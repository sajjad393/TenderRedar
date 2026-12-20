'use server'

/**
 * Server actions for a signed-in subscriber: bookmark a tender, edit alert
 * rules, send a test digest, unsubscribe.
 *
 * Every one is an HTTP call to the public API (same rule as the console): if an
 * action is not possible through the API, it is not possible here. The digest
 * worker reads the same rows, so what a subscriber sees is exactly what will be
 * mailed. Sign-in itself lives with the login route.
 */

import { revalidatePath } from 'next/cache'
import { redirect } from 'next/navigation'

import { subscriberFetch } from '@/lib/subscriber-api'

const INTERNAL = process.env.API_INTERNAL_URL ?? 'http://localhost:8080/api/v1'
const INTERNAL_TOKEN = process.env.INTERNAL_API_TOKEN ?? ''

export type ActionState = { error?: string; ok?: string; matches?: number }

type AuthResponse = {
  access_token?: string
  refresh_token?: string
  user?: { email?: string; role?: string }
  error?: string
  reason?: string
  message?: string
}

async function exchange(path: string, body: unknown): Promise<{ data: AuthResponse; status: number }> {
  const res = await fetch(`${INTERNAL}${path}`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      ...(INTERNAL_TOKEN ? { 'X-Internal-Token': INTERNAL_TOKEN } : {}),
    },
    body: JSON.stringify(body),
    cache: 'no-store',
  })
  const data = (await res.json().catch(() => ({}))) as AuthResponse
  return { data, status: res.status }
}

function message(data: AuthResponse, fallback: string): string {
  switch (data.error) {
    case 'email_taken':
      return 'That email already has an account — sign in instead.'
    case 'invalid_credentials':
      return 'That email and password do not match.'
    case 'too_many_attempts':
      return 'Too many attempts. Wait a few minutes and try again.'
    case 'weak_password':
      return data.message ?? 'Choose a longer password (at least 10 characters).'
    case 'email_invalid':
      return 'That does not look like an email address.'
    default:
      return data.reason ?? data.message ?? fallback
  }
}

/** toggleSaved is the bookmark button on a tender page. */
export async function toggleSaved(formData: FormData): Promise<void> {
  const code = String(formData.get('code') ?? '')
  const saved = String(formData.get('saved') ?? '') === 'true'
  const back = String(formData.get('next') ?? `/tenders/${code}`)
  if (!code) return

  try {
    await subscriberFetch(`/me/saved/${code}`, { method: saved ? 'DELETE' : 'PUT' })
  } catch {
    redirect('/login?next=' + encodeURIComponent(back))
  }
  revalidatePath(`/tenders/${code}`)
  revalidatePath('/alerts')
  redirect(back)
}

/** savePreferences replaces the whole rule: the form is the truth. */
export async function savePreferences(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const keywords = String(formData.get('keywords') ?? '')
    .split(/[,\n]/)
    .map((s) => s.trim())
    .filter(Boolean)
  const cities = formData.getAll('hq_cities').map(String)
  const cadence = String(formData.get('digest_cadence') ?? 'daily')
  const isEnabled = formData.get('is_enabled') === 'on'
  const quietHours = formData.get('quiet_hours') === 'on'
  const categoryIds = formData.getAll('category_ids').map(String).filter(Boolean)
  const orgIds = formData.getAll('org_ids').map(String).filter(Boolean)

  try {
    await subscriberFetch('/me/preferences', {
      method: 'PUT',
      body: JSON.stringify({
        keywords,
        hq_cities: cities,
        category_ids: categoryIds,
        org_ids: orgIds,
        digest_cadence: cadence,
        is_enabled: isEnabled,
        quiet_hours: quietHours,
      }),
    })
  } catch (err) {
    return { error: err instanceof Error ? err.message : 'Could not save your alerts' }
  }
  revalidatePath('/alerts')
  return { ok: 'Alerts saved' }
}

/** sendTestDigest mails the current rule immediately, using the real renderer. */
export async function sendTestDigest(_prev: ActionState, _formData: FormData): Promise<ActionState> {
  try {
    const res = await subscriberFetch<{ sent: boolean; matches: number }>('/me/preferences/test', {
      method: 'POST',
    })
    if (!res) return { error: 'Sign in again to send a test digest' }
    return {
      ok:
        res.matches === 0
          ? 'Test sent — but nothing matched, so the email is empty. Try broader criteria.'
          : `Test sent with ${res.matches} tender${res.matches === 1 ? '' : 's'}.`,
      matches: res.matches,
    }
  } catch (err) {
    const text = err instanceof Error ? err.message : ''
    if (text.includes('no_criteria')) {
      return { error: 'Add a keyword, category or city first.' }
    }
    if (text.includes('suppressed')) {
      return { error: 'This address is on the suppression list (it bounced before).' }
    }
    return { error: 'Could not send the test digest.' }
  }
}

/** unsubscribeToken disables alerts from the link inside an email. */
export async function unsubscribeToken(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const token = String(formData.get('token') ?? '')
  if (!token) return { error: 'This link is missing its token.' }
  try {
    const res = await fetch(`${INTERNAL}/unsubscribe`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        ...(INTERNAL_TOKEN ? { 'X-Internal-Token': INTERNAL_TOKEN } : {}),
      },
      body: JSON.stringify({ token }),
      cache: 'no-store',
    })
    if (!res.ok) {
      return { error: 'That unsubscribe link is not valid — it may have expired.' }
    }
  } catch {
    return { error: 'The API is unreachable. Please try again later.' }
  }
  revalidatePath('/alerts')
  return { ok: 'Unsubscribed. You will not receive further digests.' }
}
