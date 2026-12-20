'use client'

import { useActionState } from 'react'

import { registerSite, type ActionState } from '../actions'

const initial: ActionState = {}

const CATEGORIES: Array<[string, string]> = [
  ['', 'Let TenderRadar decide per record'],
  ['tender', 'Tenders & procurement'],
  ['real_estate', 'Real estate / property'],
  ['product', 'Products & prices'],
  ['job', 'Jobs'],
  ['news', 'News'],
  ['education', 'Education'],
  ['government', 'Government notices'],
  ['business_listing', 'Business directory'],
  ['other', 'Something else'],
]

export function NewSiteForm() {
  const [state, action, pending] = useActionState(registerSite, initial)

  return (
    <form action={action} className="card" style={{ maxWidth: 640 }}>
      <div className="field">
        <label className="field-label" htmlFor="base_url">
          Website address
        </label>
        <input
          id="base_url"
          name="base_url"
          type="url"
          required
          placeholder="https://example.pk/properties"
          autoComplete="off"
        />
        <p className="muted small" style={{ marginBottom: 0 }}>
          https:// only. Private networks and localhost are refused: the collector runs on our
          servers and must not be pointed at yours.
        </p>
      </div>

      <div className="field">
        <label className="field-label" htmlFor="name">
          Name
        </label>
        <input id="name" name="name" type="text" placeholder="Optional — defaults to the domain" />
      </div>

      <div className="field">
        <label className="field-label" htmlFor="category_hint">
          What is on this site?
        </label>
        <select id="category_hint" name="category_hint" defaultValue="">
          {CATEGORIES.map(([value, label]) => (
            <option key={value || 'auto'} value={value}>
              {label}
            </option>
          ))}
        </select>
        <p className="muted small" style={{ marginBottom: 0 }}>
          A hint, not a rule. Each record is classified on its own content, and anything ambiguous
          goes to a review queue instead of being thrown away.
        </p>
      </div>

      <div className="field">
        <label className="field-label" htmlFor="poll_interval_minutes">
          Check for changes
        </label>
        <select id="poll_interval_minutes" name="poll_interval_minutes" defaultValue="360">
          <option value="60">Every hour</option>
          <option value="180">Every 3 hours</option>
          <option value="360">Every 6 hours</option>
          <option value="720">Every 12 hours</option>
          <option value="1440">Once a day</option>
        </select>
      </div>

      <div className="field">
        <label className="field-label" htmlFor="notes">
          Notes for yourself
        </label>
        <textarea id="notes" name="notes" rows={3} placeholder="Which pages matter, who asked for this" />
      </div>

      <label className="check-row">
        <input type="checkbox" name="respect_robots" defaultChecked />
        <span>
          Respect <code className="code">robots.txt</code> and rate limits
          <span className="muted small">
            {' '}
            — recommended, and refused for anything else on some sites
          </span>
        </span>
      </label>

      {state.error ? (
        <div className="callout warn" role="alert">
          {state.error}
        </div>
      ) : null}

      <div className="cta-row">
        <button className="btn primary" type="submit" disabled={pending}>
          {pending ? 'Saving…' : 'Continue to configuration'}
        </button>
      </div>
    </form>
  )
}
