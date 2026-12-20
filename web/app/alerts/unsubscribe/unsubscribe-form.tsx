'use client'

import Link from 'next/link'
import { useActionState } from 'react'

import { unsubscribeToken, type ActionState } from '../actions'

const initial: ActionState = {}

export function UnsubscribeForm({ token }: { token: string }) {
  const [state, action, pending] = useActionState(unsubscribeToken, initial)

  if (state.ok) {
    return (
      <div>
        <p className="badge ok">{state.ok}</p>
        <p className="muted small">
          No further digests will be sent to this address. If this was a mistake, sign in and switch
          alerts back on.
        </p>
        <p>
          <Link className="btn" href="/tenders">
            Browse tenders
          </Link>
        </p>
      </div>
    )
  }

  return (
    <form action={action}>
      <input type="hidden" name="token" value={token} />
      <p className="muted small">
        You are about to stop all tender digests for this address. Your saved notices and account
        are not deleted.
      </p>
      <button className="btn primary" type="submit" disabled={pending}>
        {pending ? 'Unsubscribing…' : 'Unsubscribe me'}
      </button>
      {state.error ? (
        <p className="badge warn" role="alert">
          {state.error}
        </p>
      ) : null}
    </form>
  )
}
