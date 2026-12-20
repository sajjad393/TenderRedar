/**
 * Server-side API client.
 *
 * The browser never talks to the Go API directly: SSR fetches run over the
 * compose network (API_INTERNAL_URL) and the browser uses same-origin /api
 * paths proxied by Caddy. That keeps CORS out of the critical path and means
 * a session cookie is never sent cross-origin.
 */

const INTERNAL_URL = process.env.API_INTERNAL_URL ?? 'http://localhost:8080/api/v1'

/**
 * Operational endpoints (/health, /ready, /metrics) live at the API root,
 * while data endpoints live under /api/v1. Derive the origin once here so the
 * mismatch cannot leak into a page component.
 */
const INTERNAL_ORIGIN = INTERNAL_URL.replace(/\/api\/v\d+\/?$/, '')

/**
 * First-party marker. Every page render calls the API from this one server, so
 * the API is told "this is the site, not an anonymous client" and does not
 * spend a visitor's rate-limit budget on it. Empty in a bare local run, where
 * the API has no limiter anyway.
 */
const INTERNAL_TOKEN = process.env.INTERNAL_API_TOKEN ?? ''

function internalHeaders(extra: Record<string, string> = {}): Record<string, string> {
  return INTERNAL_TOKEN ? { 'X-Internal-Token': INTERNAL_TOKEN, ...extra } : extra
}

export type Health = {
  status: string
  uptime: string
  version: string
  commit: string
}

/** Liveness of the Go API. Never throws — the page renders a degraded state. */
export async function getHealth(): Promise<{ ok: boolean; data?: Health; error?: string }> {
  try {
    const res = await fetch(`${INTERNAL_ORIGIN}/health`, {
      headers: internalHeaders(),
      // Operational data must never be cached at build time.
      cache: 'no-store',
      signal: AbortSignal.timeout(3000),
    })
    if (!res.ok) return { ok: false, error: `API returned ${res.status}` }
    return { ok: true, data: (await res.json()) as Health }
  } catch (err) {
    return { ok: false, error: err instanceof Error ? err.message : 'unreachable' }
  }
}

export type Readiness = { ok: boolean; status: string; reason?: string }

export async function getReadiness(): Promise<Readiness> {
  try {
    const res = await fetch(`${INTERNAL_ORIGIN}/ready`, {
      headers: internalHeaders(),
      cache: 'no-store',
      signal: AbortSignal.timeout(3000),
    })
    const body = (await res.json().catch(() => ({}))) as { status?: string; reason?: string }
    return {
      ok: res.ok,
      status: body.status ?? 'unknown',
      reason: body.reason,
    }
  } catch {
    return { ok: false, status: 'unreachable' }
  }
}

// ---------------------------------------------------------------------------
// Catalog read model (mirrors internal/catalog in the Go API)
// ---------------------------------------------------------------------------

export type OrgRef = { id: string; slug: string; name: string; hq_city: string }
export type CategoryRef = { slug: string; name: string }

export type TenderCard = {
  id: string
  public_code: string
  slug: string
  title: string
  reference_number?: string | null
  organization: OrgRef
  issuing_office?: string | null
  notice_type: string
  procurement_type: string
  category?: CategoryRef | null
  project_location?: string | null
  publication_date?: string | null
  closing_date?: string | null
  bid_opening_date?: string | null
  closing_precision: 'exact' | 'date_only' | 'unknown'
  status: string
  status_source: string
  estimated_value?: string | null
  currency?: string | null
  original_source_url: string
  last_verified_at: string
}

export type Facets = {
  total: number
  by_status: Record<string, number>
  by_city: Record<string, number>
  by_category: Record<string, number>
  by_notice_type: Record<string, number>
}

export type TenderPage = {
  items: TenderCard[]
  facets: Facets
  page: number
  limit: number
  has_more: boolean
  next_cursor?: { closing_date: string; id: string } | null
  /** Set when no notice matched the query exactly and these are near misses. */
  relaxed?: boolean
}

export type SourceRecord = {
  source_code: string
  source_name: string
  external_id: string
  url: string
  reference?: string | null
  match_confidence: number
  match_reason?: string | null
  last_seen_at: string
}

export type TenderDocument = {
  id: string
  doc_type: string
  title?: string | null
  original_url: string
  mime_type?: string | null
  file_size_bytes?: number | null
  scan_status: string
  ocr_status: string
  fetch_status: string
  has_local_copy: boolean
  version_no: number
}

export type TenderChange = {
  field_name: string
  old_value?: string | null
  new_value?: string | null
  detected_at: string
  source_url?: string | null
}

export type TenderDetail = TenderCard & {
  description?: string | null
  bid_security_text?: string | null
  tender_nature?: string | null
  procurement_method?: string | null
  closing_timezone: string
  current_version: number
  sources: SourceRecord[]
  documents: TenderDocument[]
  changes: TenderChange[]
  parent_tender?: { id: string; public_code: string; slug: string; title: string; notice_type: string } | null
}

export type OrganizationRow = {
  id: string
  slug: string
  name: string
  type: string
  hq_city: string
  official_website?: string | null
  procurement_url?: string | null
  active_tenders: number
}

