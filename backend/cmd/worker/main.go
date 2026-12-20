// Command worker runs the ingestion scheduler: source syncs, document work,
// re-checks and retention.
//
// One pass is: reclaim what a dead worker left behind, honour operator sync
// requests, close tenders whose deadline has passed, queue re-checks for
// notices nobody has verified recently, sync the sources that are due (each
// under a Redis lease so two workers never crawl the same portal), then prune
// documents past their retention window. Every step is idempotent and reports
// what it did, so running two workers is boring rather than dangerous.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/tenderradar/backend/internal/config"
	"github.com/tenderradar/backend/internal/connectors"
	"github.com/tenderradar/backend/internal/database"
	"github.com/tenderradar/backend/internal/documents"
	"github.com/tenderradar/backend/internal/extract"
	"github.com/tenderradar/backend/internal/ingestion"
	"github.com/tenderradar/backend/internal/notify"
	"github.com/tenderradar/backend/internal/obs"
	"github.com/tenderradar/backend/internal/pipeline"
	"github.com/tenderradar/backend/internal/scheduler"
	"github.com/tenderradar/backend/internal/sources"
	"github.com/tenderradar/backend/internal/storage"
)

var (
	version = "dev"
	commit  = "none"
)

func main() {
	once := flag.Bool("once", false, "run a single scheduling pass and exit (CI / cron mode)")
	documentsOnly := flag.Bool("documents-only", false,
		"only drain the document queue (fetch, scan, extract text) and exit")
	maintenanceOnly := flag.Bool("maintenance-only", false,
		"run the bookkeeping jobs (reclaim, deadlines, re-checks, retention) and exit")
	digestsOnly := flag.Bool("digests-only", false,
		"queue and send email digests now, then exit")
	extractOnly := flag.Bool("extract-only", false,
		"queue due website extractions, run the queued jobs, then exit")
	flag.Parse()

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		os.Exit(1)
	}
	logger := obs.NewLogger(cfg.LogLevel, cfg.Env).With("component", "worker")

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	db, err := database.New(ctx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		logger.Error("worker cannot start without the database", "err", err)
		os.Exit(1)
	}
	defer db.Close()

	ver, dbname, err := db.ServerInfo(ctx)
	if err != nil {
		logger.Warn("could not read server info", "err", err)
	}
	logger.Info("worker started", "version", version, "commit", commit,
		"database", dbname, "server", ver)

	workerID := os.Getenv("WORKER_ID")
	if workerID == "" {
		host, _ := os.Hostname()
		workerID = fmt.Sprintf("%s-%d", host, os.Getpid())
	}
	locker := buildLocker(ctx, cfg, logger)

	client := sources.NewClient(sources.DefaultPolicy(version), logger)
	runner := pipeline.New(ingestion.NewStore(db.Pool()), logger)

	docSvc, err := newDocumentService(cfg, db.Pool(), client, logger)
	if err != nil {
		logger.Error("document pipeline unavailable", "err", err)
		os.Exit(1)
	}
	if docSvc != nil {
		// Sync stays unaware of the document stack: it just hands links over.
		runner.QueueDocuments = docSvc.Queue
	}

	// Universal extraction (Phase 11). The engine is given the *existing*
	// ingestion store as its tender router, so a tender-shaped record found on a
	// subscriber's website reaches the same organisation resolver and review
	// queue as a connector's records — it never writes to `tenders` on its own.
	exFetcher := extract.NewHTTPFetcher(logger)
	exStore := extract.NewStore(db.Pool())
	exRouter := pipeline.NewExtractTenderRouter(runner.Store, db.Pool(), logger)
	exEngine := extract.NewEngine(exStore, exFetcher, exRouter, logger)
	var exSvc *extract.Service
	if store, storeErr := storage.NewLocal(cfg.StorageRoot,
		[]byte(cfg.StorageSignKey), cfg.StorageMaxBytes); storeErr != nil {
		// Exports need a place to land; without one the service still runs
		// extraction jobs, it just cannot produce files.
		logger.Warn("extraction exports disabled: storage unavailable", "err", storeErr)
		exSvc = extract.NewService(exStore, exEngine, exFetcher, nil, logger)
	} else {
		exSvc = extract.NewService(exStore, exEngine, exFetcher, store, logger)
	}

	// Email digests (Phase 9). The service is built even when mail is off, so
	// the queue still fills and an operator can see what would have been sent.
	mailSender, unsubSigner := notify.TransportFromConfig(cfg, logger)
	alerts := notify.NewService(db.Pool(), logger, mailSender, unsubSigner, cfg.PublicBaseURL)

	if *extractOnly {
		if n, err := exSvc.QueueScheduled(ctx, 50); err != nil {
			logger.Error("could not queue website extractions", "err", err)
			os.Exit(1)
		} else if n > 0 {
			logger.Info("website extractions queued", "targets", n)
		}
		run, err := exSvc.RunQueued(ctx, 10)
		if err != nil {
			logger.Error("website extraction pass failed", "err", err, "jobs", run)
			os.Exit(1)
		}
		logger.Info("website extraction pass complete", "jobs", run)
		return
	}

	if *digestsOnly {
		if err := runDigests(ctx, logger, alerts, cfg.DigestBatch); err != nil {
			logger.Error("digest pass failed", "err", err)
			os.Exit(1)
		}
		return
	}

	if *documentsOnly {
		stats, err := docSvc.ProcessPending(ctx, cfg.DocsPerPass)
		if err != nil {
			logger.Error("document pass failed", "err", err)
			os.Exit(1)
		}
		logger.Info("document pass complete", "seen", stats.Seen, "stored", stats.Stored,
			"clean", stats.Clean, "infected", stats.Infected, "unscanned", stats.Unscanned,
			"ocr", stats.OCRDone, "ocr_blocked", stats.OCRBlocked,
			"deadlines", stats.Deadlines, "reviews", stats.Reviews, "failed", stats.Failed)
		return
	}

	if *maintenanceOnly {
		if err := runMaintenance(ctx, logger, db, docSvc); err != nil {
			logger.Error("maintenance pass failed", "err", err)
			os.Exit(1)
		}
		return
	}

	if *once {
		if err := runOnce(ctx, logger, db, client, runner, locker, workerID, docSvc, exSvc); err != nil {
			logger.Error("single pass failed", "err", err)
			os.Exit(1)
		}
		if docSvc != nil {
			if _, err := docSvc.ProcessPending(ctx, cfg.DocsPerPass); err != nil {
				logger.Error("document pass failed", "err", err)
				os.Exit(1)
			}
		}
		return
	}

	// Jitter (8.1): several workers started by the same deploy would otherwise
	// wake on the same second forever and query the same sources in lockstep.
	const baseInterval = 30 * time.Second
	for {
		if ctx.Err() != nil {
			logger.Info("shutdown signal received")
			return
		}

		// A pass gets its own context with the shutdown budget, so SIGTERM
		// during a crawl means "finish this source, release the lease, then
		// stop" rather than "abandon a half-written run". Without this the
		// lease is left to expire and the sync log is left 'running' until the
		// reclaim pass forty-five minutes later.
		passCtx, passCancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		if err := runOnce(passCtx, logger, db, client, runner, locker, workerID, docSvc, exSvc); err != nil {
			logger.Error("scheduling pass failed", "err", err)
		}
		if docSvc != nil {
			if _, err := docSvc.ProcessPending(passCtx, cfg.DocsPerPass); err != nil {
				logger.Error("document pass failed", "err", err)
			}
		}
		// Digests are cheap when nothing is due (one indexed query), so they run
		// every pass rather than on a separate 24-hour timer a restart could skip.
		if err := runDigests(passCtx, logger, alerts, cfg.DigestBatch); err != nil {
			logger.Error("digest pass failed", "err", err)
		}
		passCancel()

		jitter := time.Duration(rand.Int64N(int64(5 * time.Second)))
		timer := time.NewTimer(baseInterval + jitter)
		select {
		case <-ctx.Done():
			timer.Stop()
			logger.Info("pass finished after shutdown signal, exiting cleanly")
			return
		case <-timer.C:
		}
	}
}

