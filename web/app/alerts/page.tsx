import Link from 'next/link'
import type { Metadata } from 'next'

import { Badge, Nav } from '@/components/ui'
import { getCategoriesFresh } from '@/lib/api'
import { getPreferences, getSession, listSaved } from '@/lib/subscriber-api'
import { signOut } from '../login/actions'
import { toggleSaved } from './actions'
import { AlertForm } from './alert-form'

export const metadata: Metadata = {
  title: 'My alerts · TenderRadar',
  // A personal page has no business in an index.
  robots: { index: false, follow: false },
}

export const dynamic = 'force-dynamic'

/** Card for one saved notice, with the deadline counting down. */
function SavedRow({ item }: { item: Awaited<ReturnType<typeof listSaved>> extends (infer T)[] | null ? T : never }) {
  const days = item.days_left
  const tone = days != null && days <= 3 ? 'warn' : days != null && days <= 7 ? 'info' : 'muted'
  return (
    <div className="saved-row">
      <div className="saved-main">
        <Link className="saved-title" href={`/tenders/${item.public_code}`}>
          {item.title}
        </Link>
        <div className="muted small">
          {item.organization} · HQ {item.hq_city}
          {item.project_location ? ` · work in ${item.project_location}` : ''}
        </div>
      </div>
      <div className="saved-side">
        {item.closing_date ? (
          <Badge tone={tone}>
            {days == null
              ? 'closing soon'
              : days < 0
                ? 'closed'
                : days === 0
                  ? 'closes today'
                  : `${days} day${days === 1 ? '' : 's'} left`}
          </Badge>
        ) : (
          <Badge tone="muted">no published deadline</Badge>
        )}
        <form action={toggleSaved}>
          <input type="hidden" name="code" value={item.public_code} />
          <input type="hidden" name="saved" value="true" />
          <input type="hidden" name="next" value="/alerts" />
          <button className="link small" type="submit">
            Remove
          </button>
        </form>
      </div>
    </div>
  )
}

export default async function AlertsPage() {
  const session = await getSession()

  if (!session) {
    return (
      <main id="main" className="shell">
        <Nav />
        <div id="main-content" tabIndex={-1} className="card" style={{ maxWidth: 560, margin: '40px auto', textAlign: 'center' }}>
          <span className="eyebrow">Tender alerts</span>
          <h1 style={{ marginTop: 8 }}>Sign in to manage your alerts</h1>
          <p className="muted">
            Saved notices and email digests need an account, so we know where to send them. It is
            free and takes an email address.
          </p>
          <p className="cta-row" style={{ justifyContent: 'center' }}>
            <Link className="btn primary" href="/login?next=/alerts">
              Sign in or create an account
            </Link>
            <Link className="btn" href="/tenders">
              Browse tenders first
            </Link>
          </p>
        </div>
      </main>
    )
  }

  const [saved, preference] = await Promise.all([listSaved(), getPreferences()])
  if (!saved || !preference) {
    // Session expired between the cookie check and the API call.
    return (
      <main id="main" className="shell">
        <Nav />
        <div id="main-content" tabIndex={-1} className="card" style={{ maxWidth: 520, margin: '40px auto' }}>
          <h1>Session expired</h1>
          <p className="muted">Please sign in again — your saved notices are still there.</p>
          <Link className="btn primary" href="/login?next=/alerts">
            Sign in
          </Link>
        </div>
      </main>
    )
  }

  const categories = await getCategoriesFresh()
  const closingSoon = saved.filter((s) => s.days_left != null && s.days_left >= 0 && s.days_left <= 7)

  return (
    <main id="main" className="shell">
      <Nav />

      <div id="main-content" tabIndex={-1} className="page-head">
        <div>
          <span className="eyebrow">My alerts</span>
          <h1>Saved notices &amp; digests</h1>
          <p className="muted" style={{ maxWidth: 620, marginBottom: 0 }}>
            Signed in as <strong>{session.email}</strong>. Alerts are sent from{' '}
            <code className="code">alerts@tenderradar.pk</code>; add it to your contacts so it does
            not land in spam.
          </p>
        </div>
        <form action={signOut}>
          <button className="btn btn-ghost" type="submit">
            Sign out
          </button>
        </form>
      </div>

      {closingSoon.length > 0 ? (
        <div className="callout" role="status">
          <strong>
            {closingSoon.length} saved notice{closingSoon.length === 1 ? '' : 's'} close
            {closingSoon.length === 1 ? 's' : ''} within a week.
          </strong>{' '}
          {closingSoon.map((s, i) => (
            <span key={s.tender_id}>
              {i > 0 ? ', ' : ''}
              <Link className="link" href={`/tenders/${s.public_code}`}>
                {s.public_code}
              </Link>
            </span>
          ))}
        </div>
      ) : null}

      <AlertForm
        preference={preference}
        categories={categories
          .filter((c) => c.id)
          .map((c) => ({ id: c.id, name: c.name, active_tenders: c.active_tenders }))}
      />

      <section style={{ marginTop: 32 }}>
        <h2 className="small-heading">Saved notices ({saved.length})</h2>
        {saved.length === 0 ? (
          <div id="main-content" tabIndex={-1} className="card">
            <p className="muted" style={{ margin: 0 }}>
              Nothing saved yet. Open any notice and press <strong>Save</strong> — saved notices are
              also included in your digest, and closing ones are flagged a week ahead.
            </p>
            <p style={{ marginBottom: 0 }}>
              <Link className="btn" href="/tenders">
                Find tenders
              </Link>
            </p>
          </div>
        ) : (
          <div className="saved-list">
            {saved.map((item) => (
              <SavedRow key={item.tender_id} item={item} />
            ))}
          </div>
        )}
      </section>
    </main>
  )
}
