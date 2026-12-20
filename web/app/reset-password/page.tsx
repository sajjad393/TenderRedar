'use client'

import Link from 'next/link'
import { Suspense, useActionState } from 'react'
import { useSearchParams } from 'next/navigation'

import { resetPassword, type ActionState } from '../login/actions'

const initial: ActionState = {}

/**
 * The page the emailed link lands on.
 *
 * The token is read from the query string and carried in a hidden field, never
 * shown to the reader: it is a one-time credential, and printing it on the page
 * puts it in screenshots and support threads.
 */
export default function ResetPasswordRoute() {
  return (
    <Suspense fallback={<ResetCard token="" />}>
      <ResetWithToken />
    </Suspense>
  )
}

function ResetWithToken() {
  const params = useSearchParams()
  return <ResetCard token={params.get('token') ?? ''} />
}

function ResetCard({ token }: { token: string }) {
  const [state, action, pending] = useActionState(resetPassword, initial)

  if (!token) {
    return (
      <div className="card" style={{ maxWidth: 460, margin: '40px auto' }}>
        <h1 style={{ marginTop: 0 }}>This link is incomplete</h1>
        <p className="muted small">
          The reset link is missing its token — mail apps sometimes cut long addresses in half.
          Request a fresh one and open it directly from the email.
        </p>
        <Link className="btn" href="/forgot-password">
          Request a new link
        </Link>
      </div>
    )
  }

  return (
    <div className="card" style={{ maxWidth: 460, margin: '40px auto' }}>
      <span className="eyebrow">Tender alerts</span>
      <h1 style={{ marginTop: 8, marginBottom: 6 }}>Choose a new password</h1>
      <p className="muted small" style={{ marginTop: 0 }}>
        At least 10 characters. Anyone signed in to your account elsewhere is signed out when you
        save.
      </p>

      <form action={action} style={{ display: 'grid', gap: 12, marginTop: 18 }}>
        <input type="hidden" name="token" value={token} />
        <label className="small" htmlFor="password">
          New password
          <input
            className="input"
            id="password"
            name="password"
            type="password"
            autoComplete="new-password"
            minLength={10}
            required
            style={{ width: '100%', marginTop: 4 }}
          />
        </label>
        <label className="small" htmlFor="confirm">
          Repeat it
          <input
            className="input"
            id="confirm"
            name="confirm"
            type="password"
            autoComplete="new-password"
            minLength={10}
            required
            style={{ width: '100%', marginTop: 4 }}
          />
        </label>
        {state.error ? (
          <p className="notice error" role="alert">
            {state.error}
          </p>
        ) : null}
        <button className="btn" type="submit" disabled={pending}>
          {pending ? 'Saving…' : 'Save the new password'}
        </button>
      </form>

      <p className="muted small" style={{ marginTop: 18, marginBottom: 0 }}>
        Link already used or expired? <Link href="/forgot-password">Request another</Link>
      </p>
    </div>
  )
}