// runOnce asks the database which sources are due and syncs each one that has
// a connector. Sources without a connector are listed once per pass so the gap
// stays visible instead of looking like silence.
func runOnce(ctx context.Context, logger *slog.Logger, db *database.DB, client *sources.Client,
	runner *pipeline.Runner, locker scheduler.Locker, workerID string, docSvc *documents.Service,
	exSvc *extract.Service) error {

	// Anything a dead worker left 'running' is closed first: it costs nothing,
	// and it means the rest of this pass sees a truthful picture.
	if _, err := scheduler.ReclaimAbandonedSyncLogs(ctx, db.Pool(), logger); err != nil {
		logger.Warn("could not reclaim abandoned sync logs", "err", err)
	}
	// Time is the one source of truth we have without a network round trip.
	if _, err := scheduler.SweepDeadlines(ctx, db.Pool(), logger); err != nil {
		logger.Warn("could not sweep deadlines", "err", err)
	}
	if _, err := scheduler.RecheckStale(ctx, db.Pool(), 7*24*time.Hour, 20, logger); err != nil {
		logger.Warn("could not queue re-checks", "err", err)
	}

	// Subscriber websites come next: queue whatever is due, then drain the queue
	// under the existing Redis locker. Each target gets its own lease, so one
	// slow site cannot stall the tender sources or another worker's queue.
	if exSvc != nil {
		if n, err := exSvc.QueueScheduled(ctx, 20); err != nil {
			logger.Warn("could not queue website extraction", "err", err)
		} else if n > 0 {
			logger.Info("website extraction queued", "targets", n)
		}
		if run, err := exSvc.RunQueued(ctx, 5); err != nil {
			logger.Warn("website extraction pass stopped early", "err", err, "jobs", run)
		} else if run > 0 {
			logger.Info("website extraction jobs finished", "jobs", run)
		}
	}

	// Sources an operator asked for ("sync now") jump the schedule. Doing this
	// first means a manual request is honoured even when nothing else is due.
	if n, err := consumeQueuedSyncRequests(ctx, logger, db); err != nil {
		logger.Warn("could not read manual sync requests", "err", err)
	} else if n > 0 {
		logger.Info("manual sync requests queued", "count", n)
	}

	rows, err := db.Pool().Query(ctx,
		`SELECT id::text, code, poll_interval_minutes, consecutive_failures, is_probe
		 FROM sources_due_for_sync(10)`)
	if err != nil {
		return fmt.Errorf("query due sources: %w", err)
	}
	defer rows.Close()

	type dueSource struct {
		id      string
		code    string
		probe   bool
		failure int
	}
	var due []dueSource
	for rows.Next() {
		var d dueSource
		var interval int
		if err := rows.Scan(&d.id, &d.code, &interval, &d.failure, &d.probe); err != nil {
			return fmt.Errorf("scan due source: %w", err)
		}
		due = append(due, d)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate due sources: %w", err)
	}
	if len(due) == 0 {
		logger.Debug("no sources due this pass")
		return nil
	}

	registry := connectors.Registry(client)
	var synced, unsupported, skipped int
	for _, d := range due {
		if d.probe {
			// The breaker tripped: this run is a probe, not a schedule. Say so,
			// because a "sync" of a source that keeps failing should read as a
			// recovery attempt in the logs.
			logger.Info("probing a source whose circuit breaker tripped",
				"source", d.code, "consecutive_failures", d.failure)
		}
		src, ok := registry[d.code]
		if !ok {
			unsupported++
			logger.Info("source due but no connector implemented yet", "source", d.code)
			continue
		}
		// One source, one worker: the lease (Redis when configured, otherwise
		// this process) is what makes a second worker safe to run.
		lease, ok, lockErr := locker.TryAcquire(ctx, "sync:"+d.code, sourceLockTTL)
		if lockErr != nil {
			logger.Warn("could not take the source lease", "source", d.code, "err", lockErr)
			continue
		}
		if !ok {
			skipped++
			logger.Debug("source is already being synced by another worker", "source", d.code)
			continue
		}
		stopKeepAlive := scheduler.KeepAlive(ctx, lease, sourceLockTTL, func(err error) {
			// Losing the lease means a peer may now be crawling the same portal.
			logger.Warn("lost the source lease mid-sync", "source", d.code, "err", err)
		})

		// Ask for a wider window than the poll interval on purpose: sources
		// publish date-only notices, back-date corrections and re-list old
		// tenders, and the deduplicator makes overlap free.
		since := time.Now().Add(-48 * time.Hour)
		logID, logErr := runner.Store.StartSyncLog(ctx, d.id, "sync", workerID)
		if logErr != nil {
			logger.Warn("could not open a sync log", "source", d.code, "err", logErr)
		}
		stats, syncErr := runner.Sync(ctx, src, d.id, since)
		stopKeepAlive()
		releaseCtx, releaseCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := lease.Release(releaseCtx); err != nil {
			logger.Warn("could not release the source lease", "source", d.code, "err", err)
		}
		releaseCancel()

		if syncErr != nil {
			logger.Error("sync failed", "source", d.code, "err", syncErr)
			if err := runner.Store.MarkSourceFailing(ctx, d.id, syncErr); err != nil {
				logger.Warn("could not record source failure", "source", d.code, "err", err)
			}
			if logID != "" {
				// Close the row even on failure: a 'running' row that never
				// finishes is the thing that makes a queue look stuck.
				if _, ok := ctx.Deadline(); !ok && ctx.Err() == nil {
					_ = runner.Store.FinishSyncLog(ctx, logID, pipeline.SyncLogRow(d.id, stats))
				} else {
					shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					_ = runner.Store.FinishSyncLog(shutdownCtx, logID, pipeline.SyncLogRow(d.id, stats))
					cancel()
				}
			}
			continue
		}
		if logID != "" {
			if err := runner.Store.FinishSyncLog(ctx, logID, pipeline.SyncLogRow(d.id, stats)); err != nil {
				logger.Warn("could not close the sync log", "source", d.code, "err", err)
			}
		} else if err := pipeline.RecordSyncLog(ctx, runner.Store, d.id, stats); err != nil {
			logger.Warn("could not write sync log", "source", d.code, "err", err)
		}
		synced++
	}

	// Retention goes last: it frees disk, and nothing in this pass depends on
	// the rows it removes.
	pruned, pruneErr := scheduler.PruneExpiredDocuments(ctx, db.Pool(), 100, logger)
	if pruneErr != nil {
		logger.Warn("could not prune expired documents", "err", pruneErr)
	}
	for _, doc := range pruned {
		if docSvc != nil && doc.StorageKey != "" {
			if err := docSvc.DeleteFile(doc.StorageKey); err != nil {
				logger.Warn("could not delete an expired document file",
					"key", doc.StorageKey, "err", err)
			}
		}
	}
	if len(pruned) > 0 {
		logger.Info("deleted files past their retention window", "files", len(pruned))
	}
	if docSvc != nil && docSvc.Store != nil {
		if removed, freed, sweepErr := docSvc.Store.SweepTemp(24 * time.Hour); sweepErr != nil {
			logger.Warn("could not sweep storage tmp", "err", sweepErr)
		} else if removed > 0 {
			logger.Info("swept abandoned staging files", "files", removed, "bytes_freed", freed)
		}
	}

	logger.Info("scheduling pass complete",
		"due", len(due), "synced", synced, "skipped_locked", skipped,
		"without_connector", unsupported)
	return nil
}

