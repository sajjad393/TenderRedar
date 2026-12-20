package documents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tenderradar/backend/internal/ingestion"
	"github.com/tenderradar/backend/internal/sources"
	"github.com/tenderradar/backend/internal/storage"
)

// ocr_status vocabulary (mirrors migrations/0004_documents.sql).
const (
	OcrNotNeeded   = "not_needed"  // not a PDF, or the file was never parsed
	OcrDone        = "done"        // text extracted
	OcrUnavailable = "unavailable" // no engine / engine failed; never guessed
)

// scan_status vocabulary.
const (
	ScanPending  = "pending"
	ScanClean    = "clean"
	ScanInfected = "infected"
	ScanSkipped  = "skipped"
)

// verified reports whether a document may be read and cited. 'skipped' only
// occurs when the operator explicitly disabled scanning in development.
func verified(scanStatus string) bool {
	return scanStatus == ScanClean || scanStatus == ScanSkipped
}

// Stats summarises one document-ingestion run.
type Stats struct {
	Seen       int
	Fetched    int
	Stored     int // local copies written (allow_document_copy only)
	Clean      int
	Infected   int
	Unscanned  int
	OCRDone    int
	OCRBlocked int
	Deadlines  int // closing dates filled in from extracted text
	Reviews    int // records queued for a human
	Failed     int
}

// Service ingests documents for one tender.
type Service struct {
	Pool    *pgxpool.Pool
	Fetcher *Fetcher
	Scanner Scanner
	OCR     Extractor
	Store   *storage.Local
	Log     *slog.Logger
	Now     func() time.Time
	// MaxTextChars caps how much extracted text we persist per document.
	MaxTextChars int
}

// DeleteFile removes a stored document. Retention is a promise made to a
// source's licence terms, so the file goes when the window closes, not "later".
func (s *Service) DeleteFile(key string) error {
	if s.Store == nil {
		return nil
	}
	err := s.Store.Delete(key)
	if errors.Is(err, storage.ErrNotFound) {
		return nil // already gone: the promise is kept either way
	}
	return err
}

func NewService(pool *pgxpool.Pool, fetcher *Fetcher, scanner Scanner, ocr Extractor, store *storage.Local, log *slog.Logger) *Service {
	return &Service{
		Pool: pool, Fetcher: fetcher, Scanner: scanner, OCR: ocr, Store: store, Log: log,
		Now: time.Now, MaxTextChars: 200_000,
	}
}

// Task is one unit of document work: a queued row plus the context the sink
// needs to cite and store it.
type Task struct {
	ID         string
	TenderID   string
	SourceID   string
	PublicCode string
	URL        string
	DocType    string
	Title      string
}

// Queue records document links for a tender as pending work. It is deliberately
// cheap and idempotent: the sync path calls it while it still holds the parsed
// listing, and the worker does the expensive part later.
func (s *Service) Queue(ctx context.Context, tenderID, sourceID string, docs []sources.RawDocument) (int, error) {
	queued := 0
	for _, d := range docs {
		if d.URL == "" {
			continue
		}
		tag, err := s.Pool.Exec(ctx, `
			INSERT INTO tender_documents
				(tender_id, source_id, doc_type, title, original_url,
				 fetch_status, scan_status, ocr_status)
			VALUES ($1, $2, $3, NULLIF($4::text, ''), $5, 'pending', 'pending', 'pending')
			ON CONFLICT (tender_id, original_url, version_no) DO NOTHING`,
			tenderID, sourceID, canonicalDocType(d.DocType), d.Title, d.URL)
		if err != nil {
			return queued, fmt.Errorf("queue document %s: %w", d.URL, err)
		}
		queued += int(tag.RowsAffected())
	}
	return queued, nil
}

// IngestDocuments queues and immediately processes the documents of one tender.
// The scheduler uses Queue + ProcessPending instead; this exists for the CLI,
// tests, and for sources whose documents must be read before publishing.
func (s *Service) IngestDocuments(ctx context.Context, tenderID, sourceID, publicCode string, docs []sources.RawDocument) (Stats, error) {
	var stats Stats
	if _, err := s.Queue(ctx, tenderID, sourceID, docs); err != nil {
		return stats, err
	}
	tasks, err := s.pendingTasks(ctx, tenderID, len(docs)+1)
	if err != nil {
		return stats, err
	}
	for _, task := range tasks {
		stats.Seen++
		if err := s.Process(ctx, task, &stats); err != nil {
			stats.Failed++
			s.Log.Warn("document failed", "url", task.URL, "err", err)
		}
	}
	return stats, nil
}

