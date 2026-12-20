'use server'

/**
 * Server actions for the admin UI.
 *
 * Everything here is a thin wrapper over the public API (spec §6.5). No SQL, no
 * direct database access: if an action is not possible through the API, it is
 * not possible here either, which is what keeps the audit trail complete.
 */

import { revalidatePath } from 'next/cache'
import { cookies } from 'next/headers'
import { redirect } from 'next/navigation'

import {
  ACCESS_COOKIE,
  ApiError,
  EMAIL_COOKIE,
  REFRESH_COOKIE,
  adminFetch,
  cookieOptions,
} from '@/lib/admin-api'

const INTERNAL = process.env.API_INTERNAL_URL ?? 'http://localhost:8080/api/v1'
const INTERNAL_TOKEN = process.env.INTERNAL_API_TOKEN ?? ''

export type ActionState = { error?: string; ok?: string }

/** login exchanges credentials for a token pair and stores it in cookies. */
export async function login(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const email = String(formData.get('email') ?? '').trim()
  const password = String(formData.get('password') ?? '')
  if (!email || !password) return { error: 'Email and password are required' }

  let res: Response
  try {
    res = await fetch(`${INTERNAL}/auth/login`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        // First-party: the operator's own sign-in must not spend the visitor
        // budget of the address the web server happens to share.
        ...(INTERNAL_TOKEN ? { 'X-Internal-Token': INTERNAL_TOKEN } : {}),
      },
      body: JSON.stringify({ email, password }),
      cache: 'no-store',
    })
  } catch {
    return { error: 'The API is unreachable. Is the backend running?' }
  }

  const data = await res.json().catch(() => ({}))
  if (!res.ok) {
    return { error: data?.reason ?? data?.error ?? 'Sign-in failed' }
  }
  const role = (data?.user?.role ?? '') as string
  if (role !== 'admin' && role !== 'reviewer') {
    return { error: `This account is a "${role || 'user'}", not an operator.` }
  }

  // The refresh token comes back as an httpOnly cookie from the API; Next
  // cannot read that cookie, so the client-side token from the body is used
  // when present and the API cookie is relied on otherwise.
  const refreshToken = (data?.refresh_token as string | undefined) ?? ''
  const jar = await cookies()
  jar.set(ACCESS_COOKIE, data.access_token as string, cookieOptions(60 * 15))
  if (refreshToken) jar.set(REFRESH_COOKIE, refreshToken, cookieOptions(60 * 60 * 24 * 30))
  jar.set(EMAIL_COOKIE, data?.user?.email ?? email, cookieOptions(60 * 60 * 24 * 30))

  redirect('/admin')
}

export async function logout(): Promise<void> {
  const jar = await cookies()
  jar.delete(ACCESS_COOKIE)
  jar.delete(REFRESH_COOKIE)
  jar.delete(EMAIL_COOKIE)
  redirect('/admin/login')
}

/**
 * resolveReview records an operator decision. The note is mandatory: it is the
 * only part of a resolution that a future reader cannot reconstruct.
 */
export async function resolveReview(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const id = String(formData.get('id') ?? '')
  const action = String(formData.get('action') ?? '')
  const note = String(formData.get('note') ?? '').trim()
  const closingDate = String(formData.get('closing_date') ?? '').trim()
  const organizationId = String(formData.get('organization_id') ?? '').trim()

  if (!note) return { error: 'A note is required: explain what you checked.' }

  const body: Record<string, unknown> = { action, note }
  if (closingDate) body.closing_date = closingDate
  if (organizationId) body.organization_id = organizationId

  try {
    await adminFetch(`/admin/reviews/${id}/resolve`, {
      method: 'POST',
      body: JSON.stringify(body),
    })
  } catch (err) {
    return { error: err instanceof ApiError ? err.message : 'Could not resolve the review' }
  }
  revalidatePath('/admin/reviews')
  revalidatePath('/admin')
  return { ok: 'Resolved' }
}

