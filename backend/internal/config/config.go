// Package config loads and validates process configuration from the
// environment. Startup fails fast and loudly: a service that boots with a
// missing secret is worse than one that refuses to boot.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the full runtime configuration shared by api and worker.
type Config struct {
	Env      string
	LogLevel string

	// HTTP
	Addr            string
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	ShutdownTimeout time.Duration
	CORSOrigins     []string
	RateLimitRPM    int

	// Rate limiting (spec §6.4). A tier of 0 disables that tier.
	RateLimitPublicRPM int
	RateLimitAuthRPM   int
	RateLimitAdminRPM  int
	// InternalAPIToken lets first-party traffic (the Next server rendering a
	// page) skip the public budget. Without it every visitor would share the
	// web server's single address and the site would rate limit itself.
	InternalAPIToken string
	// RateLimitTrustForwarded reads the client address from X-Forwarded-For.
	// It is off by default: trusting a header the caller controls would let
	// anyone mint a fresh budget per request. Turn it on only behind Caddy.
	RateLimitTrustForwarded bool

	// Postgres (app role only — never the migration owner)
	DatabaseURL string
	DBMaxConns  int32

	// Redis
	RedisURL string

	// Local object storage (ADR-0002)
	StorageRoot     string
	StorageSignKey  string
	StorageMaxBytes int64
	StorageSignTTL  time.Duration

	// Documents: text extraction + malware scanning (Phase 5)
	OCRServiceURL string // empty = text extraction disabled (never guessed)
	OCRTimeout    time.Duration
	ClamAVAddr    string // empty = no scanner: files are kept but never served
	ClamAVTimeout time.Duration
	DocsPerPass   int
	ScanMaxBytes  int64
	// AllowUnscannedDocuments is the development escape hatch for sandboxes
	// with no ClamAV. It is rejected outright outside development, and even then
	// the documents are marked scan_status='skipped' so the state is visible
	// rather than disguised as 'clean'.
	AllowUnscannedDocuments bool

	// Auth (replaces Supabase Auth)
	JWTSecret       string
	JWTIssuer       string
	AccessTokenTTL  time.Duration
	RefreshTokenTTL time.Duration

	// Email digests (Phase 9). SMTPAddr empty means mail is disabled, and the
	// worker says so loudly rather than quietly dropping every digest.
	SMTPAddr        string // host:port, e.g. mailpit:1025
	SMTPFrom        string
	SMTPFromName    string
	SMTPUsername    string
	SMTPPassword    string
	SMTPImplicitTLS bool
	SMTPRequireTLS  bool
	SMTPTimeout     time.Duration
	// PublicBaseURL is what email links point at; it must be the public origin,
	// not the internal service address.
	PublicBaseURL string
	// UnsubscribeSecret signs unsubscribe links. Falls back to JWTSecret with a
	// warning: a separate key lets links be invalidated without logging everyone
	// out, but a missing one must not break sending.
	UnsubscribeSecret string
	DigestBatch       int
	DigestInterval    time.Duration

	// Scraping politeness
	UserAgent           string
	HTTPTimeout         time.Duration
	DefaultRateLimitRPM int
	CircuitBreakerLimit int
}

