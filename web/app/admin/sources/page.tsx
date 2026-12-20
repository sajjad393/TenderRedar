import { adminFetch, type SourceRow } from '@/lib/admin-api'
import { SourceRowForm, SyncButton } from './source-form'

export const dynamic = 'force-dynamic'

function when(iso?: string): string {
  if (!iso) return 'never'
  return new Date(iso).toLocaleString('en-GB', { timeZone: 'Asia/Karachi' })
}

export default async function SourcesPage() {
  const data = await adminFetch<{ items: SourceRow[] }>('/admin/sources')
  const sources = data.items

  return (
    <>
      <div className="page-head">
        <div>
          <span className="eyebrow">Sources</span>
          <h1>{sources.length} sources</h1>
          <p className="muted">
            Enabling a source and approving its legal status are separate decisions, and both are
            recorded with your name. Nothing gets crawled until it is enabled <em>and</em> approved
            (or restricted to links).
          </p>
        </div>
      </div>

      <div className="list">
        {sources.map((s) => (
          <article className="card" key={s.id}>
            <div className="section-head">
              <div>
                <h2 style={{ marginBottom: 4 }}>
                  {s.name} <span className="badge">{s.code}</span>
                </h2>
                <span className="muted small">
                  <a className="link" href={s.listing_url} target="_blank" rel="noopener noreferrer">
                    {s.listing_url} ↗
                  </a>{' '}
                  · {s.collection_method} · every {s.poll_interval_minutes} min · {s.tender_count} tenders ·{' '}
                  {s.document_count} documents
                </span>
              </div>
              <div className="tender-badges">
                <span className={`badge ${s.is_enabled ? 'badge-ok' : ''}`}>
                  {s.is_enabled ? 'enabled' : 'disabled'}
                </span>
                <span
                  className={`badge ${
                    s.legal_review_status === 'approved'
                      ? 'badge-ok'
                      : s.legal_review_status === 'rejected'
                        ? 'badge-danger'
                        : 'badge-warn'
                  }`}
                >
                  legal: {s.legal_review_status}
                </span>
                <span className={`badge ${s.allow_document_copy ? 'badge-ok' : ''}`}>
                  {s.allow_document_copy ? 'copies allowed' : 'link only'}
                </span>
                {s.consecutive_failures > 0 ? (
                  <span className="badge badge-danger">{s.consecutive_failures} failures</span>
                ) : null}
                {s.queued_sync_requests > 0 ? <span className="badge badge-warn">sync queued</span> : null}
              </div>
            </div>

            <p className="muted small" style={{ marginTop: 0 }}>
              last sync {when(s.last_sync_at)} · last success {when(s.last_success_at)}
              {s.last_error ? ` · ${s.last_error}` : ''}
            </p>

            <SourceRowForm
              code={s.code}
              isEnabled={s.is_enabled}
              allowCopy={s.allow_document_copy}
              legal={s.legal_review_status}
              pollInterval={s.poll_interval_minutes}
            />
            <SyncButton code={s.code} />
          </article>
        ))}
      </div>
    </>
  )
}
