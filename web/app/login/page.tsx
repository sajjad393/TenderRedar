'use client'

import Link from 'next/link'
import { Suspense, useActionState, useState } from 'react'
import { useSearchParams } from 'next/navigation'

import { signIn, signUp, type ActionState } from './actions'

const initial: ActionState = {}

/**
 * One page, two modes. A reader who arrives from "get alerts" needs an account;
 * a reader who already has one needs a form. Toggling is less friction than
 * sending them to a second page, and the URL keeps the intent (?next=) so the
 * tender they were reading survives the detour.
 */
/**
 * Suspense wrapper: useSearchParams() opts the page into dynamic rendering, and
 * Next refuses to prerender without a boundary. The fallback is the same card
 * with no "next" target, which is what a reader gets anyway.
 */
export default function LoginRoute() {
  return (
    <Suspense fallback={<LoginCard next="/alerts" />}>
      <LoginWithNext />
    </Suspense>
  )
}

function LoginWithNext() {
  const params = useSearchParams()
  return <LoginCard next={params.get('next') ?? '/alerts'} />
}

function LoginCard({ next }: { next: string }) {
  const [mode, setMode] = useState<'signin' | 'signup'>('signin')
  const [signInState, signInAction, signingIn] = useActionState(signIn, initial)
  const [signUpState, signUpAction, signingUp] = useActionState(signUp, initial)

  const state = mode === 'signin' ? signInState : signUpState
  const pending = mode === 'signin' ? signingIn : signingUp

  return (
    <main id="main" className="card" style={{ maxWidth: 460, margin: '40px auto' }}>
      <span className="eyebrow">Tender alerts</span>
      <h1 style={{ marginTop: 8, marginBottom: 6 }}>
        {mode === 'signin' ? 'Sign in' : 'Create an account'}
      </h1>
      <p className="muted small" style={{ marginTop: 0 }}>
        {mode === 'signin'
          ? 'Saved notices and email digests, free. We only use your email to send the alerts you ask for.'
          : 'Free account: save notices, set alert criteria, and get one email a day (or a week) when something matches.'}
      </p>

      <form
        action={mode === 'signin' ? signInAction : signUpAction}
        style={{ display: 'grid', gap: 12, marginTop: 18 }}
      >
        <input type="hidden" name="next" value={next} />
        {mode === 'signup' ? (
          <label className="small" htmlFor="full_name">
            Name (optional)
            <input
              className="input"
              id="full_name"
              name="full_name"
              autoComplete="name"
              style={{ width: '100%', marginTop: 4 }}
            />
          </label>
        ) : null}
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
        <label className="small" htmlFor="password">
          Password
          <input
            className="input"
            id="password"
            name="password"
            type="password"
            autoComplete={mode === 'signin' ? 'current-password' : 'new-password'}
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
        {state.ok ? <p className="notice ok">{state.ok}</p> : null}

        <button className="btn" type="submit" disabled={pending}>
          {pending ? 'Working…' : mode === 'signin' ? 'Sign in' : 'Create account'}
        </button>
      </form>

      {mode === 'signin' ? (
        <p className="muted small" style={{ marginTop: 12, marginBottom: 0 }}>
          <Link className="link" href="/forgot-password">
            Forgot your password?
          </Link>
        </p>
      ) : null}

      <p className="muted small" style={{ marginBottom: 0 }}>
        {mode === 'signin' ? (
          <>
            No account yet?{' '}
            <button className="link" type="button" onClick={() => setMode('signup')}>
              Create one
            </button>
          </>
        ) : (
          <>
            Already registered?{' '}
            <button className="link" type="button" onClick={() => setMode('signin')}>
              Sign in
            </button>
          </>
        )}
        {' · '}
        <Link className="link" href="/tenders">
          Browse tenders
        </Link>
      </p>
    </main>
  )
}