// Load reads the environment, applies non-secret defaults, then validates.
func Load() (*Config, error) {
	c := &Config{
		Env:      env("ENV", "development"),
		LogLevel: env("LOG_LEVEL", "info"),
		Addr:     env("ADDR", ":8080"),

		DatabaseURL: os.Getenv("DATABASE_URL"),
		RedisURL:    os.Getenv("REDIS_URL"),

		InternalAPIToken:        os.Getenv("INTERNAL_API_TOKEN"),
		RateLimitPublicRPM:      envInt("RATE_LIMIT_PUBLIC_RPM", 120),
		RateLimitAuthRPM:        envInt("RATE_LIMIT_AUTH_RPM", 20),
		RateLimitAdminRPM:       envInt("RATE_LIMIT_ADMIN_RPM", 300),
		RateLimitTrustForwarded: env("RATE_LIMIT_TRUST_FORWARDED", "") == "true",

		StorageRoot:    env("STORAGE_ROOT", "./data/storage"),
		StorageSignKey: os.Getenv("STORAGE_SIGN_KEY"),
		JWTSecret:      os.Getenv("JWT_SECRET"),
		JWTIssuer:      env("JWT_ISSUER", "tenderradar"),

		UserAgent: env("BOT_USER_AGENT", "TenderRadarBot/1.0 (+https://tenderradar.pk/bot)"),
	}

	var err error
	if c.ReadTimeout, err = envDuration("READ_TIMEOUT", 15*time.Second); err != nil {
		return nil, err
	}
	if c.WriteTimeout, err = envDuration("WRITE_TIMEOUT", 45*time.Second); err != nil {
		return nil, err
	}
	if c.ShutdownTimeout, err = envDuration("SHUTDOWN_TIMEOUT", 20*time.Second); err != nil {
		return nil, err
	}
	if c.StorageSignTTL, err = envDuration("STORAGE_SIGN_TTL", 10*time.Minute); err != nil {
		return nil, err
	}
	if c.AccessTokenTTL, err = envDuration("ACCESS_TOKEN_TTL", 15*time.Minute); err != nil {
		return nil, err
	}
	if c.RefreshTokenTTL, err = envDuration("REFRESH_TOKEN_TTL", 720*time.Hour); err != nil {
		return nil, err
	}
	if c.HTTPTimeout, err = envDuration("HTTP_TIMEOUT", 45*time.Second); err != nil {
		return nil, err
	}

	c.DBMaxConns = int32(envInt("DB_POOL_MAX_CONNS", 20))
	c.RateLimitRPM = envInt("API_RATE_LIMIT_RPM", 120)
	c.DefaultRateLimitRPM = envInt("DEFAULT_RATE_LIMIT_RPM", 10)
	c.CircuitBreakerLimit = envInt("CIRCUIT_BREAKER_THRESHOLD", 5)
	c.StorageMaxBytes = int64(envInt("STORAGE_MAX_BYTES", 50<<20))
	c.OCRServiceURL = strings.TrimRight(env("OCR_SERVICE_URL", ""), "/")

	c.SMTPAddr = os.Getenv("SMTP_ADDR")
	c.SMTPFrom = env("SMTP_FROM", "alerts@tenderradar.pk")
	c.SMTPFromName = env("SMTP_FROM_NAME", "TenderRadar Alerts")
	c.SMTPUsername = os.Getenv("SMTP_USERNAME")
	c.SMTPPassword = os.Getenv("SMTP_PASSWORD")
	c.SMTPImplicitTLS = env("SMTP_IMPLICIT_TLS", "") == "true"
	c.SMTPRequireTLS = env("SMTP_REQUIRE_TLS", "") == "true"
	c.PublicBaseURL = strings.TrimRight(env("PUBLIC_BASE_URL", "http://localhost:3000"), "/")
	c.UnsubscribeSecret = os.Getenv("UNSUBSCRIBE_SECRET")
	c.DigestBatch = envInt("DIGEST_BATCH", 50)
	if c.DigestInterval, err = envDuration("DIGEST_INTERVAL", time.Hour); err != nil {
		return nil, err
	}
	if c.SMTPTimeout, err = envDuration("SMTP_TIMEOUT", 30*time.Second); err != nil {
		return nil, err
	}
	c.ClamAVAddr = os.Getenv("CLAMAV_ADDR")
	c.DocsPerPass = envInt("DOCUMENTS_PER_PASS", 25)
	c.AllowUnscannedDocuments = env("ALLOW_UNSCANNED_DOCUMENTS", "") == "true"
	c.ScanMaxBytes = int64(envInt("SCAN_MAX_BYTES", 25<<20))
	if c.OCRTimeout, err = envDuration("OCR_TIMEOUT", 2*time.Minute); err != nil {
		return nil, err
	}
	if c.ClamAVTimeout, err = envDuration("CLAMAV_TIMEOUT", 30*time.Second); err != nil {
		return nil, err
	}

	if v := os.Getenv("CORS_ALLOWED_ORIGINS"); v != "" {
		for _, o := range strings.Split(v, ",") {
			if o = strings.TrimSpace(o); o != "" {
				c.CORSOrigins = append(c.CORSOrigins, o)
			}
		}
	}
	return c, c.Validate()
}