export type CategoryRow = {
  id: string
  slug: string
  name: string
  description?: string | null
  active_tenders: number
}

export type SourceRow = {
  code: string
  name: string
  base_url?: string | null
  jurisdiction?: string | null
  legal_review_status: string
  last_success_at?: string | null
  last_verified_at?: string | null
  tender_count: number
}

export type SiteStats = {
  total: number
  open: number
  closing_72h: number
  new_24h: number
  organizations: number
  sources: number
}

async function getJSON<T>(path: string, revalidate = 60): Promise<T | null> {
  try {
    // Catalog endpoints live under /api/v1 — unlike /health and /ready, which
    // are at the API root and use INTERNAL_ORIGIN.
    const res = await fetch(`${INTERNAL_URL}${path}`, {
      headers: internalHeaders(),
      next: { revalidate },
      signal: AbortSignal.timeout(5000),
    })
    if (!res.ok) return null
    return (await res.json()) as T
  } catch {
    return null
  }
}

export type TenderQuery = {
  q?: string
  hq_city?: string
  category?: string
  type?: string
  status?: string
  sort?: string
  page?: number
  limit?: number
  cursor?: string
  close_from?: string
  close_to?: string
}

export function tenderQueryString(q: TenderQuery): string {
  const params = new URLSearchParams()
  for (const [k, v] of Object.entries(q)) {
    if (v === undefined || v === null || v === '') continue
    params.set(k, String(v))
  }
  const s = params.toString()
  return s ? `?${s}` : ''
}

export const getTenders = (q: TenderQuery) =>
  getJSON<TenderPage>(`/tenders${tenderQueryString(q)}`, 60)

export const getTender = (key: string) =>
  getJSON<TenderDetail>(`/tenders/${encodeURIComponent(key)}`, 300)

export const getStats = () => getJSON<SiteStats>('/stats', 60)

export const getCategories = () =>
  getJSON<{ items: CategoryRow[] }>('/categories', 600)

/**
 * getCategoriesFresh bypasses the ISR cache.
 *
 * The alert form needs category ids, and a cached page body from before those
 * ids existed would render an empty picker for up to ten minutes after a
 * deploy. A form that silently offers no categories is worse than a slightly
 * slower page, so this one call opts out.
 */
export async function getCategoriesFresh(): Promise<CategoryRow[]> {
  try {
    const res = await fetch(`${INTERNAL_URL}/categories`, {
      headers: internalHeaders(),
      cache: 'no-store',
      signal: AbortSignal.timeout(5000),
    })
    if (!res.ok) return []
    const body = (await res.json()) as { items: CategoryRow[] }
    return body.items ?? []
  } catch {
    return []
  }
}

export const getSources = () => getJSON<{ items: SourceRow[] }>('/sources', 300)

export const getOrganizations = (q: { hq_city?: string; q?: string } = {}) =>
  getJSON<{ items: OrganizationRow[]; total: number }>(
    `/organizations${tenderQueryString(q)}`,
    300,
  )

// ---------------------------------------------------------------------------
// Formatting helpers — every date on the site is Pakistan Standard Time.
// ---------------------------------------------------------------------------

const PKT = 'Asia/Karachi'

export function formatDate(iso?: string | null): string {
  if (!iso) return '—'
  return new Intl.DateTimeFormat('en-GB', {
    timeZone: PKT,
    day: '2-digit',
    month: 'short',
    year: 'numeric',
  }).format(new Date(iso))
}

export function formatDateTime(iso?: string | null): string {
  if (!iso) return '—'
  return new Intl.DateTimeFormat('en-GB', {
    timeZone: PKT,
    day: '2-digit',
    month: 'short',
    year: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  }).format(new Date(iso))
}

/** Closing badges must never imply a precision we do not have. */
export function closingLabel(t: Pick<TenderCard, 'closing_date' | 'closing_precision'>): string {
  if (!t.closing_date) return 'Closing date not published'
  if (t.closing_precision === 'exact') return formatDateTime(t.closing_date) + ' PKT'
  if (t.closing_precision === 'date_only') return formatDate(t.closing_date) + ' (time not published)'
  return formatDate(t.closing_date)
}

export function daysUntil(iso?: string | null): number | null {
  if (!iso) return null
  const ms = new Date(iso).getTime() - Date.now()
  return Math.floor(ms / 86_400_000)
}

export const NOTICE_LABELS: Record<string, string> = {
  tender: 'Tender',
  ifb: 'Invitation for Bids',
  rfp: 'Request for Proposal',
  prequalification: 'Pre-qualification',
  eoi: 'Expression of Interest',
  corrigendum: 'Corrigendum',
  extension: 'Deadline extension',
  cancellation: 'Cancellation',
  retender: 'Re-tender',
  announcement: 'Announcement',
  other: 'Other',
}

export const STATUS_LABELS: Record<string, string> = {
  upcoming: 'Upcoming',
  open: 'Open',
  closing_soon: 'Closing soon',
  closed: 'Closed',
  cancelled: 'Cancelled',
  awarded: 'Awarded',
  retendered: 'Re-tendered',
  unknown: 'Deadline unconfirmed',
}
