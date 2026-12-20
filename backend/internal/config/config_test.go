package config

import (
	"strings"
	"testing"
	"time"
)

func setValidEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://app:pw@localhost:5432/tenderradar")
	t.Setenv("JWT_SECRET", strings.Repeat("a", 40))
	t.Setenv("STORAGE_SIGN_KEY", strings.Repeat("b", 40))
	t.Setenv("STORAGE_ROOT", t.TempDir())
}

func TestLoadValid(t *testing.T) {
	setValidEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.AccessTokenTTL != 15*time.Minute {
		t.Errorf("AccessTokenTTL = %v, want 15m", c.AccessTokenTTL)
	}
	if c.DBMaxConns != 20 {
		t.Errorf("DBMaxConns = %d, want 20", c.DBMaxConns)
	}
}

func TestMissingSecretsFailFast(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://app:pw@localhost:5432/x")
	t.Setenv("JWT_SECRET", "short")
	t.Setenv("STORAGE_SIGN_KEY", "")
	_, err := Load()
	if err == nil {
		t.Fatal("expected error for short/absent secrets")
	}
	for _, want := range []string{"JWT_SECRET", "STORAGE_SIGN_KEY"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention %s", err, want)
		}
	}
}

func TestBadDatabaseScheme(t *testing.T) {
	setValidEnv(t)
	t.Setenv("DATABASE_URL", "mysql://nope")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "postgres://") {
		t.Fatalf("want scheme error, got %v", err)
	}
}

func TestBadDuration(t *testing.T) {
	setValidEnv(t)
	t.Setenv("ACCESS_TOKEN_TTL", "fifteen minutes")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ACCESS_TOKEN_TTL") {
		t.Fatalf("want duration error, got %v", err)
	}
}

func TestCORSParsing(t *testing.T) {
	setValidEnv(t)
	t.Setenv("CORS_ALLOWED_ORIGINS", "https://tenderradar.pk, http://localhost:3000 ,")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.CORSOrigins) != 2 || c.CORSOrigins[1] != "http://localhost:3000" {
		t.Fatalf("origins = %#v", c.CORSOrigins)
	}
}

// TestAllowUnscannedRejectedOutsideDevelopment guards the one switch that can
// put unverified bytes in front of users: it must be impossible to turn on in
// production by accident.
func TestAllowUnscannedRejectedOutsideDevelopment(t *testing.T) {
	base := func() map[string]string {
		return map[string]string{
			"DATABASE_URL":              "postgres://u:p@localhost:5432/db",
			"JWT_SECRET":                strings.Repeat("a", 40),
			"STORAGE_SIGN_KEY":          strings.Repeat("b", 40),
			"ALLOW_UNSCANNED_DOCUMENTS": "true",
		}
	}

	t.Setenv("ENV", "development")
	for k, v := range base() {
		t.Setenv(k, v)
	}
	if _, err := Load(); err != nil {
		t.Fatalf("development should accept the switch: %v", err)
	}

	t.Setenv("ENV", "production")
	if _, err := Load(); err == nil {
		t.Fatal("production must reject ALLOW_UNSCANNED_DOCUMENTS")
	} else if !strings.Contains(err.Error(), "ALLOW_UNSCANNED_DOCUMENTS") {
		t.Fatalf("error should name the offending variable: %v", err)
	}
}

// TestDocumentConfigDefaults keeps the "no scanner, no OCR" deployment honest.
func TestDocumentConfigDefaults(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://u:p@localhost:5432/db")
	t.Setenv("JWT_SECRET", strings.Repeat("a", 40))
	t.Setenv("STORAGE_SIGN_KEY", strings.Repeat("b", 40))
	cfg, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.OCRServiceURL != "" || cfg.ClamAVAddr != "" {
		t.Fatalf("scanner and OCR must be opt-in, got ocr=%q clamav=%q",
			cfg.OCRServiceURL, cfg.ClamAVAddr)
	}
	if cfg.DocsPerPass <= 0 {
		t.Fatalf("DocsPerPass = %d", cfg.DocsPerPass)
	}
	if cfg.AllowUnscannedDocuments {
		t.Fatal("unscanned documents must be off by default")
	}
}

// TestDatabaseURLAcceptsPartialConfig pins the contract cmd/setpassword relies
// on: a recovery command must work with nothing but DATABASE_URL set.
func TestDatabaseURLAcceptsPartialConfig(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://user@localhost/db")
	t.Setenv("JWT_SECRET", "")
	t.Setenv("STORAGE_SIGN_KEY", "")
	if _, err := DatabaseURL(); err != nil {
		t.Fatalf("DatabaseURL() with a valid URL = %v", err)
	}
	t.Setenv("DATABASE_URL", "")
	if _, err := DatabaseURL(); err == nil {
		t.Fatal("DatabaseURL() with no URL should fail")
	}
	t.Setenv("DATABASE_URL", "mysql://nope")
	if _, err := DatabaseURL(); err == nil {
		t.Fatal("DatabaseURL() with a non-postgres URL should fail")
	}
}
