import { NextResponse } from 'next/server'

/**
 * Document download proxy.
 *
 * The browser must not talk to the Go API directly: the API is on a private
 * network in compose, and a signed URL minted against `API_INTERNAL_URL` is not
 * reachable from a user's browser. So the page links to /documents/{id}, this
 * route asks the API for a short-lived signed URL, and streams the bytes back.
 *
 * It is a *proxy*, not a cache: no bytes are written to disk, and the response
 * is private. If the API declines to host the file (link-only source, infected,
 * unscanned, or a copy that has gone missing) we redirect the user to the
 * original notice rather than showing an error — the source URL is the honest
 * fallback and it always exists.
 */

const INTERNAL_ORIGIN = (process.env.API_INTERNAL_URL ?? 'http://localhost:8080/api/v1').replace(
  /\/api\/v\d+\/?$/,
  '',
)

type DocumentLink = {
  download_url?: string
  original_url?: string
  hosted: boolean
  mime_type?: string
}

export const dynamic = 'force-dynamic'

export async function GET(_req: Request, ctx: { params: Promise<{ id: string }> }) {
  const { id } = await ctx.params
  if (!id || !/^[A-Za-z0-9-]{1,64}$/.test(id)) {
    return new NextResponse('invalid document id', { status: 400 })
  }

  let link: DocumentLink
  try {
    const res = await fetch(`${INTERNAL_ORIGIN}/api/v1/documents/${id}/url`, {
      cache: 'no-store',
      signal: AbortSignal.timeout(5000),
    })
    if (res.status === 404) return new NextResponse('document not found', { status: 404 })
    if (!res.ok) return new NextResponse('document service unavailable', { status: 503 })
    link = (await res.json()) as DocumentLink
  } catch {
    return new NextResponse('document service unavailable', { status: 503 })
  }

  if (!link.hosted || !link.download_url) {
    // Legal or safety fallback: send the reader to the original notice.
    if (link.original_url) {
      return NextResponse.redirect(link.original_url, 307)
    }
    return new NextResponse('no copy available', { status: 404 })
  }

  let file: Response
  try {
    file = await fetch(`${INTERNAL_ORIGIN}${link.download_url}`, {
      cache: 'no-store',
      signal: AbortSignal.timeout(30000),
    })
  } catch {
    return new NextResponse('copy unavailable', { status: 503 })
  }
  if (!file.ok || !file.body) {
    return new NextResponse('copy unavailable', { status: 503 })
  }

  const headers = new Headers({
    'Content-Type': file.headers.get('content-type') ?? 'application/octet-stream',
    'Cache-Control': 'private, max-age=300',
    'X-Content-Type-Options': 'nosniff',
  })
  const length = file.headers.get('content-length')
  if (length) headers.set('Content-Length', length)
  const disposition = file.headers.get('content-disposition')
  if (disposition) headers.set('Content-Disposition', disposition)

  // Stream rather than buffer: a notice PDF can be megabytes and the proxy
  // should not hold it in memory.
  return new NextResponse(file.body, { status: 200, headers })
}
