import { getSources } from '@/lib/api'
import { Badge, Nav } from '@/components/ui'

export const revalidate = 300

export const metadata = {
  title: 'Coverage & sources',
  description: 'Which portals TenderRadar collects from, their legal status and last verification.',
}

export default async function SourcesPage() {
  const sources = await getSources()

  return (
    <main id="main" className="shell">
      <Nav active="sources" />

      <header id="main-content" tabIndex={-1} className="page-head">
        <p className="eyebrow">Transparency</p>
        <h1>Coverage &amp; sources</h1>
        <p className="lede">
          We only collect from portals whose terms and robots directives have been reviewed by a
          human. Documents are linked to, never re-hosted, unless the source explicitly allows
          copying.
        </p>
      </header>

      <div className="table-wrap">
        <table className="table">
          <thead>
            <tr>
              <th>Source</th>
              <th>Jurisdiction</th>
              <th>Legal status</th>
              <th className="num">Tenders</th>
              <th>Last verified</th>
            </tr>
          </thead>
          <tbody>
            {(sources?.items ?? []).map((s) => (
              <tr key={s.code}>
                <td>
                  <strong>{s.name}</strong>
                  {s.base_url ? (
                    <>
                      <br />
                      <a className="link small" href={s.base_url} target="_blank" rel="noopener noreferrer">
                        {s.base_url.replace(/^https?:\/\//, '')} ↗
                      </a>
                    </>
                  ) : null}
                </td>
                <td className="muted">{s.jurisdiction ?? '—'}</td>
                <td>
                  <Badge tone={s.legal_review_status === 'approved' ? 'ok' : 'warn'}>
                    {s.legal_review_status.replaceAll('_', ' ')}
                  </Badge>
                </td>
                <td className="num">{s.tender_count}</td>
                <td className="muted small">
                  {s.last_verified_at ? new Date(s.last_verified_at).toLocaleDateString('en-GB') : '—'}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>

      {(sources?.items.length ?? 0) === 0 ? (
        <div className="empty">
          <div className="empty-mark" aria-hidden="true" />
          <h2>No sources are live yet</h2>
          <p className="muted">
            A portal appears here once its legal review is recorded and the connector is enabled.
          </p>
        </div>
      ) : null}

      <div className="callout">
        Missing a portal? We add sources one at a time, with a robots check and a terms review
        recorded in the database before the first request is made.
      </div>
    </main>
  )
}
