'use client'

import { useActionState } from 'react'

import { resolveReview, type ActionState } from '../actions'

const initial: ActionState = {}

/**
 * The resolve form. It asks for the outcome the review type actually needs —
 * a closing date for missing_closing_date, nothing extra for a plain dismissal
 * — instead of presenting one generic dialog and hoping.
 */
export function ResolveForm({
  id,
  reviewType,
  actionHint,
  documentURL,
}: {
  id: string
  reviewType: string
  actionHint?: string
  documentURL?: string
}) {
  const [state, formAction, pending] = useActionState(resolveReview, initial)
  const needsDate = reviewType === 'missing_closing_date' || reviewType === 'conflicting_amendment'

  return (
    <form action={formAction} style={{ display: 'grid', gap: 10, marginTop: 14 }}>
      <input type="hidden" name="id" value={id} />

      {documentURL ? (
        <p className="small" style={{ margin: 0 }}>
          <a className="link" href={documentURL} target="_blank" rel="noopener noreferrer">
            Open the source notice ↗
          </a>{' '}
          <span className="muted">— read the deadline from the document itself.</span>
        </p>
      ) : null}

      {actionHint ? <p className="muted small" style={{ margin: 0 }}>{actionHint}</p> : null}

      {needsDate ? (
        <label className="small" htmlFor={`closing-${id}`}>
          Closing date (leave empty to dismiss without one)
          <input
            className="input"
            id={`closing-${id}`}
            name="closing_date"
            type="datetime-local"
            style={{ width: '100%', maxWidth: 280, marginTop: 4 }}
          />
        </label>
      ) : null}

      <label className="small" htmlFor={`note-${id}`}>
        Note (required — recorded in the audit log)
        <input
          className="input"
          id={`note-${id}`}
          name="note"
          required
          placeholder="e.g. read from page 1 of the notice PDF"
          style={{ width: '100%', marginTop: 4 }}
        />
      </label>

      <div className="cta-row" style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
        <button className="btn" type="submit" name="action" value="approve" disabled={pending}>
          {needsDate ? 'Approve with this date' : 'Approve'}
        </button>
        <button className="btn btn-ghost" type="submit" name="action" value="reject" disabled={pending}>
          Reject
        </button>
        <button className="btn btn-ghost" type="submit" name="action" value="ignore" disabled={pending}>
          Ignore
        </button>
        {pending ? <span className="muted small">Saving…</span> : null}
        {state.error ? <span className="badge badge-danger">{state.error}</span> : null}
        {state.ok ? <span className="badge badge-ok">{state.ok}</span> : null}
      </div>
    </form>
  )
}
