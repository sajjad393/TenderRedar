package extract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/tenderradar/backend/internal/storage"
)

// Service is the operations layer shared by the API (for a user's own sites)
// and the worker (for scheduled runs). Keeping one implementation means "Run
// now" and "the scheduler" cannot drift apart.
type Service struct {
	Store   *Store
	Engine  *Engine
	Fetcher Fetcher
	Files   storage.Store
	Logger  *slog.Logger
	Now     func() time.Time
}

// NewService wires the service.
func NewService(store *Store, engine *Engine, fetcher Fetcher, files storage.Store, logger *slog.Logger) *Service {
	return &Service{Store: store, Engine: engine, Fetcher: fetcher, Files: files, Logger: logger, Now: time.Now}
}

// RegisterInput is a new site.
type RegisterInput struct {
	Name                string `json:"name"`
	URL                 string `json:"base_url"`
	CategoryHint        string `json:"category_hint"`
	Notes               string `json:"notes"`
	PollIntervalMinutes int    `json:"poll_interval_minutes"`
	RespectRobots       *bool  `json:"respect_robots"`
	RateLimitRPM        int    `json:"rate_limit_rpm"`
	RequestDelaySeconds int    `json:"request_delay_seconds"`
	MaxPagesPerJob      int    `json:"max_pages_per_job"`
}

// RegisterSite validates the URL, derives the domain, and stores the site as a
// draft. Validation happens here rather than at fetch time because a saved site
// is a promise that the URL is collectable.
func (s *Service) RegisterSite(ctx context.Context, ownerID string, in RegisterInput) (Site, error) {
	base, domain, err := NormaliseSiteURL(in.URL)
	if err != nil {
		return Site{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = domain
	}
	if in.CategoryHint != "" && !IsValidCategory(in.CategoryHint) {
		return Site{}, fmt.Errorf("%w: unknown category %q", ErrInvalid, in.CategoryHint)
	}
	site := Site{
		OwnerID:       ownerID,
		Name:          truncate(name, 120),
		BaseURL:       base,
		Domain:        domain,
		CategoryHint:  firstNonEmpty(in.CategoryHint, CategoryOther),
		Notes:         truncate(in.Notes, 1000),
		Status:        "draft",
		RespectRobots: true,
	}
	site.PollIntervalMinutes = clampInt(in.PollIntervalMinutes, 15, 1440, 60)
	site.RateLimitRPM = clampInt(in.RateLimitRPM, 1, 60, 10)
	site.RequestDelaySeconds = clampInt(in.RequestDelaySeconds, 0, 120, 5)
	site.MaxPagesPerJob = clampInt(in.MaxPagesPerJob, 1, 100, 20)
	if in.RespectRobots != nil {
		site.RespectRobots = *in.RespectRobots
	}
	return s.Store.CreateSite(ctx, site)
}

// NormaliseSiteURL checks a user-supplied URL and returns it plus its domain.
// The scheme allowlist matters: file:// and gopher:// are how a "website
// registration" becomes a local-file read.
func NormaliseSiteURL(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", fmt.Errorf("%w: a website URL is required", ErrInvalid)
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", fmt.Errorf("%w: only http and https websites can be registered", ErrInvalid)
	}
	if u.User != nil {
		return "", "", fmt.Errorf("%w: credentials in the URL are not allowed", ErrInvalid)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || !strings.Contains(host, ".") {
		return "", "", fmt.Errorf("%w: that does not look like a public domain", ErrInvalid)
	}
	if isPrivateHost(host) {
		return "", "", fmt.Errorf("%w: private and loopback addresses cannot be registered", ErrInvalid)
	}
	u.Fragment = ""
	domain := strings.TrimPrefix(host, "www.")
	return u.String(), domain, nil
}

// isPrivateHost is a cheap first pass; sources.Guard does the authoritative
// check (including DNS results and redirects) at fetch time. Rejecting the
// obvious cases here gives a better error message than a fetch failure later.
func isPrivateHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return true
	}
	if host == "0.0.0.0" || host == "[::1]" || host == "::1" || host == "169.254.169.254" {
		return true
	}
	if strings.HasPrefix(host, "127.") || strings.HasPrefix(host, "10.") || strings.HasPrefix(host, "192.168.") {
		return true
	}
	if strings.HasPrefix(host, "172.") {
		// 172.16.0.0 – 172.31.255.255
		var a, b int
		if _, err := fmt.Sscanf(host, "%d.%d.", &a, &b); err == nil && a == 172 && b >= 16 && b <= 31 {
			return true
		}
	}
	return false
}

