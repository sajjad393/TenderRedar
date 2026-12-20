/**
 * Streams an export file to the browser.
 *
 * The API's download route is authenticated with a bearer token, and a browser
 * following a link cannot send one. This route handler is the bridge: it reads
 * the subscriber's own session cookie, asks the API for the file with that
 * token, and passes the bytes (and the API's Content-Disposition) straight
 * through. The storage key never leaves the backend.
 */

import { cookies } from 'next/headers'
import type { NextRequest } from 'next/server'

const INTERNAL = process.env.API_INTERNAL_URL ?? 'http://localhost:8080/api/v1'
const INTERNAL_TOKEN = process.env.INTERNAL_API_TOKEN ?? ''
const ACCESS_COOKIE = 'tr_user_at'

export async function GET(_req: NextRequest, ctx: { params: Promise<{ id: string }> }) {
  const { id } = await ctx.params
  const jar = await cookies()
  const token = jar.get(ACCESS_COOKIE)?.value ?? ''
  if (!token) {
    return new Response('Sign in to download this export.', { status: 401 })
  }

  const upstream = await fetch(`${INTERNAL}/me/exports/${encodeURIComponent(id)}/download`, {
    headers: {
      ...(INTERNAL_TOKEN ? { 'X-Internal-Token': INTERNAL_TOKEN } : {}),
      Authorization: `Bearer ${token}`,
    },
    cache: 'no-store',
  })

  if (!upstream.ok) {
    const detail = await upstream.text().catch(() => '')
    return new Response(detail || 'Export unavailable', { status: upstream.status })
  }

  const headers = new Headers()
  for (const key of ['content-type', 'content-disposition', 'content-length']) {
    const v = upstream.headers.get(key)
    if (v) headers.set(key, v)
  }
  headers.set('Cache-Control', 'private, no-store')

  return new Response(upstream.body, { status: 200, headers })
}
