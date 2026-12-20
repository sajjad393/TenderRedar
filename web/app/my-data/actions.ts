'use server'

/**
 * Server actions for "My extracted data".
 *
 * Every action is an HTTP call to the extraction API — the website never talks
 * to Postgres, the queue or the storage bucket directly. A subscriber therefore
 * can only do what the API lets them do, and the worker's state is the truth.
 */

import { revalidatePath } from 'next/cache'
import { redirect } from 'next/navigation'

import { subscriberFetch } from '@/lib/subscriber-api'

export type ActionState = { error?: string; ok?: string; preview?: string }

type ApiError = { error?: string; reason?: string }

async function explain(err: unknown, fallback: string): Promise<string> {
  const text = err instanceof Error ? err.message : String(err)
  // subscriberFetch throws "HTTP 400: {"error":"invalid_request","reason":"…"}"
  const json = text.slice(text.indexOf('{'))
  try {
    const parsed = JSON.parse(json) as ApiError
    if (parsed.reason) return parsed.reason
    if (parsed.error === 'forbidden') return 'That site belongs to another account.'
    if (parsed.error === 'not_found') return 'That item no longer exists.'
    if (parsed.error === 'conflict') return 'That already exists.'
  } catch {
    /* not JSON: fall through */
  }
  return text || fallback
}

/** registerSite creates the draft a subscriber configures next. */
export async function registerSite(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const body = {
    name: String(formData.get('name') ?? '').trim(),
    base_url: String(formData.get('base_url') ?? '').trim(),
    category_hint: String(formData.get('category_hint') ?? '').trim() || undefined,
    notes: String(formData.get('notes') ?? '').trim() || undefined,
    poll_interval_minutes: Number(formData.get('poll_interval_minutes') ?? 360) || 360,
    respect_robots: formData.get('respect_robots') !== 'off',
  }
  if (!body.base_url) return { error: 'Enter the website address you want to collect from.' }

  try {
    const created = await subscriberFetch<{ id: string }>('/me/sites', {
      method: 'POST',
      body: JSON.stringify(body),
    })
    if (!created?.id) return { error: 'Sign in again to add a website.' }
    revalidatePath('/my-data')
    redirect(`/my-data/${created.id}`)
  } catch (err) {
    if (err instanceof Error && err.message === 'NEXT_REDIRECT') throw err
    return { error: await explain(err, 'Could not register that website.') }
  }
}

/** inspect asks the backend to propose a config for a URL on the site. */
export async function inspectUrl(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const siteId = String(formData.get('site_id') ?? '')
  const url = String(formData.get('url') ?? '').trim()
  if (!siteId || !url) return { error: 'Enter the listing URL to inspect.' }
  try {
    const res = await subscriberFetch<{
      method: string
      item_selector?: string
      items_path?: string
      sample_count: number
      fields?: unknown[]
      notes?: string[]
    }>(`/me/sites/${siteId}/inspect`, { method: 'POST', body: JSON.stringify({ url }) })
    if (!res) return { error: 'Sign in again to run an inspection.' }
    const shown = res.item_selector ?? res.items_path ?? 'nothing'
    const notes = (res.notes ?? []).join(' · ')
    return {
      ok: `Found ${res.sample_count} candidate record(s) using ${res.method} (${shown}). ${notes}`,
      preview: JSON.stringify({ method: res.method, fields: res.fields }, null, 2),
    }
  } catch (err) {
    return { error: await explain(err, 'The inspection could not read that page.') }
  }
}

/** addTarget saves a configuration. It stays inactive until it is approved. */
export async function addTarget(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const siteId = String(formData.get('site_id') ?? '')
  const url = String(formData.get('url') ?? '').trim()
  const label = String(formData.get('label') ?? '').trim()
  const method = String(formData.get('method') ?? 'html')
  const rawConfig = String(formData.get('config') ?? '').trim()

  if (!siteId || !url) return { error: 'A target needs a URL.' }
  let config: unknown = {}
  if (rawConfig) {
    try {
      config = JSON.parse(rawConfig)
    } catch {
      return { error: 'The configuration must be valid JSON.' }
    }
  }
  try {
    await subscriberFetch(`/me/sites/${siteId}/targets`, {
      method: 'POST',
      body: JSON.stringify({ label, url, method, config }),
    })
    revalidatePath(`/my-data/${siteId}`)
    return { ok: 'Configuration saved. Run a test extraction, then approve it.' }
  } catch (err) {
    return { error: await explain(err, 'Could not save that configuration.') }
  }
}

