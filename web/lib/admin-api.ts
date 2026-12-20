/**
 * Admin API client (server-side only).
 *
 * Rule 6.5 of the spec: the admin UI talks to the same public API the website
 * uses — never to the database. So every operator action in this file is an
 * HTTP call to /api/v1/admin/..., which means the audit trail, the role checks
 * and the validation are the ones the API already enforces, exercised once.
 *
 * Session handling: the API issues a short-lived access token (15 min) plus a
 * rotating refresh token. Both live in httpOnly cookies; on a 401 this module
 * swaps the refresh token for a new pair and retries once, so an operator who
 * leaves a tab open is not logged out mid-task.
 */

import { cookies } from 'next/headers'
import { redirect } from 'next/navigation'

const INTERNAL = process.env.API_INTERNAL_URL ?? 'http://localhost:8080/api/v1'

// The console renders on this server too: mark the calls as first-party so the
// API's public/auth tiers are not spent on an operator's own page loads.
const INTERNAL_TOKEN = process.env.INTERNAL_API_TOKEN ?? ''

export const ACCESS_COOKIE = 'tr_admin_at'
export const REFRESH_COOKIE = 'tr_admin_rt'
export const EMAIL_COOKIE = 'tr_admin_email'

export type Session = {
  accessToken: string
  refreshToken: string
  email: string
}

export async function getSession(): Promise<Session | null> {
  const jar = await cookies()
  const accessToken = jar.get(ACCESS_COOKIE)?.value ?? ''
  const refreshToken = jar.get(REFRESH_COOKIE)?.value ?? ''
  if (!accessToken && !refreshToken) return null
  return { accessToken, refreshToken, email: jar.get(EMAIL_COOKIE)?.value ?? '' }
}

export async function requireSession(): Promise<Session> {
  const session = await getSession()
  if (!session) redirect('/admin/login')
  return session
}

class Unauthorized extends Error {}

async function rawFetch(path: string, token: string, init: RequestInit = {}): Promise<Response> {
  return fetch(`${INTERNAL}${path}`, {
    ...init,
    headers: {
      ...(INTERNAL_TOKEN ? { 'X-Internal-Token': INTERNAL_TOKEN } : {}),
      ...(init.body ? { 'Content-Type': 'application/json' } : {}),
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
      ...(init.headers ?? {}),
    },
    cache: 'no-store',
  })
}

/**
 * adminFetch performs an authenticated call, refreshing the access token once
 * if the API says it has expired. Returns the parsed JSON body.
 */
export async function adminFetch<T>(path: string, init: RequestInit = {}): Promise<T> {
  const session = await getSession()
  if (!session) redirect('/admin/login')

  let res = await rawFetch(path, session.accessToken, init)
  if (res.status === 401 && session.refreshToken) {
    const refreshed = await refresh(session.refreshToken)
    if (!refreshed) redirect('/admin/login')
    res = await rawFetch(path, refreshed.accessToken, init)
  }
  if (res.status === 401) redirect('/admin/login')

  const text = await res.text()
  const body = text ? JSON.parse(text) : {}
  if (!res.ok) {
    throw new ApiError(res.status, body?.reason ?? body?.error ?? `API returned ${res.status}`)
  }
  return body as T
}

export class ApiError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

/**
 * refresh exchanges the refresh token for a new pair and stores it. It is only
 * callable from a server action or route handler (Next forbids cookie writes in
 * a render pass) — which is exactly where the retry above runs.
 */
export async function refresh(refreshToken: string): Promise<Session | null> {
  try {
    const res = await fetch(`${INTERNAL}/auth/refresh`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', Cookie: `tr_refresh=${refreshToken}` },
      body: JSON.stringify({ refresh_token: refreshToken }),
      cache: 'no-store',
    })
    if (!res.ok) return null
    const data = (await res.json()) as {
      access_token: string
      user?: { email?: string }
    }
    const jar = await cookies()
    const next: Session = {
      accessToken: data.access_token,
      refreshToken,
      email: data.user?.email ?? '',
    }
    jar.set(ACCESS_COOKIE, next.accessToken, cookieOptions(60 * 15))
    return next
  } catch {
    return null
  }
}

export function cookieOptions(maxAge: number) {
  return {
    httpOnly: true,
    sameSite: 'lax' as const,
    secure: process.env.NODE_ENV === 'production',
    path: '/',
    maxAge,
  }
}

// ---------------------------------------------------------------------------
// Types mirrored from the Go admin package
// ---------------------------------------------------------------------------

export type Dashboard = {
  tenders: {
    total: number
    published: number
    unpublished: number
    merged: number
    new_last_24h: number
    without_closing_date: number
    by_status: Record<string, number>
  }
  reviews: { open: number; by_type: Record<string, number>; oldest_open_at?: string }
  documents: {
    total: number
    pending_scan: number
    infected: number
    ocr_unavailable: number
    text_extracted: number
    stored_copies: number
  }
  sources: { total: number; enabled: number; failing: number; pending_legal_review: number }
  sync: {
    last_success_at?: string
    last_sync_at?: string
    last_failure_at?: string
    sources_not_synced_24h: number
    queued_sync_requests: number
  }
  imports_last_7d: number
  storage?: { files: number; bytes: number }
}

export type Review = {
  id: string
  review_type: string
  status: string
  priority: number
  created_at: string
  source_code?: string | null
  tender_id?: string | null
  tender_public_code?: string | null
  tender_title?: string | null
  candidate_tender_id?: string | null
  external_id?: string | null
  payload: Record<string, unknown>
  resolution_note?: string | null
  resolved_at?: string | null
}

export type SourceRow = {
  id: string
  code: string
  name: string
  listing_url: string
  collection_method: string
  legal_review_status: string
  allow_document_copy: boolean
  is_enabled: boolean
  poll_interval_minutes: number
  last_sync_at?: string
  last_success_at?: string
  last_error?: string | null
  consecutive_failures: number
  tender_count: number
  document_count: number
  queued_sync_requests: number
}

export type OrgRow = {
  id: string
  slug: string
  name: string
  organization_type: string
  headquarters_city: string
  v1_approved: boolean
  verification_status: string
  is_active: boolean
  tender_count: number
  aliases: string[]
}
