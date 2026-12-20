/**
 * Client for the universal extraction surface ("My extracted data").
 *
 * Same rule as the rest of the site: every call goes through the public API with
 * the subscriber's bearer token (see subscriber-api.ts). The website owns no
 * extraction logic of its own, so the numbers a subscriber sees here are the
 * numbers the worker wrote.
 */

import { subscriberFetch } from '@/lib/subscriber-api'

export type ExtractSite = {
  id: string
  name: string
  base_url: string
  domain: string
  category_hint: string
  status: 'draft' | 'ready' | 'active' | 'paused' | 'blocked' | 'failed'
  notes?: string
  poll_interval_minutes: number
  max_pages_per_job: number
  request_delay_seconds: number
  rate_limit_rpm: number
  respect_robots: boolean
  last_run_at?: string | null
  last_success_at?: string | null
  next_run_at?: string | null
  last_error?: string
  consecutive_failures: number
  created_at: string
  updated_at: string
  target_count: number
  active_target_count: number
  record_count: number
}

export type ExtractTarget = {
  id: string
  site_id: string
  label?: string | null
  url: string
  method: string
  config: Record<string, unknown> & {
    item_selector?: string
    items_path?: string
    fields?: Array<{ name: string; from: string; selector?: string; path?: string; attribute?: string }>
    category_hint?: string
    pagination?: { mode?: string; max_pages?: number }
  }
  config_version: number
  is_active: boolean
  approved_at?: string | null
  last_run_at?: string | null
  last_error?: string
}

export type ExtractRecord = {
  id: string
  site_id: string
  site_name?: string
  domain?: string
  canonical_url: string
  source_url: string
  title?: string
  category: string
  classified_by: string
  confidence?: number | null
  status: string
  fields: Record<string, unknown>
  first_seen_at: string
  last_seen_at: string
  tender_id?: string | null
}

export type ExtractJob = {
  id: string
  site_id: string
  target_id?: string | null
  site_name?: string
  target_url?: string
  triggered_by: string
  status: 'queued' | 'running' | 'completed' | 'partial_success' | 'failed' | 'cancelled' | 'retrying'
  attempt: number
  config_version: number
  pages_fetched: number
  records_seen: number
  records_created: number
  records_updated: number
  records_skipped: number
  records_failed: number
  error?: string
  started_at?: string | null
  finished_at?: string | null
  created_at: string
}

export type ExtractExport = {
  id: string
  site_id?: string | null
  domain?: string
  format: string
  record_count: number
  byte_size?: number | null
  status: string
  created_at: string
}

export type ExtractDashboard = {
  sites: number
  active_targets: number
  paused_sites: number
  failed_sites: number
  records: number
  tender_records: number
  pending_classification: number
  jobs_total: number
  jobs_succeeded: number
  jobs_failed: number
  active_jobs: number
  last_run_at?: string | null
}

export async function getExtractDashboard(): Promise<ExtractDashboard | null> {
  return subscriberFetch<ExtractDashboard>('/me/dashboard')
}

export async function listSites(): Promise<ExtractSite[] | null> {
  const body = await subscriberFetch<{ sites: ExtractSite[] }>('/me/sites')
  return body ? body.sites ?? [] : null
}

export async function getSite(id: string): Promise<ExtractSite | null> {
  const body = await subscriberFetch<{ site: ExtractSite }>(`/me/sites/${id}`)
  return body ? body.site : null
}

export async function listTargets(siteId: string): Promise<ExtractTarget[]> {
  const body = await subscriberFetch<{ targets: ExtractTarget[] }>(`/me/sites/${siteId}/targets`)
  return body ? body.targets ?? [] : []
}

export async function listRecords(params: {
  site?: string
  q?: string
  category?: string
  sort?: string
  page?: number
  pageSize?: number
}): Promise<{ records: ExtractRecord[]; total: number; columns: string[] }> {
  const search = new URLSearchParams()
  if (params.site) search.set('site', params.site)
  if (params.q) search.set('q', params.q)
  if (params.category) search.set('category', params.category)
  if (params.sort) search.set('sort', params.sort)
  search.set('page', String(params.page ?? 1))
  search.set('page_size', String(params.pageSize ?? 25))
  const body = await subscriberFetch<{
    records: ExtractRecord[]
    total: number
    columns: string[]
  }>(`/me/records?${search.toString()}`)
  return body ?? { records: [], total: 0, columns: [] }
}

export async function getRecord(id: string): Promise<ExtractRecord | null> {
  const body = await subscriberFetch<{ record: ExtractRecord }>(`/me/records/${id}`)
  return body ? body.record : null
}

export async function listJobs(siteId?: string): Promise<ExtractJob[]> {
  const search = siteId ? `?site=${siteId}` : ''
  const body = await subscriberFetch<{ jobs: ExtractJob[] }>(`/me/jobs${search}`)
  return body ? body.jobs ?? [] : []
}

export async function listExports(siteId?: string): Promise<ExtractExport[]> {
  const search = siteId ? `?site=${siteId}` : ''
  const body = await subscriberFetch<{ exports: ExtractExport[] }>(`/me/exports${search}`)
  return body ? body.exports ?? [] : []
}

/**
 * pickTableFields chooses which dynamic fields deserve a column in the table.
 * A JSONB dataset has no fixed schema, so the honest default is a handful of
 * likely-useful ones (price, location, dates) rather than the first three keys
 * alphabetically — which, on a shop, is "image".
 */
const FIELD_PRIORITY = [
  'price',
  'amount',
  'salary',
  'rent',
  'location',
  'city',
  'area',
  'bedrooms',
  'company',
  'organization',
  'employer',
  'date',
  'posted',
  'closing',
  'deadline',
  'category',
  'type',
  'status',
]

export function pickTableFields(columns: string[], limit = 4): string[] {
  const reserved = new Set(['title', 'url', 'source_url', 'canonical_url', 'image', 'summary'])
  const usable = columns.filter((c) => !reserved.has(c.toLowerCase()))
  const score = (name: string) => {
    const i = FIELD_PRIORITY.findIndex((p) => name.toLowerCase().includes(p))
    return i === -1 ? FIELD_PRIORITY.length : i
  }
  return [...usable].sort((a, b) => score(a) - score(b) || a.localeCompare(b)).slice(0, limit)
}

export const CATEGORY_LABELS: Record<string, string> = {
  tender: 'Tender',
  real_estate: 'Real estate',
  product: 'Product',
  job: 'Job',
  news: 'News',
  event: 'Event',
  business_listing: 'Business listing',
  education: 'Education',
  government: 'Government',
  other: 'Other',
}

export function statusTone(status: string): 'ok' | 'warn' | 'info' | 'muted' | 'neutral' {
  switch (status) {
    case 'active':
    case 'completed':
    case 'published':
      return 'ok'
    case 'failed':
    case 'blocked':
      return 'warn'
    case 'running':
    case 'queued':
    case 'retrying':
    case 'partial_success':
      return 'info'
    default:
      return 'muted'
  }
}
