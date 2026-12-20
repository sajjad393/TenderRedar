import Link from 'next/link'
import type { Metadata } from 'next'

import { Badge, EmptyState, Kpi, Nav } from '@/components/ui'
import { getSession } from '@/lib/subscriber-api'
import {
  CATEGORY_LABELS,
  getExtractDashboard,
  listJobs,
  listSites,
  statusTone,
} from '@/lib/my-data-api'

export const metadata: Metadata = {
  title: 'My extracted data · TenderRadar',
  robots: { index: false, follow: false },
}

export const dynamic = 'force-dynamic'

function formatWhen(iso?: string | null): string {
  if (!iso) return 'never'
  const d = new Date(iso)
  return d.toLocaleString('en-GB', { dateStyle: 'medium', timeStyle: 'short' })
}

export default async function MyDataPage() {
  const session = await getSession()

  if (!session) {
    return (
      <main id="main" className="shell">
        <Nav />
        <div id="main-content" tabIndex={-1} className="card" style={{ maxWidth: 560, margin: '40px auto', textAlign: 'center' }}>
          <span className="eyebrow">My extracted data</span>
          <h1 style={{ marginTop: 8 }}>Sign in to collect from a website</h1>
          <p className="muted">
            Register a site, preview what comes back, and keep the records here. Nothing is collected
            until you approve a configuration.
          </p>
          <p className="cta-row" style={{ justifyContent: 'center' }}>
            <Link className="btn primary" href="/login?next=/my-data">
              Sign in or create an account
            </Link>
            <Link className="btn" href="/tenders">
              Browse tenders instead
            </Link>
          </p>
        </div>
      </main>
    )
  }

  const [dashboard, sites, jobs] = await Promise.all([getExtractDashboard(), listSites(), listJobs()])

  if (!dashboard || !sites) {
    return (
      <main id="main" className="shell">
        <Nav />
        <div id="main-content" tabIndex={-1} className="card" style={{ maxWidth: 520, margin: '40px auto' }}>
          <h1>Session expired</h1>
          <p className="muted">Sign in again — your sites and records are still here.</p>
          <Link className="btn primary" href="/login?next=/my-data">
            Sign in
          </Link>
        </div>
      </main>
    )
  }

  return (
    <main id="main" className="shell">
      <Nav />

      <div id="main-content" tabIndex={-1} className="page-head">
        <div>
          <span className="eyebrow">My extracted data</span>
          <h1>Websites you collect from</h1>
          <p className="muted" style={{ maxWidth: 660, marginBottom: 0 }}>
            Signed in as <strong>{session.email}</strong>. Every record below was read from a page you
            registered, and every row links back to the page it came from.
          </p>
        </div>
        <Link className="btn primary" href="/my-data/new">
          Add a website
        </Link>
      </div>

      <div className="kpi-row">
        <Kpi label="Sites" value={dashboard.sites} hint={`${dashboard.active_targets} active configuration(s)`} />
        <Kpi label="Records" value={dashboard.records} hint="stored and searchable" />
        <Kpi
          label="Needs review"
          value={dashboard.pending_classification}
          hint="classification decisions waiting"
        />
        <Kpi
          label="Successful jobs"
          value={dashboard.jobs_succeeded}
          hint={`${dashboard.jobs_failed} failed of ${dashboard.jobs_total}`}
        />
      </div>

      {dashboard.tender_records > 0 ? (
        <div className="callout" role="status" style={{ marginTop: 18 }}>
          <strong>{dashboard.tender_records} record(s) look like tenders.</strong> They are held here
          and sent to an operator for review — a notice reaches the public directory only after a
          person promotes it.
        </div>
      ) : null}

      {sites.length === 0 ? (
        <EmptyState
          title="No websites yet"
          hint="Add a listing page — a property portal, a shop, a job board, a directory — and TenderRadar will propose a configuration you can test before anything is collected."
          action={
            <Link className="btn primary" href="/my-data/new">
              Add your first website
            </Link>
          }
        />
      ) : (
        <div className="stack" style={{ marginTop: 22 }}>
          {sites.map((site) => (
            <div key={site.id} className="saved-row">
              <div className="saved-main">
                <Link className="saved-title" href={`/my-data/${site.id}`}>
                  {site.name}
                </Link>
                <div className="muted small">
                  {site.domain} · {CATEGORY_LABELS[site.category_hint] ?? 'unclassified'} ·{' '}
                  {site.record_count} record{site.record_count === 1 ? '' : 's'} · every{' '}
                  {site.poll_interval_minutes >= 60
                    ? `${Math.round(site.poll_interval_minutes / 60)}h`
                    : `${site.poll_interval_minutes}m`}
                </div>
                <div className="muted small">
                  Last run {formatWhen(site.last_run_at)}
                  {site.last_error ? ` · ${site.last_error.slice(0, 120)}` : ''}
                </div>
              </div>
              <div className="saved-side">
                <Badge tone={statusTone(site.status)}>{site.status}</Badge>
                <Badge tone={site.active_target_count > 0 ? 'ok' : 'muted'}>
                  {site.active_target_count > 0
                    ? `${site.active_target_count} approved`
                    : 'no approved config'}
                </Badge>
                <Link className="link small" href={`/my-data/${site.id}`}>
                  Open
                </Link>
              </div>
            </div>
          ))}
        </div>
      )}

      {jobs.length > 0 ? (
        <section style={{ marginTop: 34 }}>
          <h2 style={{ fontSize: 18, marginBottom: 10 }}>Recent runs</h2>
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th scope="col">When</th>
                  <th scope="col">Site</th>
                  <th scope="col">Status</th>
                  <th scope="col" className="num">
                    Seen
                  </th>
                  <th scope="col" className="num">
                    New
                  </th>
                  <th scope="col" className="num">
                    Changed
                  </th>
                </tr>
              </thead>
              <tbody>
                {jobs.slice(0, 8).map((job) => (
                  <tr key={job.id}>
                    <td className="muted small">{formatWhen(job.started_at ?? job.created_at)}</td>
                    <td>{job.site_name ?? '—'}</td>
                    <td>
                      <Badge tone={statusTone(job.status)}>{job.status.replace('_', ' ')}</Badge>
                    </td>
                    <td className="num">{job.records_seen}</td>
                    <td className="num">{job.records_created}</td>
                    <td className="num">{job.records_updated}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </section>
      ) : null}
    </main>
  )
}
