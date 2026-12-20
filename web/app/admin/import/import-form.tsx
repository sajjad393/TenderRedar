'use client'

import { useActionState } from 'react'

import { importTenders, type ImportState } from '../actions'

const initial: ImportState = {}

export function ImportForm() {
  const [state, formAction, pending] = useActionState(importTenders, initial)
  const report = state.report

  return (
    <>
      <form action={formAction} style={{ display: 'flex', gap: 12, alignItems: 'center', flexWrap: 'wrap' }}>
        <input className="input" type="file" name="file" accept=".csv,.json,text/csv,application/json" required />
        <button className="btn" type="submit" disabled={pending}>
          {pending ? 'Validating…' : 'Upload and validate'}
        </button>
        {state.error ? <span className="badge badge-danger">{state.error}</span> : null}
      </form>

      {report ? (
        <div style={{ marginTop: 16 }}>
          <p>
            <span className="badge badge-ok">{report.rows_created} created</span>{' '}
            <span className="badge">{report.rows_updated} updated</span>{' '}
            <span className="badge">{report.rows_unchanged} unchanged</span>{' '}
            {report.rows_rejected > 0 ? (
              <span className="badge badge-danger">{report.rows_rejected} rejected</span>
            ) : null}
          </p>
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th>Row</th>
                  <th>Title</th>
                  <th>Result</th>
                  <th>Notes</th>
                </tr>
              </thead>
              <tbody>
                {report.rows.map((r) => (
                  <tr key={r.row}>
                    <td>{r.row}</td>
                    <td className="small">{r.title || '—'}</td>
                    <td>
                      {r.errors?.length ? (
                        <span className="badge badge-danger">rejected</span>
                      ) : (
                        <span className="badge badge-ok">
                          {r.action} {r.public_code ? `· ${r.public_code}` : ''}
                        </span>
                      )}
                    </td>
                    <td className="small muted">
                      {r.errors?.join('; ')}
                      {r.errors?.length && r.warnings?.length ? ' — ' : ''}
                      {r.warnings?.join('; ')}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
      ) : null}
    </>
  )
}
