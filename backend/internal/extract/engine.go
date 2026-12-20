package extract

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// TenderRouter hands a tender-shaped record to the existing tender pipeline.
// Implementing it in the worker (rather than importing ingestion here) keeps
// the engine free of the tender schema and makes the routing testable with a
// fake.
type TenderRouter interface {
	RouteTender(ctx context.Context, route TenderRoute) (tenderID string, err error)
}

// TenderRoute is the subset of a record a tender needs.
type TenderRoute struct {
	SiteName string
	// SourceURL is the record's own page — its identity. FoundOn is the listing
	// page it was read from, kept for the operator's benefit.
	SourceURL    string
	FoundOn      string
	Title        string
	Organization string
	Reference    string
	PublishedRaw string
	ClosingRaw   string
	Description  string
	Fields       map[string]string
}

// RunOptions control one extraction run.
type RunOptions struct {
	// JobID is the persisted job, empty for a test run.
	JobID string
	// DryRun extracts and classifies but writes nothing (the "test extraction"
	// preview: up to N records, no persistence).
	DryRun bool
	// PreviewLimit caps a dry run.
	PreviewLimit int
	// PageLimit overrides the target's page cap (never exceeds it).
	PageLimit int
	// Logger receives progress; nil is fine.
	Logger *slog.Logger
}

// RunResult is what one run did.
type RunResult struct {
	Pages     int
	Seen      int
	Created   int
	Updated   int
	Skipped   int
	Failed    int
	Items     []PreviewItem
	Warnings  []string
	Cancelled bool
}

// PreviewItem is one extracted record as the UI shows it in a test run.
type PreviewItem struct {
	Title         string            `json:"title"`
	Category      string            `json:"category"`
	Confidence    float64           `json:"confidence"`
	Reasons       []string          `json:"reasons"`
	NeedsReview   bool              `json:"needs_review"`
	Fields        map[string]string `json:"fields"`
	SourceURL     string            `json:"source_url"`
	CanonicalURL  string            `json:"canonical_url"`
	DetailFetched bool              `json:"detail_fetched,omitempty"`
	DetailError   string            `json:"detail_error,omitempty"`
}

// Engine runs extraction for one target.
type Engine struct {
	Store   *Store
	Fetcher Fetcher
	Router  TenderRouter
	Logger  *slog.Logger
	// Now is injectable so tests can make "due" deterministic.
	Now func() time.Time
}

// NewEngine wires an engine.
func NewEngine(store *Store, fetcher Fetcher, router TenderRouter, logger *slog.Logger) *Engine {
	return &Engine{Store: store, Fetcher: fetcher, Router: router, Logger: logger, Now: time.Now}
}

// ErrCancelled is returned when a job was cancelled mid-run.
var ErrCancelled = errors.New("extract: job cancelled")