/** patchSource toggles a source's flags and records who did it. */
export async function patchSource(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const code = String(formData.get('code') ?? '')
  const patch: Record<string, unknown> = {}
  for (const field of ['is_enabled', 'allow_document_copy']) {
    const raw = formData.get(field)
    if (raw !== null) patch[field] = raw === 'true'
  }
  const legal = String(formData.get('legal_review_status') ?? '')
  if (legal) patch.legal_review_status = legal
  const note = String(formData.get('note') ?? '').trim()
  if (note) patch.note = note

  if (Object.keys(patch).length === 0) return { error: 'Nothing to change' }

  try {
    await adminFetch(`/admin/sources/${code}`, { method: 'PATCH', body: JSON.stringify(patch) })
  } catch (err) {
    return { error: err instanceof ApiError ? err.message : 'Could not update the source' }
  }
  revalidatePath('/admin/sources')
  return { ok: `${code} updated` }
}

/** requestSync queues a manual crawl for the next worker pass. */
export async function requestSync(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const code = String(formData.get('code') ?? '')
  try {
    await adminFetch(`/admin/sources/${code}/sync`, {
      method: 'POST',
      body: JSON.stringify({ reason: String(formData.get('reason') ?? 'requested from admin UI') }),
    })
  } catch (err) {
    return { error: err instanceof ApiError ? err.message : 'Could not queue the sync' }
  }
  revalidatePath('/admin/sources')
  return { ok: `${code} queued for the next pass` }
}

/** addAlias teaches the resolver another name for an organisation. */
export async function addAlias(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const slug = String(formData.get('slug') ?? '')
  const alias = String(formData.get('alias') ?? '').trim()
  if (!alias) return { error: 'Alias is required' }
  try {
    await adminFetch(`/admin/organizations/${slug}/aliases`, {
      method: 'POST',
      body: JSON.stringify({ alias }),
    })
  } catch (err) {
    return { error: err instanceof ApiError ? err.message : 'Could not add the alias' }
  }
  revalidatePath('/admin/organizations')
  return { ok: 'Alias added' }
}

/** mergeTenders folds a duplicate into the record that survives. */
export async function mergeTenders(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const loser = String(formData.get('loser') ?? '').trim()
  const target = String(formData.get('target') ?? '').trim()
  const note = String(formData.get('note') ?? '').trim()
  if (!loser || !target) return { error: 'Both public codes are required' }
  try {
    await adminFetch(`/admin/tenders/merge`, {
      method: 'POST',
      body: JSON.stringify({ loser, target, note }),
    })
  } catch (err) {
    return { error: err instanceof ApiError ? err.message : 'Merge failed' }
  }
  revalidatePath('/admin')
  return { ok: `${loser} merged into ${target}` }
}

export type ImportState = {
  error?: string
  report?: {
    run_id: string
    rows_total: number
    rows_created: number
    rows_updated: number
    rows_unchanged: number
    rows_rejected: number
    rows: Array<{
      row: number
      title?: string
      public_code?: string
      action?: string
      errors?: string[]
      warnings?: string[]
    }>
  }
}

/**
 * importTenders uploads a CSV/JSON file to the API and returns the validation
 * report. The report is the deliverable: an operator needs to see which rows
 * were rejected and why, not just a count.
 */
export async function importTenders(_prev: ImportState, formData: FormData): Promise<ImportState> {
  const file = formData.get('file')
  if (!(file instanceof File) || file.size === 0) {
    return { error: 'Choose a CSV or JSON file first' }
  }
  if (file.size > 8 * 1024 * 1024) {
    return { error: 'That file is larger than 8 MB' }
  }

  const text = await file.text()
  const isJSON = file.name.toLowerCase().endsWith('.json')
  const format = isJSON ? 'json' : 'csv'

  try {
    const report = await adminFetch<ImportState['report']>(
      `/admin/import?format=${format}&filename=${encodeURIComponent(file.name)}`,
      {
        method: 'POST',
        headers: { 'Content-Type': isJSON ? 'application/json' : 'text/csv' },
        body: text,
      },
    )
    revalidatePath('/admin/import')
    revalidatePath('/admin')
    return { report }
  } catch (err) {
    return { error: err instanceof ApiError ? err.message : 'Import failed' }
  }
}
