'use server'

/**
 * Sign-in, sign-up and sign-out for subscribers.
 *
 * These live with the login route (rather than beside the alerts code) because
 * they are the only actions a signed-out visitor can reach. They set the
 * subscriber's own cookies — never the console's.
 */

import { cookies } from 'next/headers'
import { redirect } from 'next/navigation'

import { ACCESS_COOKIE, EMAIL_COOKIE, REFRESH_COOKIE, cookieOptions } from '@/lib/subscriber-api'

const INTERNAL = process.env.API_INTERNAL_URL ?? 'http://localhost:8080/api/v1'
const INTERNAL_TOKEN = process.env.INTERNAL_API_TOKEN ?? ''

export type ActionState = { error?: string; ok?: string; matches?: number }

type AuthResponse = {
  access_token?: string
  refresh_token?: string
  user?: { email?: string; role?: string }
  error?: string
  reason?: string
  message?: string
}

async function exchange(path: string, body: unknown): Promise<{ data: AuthResponse; status: number }> {
  const res = await fetch(`${INTERNAL}${path}`, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      ...(INTERNAL_TOKEN ? { 'X-Internal-Token': INTERNAL_TOKEN } : {}),
    },
    body: JSON.stringify(body),
    cache: 'no-store',
  })
  const data = (await res.json().catch(() => ({}))) as AuthResponse
  return { data, status: res.status }
}

function message(data: AuthResponse, fallback: string): string {
  switch (data.error) {
    case 'email_taken':
      return 'That email already has an account — sign in instead.'
    case 'invalid_credentials':
      return 'That email and password do not match.'
    case 'too_many_attempts':
      return 'Too many attempts. Wait a few minutes and try again.'
    case 'weak_password':
      return data.message ?? 'Choose a longer password (at least 10 characters).'
    case 'email_invalid':
      return 'That does not look like an email address.'
    default:
      return data.reason ?? data.message ?? fallback
  }
}

/** signIn stores the subscriber's own tokens, separate from the console's. */
export async function signIn(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const email = String(formData.get('email') ?? '').trim()
  const password = String(formData.get('password') ?? '')
  const next = String(formData.get('next') ?? '/alerts')
  if (!email || !password) return { error: 'Email and password are required' }

  let result: { data: AuthResponse; status: number }
  try {
    result = await exchange('/auth/login', { email, password })
  } catch {
    return { error: 'The API is unreachable. Is the backend running?' }
  }
  if (result.status !== 200 || !result.data.access_token) {
    return { error: message(result.data, 'Sign-in failed') }
  }

  const jar = await cookies()
  jar.set(ACCESS_COOKIE, result.data.access_token, cookieOptions(60 * 15))
  if (result.data.refresh_token) {
    jar.set(REFRESH_COOKIE, result.data.refresh_token, cookieOptions(60 * 60 * 24 * 30))
  }
  jar.set(EMAIL_COOKIE, result.data.user?.email ?? email, cookieOptions(60 * 60 * 24 * 30))

  // Only same-site paths, so a crafted "next" cannot turn the login page into an
  // open redirect.
  redirect(next.startsWith('/') && !next.startsWith('//') ? next : '/alerts')
}

/** signUp registers and then signs in, because one form is one intent. */
export async function signUp(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const email = String(formData.get('email') ?? '').trim()
  const password = String(formData.get('password') ?? '')
  const fullName = String(formData.get('full_name') ?? '').trim()
  if (!email || !password) return { error: 'Email and password are required' }

  let result: { data: AuthResponse; status: number }
  try {
    result = await exchange('/auth/register', { email, password, full_name: fullName })
  } catch {
    return { error: 'The API is unreachable. Is the backend running?' }
  }
  if (result.status !== 200 && result.status !== 201) {
    return { error: message(result.data, 'Could not create the account') }
  }

  const login = await exchange('/auth/login', { email, password }).catch(() => null)
  if (!login || login.status !== 200 || !login.data.access_token) {
    return { error: 'Account created — please sign in.' }
  }

  const jar = await cookies()
  jar.set(ACCESS_COOKIE, login.data.access_token, cookieOptions(60 * 15))
  if (login.data.refresh_token) {
    jar.set(REFRESH_COOKIE, login.data.refresh_token, cookieOptions(60 * 60 * 24 * 30))
  }
  jar.set(EMAIL_COOKIE, login.data.user?.email ?? email, cookieOptions(60 * 60 * 24 * 30))
  redirect('/alerts?welcome=1')
}

export async function signOut(): Promise<void> {
  const jar = await cookies()
  const token = jar.get(ACCESS_COOKIE)?.value
  if (token) {
    // Best-effort server-side revocation; the cookies go regardless.
    await fetch(`${INTERNAL}/auth/logout-all`, {
      method: 'POST',
      headers: {
        Authorization: `Bearer ${token}`,
        ...(INTERNAL_TOKEN ? { 'X-Internal-Token': INTERNAL_TOKEN } : {}),
      },
      cache: 'no-store',
    }).catch(() => undefined)
  }
  jar.delete(ACCESS_COOKIE)
  jar.delete(REFRESH_COOKIE)
  jar.delete(EMAIL_COOKIE)
  redirect('/')
}


/**
 * Requesting a reset link.
 *
 * The response is the same whether or not the address has an account, because
 * that is what the API does and what the copy promises: "if that address has an
 * account". A form that said "no such user" would be a free membership list.
 */
export async function requestPasswordReset(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const email = String(formData.get('email') ?? '').trim()
  if (!email) return { error: 'Enter the email address on your account' }

  try {
    const res = await exchange('/auth/forgot-password', { email })
    if (res.status >= 500) {
      return { error: 'Something went wrong on our side. Try again in a minute.' }
    }
  } catch {
    return { error: 'The API is unreachable. Is the backend running?' }
  }
  return {
    ok: 'If that address has an account, a reset link is on its way. It expires in 30 minutes.',
  }
}

/** Completing the reset. The token arrives as a hidden field from the link. */
export async function resetPassword(_prev: ActionState, formData: FormData): Promise<ActionState> {
  const token = String(formData.get('token') ?? '').trim()
  const password = String(formData.get('password') ?? '')
  const confirm = String(formData.get('confirm') ?? '')

  if (!token) return { error: 'This link is missing its token. Request a new one.' }
  if (password.length < 10) return { error: 'Choose a password of at least 10 characters.' }
  if (password !== confirm) return { error: 'The two passwords do not match.' }

  let result: { data: AuthResponse; status: number }
  try {
    result = await exchange('/auth/reset-password', { token, password })
  } catch {
    return { error: 'The API is unreachable. Is the backend running?' }
  }
  if (result.status === 400) {
    return { error: 'This reset link is invalid or has expired. Request a new one.' }
  }
  if (result.status !== 200) {
    return { error: message(result.data, 'Could not change the password') }
  }
  redirect('/login?reset=1')
}