// consumeQueuedSyncRequests forces sources with a queued request into the due
// list by clearing last_sync_at, and marks the requests consumed so the same
// operator action cannot trigger two crawls.
func consumeQueuedSyncRequests(ctx context.Context, logger *slog.Logger, db *database.DB) (int, error) {
	rows, err := db.Pool().Query(ctx, `
		SELECT DISTINCT s.id::text, s.code
		FROM sync_requests r
		JOIN tender_sources s ON s.id = r.source_id
		WHERE r.status = 'queued'`)
	if err != nil {
		return 0, err
	}
	type pending struct{ id, code string }
	var list []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.code); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	for _, p := range list {
		// last_sync_at = NULL is the "due now" signal sources_due_for_sync reads.
		if _, err := db.Pool().Exec(ctx,
			`UPDATE tender_sources SET last_sync_at = NULL WHERE id = $1`, p.id); err != nil {
			return 0, err
		}
		if _, err := db.Pool().Exec(ctx, `
			UPDATE sync_requests SET status = 'consumed', consumed_at = now()
			WHERE source_id = $1 AND status = 'queued'`, p.id); err != nil {
			return 0, err
		}
		logger.Info("manual sync honoured", "source", p.code)
	}
	return len(list), nil
}

// newDocumentService assembles the fetch → scan → extract stack.
//
// Both collaborators are optional and both degrade honestly: without ClamAV no
// file is ever served (scan_status stays pending), and without the OCR sidecar
// no text is ever invented (ocr_status becomes unavailable). A deployment with
// neither still ingests links and still records why a deadline is missing.
func newDocumentService(cfg *config.Config, pool *pgxpool.Pool, client *sources.Client, logger *slog.Logger) (*documents.Service, error) {
	store, err := storage.NewLocal(cfg.StorageRoot, []byte(cfg.StorageSignKey), cfg.StorageMaxBytes)
	if err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}

	var scanner documents.Scanner
	switch {
	case cfg.ClamAVAddr != "":
		scanner = documents.NewClamAV(cfg.ClamAVAddr, cfg.ClamAVTimeout)
		logger.Info("virus scanning enabled", "clamav", cfg.ClamAVAddr)
	case cfg.AllowUnscannedDocuments:
		// Development only (config.Validate rejects it elsewhere). Every document
		// is stored as scan_status='skipped' so nobody can mistake it for clean.
		scanner = documents.SkippedScanner{}
		logger.Warn("DEVELOPMENT: documents are NOT scanned",
			"scan_status", "skipped", "enable", "CLAMAV_ADDR")
	default:
		logger.Warn("no CLAMAV_ADDR configured: documents will be fetched but never served")
		scanner = documents.DisabledScanner{}
	}

	var ocr documents.Extractor
	if cfg.OCRServiceURL != "" {
		ocr = documents.NewHTTPOCR(cfg.OCRServiceURL, cfg.OCRTimeout)
		logger.Info("text extraction enabled", "sidecar", cfg.OCRServiceURL)
	} else {
		logger.Warn("no OCR_SERVICE_URL configured: scanned notices will keep closing_date NULL")
		ocr = documents.NoopExtractor{}
	}

	return documents.NewService(pool, &documents.Fetcher{Client: client}, scanner, ocr, store, logger), nil
}

