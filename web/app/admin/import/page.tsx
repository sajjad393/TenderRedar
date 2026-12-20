import { adminFetch } from '@/lib/admin-api'
import { ImportForm } from './import-form'

export const dynamic = 'force-dynamic'

type ImportRun = {
  id: string
  filename: string
  rows_total: number
  rows_created: number
  rows_updated: number
  rows_rejected: number
  created_at: string
}

export default async function ImportPage() {
  // The audit trail doubles as the import history: every run writes an entry.
  const audit = await adminFetch<{ items: Array<Record<string, unknown>> }>('/admin/audit?limit=50')
  const runs = audit.items
    .filter((e) => e.action === 'import.run')
    .slice(0, 10)
    .map((e) => ({
      at: String(e.at),
      changes: (e.changes ?? {}) as Record<string, unknown>,
      actor: String(e.actor ?? ''),
    }))

  return (
    <>
      <div className="page-head">
        <div>
          <span className="eyebrow">Import</span>
          <h1>CSV / JSON import</h1>
          <p className="muted">
            Rows go through the same normaliser as scraped notices, so an imported tender is
            indistinguishable from a crawled one. Every row is validated; rejected rows are listed
            with their reasons rather than silently dropped.
          </p>
        </div>
      </div>

      <section className="card">
        <h2>Upload</h2>
        <p className="muted small">
          Columns: <code className="code">title, organization</code> (or{' '}
          <code className="code">organization_slug</code>), <code className="code">source_url</code>,{' '}
          <code className="code">closing_date</code>, <code className="code">publication_date</code>,{' '}
          <code className="code">reference</code>, <code className="code">notice_type</code>,{' '}
          <code className="code">description</code>. Unknown columns are rejected — a misspelled{' '}
          <code className="code">closing_date</code> header must not produce a batch of undated
          tenders.
        </p>
        <ImportForm />
      </section>

      <section className="card">
        <h2>Recent runs</h2>
        {runs.length === 0 ? (
          <p className="muted small">No imports yet.</p>
        ) : (
          <table className="table">
            <thead>
              <tr>
                <th>When</th>
                <th>File</th>
                <th style={{ textAlign: 'right' }}>Rows</th>
                <th style={{ textAlign: 'right' }}>Created</th>
                <th style={{ textAlign: 'right' }}>Updated</th>
                <th style={{ textAlign: 'right' }}>Rejected</th>
                <th>By</th>
              </tr>
            </thead>
            <tbody>
              {runs.map((r, i) => (
                <tr key={i}>
                  <td className="small">{new Date(r.at).toLocaleString('en-GB', { timeZone: 'Asia/Karachi' })}</td>
                  <td className="small">{String(r.changes.filename ?? '—')}</td>
                  <td style={{ textAlign: 'right' }}>{String(r.changes.total ?? '—')}</td>
                  <td style={{ textAlign: 'right' }}>{String(r.changes.created ?? '—')}</td>
                  <td style={{ textAlign: 'right' }}>{String(r.changes.updated ?? '—')}</td>
                  <td style={{ textAlign: 'right' }}>{String(r.changes.rejected ?? '—')}</td>
                  <td className="small">{r.actor}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </section>
    </>
  )
}