// Run extracts a site's target.
//
// The loop is deliberately boring: fetch page, extract items, classify, save,
// ask for the next page. Everything that can go wrong is counted rather than
// swallowed, because the job's numbers are what the workspace shows.
func (e *Engine) Run(ctx context.Context, site Site, target Target, opts RunOptions) (RunResult, error) {
	logger := opts.Logger
	if logger == nil {
		logger = e.Logger
	}
	if logger == nil {
		logger = slog.Default()
	}
	if e.Fetcher == nil {
		return RunResult{}, errors.New("extract: no fetcher configured")
	}
	cfg := target.Config
	cfg.Normalise()
	if err := cfg.Validate(target.Method); err != nil {
		return RunResult{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}

	pageLimit := cfg.MaxPages
	if site.MaxPagesPerJob > 0 && site.MaxPagesPerJob < pageLimit {
		pageLimit = site.MaxPagesPerJob
	}
	if opts.PageLimit > 0 && opts.PageLimit < pageLimit {
		pageLimit = opts.PageLimit
	}

	fetchOpts := FetchOptions{
		RateLimitRPM:  site.RateLimitRPM,
		Delay:         time.Duration(site.RequestDelaySeconds) * time.Second,
		RespectRobots: site.RespectRobots,
		RenderJS:      cfg.RenderJS,
	}
	if cfg.RenderJS {
		// A rendered page is also fetched by a browser; keep the request rate low
		// enough that we are not a nuisance.
		fetchOpts.RateLimitRPM = minInt(fetchOpts.RateLimitRPM, 6)
	}

	res := RunResult{}
	url := target.URL
	detailFetches := 0

	for page := 0; page < pageLimit && url != ""; page++ {
		if opts.JobID != "" && e.Store != nil && e.Store.JobCancelled(ctx, opts.JobID) {
			res.Cancelled = true
			return res, ErrCancelled
		}
		if ctx.Err() != nil {
			res.Cancelled = true
			return res, ctx.Err()
		}

		pg, err := e.Fetcher.Fetch(ctx, target.Method, url, site.Domain, fetchOpts)
		if err != nil {
			// Page 1 failing is a failed run; page N failing is a partial success.
			if page == 0 {
				return res, err
			}
			res.Warnings = append(res.Warnings, fmt.Sprintf("page %d (%s): %v", page+1, url, err))
			break
		}
		res.Pages++

		items, err := ExtractItems(target.Method, pg, cfg)
		if err != nil {
			if errors.Is(err, ErrNoItems) {
				res.Warnings = append(res.Warnings, fmt.Sprintf("page %d (%s) produced no records", page+1, url))
				if page == 0 {
					return res, fmt.Errorf("%w: %s produced no records (check item_selector / items_path)", ErrNoItems, url)
				}
				break
			}
			if page == 0 {
				return res, err
			}
			res.Warnings = append(res.Warnings, fmt.Sprintf("page %d: %v", page+1, err))
			break
		}

		for _, it := range items {
			if opts.DryRun && opts.PreviewLimit > 0 && len(res.Items) >= opts.PreviewLimit {
				break
			}
			res.Seen++

			// Detail pages: only when configured and within the budget.
			if cfg.Detail.Enabled && detailFetches < cfg.Detail.MaxFetches {
				detailURL := it.Fields[cfg.Detail.URLField]
				if detailURL == "" {
					detailURL = it.CanonicalURL
				}
				if detailURL != "" {
					detailFetches++
					dpg, derr := e.Fetcher.Fetch(ctx, MethodHTML, detailURL, site.Domain, fetchOpts)
					if derr != nil {
						it.DetailError = derr.Error()
						res.Failed++
					} else if len(cfg.Detail.Fields) > 0 {
						sub := Config{Fields: cfg.Detail.Fields}
						sub.Normalise()
						one := htmlItemFromPage(dpg, sub)
						for k, v := range one {
							if v != "" {
								it.Fields[k] = v
							}
						}
					}
					if cfg.Detail.DelayMillis > 0 {
						time.Sleep(time.Duration(cfg.Detail.DelayMillis) * time.Millisecond)
					}
				}
			}

			cls := Classify(Signals{
				Hint:        firstNonEmpty(cfg.CategoryHint, site.CategoryHint),
				URL:         firstNonEmpty(it.CanonicalURL, url),
				Title:       it.Title,
				Body:        excerpt(it.Fields),
				FieldNames:  fieldNameList(it.Fields),
				FieldValues: it.Fields,
				SiteName:    site.Name,
				Method:      target.Method,
			})

			if opts.DryRun {
				res.Items = append(res.Items, PreviewItem{
					Title: it.Title, Category: cls.Category, Confidence: cls.Confidence,
					Reasons: cls.Reasons, NeedsReview: cls.NeedsReview, Fields: it.Fields,
					SourceURL: it.SourceURL, CanonicalURL: it.CanonicalURL,
					DetailFetched: cfg.Detail.Enabled && it.DetailError == "",
					DetailError:   it.DetailError,
				})
				continue
			}

			out, err := e.persist(ctx, site, target, opts, it, cls)
			switch {
			case err != nil:
				res.Failed++
				logger.Warn("record save failed", "site", site.ID, "url", it.CanonicalURL, "err", err)
			case out.Created:
				res.Created++
			case out.Updated:
				res.Updated++
			default:
				res.Skipped++
			}
		}

		url = NextPageURL(target.Method, pg, cfg, page)
		if opts.DryRun && opts.PreviewLimit > 0 && len(res.Items) >= opts.PreviewLimit {
			break
		}
	}

	if res.Seen == 0 {
		return res, fmt.Errorf("%w: nothing extracted from %s", ErrNoItems, target.URL)
	}
	return res, nil
}

// persist classifies a record then writes it, routing tenders into the existing
// pipeline first so the record carries the tender id it produced.
func (e *Engine) persist(ctx context.Context, site Site, target Target, opts RunOptions, it Item, cls Classification) (SaveOutcome, error) {
	if e.Store == nil {
		return SaveOutcome{}, errors.New("extract: no store configured")
	}
	status := "published"
	if cls.NeedsReview {
		status = "pending_classification"
	}

	tenderID := ""
	if cls.Category == CategoryTender && e.Router != nil && !cls.NeedsReview {
		id, err := e.Router.RouteTender(ctx, TenderRoute{
			SiteName:     site.Name,
			SourceURL:    firstNonEmpty(it.CanonicalURL, it.SourceURL),
			FoundOn:      it.SourceURL,
			Title:        it.Title,
			Organization: pick(it.Fields, "organization", "organisation", "issuer", "department", "company"),
			Reference:    pick(it.Fields, "reference", "reference_number", "ref", "tender_no", "tender_number"),
			PublishedRaw: pick(it.Fields, "published", "publication_date", "published_date", "date"),
			ClosingRaw:   pick(it.Fields, "closing", "closing_date", "deadline", "submission_deadline", "due_date"),
			Description:  pick(it.Fields, "description", "summary", "details"),
			Fields:       it.Fields,
		})
		if err != nil {
			// A routing failure must not lose the record: keep it, but flag it.
			status = "pending_classification"
			if opts.Logger != nil {
				opts.Logger.Warn("tender routing failed", "url", it.SourceURL, "err", err)
			}
		} else if id != "" {
			tenderID = id
		}
	}

	var raw map[string]any
	if it.Raw != nil {
		raw = it.Raw
	}
	return e.Store.SaveRecord(ctx, SaveRecordInput{
		SiteID:       site.ID,
		TargetID:     target.ID,
		JobID:        opts.JobID,
		ExternalID:   it.ExternalID,
		CanonicalURL: it.CanonicalURL,
		SourceURL:    it.SourceURL,
		Title:        it.Title,
		Category:     cls.Category,
		ClassifiedBy: "rules",
		Confidence:   cls.Confidence,
		Status:       status,
		Fields:       it.Fields,
		Raw:          raw,
		ContentHash:  ContentHash(it.Fields, target.Config.MatchFields),
		TenderID:     tenderID,
	}, target.Config.MatchFields)
}

// htmlItemFromPage applies detail fields to a fetched detail page.
func htmlItemFromPage(pg Page, cfg Config) map[string]string {
	items, err := htmlItems(pg, cfg)
	if err != nil || len(items) == 0 {
		// No item selector on a detail page: read the fields against the document
		// root by wrapping in a synthetic single item.
		nodes, nerr := ExtractItems(MethodHTML, pg, Config{
			ItemSelector: "html",
			Fields:       cfg.Fields,
		})
		if nerr != nil || len(nodes) == 0 {
			return map[string]string{}
		}
		return nodes[0].Fields
	}
	return items[0].Fields
}

// LooksLikeTender is the cheap pre-check used by inspection: does this page look
// like a procurement listing at all? It is a hint for the UI, not a decision.
func LooksLikeTender(title string, fields map[string]string) bool {
	cls := Classify(Signals{Title: title, FieldNames: fieldNameList(fields), FieldValues: fields})
	return cls.Category == CategoryTender
}

// PageHash is used to avoid re-processing an unchanged listing page.
func PageHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func pick(fields map[string]string, keys ...string) string {
	for _, k := range keys {
		if v, ok := fields[k]; ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	// Case-insensitive fallback: a config written by a person will not always
	// match the canonical spelling.
	for k, v := range fields {
		for _, want := range keys {
			if strings.EqualFold(k, want) && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

func fieldNameList(fields map[string]string) []string {
	out := make([]string, 0, len(fields))
	for k := range fields {
		out = append(out, k)
	}
	return out
}

func excerpt(fields map[string]string) string {
	var b strings.Builder
	n := 0
	for k, v := range fields {
		if strings.TrimSpace(v) == "" {
			continue
		}
		b.WriteString(k)
		b.WriteString(": ")
		b.WriteString(v)
		b.WriteString(" ")
		n++
		if n >= 12 || b.Len() > 600 {
			break
		}
	}
	return b.String()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func minInt(a, b int) int {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	if a < b {
		return a
	}
	return b
}

// PreviewJSON renders a preview for the API (kept here so the shape lives next
// to the type it serialises).
func PreviewJSON(items []PreviewItem) json.RawMessage {
	b, _ := json.Marshal(items)
	return b
}