// sourceLockTTL bounds how long one worker may hold a source. It must exceed a
// slow crawl; KeepAlive renews it while the crawl runs, so the TTL only matters
// when a worker dies without releasing.
const sourceLockTTL = 3 * time.Minute

// buildLocker prefers Redis: it is the only way two worker processes can agree
// on who is crawling what. Without REDIS_URL a single process still gets the
// same code path, with a warning that the guarantee is now local only.
func buildLocker(ctx context.Context, cfg *config.Config, logger *slog.Logger) scheduler.Locker {
	if cfg.RedisURL != "" {
		opts, err := redis.ParseURL(cfg.RedisURL)
		if err == nil {
			client := redis.NewClient(opts)
			pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			if err := client.Ping(pingCtx).Err(); err == nil {
				logger.Info("source locking enabled", "backend", "redis")
				return scheduler.NewRedisLocker(client)
			} else {
				logger.Error("redis unreachable, source locking is process-local", "err", err)
			}
		} else {
			logger.Error("invalid REDIS_URL, source locking is process-local", "err", err)
		}
	} else {
		logger.Warn("REDIS_URL not set: source locks only work inside this process")
	}
	return scheduler.NewMemoryLocker(nil)
}

// runMaintenance runs the jobs that do not talk to a portal: reclaiming dead
// workers' rows, closing expired deadlines, queueing re-checks and pruning
// documents past their retention window. It is exposed on its own so an
// operator (or a cron entry) can run it without triggering any crawling.
// Each step is independent on purpose: a broken re-check query must not stop
// the retention prune, or a licence promise is broken by an unrelated bug.
func runMaintenance(ctx context.Context, logger *slog.Logger, db *database.DB, docSvc *documents.Service) error {
	var failures int
	step := func(name string, fn func() error) {
		if err := fn(); err != nil {
			failures++
			logger.Error("maintenance step failed", "step", name, "err", err)
		}
	}

	step("reclaim", func() error {
		n, err := scheduler.ReclaimAbandonedSyncLogs(ctx, db.Pool(), logger)
		if err == nil {
			logger.Info("reclaim pass complete", "abandoned", n)
		}
		return err
	})
	step("deadlines", func() error {
		n, err := scheduler.SweepDeadlines(ctx, db.Pool(), logger)
		if err == nil {
			logger.Info("deadline sweep complete", "closed", n)
		}
		return err
	})
	step("rechecks", func() error {
		n, err := scheduler.RecheckStale(ctx, db.Pool(), 7*24*time.Hour, 20, logger)
		if err == nil {
			logger.Info("re-check queued", "sources", n)
		}
		return err
	})

	var pruned []scheduler.PrunedDocument
	step("retention", func() error {
		var err error
		pruned, err = scheduler.PruneExpiredDocuments(ctx, db.Pool(), 100, logger)
		return err
	})
	var files int
	for _, doc := range pruned {
		if docSvc != nil && doc.StorageKey != "" {
			if err := docSvc.DeleteFile(doc.StorageKey); err != nil {
				logger.Warn("could not delete an expired document file", "key", doc.StorageKey, "err", err)
				continue
			}
			files++
		}
	}
	logger.Info("retention prune complete", "documents", len(pruned), "files_deleted", files)

	if docSvc != nil && docSvc.Store != nil {
		// Staging files from a crashed write are invisible to Usage() and would
		// sit there forever; a day is long enough to exclude a live write.
		step("tmp-sweep", func() error {
			removed, freed, err := docSvc.Store.SweepTemp(24 * time.Hour)
			if err == nil {
				logger.Info("storage tmp swept", "files", removed, "bytes_freed", freed)
			}
			return err
		})
	}
	if failures > 0 {
		return fmt.Errorf("%d maintenance step(s) failed", failures)
	}
	return nil
}

