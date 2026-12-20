'use client'

import { useActionState } from 'react'

import { patchSource, requestSync, type ActionState } from '../actions'

const initial: ActionState = {}

/** patchSource form: the two legal flags plus a note explaining the change. */
export function SourceRowForm({
  code,
  isEnabled,
  allowCopy,
  legal,
  pollInterval,
}: {
  code: string
  isEnabled: boolean
  allowCopy: boolean
  legal: string
  pollInterval: number
}) {
  const [state, formAction, pending] = useActionState(patchSource, initial)

  return (
    <form
      action={formAction}
      style={{ display: 'flex', gap: 14, alignItems: 'flex-end', flexWrap: 'wrap', marginTop: 12 }}
    >
      <input type="hidden" name="code" value={code} />

      <label className="small">
        Enabled
        <select className="input" name="is_enabled" defaultValue={String(isEnabled)} style={{ marginLeft: 6 }}>
          <option value="true">yes</option>
          <option value="false">no</option>
        </select>
      </label>

      <label className="small">
        Hosting
        <select
          className="input"
          name="allow_document_copy"
          defaultValue={String(allowCopy)}
          style={{ marginLeft: 6 }}
        >
          <option value="true">host copies</option>
          <option value="false">link only</option>
        </select>
      </label>

      <label className="small">
        Legal
        <select className="input" name="legal_review_status" defaultValue={legal} style={{ marginLeft: 6 }}>
          <option value="pending">pending</option>
          <option value="approved">approved</option>
          <option value="restricted_links_only">restricted (links only)</option>
          <option value="rejected">rejected</option>
        </select>
      </label>

      <label className="small" style={{ flex: '1 1 240px' }}>
        Note (why)
        <input
          className="input"
          name="note"
          placeholder={`e.g. robots.txt allows /tenders (checked ${new Date().toISOString().slice(0, 10)})`}
          style={{ width: '100%', marginTop: 4 }}
        />
      </label>

      <button className="btn" type="submit" disabled={pending}>
        {pending ? 'Saving…' : 'Save'}
      </button>

      {state.error ? <span className="badge badge-danger">{state.error}</span> : null}
      {state.ok ? <span className="badge badge-ok">{state.ok}</span> : null}
      <span className="muted small">poll {pollInterval} min</span>
    </form>
  )
}

/** "Sync now": queues a request the worker honours on its next pass. */
export function SyncButton({ code }: { code: string }) {
  const [state, formAction, pending] = useActionState(requestSync, initial)
  return (
    <form action={formAction} style={{ marginTop: 10, display: 'flex', gap: 10, alignItems: 'center' }}>
      <input type="hidden" name="code" value={code} />
      <input type="hidden" name="reason" value="requested from the admin console" />
      <button className="btn btn-ghost" type="submit" disabled={pending}>
        {pending ? 'Queueing…' : 'Sync now'}
      </button>
      {state.error ? <span className="badge badge-danger">{state.error}</span> : null}
      {state.ok ? <span className="badge badge-ok">{state.ok}</span> : null}
    </form>
  )
}
