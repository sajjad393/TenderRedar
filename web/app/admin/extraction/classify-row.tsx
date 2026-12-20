'use client'

import { useActionState } from 'react'

import { classifyRecord, type ClassifyState } from './actions'

const initial: ClassifyState = {}
const CATEGORIES = ['tender', 'real_estate', 'product', 'job', 'news', 'education', 'government', 'other']

/**
 * A per-row classification form. "tender" is spelled out in the button label
 * because choosing it does more than tag a record: it sends the record through
 * the tender pipeline, and an operator should know that before clicking.
 */
export function ClassifyRow({ recordId }: { recordId: string }) {
  const [state, action, pending] = useActionState(classifyRecord, initial)

  return (
    <form action={action} className="filter-bar" style={{ margin: 0 }}>
      <input type="hidden" name="record_id" value={recordId} />
      <select name="category" defaultValue="other" aria-label="Category">
        {CATEGORIES.map((c) => (
          <option key={c} value={c}>
            {c === 'tender' ? 'tender → promote' : c.replace('_', ' ')}
          </option>
        ))}
      </select>
      <button className="btn btn-ghost small" type="submit" disabled={pending}>
        {pending ? 'Saving…' : 'Assign'}
      </button>
      {state.ok ? <span className="badge ok">{state.ok}</span> : null}
      {state.error ? <span className="badge warn">{state.error}</span> : null}
    </form>
  )
}