/** testTarget runs a dry extraction (max 10 records) and persists nothing. */
export async function testTarget(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const targetId = String(formData.get('target_id') ?? '')
  const siteId = String(formData.get('site_id') ?? '')
  if (!targetId) return { error: 'Missing target.' }
  try {
    const res = await subscriberFetch<{
      items?: Array<{ title?: string; category: string; fields: Record<string, unknown> }>
      pages_fetched?: number
      warnings?: string[]
      errors?: string[]
    }>(`/me/targets/${targetId}/test`, { method: 'POST' })
    if (!res) return { error: 'Sign in again to run a test.' }
    const items = res.items ?? []
    if (items.length === 0) {
      return {
        error:
          'The page was fetched but no records matched this configuration. Adjust the selector or the URL and test again.',
      }
    }
    const sample = items
      .slice(0, 5)
      .map((i, n) => `${n + 1}. ${i.title || '(no title)'} — ${i.category}`)
      .join('\n')
    revalidatePath(`/my-data/${siteId}`)
    return {
      ok: `Test extraction returned ${items.length} record(s) from ${res.pages_fetched ?? 1} page(s). Nothing was saved.`,
      preview: sample,
    }
  } catch (err) {
    return { error: await explain(err, 'The test extraction failed.') }
  }
}

/** approveTarget is the human approval step before a schedule is allowed. */
export async function approveTarget(formData: FormData): Promise<void> {
  const targetId = String(formData.get('target_id') ?? '')
  const siteId = String(formData.get('site_id') ?? '')
  if (!targetId) return
  await subscriberFetch(`/me/targets/${targetId}/approve`, { method: 'POST' })
  revalidatePath(`/my-data/${siteId}`)
  revalidatePath('/my-data')
}

/** runTarget queues one job now. The worker executes it, not the browser. */
export async function runTarget(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const targetId = String(formData.get('target_id') ?? '')
  const siteId = String(formData.get('site_id') ?? '')
  if (!targetId) return { error: 'Missing target.' }
  try {
    await subscriberFetch(`/me/targets/${targetId}/run`, { method: 'POST' })
    revalidatePath(`/my-data/${siteId}`)
    return { ok: 'Run queued. The worker picks it up within a minute; refresh to see the result.' }
  } catch (err) {
    return { error: await explain(err, 'Could not queue that run.') }
  }
}

/** setSiteState pauses or resumes the whole schedule for a site. */
export async function setSiteState(formData: FormData): Promise<void> {
  const siteId = String(formData.get('site_id') ?? '')
  const action = String(formData.get('action') ?? '')
  if (!siteId || !action) return
  await subscriberFetch(`/me/sites/${siteId}/${action}`, { method: 'POST' })
  revalidatePath(`/my-data/${siteId}`)
  revalidatePath('/my-data')
}

/** deleteSite removes the site, its targets and its records. */
export async function deleteSite(formData: FormData): Promise<void> {
  const siteId = String(formData.get('site_id') ?? '')
  if (!siteId) return
  await subscriberFetch(`/me/sites/${siteId}`, { method: 'DELETE' })
  revalidatePath('/my-data')
  redirect('/my-data')
}

/**
 * exportData asks the backend to build a file and then sends the browser to the
 * download route. The file is generated server-side (PDF/CSV/XLSX) from the same
 * filters the table is showing, so "export what I can see" is literally true.
 */
export async function exportData(formData: FormData): Promise<void> {
  const siteId = String(formData.get('site_id') ?? '')
  const format = String(formData.get('format') ?? 'pdf')
  const query = String(formData.get('q') ?? '').trim()
  const category = String(formData.get('category') ?? '').trim()
  const back = String(formData.get('next') ?? (siteId ? `/my-data/${siteId}` : '/my-data'))

  const body: Record<string, unknown> = { format }
  if (siteId) body.site_id = siteId
  if (query) body.query = query
  if (category) body.category = category

  try {
    const res = await subscriberFetch<{ id: string }>('/me/exports', {
      method: 'POST',
      body: JSON.stringify(body),
    })
    if (!res?.id) {
      redirect(`${back}?export=signin`)
    }
    redirect(`/api/export-download/${res.id}`)
  } catch (err) {
    if (err instanceof Error && err.message === 'NEXT_REDIRECT') throw err
    const message = err instanceof Error ? err.message : ''
    // 422 export_too_large: the filters match more rows than one file may hold.
    // Tell the user how many matched and send them back to narrow it, instead of
    // handing them a truncated file that looks complete.
    if (message.startsWith('422')) {
      const matched = /"matched"\s*:\s*(\d+)/.exec(message)?.[1]
      const max = /"max_rows"\s*:\s*(\d+)/.exec(message)?.[1]
      const q = new URLSearchParams({ export: 'too_large' })
      if (matched) q.set('matched', matched)
      if (max) q.set('max', max)
      redirect(`${back}${back.includes('?') ? '&' : '?'}${q.toString()}`)
    }
    redirect(`${back}?export=failed`)
  }
}