// runDigests is the digest pass: queue what is due, then empty the queue.
//
// The two halves are separate on purpose. QueueDue decides who should hear
// something and writes the deliveries under a unique (preference, period) key;
// SendQueued mails them. Running both here keeps the common case (one pass, one
// digest) simple, while a crash between them only delays mail to the next pass.
func runDigests(ctx context.Context, logger *slog.Logger, alerts *notify.Service, batch int) error {
	// A sender that died mid-conversation left a claim behind; put it back.
	if n, err := alerts.ReclaimStuck(ctx); err != nil {
		return err
	} else if n > 0 {
		logger.Warn("returned abandoned digest claims to the queue", "count", n)
	}

	q, err := alerts.QueueDue(ctx, batch)
	if err != nil {
		return err
	}
	if q.Queued > 0 || q.Suppressed > 0 {
		logger.Info("digest queue built", "considered", q.Considered, "queued", q.Queued,
			"already_sent", q.Skipped, "no_matches", q.Empty, "quiet_hours", q.Graced,
			"suppressed", q.Suppressed)
	}

	sent, err := alerts.SendQueued(ctx, batch)
	if errors.Is(err, notify.ErrNoTransport) {
		// Expected when SMTP_ADDR is unset: the queue is the record of what would
		// have been sent, and it is not a pass failure.
		logger.Debug("digests queued but not sent: no mail transport configured", "queued", q.Queued)
		return nil
	}
	if err != nil {
		return err
	}
	if sent.Claimed > 0 {
		logger.Info("digest queue drained", "claimed", sent.Claimed, "sent", sent.Sent,
			"failed", sent.Failed, "suppressed", sent.Suppressed, "empty", sent.Abandoned)
	}
	return nil
}
