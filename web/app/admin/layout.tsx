import Link from 'next/link'
import type { Metadata } from 'next'

import { getSession } from '@/lib/admin-api'
import { logout } from './actions'

export const metadata: Metadata = {
  title: 'Operator console · TenderRadar',
  robots: { index: false, follow: false },
}

/**
 * The console is deliberately plain: an operator needs numbers, queues and a
 * record of what happened. It is also noindex/nofollow and never linked from
 * the public site.
 */
export default async function AdminLayout({ children }: { children: React.ReactNode }) {
  const session = await getSession()

  return (
    <div className="shell">
      <header className="nav">
        <div className="brand">
          <Link href="/admin" className="link">
            TenderRadar<span className="muted"> · console</span>
          </Link>
        </div>
        <nav className="nav-links">
          <Link className="nav-link" href="/admin">
            Dashboard
          </Link>
          <Link className="nav-link" href="/admin/reviews">
            Review queue
          </Link>
          <Link className="nav-link" href="/admin/sources">
            Sources
          </Link>
          <Link className="nav-link" href="/admin/organizations">
            Organisations
          </Link>
          <Link className="nav-link" href="/admin/extraction">
            Scrapers
          </Link>
          <Link className="nav-link" href="/admin/import">
            Import
          </Link>
          <Link className="nav-link" href="/">
            Public site ↗
          </Link>
        </nav>
        <div className="nav-right">
          {session ? (
            <form action={logout}>
              <span className="muted small">{session.email}</span>{' '}
              <button className="btn btn-ghost small" type="submit">
                Sign out
              </button>
            </form>
          ) : (
            <Link className="badge" href="/admin/login">
              Signed out
            </Link>
          )}
        </div>
      </header>
      <main id="main" className="section">{children}</main>
    </div>
  )
}
