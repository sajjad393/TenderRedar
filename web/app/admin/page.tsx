import Link from 'next/link'

import { adminFetch, type Dashboard } from '@/lib/admin-api'

export const dynamic = 'force-dynamic'

function bytes(n: number): string {
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${Math.round(n / 1024)} KB`
  if (n < 1024 * 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(1)} MB`
  return `${(n / (1024 * 1024 * 1024)).toFixed(2)} GB`
}

function ago(iso?: string): string {
  if (!iso) return 'never'
  const ms = Date.now() - new Date(iso).getTime()
  const mins = Math.round(ms / 60000)
  if (mins < 1) return 'just now'
  if (mins < 60) return `${mins} min ago`
  const hours = Math.round(mins / 60)
  if (hours < 48) return `${hours} h ago`
  return `${Math.round(hours / 24)} d ago`
}

function Kpi({ label, value, hint, tone }: { label: string; value: string | number; hint?: string; tone?: string }) {
  return (
    <div className={`kpi${tone ? ` ${tone}` : ''}`}>
      <span className="kpi-label">{label}</span>
      <span className="kpi-value">{value}</span>
      {hint ? <span className="kpi-hint">{hint}</span> : null}
    </div>
  )
}

export default async function AdminDashboard() {
  const d = await adminFetch<Dashboard>('/admin/dashboard')

  const statuses = Object.entries(d.tenders.by_status).sort((a, b) => b[1] - a[1])
  const reviewTypes = Object.entries(d.reviews.by_type).sort((a, b) => b[1] - a[1])

  return (
    <>
      <div className="page-head">
        <div>
          <span className="eyebrow">Dashboard</span>
          <h1>Is anything broken?</h1>
          <p className="muted">
            Live figures from the same API the public site reads. No number here is computed
            separately from what a user would see.
          </p>
        </div>
      </div>

      <div className="kpi-row">
        <Kpi label="Published tenders" value={d.tenders.published} hint={`${d.tenders.total} in total`} />
        <Kpi
          label="Open reviews"
          value={d.reviews.open}
          hint={d.reviews.oldest_open_at ? `oldest ${ago(d.reviews.oldest_open_at)}` : 'queue empty'}
          tone={d.reviews.open > 0 ? 'warn' : undefined}
        />
        <Kpi
          label="Missing deadlines"
          value={d.tenders.without_closing_date}
          hint="published with no closing date"
          tone={d.tenders.without_closing_date > 0 ? 'warn' : undefined}
        />
        <Kpi
          label="Sources failing"
          value={d.sources.failing}
          hint={`${d.sources.enabled} of ${d.sources.total} enabled`}
          tone={d.sources.failing > 0 ? 'danger' : undefined}
        />
        <Kpi label="New (24h)" value={d.tenders.new_last_24h} hint="first seen" />
        <Kpi
          label="Storage"
          value={d.storage ? bytes(d.storage.bytes) : '—'}
          hint={d.storage ? `${d.storage.files} files` : 'store not configured'}
        />
      </div>

      <div className="grid" style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(300px, 1fr))', gap: 18 }}>
        <section className="card">
          <div className="section-head">
            <h2>Review queue</h2>
            <Link className="link small" href="/admin/reviews">
              Open the queue →
            </Link>
          </div>
          {reviewTypes.length === 0 ? (
            <p className="muted">Nothing waiting. </p>
          ) : (
            <table className="table">
              <thead>
                <tr>
                  <th>Type</th>
                  <th style={{ textAlign: 'right' }}>Open</th>
                </tr>
              </thead>
              <tbody>
                {reviewTypes.map(([type, count]) => (
                  <tr key={type}>
                    <td>{type.replaceAll('_', ' ')}</td>
                    <td style={{ textAlign: 'right' }}>{count}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </section>

        <section className="card">
          <div className="section-head">
            <h2>Tenders by status</h2>
            <Link className="link small" href="/tenders">
              Public list →
            </Link>
          </div>
          <table className="table">
            <thead>
              <tr>
                <th>Status</th>
                <th style={{ textAlign: 'right' }}>Count</th>
              </tr>
            </thead>
            <tbody>
              {statuses.map(([status, count]) => (
                <tr key={status}>
                  <td>{status.replaceAll('_', ' ')}</td>
                  <td style={{ textAlign: 'right' }}>{count}</td>
                </tr>
              ))}
            </tbody>
          </table>
          {d.tenders.merged > 0 ? (
            <p className="muted small">{d.tenders.merged} merged into another record and hidden.</p>
          ) : null}
        </section>

        <section className="card">
          <div className="section-head">
            <h2>Documents</h2>
            <span className="muted small">{d.documents.total} tracked</span>
          </div>
          <table className="table">
            <tbody>
              <tr>
                <td>Stored copies</td>
                <td style={{ textAlign: 'right' }}>{d.documents.stored_copies}</td>
              </tr>
              <tr>
                <td>Text extracted</td>
                <td style={{ textAlign: 'right' }}>{d.documents.text_extracted}</td>
              </tr>
              <tr>
                <td>OCR unavailable</td>
                <td style={{ textAlign: 'right' }}>{d.documents.ocr_unavailable}</td>
              </tr>
              <tr>
                <td>Awaiting scan</td>
                <td style={{ textAlign: 'right' }}>{d.documents.pending_scan}</td>
              </tr>
              <tr>
                <td>Infected (quarantined)</td>
                <td style={{ textAlign: 'right' }}>{d.documents.infected}</td>
              </tr>
            </tbody>
          </table>
          {d.documents.ocr_unavailable > 0 ? (
            <p className="muted small">
              Notices whose text could not be read. Their deadlines stay empty until an operator
              reads the scan — that is why the review queue has items in it.
            </p>
          ) : null}
        </section>

        <section className="card">
          <div className="section-head">
            <h2>Ingestion</h2>
            <Link className="link small" href="/admin/sources">
              Sources →
            </Link>
          </div>
          <table className="table">
            <tbody>
              <tr>
                <td>Last successful sync</td>
                <td style={{ textAlign: 'right' }}>{ago(d.sync.last_success_at)}</td>
              </tr>
              <tr>
                <td>Last failure</td>
                <td style={{ textAlign: 'right' }}>{ago(d.sync.last_failure_at)}</td>
              </tr>
              <tr>
                <td>Sources idle &gt; 24 h</td>
                <td style={{ textAlign: 'right' }}>{d.sync.sources_not_synced_24h}</td>
              </tr>
              <tr>
                <td>Queued manual syncs</td>
                <td style={{ textAlign: 'right' }}>{d.sync.queued_sync_requests}</td>
              </tr>
              <tr>
                <td>Legal reviews pending</td>
                <td style={{ textAlign: 'right' }}>{d.sources.pending_legal_review}</td>
              </tr>
              <tr>
                <td>Imports (7 d)</td>
                <td style={{ textAlign: 'right' }}>{d.imports_last_7d}</td>
              </tr>
            </tbody>
          </table>
        </section>
      </div>
    </>
  )
}
