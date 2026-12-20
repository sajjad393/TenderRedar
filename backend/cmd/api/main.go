// Command api serves the public and admin HTTP API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tenderradar/backend/internal/admin"
	"github.com/tenderradar/backend/internal/api"
	"github.com/tenderradar/backend/internal/auth"
	"github.com/tenderradar/backend/internal/catalog"
	"github.com/tenderradar/backend/internal/config"
	"github.com/tenderradar/backend/internal/database"
	"github.com/tenderradar/backend/internal/extract"
	"github.com/tenderradar/backend/internal/notify"
	"github.com/tenderradar/backend/internal/obs"
	"github.com/tenderradar/backend/internal/ratelimit"
	"github.com/tenderradar/backend/internal/storage"
)

// Overridden at build time: -X main.version=… -X main.commit=…
var (
	version = "dev"
	commit  = "none"
)

func main() {
	healthcheck := flag.Bool("healthcheck", false, "probe the local /health endpoint and exit (container healthcheck)")
	flag.Parse()

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		os.Exit(1)
	}
	logger := obs.NewLogger(cfg.LogLevel, cfg.Env)

	if *healthcheck {
		os.Exit(probe(cfg.Addr))
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// The API must not refuse to start while Postgres is briefly unavailable
	// (compose start order, failover) — it starts and reports itself unready.
	db, err := database.New(ctx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		logger.Error("database unavailable at startup — serving as NOT ready", "err", err)
	} else {
		defer db.Close()
		logger.Info("database connected")
	}

	// Rate limiting (spec §6.4) lives in Redis so that two replicas cannot each
	// hand out the full budget. No REDIS_URL means one process with no shared
	// state: the limiter is simply off, which is the right default for a bare
	// `go run ./cmd/api`.
	srv := &api.Server{
		Cfg:   cfg,
		Log:   logger,
		Build: api.BuildInfo{Version: version, Commit: commit},
	}
	if db != nil {
		srv.DB = db

		// Public read model: tenders, organisations, categories, sources.
		srv.Catalog = catalog.New(db.Pool())

		// Operator surface (spec §6.3). Mounted only alongside auth: every
		// admin route needs an authenticated reviewer or admin.
		srv.Admin = admin.New(db.Pool())

		// Subscriber surface (Phase 9): saved tenders, alert preferences and the
		// unsubscribe endpoint. The api mints unsubscribe links but does not
		// send digests — that is the worker's job.
		mailSender, unsubSigner := notify.TransportFromConfig(cfg, logger)
		srv.Alerts = notify.NewService(db.Pool(), logger, mailSender, unsubSigner, cfg.PublicBaseURL)

		// Document downloads: signed URLs over the local store, gated on the
		// source's copy permission and the scanner verdict (spec §5.4).
		if store, storeErr := storage.NewLocal(cfg.StorageRoot,
			[]byte(cfg.StorageSignKey), cfg.StorageMaxBytes); storeErr != nil {
			logger.Error("document downloads disabled: storage unavailable", "err", storeErr)
		} else {
			srv.Store = store
			srv.Documents = api.NewDocumentStore(db.Pool())

			// Universal extraction (Phase 11): subscriber-registered websites,
			// their datasets and their export files. Exports land in the same
			// store as documents, so one retention policy and one backup cover
			// both.
			exStore := extract.NewStore(db.Pool())
			exFetcher := extract.NewHTTPFetcher(logger)
			exEngine := extract.NewEngine(exStore, exFetcher, nil, logger)
			srv.Extraction = extract.NewService(exStore, exEngine, exFetcher, store, logger)
			// The signed-URL handler redirects clients to /files/…; serving those
			// and the usage gauge are Phase 5.6 and live on the same router.
			if usage, err := storage.CollectUsage(store); err != nil {
				logger.Warn("could not read storage usage", "err", err)
			} else {
				logger.Info("storage ready", "root", store.Root(),
					"files", usage.Files, "bytes", usage.Bytes)
			}
		}

		// Auth is real here: argon2id + JWT + rotating refresh tokens, all in
		// our own tables (ADR-0001 §4). No third-party auth service.
		issuer, err := auth.NewTokenIssuer(cfg.JWTSecret, cfg.JWTIssuer, cfg.AccessTokenTTL)
		if err != nil {
			logger.Error("auth disabled: invalid token config", "err", err)
		} else {
			svc := auth.NewService(auth.NewPgStore(db.Pool()), auth.Config{
				Issuer:     issuer,
				RefreshTTL: cfg.RefreshTokenTTL,
			})
			srv.Auth = &auth.Handlers{
				Svc:    svc,
				Cookie: auth.DefaultCookieConfig(cfg.IsProduction()),
				// Password reset mail goes out through the same SMTP transport
				// as the digests, so there is one place to configure mail and
				// one place it can break.
				Mail:    srv.Alerts,
				BaseURL: cfg.PublicBaseURL,
				Log:     logger,
			}
			logger.Info("auth enabled", "access_ttl", cfg.AccessTokenTTL.String(),
				"refresh_ttl", cfg.RefreshTokenTTL.String(),
				"cookie_secure", cfg.IsProduction())
		}
	}

	if cfg.RedisURL != "" {
		if rl, err := ratelimit.Dial(ctx, cfg.RedisURL); err != nil {
			logger.Error("rate limiting disabled: redis unreachable", "err", err)
		} else {
			srv.Limiter = ratelimit.New(rl, time.Minute, logger)
			logger.Info("rate limiting enabled",
				"window", "1m",
				"public_rpm", cfg.RateLimitPublicRPM,
				"auth_rpm", cfg.RateLimitAuthRPM,
				"admin_rpm", cfg.RateLimitAdminRPM,
				"trust_forwarded", cfg.RateLimitTrustForwarded)
		}
	} else {
		logger.Warn("rate limiting disabled: REDIS_URL is not set")
	}

	httpServer := &http.Server{
		Addr:         cfg.Addr,
		Handler:      api.NewRouter(srv),
		ReadTimeout:  cfg.ReadTimeout,
		WriteTimeout: cfg.WriteTimeout,
		IdleTimeout:  90 * time.Second,
		ErrorLog:     slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	go func() {
		logger.Info("api listening", "addr", cfg.Addr, "version", version, "env", cfg.Env)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server failed", "err", err)
			cancel()
		}
	}()

	<-ctx.Done()
	logger.Info("shutdown signal received", "grace", cfg.ShutdownTimeout.String())

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer shutdownCancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "err", err)
		os.Exit(1)
	}
	logger.Info("shutdown complete")
}

// probe hits /health on the local listener. Used by HEALTHCHECK in the image.
func probe(addr string) int {
	if addr == "" || addr[0] == ':' {
		addr = "127.0.0.1" + addr
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + addr + "/health")
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck: status %d\n", resp.StatusCode)
		return 1
	}
	return 0
}
