/**
 * Subscriber API client (server-side only).
 *
 * The public site had no session of its own until now: only the operator
 * console did, with its own cookies. This module is the subscriber's equivalent
 * — different cookie names, because a reader signing in must never be handed an
 * operator's tab, and signing out of "my alerts" must not end a console session.
 *
 * Everything is HTTP against the same /api/v1 the website reads, so the alert
 * rules the account page edits are the ones the digest worker reads.
 */

import { cookies } from 'next/headers'

const INTERNAL = process.env.API_INTERNAL_URL ?? 'http://localhost:8080/api/v1'
const INTERNAL_TOKEN = process.env.INTERNAL_API_TOKEN ?? ''

export const ACCESS_COOKIE = 'tr_user_at'
export const REFRESH_COOKIE = 'tr_user_rt'
export const EMAIL_COOKIE = 'tr_user_email'

export type SubscriberSession = {
  accessToken: string
  refreshToken: string
  email: string
}

export type SavedTender = {
  tender_id: string
  public_code: string
  slug: string
  title: string
  organization: string
  hq_city: string
  project_location?: string
  status: string
  closing_date?: string | null
  publication_date?: string | null
  note?: string | null
  saved_at: string
  days_left?: number | null
}

export type AlertPreferences = {
  id: string
  keywords: string[]
  category_ids: string[]
  org_ids: string[]
  hq_cities: string[]
  digest_cadence: 'instant' | 'daily' | 'weekly'
  is_enabled: boolean
  quiet_hours: boolean
  last_digest_at?: string | null
  category_names?: Record<string, string>
  org_names?: Record<string, string>
  has_criteria: boolean
}

export async function getSession(): Promise<SubscriberSession | null> {
  const jar = await cookies()
  const accessToken = jar.get(ACCESS_COOKIE)?.value ?? ''
  const refreshToken = jar.get(REFRESH_COOKIE)?.value ?? ''
  if (!accessToken && !refreshToken) return null
  return { accessToken, refreshToken, email: jar.get(EMAIL_COOKIE)?.value ?? '' }
}

class Unauthorized extends Error {}

async function raw(path: string, token: string, init: RequestInit = {}): Promise<Response> {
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
 * subscriberFetch performs an authenticated call, refreshing the access token
 * once when it has expired. Returns null when there is no session at all, so a
 * page can render a prompt instead of an error.
 */
export async function subscriberFetch<T>(path: string, init: RequestInit = {}): Promise<T | null> {
  const session = await getSession()
  if (!session) return null

  let res = await raw(path, session.accessToken, init)
  if (res.status === 401 && session.refreshToken) {
    const refreshed = await refresh(session.refreshToken)
    if (!refreshed) return null
    res = await raw(path, refreshed.access_token, init)
  }
  if (res.status === 401) return null
  if (!res.ok) {
    const text = await res.text()
    throw new Error(`${res.status}: ${text.slice(0, 200)}`)
  }
  if (res.status === 204) return {} as T
  const text = await res.text()
  return text ? (JSON.parse(text) as T) : ({} as T)
}

export async function refresh(refreshToken: string): Promise<{ access_token: string } | null> {
  const res = await fetch(`${INTERNAL}/auth/refresh`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      ...(INTERNAL_TOKEN ? { 'X-Internal-Token': INTERNAL_TOKEN } : {}),
    },
    body: JSON.stringify({ refresh_token: refreshToken }),
    cache: 'no-store',
  })
  if (!res.ok) return null
  return (await res.json()) as { access_token: string }
}

/** cookieOptions are shared by the login and signup actions. */
export function cookieOptions(maxAgeSeconds: number) {
  return {
    httpOnly: true,
    sameSite: 'lax' as const,
    secure: process.env.NODE_ENV === 'production',
    path: '/',
    maxAge: maxAgeSeconds,
  }
}

export async function listSaved(): Promise<SavedTender[] | null> {
  const body = await subscriberFetch<{ items: SavedTender[] }>('/me/saved')
  return body ? body.items ?? [] : null
}

export async function getPreferences(): Promise<AlertPreferences | null> {
  const body = await subscriberFetch<{ preference: AlertPreferences }>('/me/preferences')
  return body ? body.preference : null
}
