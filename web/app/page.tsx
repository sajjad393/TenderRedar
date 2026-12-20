import Link from 'next/link'
import { getHealth, getReadiness, getStats, getTenders } from '@/lib/api'
import { Kpi, Nav, TenderRow } from '@/components/ui'

export const revalidate = 300

export default async function Home() {
  const [health, readiness, stats, latest] = await Promise.all([
    getHealth(),
    getReadiness(),
    getStats(),
    getTenders({ sort: 'newest', limit: 5 }),
  ])

  return (
    <main id="main" className="shell">
      <Nav />

      <section id="main-content" tabIndex={-1} className="hero">
        <p className="eyebrow">Procurement intelligence · Islamabad &amp; Rawalpindi</p>
        <h1>
          Find Opportunities.
          <br />
          <em>Stay Ahead.</em>
        </h1>
        <p className="lede">
          Every tender issued by an organisation headquartered in Islamabad or Rawalpindi —
          normalised, de-duplicated across federal, provincial and agency portals, and linked back to
          the official source. The project itself may be anywhere in Pakistan.
        </p>
        <div className="actions">
          <Link className="btn primary" href="/tenders?sort=closing_soon">
            Closing soon
          </Link>
          <Link className="btn" href="/tenders">
            Browse all tenders
          </Link>
          <Link className="btn" href="/sources">
            Coverage &amp; sources
          </Link>
        </div>
      </section>

      <div className="kpi-row">
        <Kpi label="Published tenders" value={stats?.total ?? '—'} hint="in V1 scope" />
        <Kpi label="Open now" value={stats?.open ?? '—'} hint="accepting bids" />
        <Kpi label="Closing in 72h" value={stats?.closing_72h ?? '—'} hint="confirmed deadlines" />
        <Kpi label="Added in 24h" value={stats?.new_24h ?? '—'} hint="fresh notices" />
        <Kpi label="Organisations" value={stats?.organizations ?? '—'} hint="V1 approved" />
      </div>

      <section className="section">
        <div className="section-head">
          <h2>Latest notices</h2>
          <Link className="link small" href="/tenders">
            View all →
          </Link>
        </div>
        {latest && latest.items.length > 0 ? (
          <div className="tender-list">
            {latest.items.map((t) => (
              <TenderRow key={t.id} t={t} />
            ))}
          </div>
        ) : (
          <div className="empty">
            <div className="empty-mark" aria-hidden="true" />
            <h2>No tenders collected yet</h2>
            <p className="muted">
              Sources are enabled after legal review; the worker then fills this page within one
              polling cycle.
            </p>
          </div>
        )}
      </section>

      <section className="section">
        <div className="section-head">
          <h2>How it works</h2>
        </div>
        <div className="grid cols-3">
          <div className="card">
            <h2>1 · Collected politely</h2>
            <p className="muted">
              One fetcher for every portal: robots.txt honoured, 10 requests/minute per host, circuit
              breaker, and a raw snapshot stored before parsing.
            </p>
          </div>
          <div className="card">
            <h2>2 · Normalised</h2>
            <p className="muted">
              Dates converted from PKT to UTC with a precision flag, references canonicalised, Urdu
              titles kept as published, and nothing invented when a source is silent.
            </p>
          </div>
          <div className="card">
            <h2>3 · De-duplicated</h2>
            <p className="muted">
              The same notice on three portals becomes one record with three citations. Weak matches
              go to a human queue instead of being merged quietly.
            </p>
          </div>
        </div>
      </section>

      <section className="section">
        <div className="section-head">
          <h2>Platform status</h2>
        </div>
        <div className="pills">
          <span className={`pill ${health.ok ? 'ok' : 'bad'}`}>
            <i className="dot" /> API {health.ok ? `up · ${health.data?.uptime}` : 'down'}
          </span>
          <span className={`pill ${readiness.ok ? 'ok' : 'bad'}`}>
            <i className="dot" /> Database{' '}
            {readiness.ok ? 'ready' : readiness.reason ?? readiness.status}
          </span>
          <span className="pill">sources live {stats?.sources ?? 0}</span>
          <span className="pill">build {health.data?.version ?? 'dev'}</span>
        </div>
      </section>
    </main>
  )
}