// MaxAttempts bounds retries so a permanently broken file cannot occupy the
// queue for ever.
const MaxAttempts = 3

// pendingTasks loads outstanding work. When tenderID is empty it drains the
// global queue, oldest first.
func (s *Service) pendingTasks(ctx context.Context, tenderID string, limit int) ([]Task, error) {
	if limit <= 0 {
		limit = 25
	}
	q := `
		SELECT d.id::text, d.tender_id::text, d.source_id::text, t.public_code,
		       d.original_url, d.doc_type, COALESCE(d.title, '')
		FROM tender_documents d
		JOIN tenders t ON t.id = d.tender_id
		WHERE (d.fetch_status IN ('pending', 'failed') OR d.ocr_status = 'pending')
		  AND d.fetch_attempts < $1
		  AND d.created_at > now() - interval '14 days'
		  AND ($2 = '' OR d.tender_id = $2::uuid)`
	rows, err := s.Pool.Query(ctx, q+`
		ORDER BY d.created_at, d.id
		LIMIT $3`, MaxAttempts, tenderID, limit)
	if err != nil {
		return nil, fmt.Errorf("load document queue: %w", err)
	}
	defer rows.Close()

	var out []Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.TenderID, &t.SourceID, &t.PublicCode,
			&t.URL, &t.DocType, &t.Title); err != nil {
			return nil, fmt.Errorf("scan document task: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// QueueDepth reports outstanding work, for readiness and dashboards.
func (s *Service) QueueDepth(ctx context.Context) (pending, blocked int, err error) {
	err = s.Pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE fetch_status IN ('pending','failed')
		                           OR ocr_status = 'pending')::int,
		       count(*) FILTER (WHERE ocr_status = 'unavailable')::int
		FROM tender_documents
		WHERE created_at > now() - interval '14 days'`).Scan(&pending, &blocked)
	return pending, blocked, err
}

// ProcessPending drains up to limit queued documents.
func (s *Service) ProcessPending(ctx context.Context, limit int) (Stats, error) {
	tasks, err := s.pendingTasks(ctx, "", limit)
	if err != nil {
		return Stats{}, err
	}
	var stats Stats
	for _, task := range tasks {
		stats.Seen++
		if err := s.Process(ctx, task, &stats); err != nil {
			stats.Failed++
			s.Log.Warn("document failed", "url", task.URL, "err", err)
		}
	}
	if stats.Seen > 0 {
		s.Log.Info("document pass complete",
			"seen", stats.Seen, "stored", stats.Stored, "ocr", stats.OCRDone,
			"ocr_blocked", stats.OCRBlocked, "deadlines", stats.Deadlines,
			"reviews", stats.Reviews, "failed", stats.Failed)
	}
	return stats, nil
}

// Process does the work for one queued document.
func (s *Service) Process(ctx context.Context, task Task, stats *Stats) error {
	docID, tenderID, sourceID, publicCode, d := task.ID, task.TenderID, task.SourceID, task.PublicCode, task
	if _, err := s.Pool.Exec(ctx,
		`UPDATE tender_documents SET fetch_attempts = fetch_attempts + 1,
		        last_attempt_at = now(), updated_at = now() WHERE id = $1`, docID); err != nil {
		return fmt.Errorf("bump attempt: %w", err)
	}

	fetched, err := s.Fetcher.Fetch(ctx, d.URL)
	if err != nil {
		s.markFetchFailed(ctx, docID, err)
		return err
	}
	stats.Fetched++

	// 1. Copy gate: we host a file only when the source's terms allow it.
	allowed, err := s.copyAllowed(ctx, sourceID)
	if err != nil {
		return err
	}
	var storageKey *string
	if allowed {
		res, err := s.Store.PutDocument(publicCode, 1, fetched.Bytes, fetched.ContentType)
		if err != nil {
			return fmt.Errorf("store document: %w", err)
		}
		storageKey = &res.RelPath
		stats.Stored++
	}

	// 2. Scan. Anything that is not provably clean stays unservable.
	scanStatus, scanNote := ScanPending, ""
	verdict, err := s.Scanner.Scan(ctx, fetched.Bytes)
	switch {
	case err == nil && verdict.Clean && verdict.Skipped:
		// Development only: nothing inspected these bytes. The status says so.
		scanStatus = ScanSkipped
		stats.Clean++
	case err == nil && verdict.Clean:
		scanStatus = ScanClean
		stats.Clean++
	case err == nil && !verdict.Clean:
		scanStatus = ScanInfected
		scanNote = verdict.Signature
		stats.Infected++
		// Quarantine: the verdict is on the row, the bytes are gone. Keeping a
		// known-malicious file in the same directory that serves downloads is a
		// liability we get nothing for.
		if storageKey != nil {
			if delErr := s.Store.Delete(*storageKey); delErr != nil {
				s.Log.Warn("could not quarantine infected copy", "key", *storageKey, "err", delErr)
			}
			storageKey = nil
			stats.Stored--
		}
	default:
		// Scanner down: keep the row, drop the copy. We never serve unverified
		// bytes and never claim they were checked.
		scanStatus = ScanPending
		scanNote = err.Error()
		stats.Unscanned++
		if storageKey != nil {
			if delErr := s.Store.Delete(*storageKey); delErr != nil {
				s.Log.Warn("could not remove unscanned copy", "key", *storageKey, "err", delErr)
			}
			storageKey = nil
			stats.Stored--
		}
	}

	ocrStatus, extracted, pages, chars, ocrNote := OcrNotNeeded, "", 0, 0, ""
	if fetched.IsPDF() && verified(scanStatus) {
		res, err := s.OCR.Extract(ctx, fetched.Bytes)
		switch {
		case err == nil:
			ocrStatus, extracted = OcrDone, truncate(res.Text, s.MaxTextChars)
			pages, chars = res.Pages, len([]rune(extracted))
			stats.OCRDone++
		default:
			ocrStatus = OcrUnavailable
			ocrNote = err.Error()
			stats.OCRBlocked++
			s.Log.Info("text extraction unavailable", "url", d.URL, "reason", ocrNote)
		}
	}

	if _, err := s.Pool.Exec(ctx, `
		UPDATE tender_documents SET
			storage_key = $2,
			mime_type = $3,
			file_size_bytes = $4,
			sha256_hash = $5,
			scan_status = $6,
			ocr_status = $7,
			extracted_text = NULLIF($8::text, ''),
			page_count = $9,
			extracted_chars = $10,
			fetch_status = 'ok',
			fetch_error = NULLIF($11::text, ''),
			updated_at = now()
		WHERE id = $1`,
		docID, storageKey, fetched.ContentType, fetched.Size, fetched.SHA256,
		scanStatus, ocrStatus, extracted, pages, chars, scanNote); err != nil {
		return fmt.Errorf("update document: %w", err)
	}

	// 3. Only a clean, text-bearing document may inform the deadline.
	if verified(scanStatus) && extracted != "" {
		filled, review, err := s.applyDeadline(ctx, tenderID, sourceID, d.URL, extracted)
		if err != nil {
			return err
		}
		if filled {
			stats.Deadlines++
		}
		if review {
			stats.Reviews++
		}
	} else if verified(scanStatus) && fetched.IsPDF() {
		// A readable document that yielded no text is the CDA case: an image-only
		// scan with no OCR engine available. The deadline stays NULL — we never
		// invent one — but a human is asked to fill it in from the portal.
		queued, err := s.ensureMissingDeadlineReview(ctx, tenderID, sourceID, d.URL, ocrStatus, ocrNote)
		if err != nil {
			return err
		}
		if queued {
			stats.Reviews++
		}
	}
	return nil
}

// ensureMissingDeadlineReview queues one open review per (tender, document)
// when a tender has no closing date and its document produced no text. Without
// it, image-only scans would sit in the database looking "processed" forever.
func (s *Service) ensureMissingDeadlineReview(ctx context.Context, tenderID, sourceID, docURL, ocrStatus, ocrNote string) (bool, error) {
	var hasDeadline bool
	if err := s.Pool.QueryRow(ctx,
		`SELECT closing_date IS NOT NULL FROM tenders WHERE id = $1`, tenderID).Scan(&hasDeadline); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if hasDeadline {
		return false, nil
	}

	var exists bool
	if err := s.Pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM admin_reviews
			WHERE tender_id = $1 AND review_type = 'missing_closing_date' AND status = 'open'
			  AND payload->>'document_url' = $2
		)`, tenderID, docURL).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	if err := s.queueReview(ctx, tenderID, sourceID, "missing_closing_date", docURL, map[string]any{
		"reason":     "no closing date published in structured form and no text extracted from the notice",
		"ocr_status": ocrStatus,
		"ocr_note":   truncate(ocrNote, 300),
	}); err != nil {
		return false, err
	}
	return true, nil
}

