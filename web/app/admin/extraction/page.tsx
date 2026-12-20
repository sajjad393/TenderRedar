import Link from 'next/link'

import { adminFetch } from '@/lib/admin-api'
import { ClassifyRow } from './classify-row'

export const metadata = {
  title: 'Scrapers · console',
  robots: { index: false, follow: false },
}

export const dynamic = 'force-dynamic'

type Overview = {
  sites: number
  active_sites: number
  paused_sites: number
  failed_sites: number
  targets: number
  active_targets: number
  jobs_total: number
  jobs_succeeded: number
  jobs_failed: number
  jobs_active: number
  records: number
  tender_records: number
  pending_classification: number
  promoted_tenders: number
  records_by_category: Record<string, number>
  exports: number
  last_job_at?: string | null
}

type PendingRecord = {
  id: string
  site_name: string
  domain: string
  title: string
  category: string
  source_url: string
  fields: Record<string, unknown>
  created_at: string
}

function ago(iso?: string | null): string {
  if (!iso) return 'never'
  const mins = Math.round((Date.now() - new Date(iso).getTime()) / 60000)
  if (mins < 1) return 'just now'
  if (mins < 60) return `${mins} min ago`
  const hours = Math.round(mins / 60)
  if (hours < 48) return `${hours} h ago`
  return `${Math.round(hours / 24)} d ago`
}

/** The scraper section of the operator console. Every figure is a table count. */
export default async function AdminExtractionPage() {
  const [overview, pending] = await Promise.all([
    adminFetch<Overview>('/admin/extraction/overview'),
    adminFetch<{ records: PendingRecord[]; count: number }>(
      '/admin/extraction/classifications?limit=50',
    ),
  ])

  const categories = Object.entries(overview.records_by_category ?? {}).sort((a, b) => b[1] - a[1])
  const promotionRate =
    overview.tender_records > 0
      ? `${Math.round((overview.promoted_tenders / overview.tender_records) * 100)}%`
      : '—'

  return (
    <>
      <div className="page-head">
        <div>
          <span className="eyebrow">Website extraction</span>
          <h1 style={{ fontSize: 'clamp(24px, 3vw, 32px)' }}>Scrapers &amp; extracted data</h1>
          <p className="muted" style={{ marginBottom: 0 }}>
            Subscriber-registered sources. Tender-shaped records wait here until someone promotes them
            into the directory.
          </p>
        </div>
      </div>

      <div className="kpi-row">
        <div className="kpi">
          <span className="kpi-label">Sites</span>
          <span className="kpi-value">{overview.sites}</span>
          <span className="kpi-hint">
            {overview.active_sites} active · {overview.paused_sites} paused · {overview.failed_sites} failing
          </span>
        </div>
        <div className="kpi">
          <span className="kpi-label">Configurations</span>
          <span className="kpi-value">{overview.active_targets}</span>
          <span className="kpi-hint">of {overview.targets} saved, approved and scheduled</span>
        </div>
        <div className="kpi">
          <span className="kpi-label">Runs</span>
          <span className="kpi-value">{overview.jobs_total}</span>
          <span className="kpi-hint">
            {overview.jobs_succeeded} ok · {overview.jobs_failed} failed · {overview.jobs_active} in flight
          </span>
        </div>
        <div className="kpi">
          <span className="kpi-label">Records</span>
          <span className="kpi-value">{overview.records}</span>
          <span className="kpi-hint">last run {ago(overview.last_job_at)}</span>
        </div>
        <div className="kpi">
          <span className="kpi-label">Tender-shaped</span>
          <span className="kpi-value">{overview.tender_records}</span>
          <span className="kpi-hint">{promotionRate} promoted · {overview.pending_classification} awaiting a decision</span>
        </div>
        <div className="kpi">
          <span className="kpi-label">Exports</span>
          <span className="kpi-value">{overview.exports}</span>
          <span className="kpi-hint">PDF, CSV and XLSX files generated</span>
        </div>
      </div>

      <section className="section">
        <h2 style={{ fontSize: 18 }}>Records by category</h2>
        {categories.length === 0 ? (
          <p className="muted">No records collected yet.</p>
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th scope="col">Category</th>
                  <th scope="col" className="num">
                    Records
                  </th>
                </tr>
              </thead>
              <tbody>
                {categories.map(([cat, n]) => (
                  <tr key={cat}>
                    <td>{cat.replace('_', ' ')}</td>
                    <td className="num">{n}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      <section className="section">
        <h2 style={{ fontSize: 18 }}>Classification queue</h2>
        <p className="muted small">
          The classifier could not route these with confidence. Assigning a category is audited; the
          record is never discarded.
        </p>
        {pending.records.length === 0 ? (
          <p className="muted">Nothing waiting.</p>
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th scope="col">Site</th>
                  <th scope="col">Title</th>
                  <th scope="col">Guessed</th>
                  <th scope="col">Source</th>
                  <th scope="col">Assign</th>
                </tr>
              </thead>
              <tbody>
                {pending.records.map((rec) => (
                  <tr key={rec.id}>
                    <td className="muted small">{rec.domain}</td>
                    <td>{rec.title || '(untitled)'}</td>
                    <td>
                      <span className="badge muted">{rec.category}</span>
                    </td>
                    <td className="cell-clip">
                      <a className="link small" href={rec.source_url} target="_blank" rel="noopener noreferrer nofollow">
                        Open
                      </a>
                    </td>
                    <td>
                      <ClassifyRow recordId={rec.id} />
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>
    </>
  )
}
