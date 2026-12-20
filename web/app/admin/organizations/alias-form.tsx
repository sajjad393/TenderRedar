'use client'

import { useActionState } from 'react'

import { addAlias, type ActionState } from '../actions'

const initial: ActionState = {}

export function AliasForm({ slug }: { slug: string }) {
  const [state, formAction, pending] = useActionState(addAlias, initial)
  const inputId = `alias-${slug}`
  return (
    <form action={formAction} style={{ display: 'flex', gap: 8, alignItems: 'center', flexWrap: 'wrap' }}>
      <input type="hidden" name="slug" value={slug} />
      <label className="small" htmlFor={inputId} style={{ flex: '1 1 260px' }}>
        <span className="muted">Add an alias (another spelling seen on a portal)</span>
        <input
          className="input"
          id={inputId}
          name="alias"
          placeholder="e.g. C.D.A. Islamabad"
          style={{ width: '100%', marginTop: 4 }}
        />
      </label>
      <button className="btn btn-ghost" type="submit" disabled={pending}>
        {pending ? 'Adding…' : 'Add alias'}
      </button>
      {state.error ? <span className="badge badge-danger">{state.error}</span> : null}
      {state.ok ? <span className="badge badge-ok">{state.ok}</span> : null}
    </form>
  )
}
