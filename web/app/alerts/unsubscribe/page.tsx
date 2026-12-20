import Link from 'next/link'
import type { Metadata } from 'next'

import { UnsubscribeForm } from './unsubscribe-form'

export const metadata: Metadata = {
  title: 'Unsubscribe · TenderRadar',
  robots: { index: false, follow: false },
}

export const dynamic = 'force-dynamic'

/**
 * The unsubscribe landing page.
 *
 * It is deliberately a confirmation rather than an immediate action: mail
 * scanners and link previewers follow every URL in a message, and a GET that
 * unsubscribes would let a security appliance quietly opt a subscriber out.
 * The form POSTs, which scanners do not do.
 */
export default async function UnsubscribePage({
  searchParams,
}: {
  searchParams: Promise<{ token?: string }>
}) {
  const { token } = await searchParams

  return (
    <main id="main" className="shell">
      <div className="card" style={{ maxWidth: 520, margin: '48px auto' }}>
        <span className="eyebrow">TenderRadar alerts</span>
        <h1 style={{ marginTop: 8 }}>Stop sending me digests</h1>

        {token ? (
          <UnsubscribeForm token={token} />
        ) : (
          <p className="badge warn" role="alert">
            This link is missing its token. Use the unsubscribe link at the bottom of any digest
            email, or manage your alerts while signed in.
          </p>
        )}

        <p className="muted small" style={{ marginBottom: 0 }}>
          Unsubscribing turns off email digests. Saved notices stay in your account. You can turn
          alerts back on any time from{' '}
          <Link className="link" href="/alerts">
            your alerts page
          </Link>
          .
        </p>
      </div>
    </main>
  )
}