// DatabaseURL is the one setting a maintenance command needs. Recovery has to
// work while the app's secrets are missing or being rotated, so it validates
// nothing else — cmd/setpassword runs on a host where JWT_SECRET may well be
// exactly what is broken.
func DatabaseURL() (string, error) {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return "", errors.New("DATABASE_URL is required")
	}
	if !strings.HasPrefix(url, "postgres://") && !strings.HasPrefix(url, "postgresql://") {
		return "", errors.New("DATABASE_URL must be a postgres:// or postgresql:// URL")
	}
	return url, nil
}

// Validate enforces the invariants we refuse to boot without.
func (c *Config) Validate() error {
	var problems []string

	if c.DatabaseURL == "" {
		problems = append(problems, "DATABASE_URL is required")
	} else if !strings.HasPrefix(c.DatabaseURL, "postgres://") &&
		!strings.HasPrefix(c.DatabaseURL, "postgresql://") {
		problems = append(problems, "DATABASE_URL must be a postgres:// or postgresql:// URL")
	}
	if len(c.JWTSecret) < 32 {
		problems = append(problems, "JWT_SECRET must be at least 32 characters (openssl rand -base64 48)")
	}
	if c.AllowUnscannedDocuments && c.Env != "development" {
		problems = append(problems,
			"ALLOW_UNSCANNED_DOCUMENTS is a development-only switch; run a virus scanner in production")
	}
	if len(c.StorageSignKey) < 32 {
		problems = append(problems, "STORAGE_SIGN_KEY must be at least 32 characters")
	}
	if c.StorageRoot == "" {
		problems = append(problems, "STORAGE_ROOT is required")
	}
	if c.StorageMaxBytes <= 0 {
		problems = append(problems, "STORAGE_MAX_BYTES must be positive")
	}
	if c.DBMaxConns <= 0 {
		problems = append(problems, "DB_POOL_MAX_CONNS must be positive")
	}
	if c.InternalAPIToken != "" && len(c.InternalAPIToken) < 24 {
		problems = append(problems, "INTERNAL_API_TOKEN must be at least 24 characters")
	}
	if c.SMTPAddr != "" {
		// The address is host:port; a bare host silently makes net.Dial guess.
		if !strings.Contains(c.SMTPAddr, ":") {
			problems = append(problems, "SMTP_ADDR must be host:port (e.g. mailpit:1025)")
		}
		if strings.TrimSpace(c.SMTPFrom) == "" {
			problems = append(problems, "SMTP_FROM is required when SMTP_ADDR is set")
		}
	}
	if c.SMTPRequireTLS && c.SMTPImplicitTLS {
		problems = append(problems, "SMTP_REQUIRE_TLS and SMTP_IMPLICIT_TLS are mutually exclusive")
	}
	if !strings.HasPrefix(c.PublicBaseURL, "http") {
		problems = append(problems, "PUBLIC_BASE_URL must be an absolute http(s) URL")
	}
	if c.DigestBatch <= 0 {
		problems = append(problems, "DIGEST_BATCH must be positive")
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		problems = append(problems, fmt.Sprintf("LOG_LEVEL %q must be debug|info|warn|error", c.LogLevel))
	}

	if len(problems) > 0 {
		return fmt.Errorf("invalid configuration:\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

// IsProduction reports whether hardened defaults should apply.
func (c *Config) IsProduction() bool { return c.Env == "production" }

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envDuration(key string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a valid duration (e.g. 15m, 720h)", key, v)
	}
	return d, nil
}
