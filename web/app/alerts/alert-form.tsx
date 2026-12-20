'use client'

import { useActionState, useState } from 'react'

import { sendTestDigest, savePreferences, type ActionState } from './actions'
import type { AlertPreferences } from '@/lib/subscriber-api'

const initial: ActionState = {}

type Category = { id: string; name: string; active_tenders: number }

const CITIES = ['Islamabad', 'Rawalpindi'] as const

/**
 * The alert form is a client component because it has to feel immediate: the
 * cadence choice changes the explanation text, and saving must not reload the
 * page to show what was saved.
 *
 * Keywords are a free-text box rather than chips: a user typing "water, sewer"
 * is expressing two things, and making them press Enter between them is a
 * smaller gain than the confusion of a comma that silently does nothing.
 */
export function AlertForm({
  preference,
  categories,
}: {
  preference: AlertPreferences
  categories: Category[]
}) {
  const [state, action, pending] = useActionState(savePreferences, initial)
  const [testState, testAction, testing] = useActionState(sendTestDigest, initial)
  const [cadence, setCadence] = useState(preference.digest_cadence)

  const cadenceHelp: Record<string, string> = {
    instant: 'One email an hour, at most — only when something new matches.',
    daily: 'One email each morning at 09:00 PKT with everything new in the last 24 hours.',
    weekly: 'One email on Monday morning with the week’s new notices.',
  }

  return (
    <div className="alert-grid">
      <form action={action} className="card alert-form">
        <h2 style={{ marginTop: 0 }}>Your alert criteria</h2>
        <p className="muted small" style={{ marginTop: 0 }}>
          A notice must match <strong>every</strong> row you fill in. Leave a row empty to ignore it.
        </p>

        <label className="field" htmlFor="keywords">
          <span className="field-label">Keywords</span>
          <input
            className="input"
            id="keywords"
            name="keywords"
            defaultValue={preference.keywords.join(', ')}
            placeholder="water, drainage, solar"
            style={{ width: '100%' }}
          />
          <span className="field-hint">Separate with commas. Matches titles and descriptions.</span>
        </label>

        <fieldset className="field">
          <legend className="field-label">Head office in</legend>
          <div className="chips">
            {CITIES.map((city) => (
              <label key={city} className={`chip checkbox ${preference.hq_cities.includes(city) ? 'on' : ''}`}>
                <input
                  type="checkbox"
                  name="hq_cities"
                  value={city}
                  defaultChecked={preference.hq_cities.includes(city)}
                />
                {city}
              </label>
            ))}
          </div>
          <span className="field-hint">
            Only organisations headquartered in these cities are collected at all.
          </span>
        </fieldset>

        {categories.length > 0 ? (
          <fieldset className="field">
            <legend className="field-label">Categories</legend>
            <div className="chips">
              {categories.map((c) => (
                <label
                  key={c.id}
                  className={`chip checkbox ${preference.category_ids.includes(c.id) ? 'on' : ''}`}
                  title={`${c.active_tenders} open notices`}
                >
                  <input
                    type="checkbox"
                    name="category_ids"
                    value={c.id}
                    defaultChecked={preference.category_ids.includes(c.id)}
                  />
                  {c.name}
                </label>
              ))}
            </div>
          </fieldset>
        ) : null}

        <fieldset className="field">
          <legend className="field-label">How often</legend>
          <div className="chips">
            {(['instant', 'daily', 'weekly'] as const).map((c) => (
              <label key={c} className={`chip radio ${cadence === c ? 'on' : ''}`}>
                <input
                  type="radio"
                  name="digest_cadence"
                  value={c}
                  checked={cadence === c}
                  onChange={() => setCadence(c)}
                />
                {c[0].toUpperCase() + c.slice(1)}
              </label>
            ))}
          </div>
          <span className="field-hint">{cadenceHelp[cadence]}</span>
        </fieldset>

        <label className="check">
          <input type="checkbox" name="is_enabled" defaultChecked={preference.is_enabled} />
          Send me these alerts
        </label>
        <label className="check">
          <input type="checkbox" name="quiet_hours" defaultChecked={preference.quiet_hours} />
          Never email me between 21:00 and 07:00 (hold it until morning)
        </label>

        <div className="actions">
          <button className="btn primary" type="submit" disabled={pending}>
            {pending ? 'Saving…' : 'Save alerts'}
          </button>
          {state.ok ? <span className="badge ok">{state.ok}</span> : null}
          {state.error ? (
            <span className="badge warn" role="alert">
              {state.error}
            </span>
          ) : null}
        </div>
      </form>

      <div className="card">
        <h2 style={{ marginTop: 0 }}>Check it works</h2>
        <p className="muted small">
          Sends the digest you would get right now, using the last 30 days of notices, with a working
          unsubscribe link.
        </p>
        <form action={testAction}>
          <button className="btn" type="submit" disabled={testing}>
            {testing ? 'Sending…' : 'Send me a test digest'}
          </button>
        </form>
        {testState.ok ? <p className="badge ok">{testState.ok}</p> : null}
        {testState.error ? (
          <p className="badge warn" role="alert">
            {testState.error}
          </p>
        ) : null}

        <hr className="rule" />
        <h3 className="small-heading">What will arrive</h3>
        <ul className="plain small muted">
          <li>New notices that match your criteria, newest first.</li>
          <li>Your saved notices whose deadline is within seven days — even if they do not match a keyword.</li>
          <li>A link to the official portal on every notice. We never claim to be the authority.</li>
          <li>One click to unsubscribe, no password needed.</li>
        </ul>
        {preference.last_digest_at ? (
          <p className="muted small">
            Last digest queued {new Date(preference.last_digest_at).toLocaleDateString('en-GB')}.
          </p>
        ) : null}
      </div>
    </div>
  )
}