// canonicalDocType maps connector vocabulary onto the document_type enum.
func canonicalDocType(v string) string {
	switch v {
	case "notice", "advertisement", "corrigendum", "boq", "bidding_doc":
		return v
	default:
		return "notice"
	}
}

func (s *Service) markFetchFailed(ctx context.Context, docID string, cause error) {
	_, err := s.Pool.Exec(ctx, `
		UPDATE tender_documents
		SET fetch_status = 'failed', fetch_error = $2, updated_at = now()
		WHERE id = $1`, docID, truncate(cause.Error(), 500))
	if err != nil {
		s.Log.Warn("could not record document fetch failure", "id", docID, "err", err)
	}
}

// copyAllowed reads the per-source permission that decides whether we may host
// a file or only link to it (spec §2 legal gate).
func (s *Service) copyAllowed(ctx context.Context, sourceID string) (bool, error) {
	var allowed bool
	err := s.Pool.QueryRow(ctx,
		`SELECT allow_document_copy FROM tender_sources WHERE id = $1`, sourceID).Scan(&allowed)
	return allowed, err
}

// applyDeadline fills a missing closing date from extracted text. It never
// overwrites a date the source published structurally (spec §5.3).
func (s *Service) applyDeadline(ctx context.Context, tenderID, sourceID, docURL, text string) (filled, review bool, err error) {
	cand := ingestion.ExtractDeadline(text)
	if cand.Date.Precision == ingestion.PrecisionUnknown {
		return false, false, nil
	}
	if cand.Confidence < 0.75 {
		// Weak evidence: leave the record alone, but ask a human.
		if err := s.queueReview(ctx, tenderID, sourceID, "missing_closing_date", docURL, map[string]any{
			"candidate":  cand.Date.Time,
			"confidence": cand.Confidence,
			"evidence":   cand.Evidence,
			"reason":     "deadline found with low confidence",
		}); err != nil {
			return false, false, err
		}
		return false, true, nil
	}

	var existing *time.Time
	if err := s.Pool.QueryRow(ctx, `SELECT closing_date FROM tenders WHERE id = $1`, tenderID).Scan(&existing); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, false, nil
		}
		return false, false, err
	}
	if existing != nil {
		// A structured date already exists. If OCR disagrees materially, that is
		// an amendment worth a human look — but we never silently rewrite it.
		if diff := existing.Sub(cand.Date.Time); diff > 12*time.Hour || diff < -12*time.Hour {
			if err := s.queueReview(ctx, tenderID, sourceID, "conflicting_amendment", docURL, map[string]any{
				"structured": existing,
				"extracted":  cand.Date.Time,
				"evidence":   cand.Evidence,
			}); err != nil {
				return false, false, err
			}
			return false, true, nil
		}
		return false, false, nil
	}

	precision := "date_only"
	if cand.Date.Precision == ingestion.PrecisionExact {
		precision = "exact"
	}
	if _, err := s.Pool.Exec(ctx, `
		UPDATE tenders SET
			closing_date = $2,
			closing_precision = $3::date_precision,
			status = CASE
				WHEN status = 'unknown' THEN
					CASE WHEN $2 < now() THEN 'closed'::tender_status
					     WHEN $2 <= now() + interval '72 hours' THEN 'closing_soon'::tender_status
					     ELSE 'open'::tender_status END
				ELSE status END,
			updated_at = now()
		WHERE id = $1`, tenderID, cand.Date.Time, precision); err != nil {
		return false, false, fmt.Errorf("fill closing date: %w", err)
	}

	snapshot, _ := json.Marshal(map[string]any{
		"source": "document_ocr", "url": docURL,
		"evidence": cand.Evidence, "confidence": cand.Confidence,
	})
	if _, err := s.Pool.Exec(ctx, `
		INSERT INTO tender_changes (tender_id, version_no, field_name, old_value, new_value, source_id, source_url)
		SELECT t.id, t.current_version, 'closing_date', NULL, $2::text, $3, $4
		FROM tenders t WHERE t.id = $1`,
		tenderID, cand.Date.Time.UTC().Format(time.RFC3339), sourceID, docURL); err != nil {
		return false, false, fmt.Errorf("record closing_date change: %w", err)
	}
	_ = snapshot

	s.Log.Info("closing date recovered from document",
		"tender", tenderID, "closing", cand.Date.Time, "confidence", cand.Confidence)
	return true, false, nil
}

func (s *Service) queueReview(ctx context.Context, tenderID, sourceID, reviewType, docURL string, payload map[string]any) error {
	payload["document_url"] = docURL
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = s.Pool.Exec(ctx, `
		INSERT INTO admin_reviews (review_type, status, source_id, tender_id, external_id, payload)
		SELECT $1::review_type, 'open', $2, $3, d.original_url, $4
		FROM tender_documents d
		WHERE d.tender_id = $3 AND d.original_url = $5
		LIMIT 1`, reviewType, sourceID, tenderID, body, docURL)
	if err != nil {
		return fmt.Errorf("queue review: %w", err)
	}
	return nil
}

func truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max]
}
