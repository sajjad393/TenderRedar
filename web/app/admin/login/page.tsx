'use client'

import { useActionState } from 'react'

import { login, type ActionState } from '../actions'

const initial: ActionState = {}

export default function LoginPage() {
  const [state, formAction, pending] = useActionState(login, initial)

  return (
    <div className="card" style={{ maxWidth: 420, margin: '40px auto' }}>
      <span className="eyebrow">Operator console</span>
      <h1 style={{ marginTop: 8, marginBottom: 6 }}>Sign in</h1>
      <p className="muted small" style={{ marginTop: 0 }}>
        Admin and reviewer accounts only. Every change you make is recorded in the audit log
        with your email.
      </p>

      <form action={formAction} style={{ display: 'grid', gap: 12, marginTop: 18 }}>
        <label className="small" htmlFor="email">
          Email
          <input
            className="input"
            id="email"
            name="email"
            type="email"
            autoComplete="username"
            required
            style={{ width: '100%', marginTop: 4 }}
          />
        </label>
        <label className="small" htmlFor="password">
          Password
          <input
            className="input"
            id="password"
            name="password"
            type="password"
            autoComplete="current-password"
            required
            style={{ width: '100%', marginTop: 4 }}
          />
        </label>

        {state.error ? (
          <p className="badge badge-danger" role="alert">
            {state.error}
          </p>
        ) : null}

        <button className="btn" type="submit" disabled={pending}>
          {pending ? 'Signing in…' : 'Sign in'}
        </button>
      </form>

      <p className="muted small" style={{ marginBottom: 0 }}>
        No operator account? Set one from the backend:{' '}
        <code className="code">go run ./cmd/setpassword -email you@example.pk -role admin</code>
      </p>
    </div>
  )
}
