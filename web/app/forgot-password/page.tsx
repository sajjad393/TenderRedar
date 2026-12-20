'use client'

import Link from 'next/link'
import { useActionState } from 'react'

import { requestPasswordReset, type ActionState } from '../login/actions'

const initial: ActionState = {}

/**
 * "Forgot your password?" — one field, one neutral answer.
 *
 * The success copy is written so that it is true either way: we do not say "we
 * sent you an email", because for an address with no account we sent nothing,
 * and saying otherwise would be a lie told to a stranger.
 */
export default function ForgotPasswordPage() {
  const [state, action, pending] = useActionState(requestPasswordReset, initial)

  return (
    <div className="card" style={{ maxWidth: 460, margin: '40px auto' }}>
      <span className="eyebrow">Tender alerts</span>
      <h1 style={{ marginTop: 8, marginBottom: 6 }}>Reset your password</h1>
      <p className="muted small" style={{ marginTop: 0 }}>
        Enter the address you signed up with and we will email a link that lets you choose a new
        password. The link works once and expires in 30 minutes.
      </p>

      {state.ok ? (
        <p className="notice ok" role="status" style={{ marginTop: 18 }}>
          {state.ok}
        </p>
      ) : (
        <form action={action} style={{ display: 'grid', gap: 12, marginTop: 18 }}>
          <label className="small" htmlFor="email">
            Email
            <input
              className="input"
              id="email"
              name="email"
              type="email"
              autoComplete="email"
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
            {pending ? 'Sending…' : 'Email me a reset link'}
          </button>
        </form>
      )}

      <p className="muted small" style={{ marginTop: 18, marginBottom: 0 }}>
        Remembered it? <Link href="/login">Sign in</Link>
      </p>
    </div>
  )
}