// TargetInput is a new listing URL.
type TargetInput struct {
	Label  string  `json:"label"`
	URL    string  `json:"url"`
	Method string  `json:"method"`
	Config *Config `json:"config"`
}

// AddTarget validates and stores a target (inactive until approved).
func (s *Service) AddTarget(ctx context.Context, ownerID, siteID string, in TargetInput) (Target, error) {
	site, err := s.Store.GetSite(ctx, ownerID, siteID)
	if err != nil {
		return Target{}, err
	}
	u, domain, err := NormaliseSiteURL(in.URL)
	if err != nil {
		return Target{}, err
	}
	if domain != site.Domain {
		return Target{}, fmt.Errorf("%w: %s is not on the registered domain %s", ErrInvalid, domain, site.Domain)
	}
	method := in.Method
	if method == "" {
		method = MethodHTML
	}
	cfg := Config{}
	if in.Config != nil {
		cfg = *in.Config
	}
	cfg.Normalise()
	if cfg.CategoryHint == "" {
		cfg.CategoryHint = site.CategoryHint
	}
	if err := cfg.Validate(method); err != nil {
		return Target{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return s.Store.CreateTarget(ctx, ownerID, Target{
		SiteID: siteID, Label: truncate(in.Label, 120), URL: u, Method: method, Config: cfg,
	})
}

// Inspect fetches a URL for the owner and proposes a config.
func (s *Service) Inspect(ctx context.Context, ownerID, siteID, rawURL string) (Suggestions, error) {
	site, err := s.Store.GetSite(ctx, ownerID, siteID)
	if err != nil {
		return Suggestions{}, err
	}
	u, domain, err := NormaliseSiteURL(rawURL)
	if err != nil {
		return Suggestions{}, err
	}
	if domain != site.Domain {
		return Suggestions{}, fmt.Errorf("%w: %s is not on the registered domain %s", ErrInvalid, domain, site.Domain)
	}
	opts := FetchOptions{
		RateLimitRPM:  minInt(site.RateLimitRPM, 6),
		Delay:         time.Duration(site.RequestDelaySeconds) * time.Second,
		RespectRobots: site.RespectRobots,
		MaxBytes:      8 << 20,
	}
	sug, err := s.Engine.Inspect(ctx, u, site.Domain, opts)
	if err != nil {
		// A failed inspection is information, not a crash: tell the user what the
		// fetcher said so they can fix the URL or ask for rendering.
		return sug, err
	}
	if sug.Config.CategoryHint == "" {
		sug.Config.CategoryHint = site.CategoryHint
	}
	return sug, nil
}

// TestExtract runs a target without persisting anything (the "preview up to 10
// records" step).
//
// The approval rule, stated exactly as it is enforced: a preview is allowed
// while the *site* is still being configured (draft/ready/blocked — a blocked
// site is precisely the one an owner needs to debug), and it is allowed on any
// approved target. It is refused for a configuration that an operator or the
// owner has switched off on an already-live site: re-enabling it would make
// "test" a way to run a config that failed review.
func (s *Service) TestExtract(ctx context.Context, ownerID, targetID string, limit int) (RunResult, Target, error) {
	target, err := s.Store.GetTargetByID(ctx, targetID)
	if err != nil {
		return RunResult{}, Target{}, err
	}
	if target.OwnerID != ownerID {
		return RunResult{}, Target{}, ErrForbidden
	}
	site, err := s.Store.GetSite(ctx, ownerID, target.SiteID)
	if err != nil {
		return RunResult{}, Target{}, err
	}
	if !target.IsActive && site.Status != "draft" && site.Status != "ready" && site.Status != "blocked" {
		return RunResult{}, target, fmt.Errorf(
			"%w: this configuration is switched off on a live site — edit and re-approve it before testing", ErrInvalid)
	}
	if limit <= 0 || limit > 10 {
		limit = 10
	}
	res, err := s.Engine.Run(ctx, site, target, RunOptions{
		DryRun: true, PreviewLimit: limit, PageLimit: 1, Logger: s.Logger,
	})
	return res, target, err
}

// RequestRun queues a job for immediate execution.
func (s *Service) RequestRun(ctx context.Context, ownerID, siteID, targetID, userID string) (Job, error) {
	target, err := s.Store.GetTargetByID(ctx, targetID)
	if err != nil {
		return Job{}, err
	}
	if target.OwnerID != ownerID {
		return Job{}, ErrForbidden
	}
	if !target.IsActive {
		return Job{}, fmt.Errorf("%w: approve the configuration before running it", ErrInvalid)
	}
	if siteID != "" && siteID != target.SiteID {
		return Job{}, fmt.Errorf("%w: target does not belong to that site", ErrInvalid)
	}
	return s.Store.CreateJob(ctx, target.SiteID, target.ID, userID, "manual", target.ConfigVersion)
}

// QueueScheduled creates jobs for sites whose next_run_at has passed. One job
// per active target, and the unique index inside CreateJob makes a duplicate
// attempt a no-op rather than two crawlers.
func (s *Service) QueueScheduled(ctx context.Context, limit int) (int, error) {
	rows, err := s.Store.pool.Query(ctx, `
		SELECT t.id::text, t.site_id::text, t.config_version
		FROM web_site_targets t
		JOIN web_sites w ON w.id = t.site_id
		WHERE t.is_active AND w.status = 'active'
		  AND (w.next_run_at IS NULL OR w.next_run_at <= NOW())
		  AND NOT EXISTS (
		      SELECT 1 FROM web_jobs j
		      WHERE j.target_id = t.id AND j.status IN ('queued','running','retrying'))
		ORDER BY w.next_run_at NULLS FIRST
		LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type due struct {
		targetID, siteID string
		version          int
	}
	var list []due
	for rows.Next() {
		var d due
		if err := rows.Scan(&d.targetID, &d.siteID, &d.version); err != nil {
			return 0, err
		}
		list = append(list, d)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	queued := 0
	for _, d := range list {
		if _, err := s.Store.CreateJob(ctx, d.siteID, d.targetID, "", "schedule", d.version); err != nil {
			if !isUnique(err) {
				if s.Logger != nil {
					s.Logger.Warn("could not queue extraction job", "target", d.targetID, "err", err)
				}
			}
			continue
		}
		queued++
	}
	return queued, nil
}

// RunQueued executes up to `limit` queued jobs. This is the step the existing
// worker loop calls; it is not a second scheduler.
func (s *Service) RunQueued(ctx context.Context, limit int) (int, error) {
	jobs, err := s.Store.DueJobs(ctx, limit)
	if err != nil {
		return 0, err
	}
	done := 0
	for _, job := range jobs {
		if ctx.Err() != nil {
			return done, ctx.Err()
		}
		if job.TargetID == nil {
			continue
		}
		claimed, err := s.Store.ClaimJob(ctx, job.ID)
		if err != nil || !claimed {
			continue // another worker got it
		}
		s.runJob(ctx, job)
		done++
	}
	return done, nil
}

// RunJobByID runs one specific job (the worker's cancel/retry path and tests).
func (s *Service) RunJobByID(ctx context.Context, jobID string) error {
	jobs, err := s.Store.DueJobs(ctx, 100)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.ID != jobID {
			continue
		}
		s.runJob(ctx, job)
		return nil
	}
	return ErrNotFound
}

func (s *Service) runJob(ctx context.Context, job Job) {
	logger := s.Logger
	if logger == nil {
		logger = slog.Default()
	}
	target, err := s.Store.GetTargetByID(ctx, *job.TargetID)
	if err != nil {
		s.finishFailed(ctx, job, "target missing: "+err.Error(), logger)
		return
	}
	target.OwnerID = ""
	site, err := s.Store.GetSiteAny(ctx, job.SiteID)
	if err != nil {
		s.finishFailed(ctx, job, "site missing: "+err.Error(), logger)
		return
	}

	s.Store.AppendLog(ctx, job.ID, "info", fmt.Sprintf("run started against %s", target.URL))
	res, runErr := s.Engine.Run(ctx, site, target, RunOptions{JobID: job.ID, Logger: logger})

	status := "completed"
	msg := ""
	switch {
	case runErr != nil && (res.Seen == 0 || isCancelled(runErr)):
		status = "failed"
		if isCancelled(runErr) {
			status = "cancelled"
		}
		msg = runErr.Error()
	case runErr != nil || res.Failed > 0 || len(res.Warnings) > 0:
		status = "partial_success"
		if runErr != nil {
			msg = runErr.Error()
		}
	case res.Seen > 0 && res.Created+res.Updated+res.Skipped == 0:
		// Every record failed to save: the page fetched, nothing landed.
		status = "failed"
		msg = "no records could be saved"
	}
	if res.Seen == 0 && status == "completed" {
		// A successful HTTP response with zero records is not a success (request
		// §12). This is the single most important line in this function.
		status = "failed"
		msg = "page fetched but no records were extracted"
	}

	// Transport failure with attempts left: schedule a retry instead of asking a
	// human to press Run now.
	var retryAt *time.Time
	if status == "failed" && isTransient(runErr) && !isCancelled(runErr) && job.Attempt < maxJobAttempts {
		wait := retryBackoff(job.Attempt)
		at := s.Now().Add(wait)
		retryAt = &at
		msg = fmt.Sprintf("%s (attempt %d of %d; retrying at %s)",
			strings.TrimSpace(msg), job.Attempt, maxJobAttempts, at.UTC().Format(time.RFC3339))
		logger.Info("extraction job will retry",
			"job", job.ID, "attempt", job.Attempt, "in", wait.String(), "err", runErr)
	}

	meta, _ := json.Marshal(map[string]any{
		"warnings": res.Warnings, "pages": res.Pages, "cancelled": res.Cancelled,
		"retry_at": retryAt,
	})
	if err := s.Store.FinishJob(ctx, job.ID, Job{
		Status:         status,
		PagesFetched:   res.Pages,
		RecordsSeen:    res.Seen,
		RecordsCreated: res.Created,
		RecordsUpdated: res.Updated,
		RecordsSkipped: res.Skipped,
		RecordsFailed:  res.Failed,
		ErrorMessage:   msg,
		RetryAt:        retryAt,
	}, meta); err != nil {
		logger.Error("could not record job result", "job", job.ID, "err", err)
	}
	s.Store.AppendLog(ctx, job.ID, levelFor(status), fmt.Sprintf(
		"%s: %d page(s), %d record(s) seen, %d new, %d changed, %d unchanged, %d failed",
		status, res.Pages, res.Seen, res.Created, res.Updated, res.Skipped, res.Failed))
}

func (s *Service) finishFailed(ctx context.Context, job Job, msg string, logger *slog.Logger) {
	logger.Error("extraction job failed to start", "job", job.ID, "err", msg)
	_ = s.Store.FinishJob(ctx, job.ID, Job{Status: "failed", ErrorMessage: msg}, nil)
	s.Store.AppendLog(ctx, job.ID, "error", msg)
}

// isTransient decides whether a failed run is worth repeating unattended.
// A page we cannot parse, a URL outside the registered domain or a JS-only page
// will fail identically forever, so those are left for a human; timeouts,
// connection errors and 5xx responses usually clear on their own.
func isTransient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrInvalid) || errors.Is(err, ErrNeedsRenderer) ||
		errors.Is(err, ErrForbidden) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrNoItems) {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, permanent := range []string{
		"robots", "blocked", "disallowed", "captcha", "no records", "unauthorized",
		"forbidden", "not found", "http 4", "status 4", "invalid",
	} {
		if strings.Contains(msg, permanent) {
			return false
		}
	}
	for _, transient := range []string{
		"timeout", "timed out", "deadline exceeded", "connection reset", "connection refused",
		"no such host", "temporary failure", "eof", "broken pipe", "http 5", "status 5",
		"too many requests", "http 429",
	} {
		if strings.Contains(msg, transient) {
			return true
		}
	}
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return false
}

func isCancelled(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "cancelled") || err == context.Canceled)
}

func levelFor(status string) string {
	switch status {
	case "completed":
		return "info"
	case "partial_success":
		return "warn"
	default:
		return "error"
	}
}

// ---------------------------------------------------------------------------
// Exports
// ---------------------------------------------------------------------------

// ExportRequest asks for a file.
type ExportRequest struct {
	SiteID    string   `json:"site_id"`
	Format    string   `json:"format"`
	Query     string   `json:"query"`
	Category  string   `json:"category"`
	Status    string   `json:"status"`
	Sort      string   `json:"sort"`
	RecordIDs []string `json:"record_ids"`
	// Limit caps how many rows a single file may hold; a runaway export is a
	// denial of service on our own disk.
	Limit int `json:"-"`
}

// maxExportRows is a hard ceiling for one file, so one click cannot fill the
// disk.
const maxExportRows = 20000

// ErrExportTooLarge reports that the filters matched more rows than a single
// file may hold. Returning an error instead of quietly shipping the first 20 000
// rows is the point: a truncated tender list looks complete and somebody bids on
// the wrong data.
var ErrExportTooLarge = errors.New("extract: export too large")

// ExportTooLargeError carries the numbers the UI needs to say how far over the
// line the request was.
type ExportTooLargeError struct {
	Matched int
	MaxRows int
}

func (e *ExportTooLargeError) Error() string {
	return fmt.Sprintf(
		"%v: %d records match these filters but one file holds at most %d — narrow your filters (pick a site, a category, a status or a record selection) and export again",
		ErrExportTooLarge, e.Matched, e.MaxRows)
}

func (e *ExportTooLargeError) Unwrap() error { return ErrExportTooLarge }

// Retry policy for a failed extraction job.
//
// Only *transport* failures are retried — a timeout, a 5xx, a connection reset.
// A page that fetched perfectly and produced zero records is a configuration
// error: retrying it would hammer somebody else's server every couple of minutes
// to no purpose, and would hide the fact that a human has to fix a selector.
const (
	maxJobAttempts = 3
	retryBaseDelay = 2 * time.Minute
	retryMaxDelay  = 30 * time.Minute
)

// retryBackoff is the wait before attempt n+1: 2, 4, 8 … capped at 30 minutes.
// Attempt 1 has just failed, so the exponent is (attempt - 1).
func retryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := retryBaseDelay
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= retryMaxDelay {
			return retryMaxDelay
		}
	}
	if d > retryMaxDelay {
		d = retryMaxDelay
	}
	return d
}

// Export builds the requested file, stores it, and records the export.
func (s *Service) Export(ctx context.Context, ownerID string, req ExportRequest) (Export, error) {
	format := strings.ToLower(strings.TrimSpace(req.Format))
	if format == "" {
		format = "pdf"
	}
	if format != "pdf" && format != "csv" && format != "xlsx" {
		return Export{}, fmt.Errorf("%w: unsupported format %q", ErrInvalid, format)
	}
	if s.Files == nil {
		return Export{}, fmt.Errorf("extract: file storage is not configured")
	}
	siteName, domain := "", ""
	if req.SiteID != "" {
		site, err := s.Store.GetSite(ctx, ownerID, req.SiteID)
		if err != nil {
			return Export{}, err
		}
		siteName, domain = site.Name, site.Domain
	}

	limit := req.Limit
	if limit <= 0 || limit > maxExportRows {
		limit = maxExportRows
	}
	rows, total, err := s.collectRows(ctx, ownerID, req, limit)
	if err != nil {
		return Export{}, err
	}
	if total > limit {
		return Export{}, &ExportTooLargeError{Matched: total, MaxRows: limit}
	}

	now := s.Now().UTC()
	filters := describeFilters(req)
	ds := Dataset{
		Title:       exportTitle(siteName),
		SiteName:    siteName,
		Domain:      domain,
		Filters:     filters,
		GeneratedAt: now,
		Columns:     columnOrder(rows),
		Rows:        rows,
	}
	if total > len(rows) {
		ds.Filters = strings.TrimSpace(ds.Filters + fmt.Sprintf(" (first %d of %d records)", len(rows), total))
	}

	body, err := GenerateExport(format, ds)
	if err != nil {
		return Export{}, err
	}
	res, err := s.Files.Put("exports", body, contentTypeFor(format))
	if err != nil {
		return Export{}, fmt.Errorf("extract: store export: %w", err)
	}

	filterJSON, _ := json.Marshal(map[string]any{
		"query": req.Query, "category": req.Category, "status": req.Status,
		"sort": req.Sort, "record_ids": req.RecordIDs, "limit": limit,
	})
	size := int64(len(body))
	var siteRef *string
	if req.SiteID != "" {
		id := req.SiteID
		siteRef = &id
	}
	return s.Store.CreateExport(ctx, Export{
		OwnerID: ownerID, SiteID: siteRef, Format: format, Filters: filterJSON,
		RecordCount: len(rows), ByteSize: &size, StorageKey: res.RelPath, Status: "ready",
	})
}

func (s *Service) collectRows(ctx context.Context, ownerID string, req ExportRequest, limit int) ([]Row, int, error) {
	var all []Row
	total := 0
	page := 1
	cols := map[string]bool{}
	for {
		recs, count, err := s.Store.ListRecords(ctx, RecordFilter{
			OwnerID: ownerID, SiteID: req.SiteID, Query: req.Query, Category: req.Category,
			Status: req.Status, Sort: req.Sort, Page: page, PageSize: 200, RecordIDs: req.RecordIDs,
		})
		if err != nil {
			return nil, 0, err
		}
		if page == 1 {
			total = count
		}
		for _, r := range recs {
			fields := map[string]string{}
			for k, v := range r.Fields {
				s := stringifyOne(v)
				fields[k] = s
				if strings.TrimSpace(s) != "" {
					cols[k] = true
				}
			}
			// The record's own page is the link a reader wants in an export;
			// the listing page it was found on survives as the "source_page"
			// column every config collects.
			source := r.CanonicalURL
			if strings.TrimSpace(source) == "" {
				source = r.SourceURL
			}
			all = append(all, Row{
				Number: len(all) + 1, Title: r.Title, Category: r.Category,
				SourceURL: source, Fields: fields,
				FirstSeen: r.FirstSeenAt, LastSeen: r.LastSeenAt,
			})
			if len(all) >= limit {
				return all, total, nil
			}
		}
		if len(recs) < 200 {
			break
		}
		page++
	}
	return all, total, nil
}

func columnOrder(rows []Row) []string {
	// Columns the export already renders from the record itself. Repeating them
	// as dynamic field columns produced tables with "Title" and "title" side by
	// side, which is noise in all three formats.
	reserved := map[string]bool{
		"title": true, "url": true, "source_url": true, "canonical_url": true,
		"number": true, "category": true, "first_seen": true, "last_seen": true,
	}
	counts := map[string]int{}
	for _, r := range rows {
		for k, v := range r.Fields {
			if reserved[strings.ToLower(k)] || strings.TrimSpace(v) == "" {
				continue
			}
			counts[k]++
		}
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	// Densest columns first (a field present in every row is more useful than
	// one that appears in a single row), then alphabetical for stability.
	sort.Slice(keys, func(i, j int) bool {
		if counts[keys[i]] != counts[keys[j]] {
			return counts[keys[i]] > counts[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return keys
}

func describeFilters(req ExportRequest) string {
	var parts []string
	if req.Query != "" {
		parts = append(parts, fmt.Sprintf("search %q", req.Query))
	}
	if req.Category != "" {
		parts = append(parts, "category "+req.Category)
	}
	if req.Status != "" {
		parts = append(parts, "status "+req.Status)
	}
	if len(req.RecordIDs) > 0 {
		parts = append(parts, fmt.Sprintf("%d selected record(s)", len(req.RecordIDs)))
	}
	return strings.Join(parts, ", ")
}

func exportTitle(siteName string) string {
	if siteName == "" {
		return "Extracted data"
	}
	return "Extracted data — " + siteName
}

func clampInt(v, lo, hi, def int) int {
	if v == 0 {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
