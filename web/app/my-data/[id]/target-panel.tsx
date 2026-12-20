'use client'

import { useActionState, useState } from 'react'

import { Badge } from '@/components/ui'
import { statusTone, type ExtractTarget } from '@/lib/my-data-api'
import { addTarget, approveTarget, inspectUrl, runTarget, testTarget, type ActionState } from '../actions'

const initial: ActionState = {}

/**
 * The configuration workspace for one site: inspect a URL, edit the JSON config,
 * run a dry extraction, approve it, run it for real.
 *
 * Every step is a server action calling the API; the browser holds no state
 * beyond what is being typed. That keeps "the API is the only writer" true.
 */
export function TargetPanel({
  siteId,
  domain,
  targets,
  categoryHint,
}: {
  siteId: string
  domain: string
  targets: ExtractTarget[]
  categoryHint: string
}) {
  const [inspectState, inspectAction, inspecting] = useActionState(inspectUrl, initial)
  const [addState, addAction, adding] = useActionState(addTarget, initial)
  const [testState, testAction, testing] = useActionState(testTarget, initial)
  const [runState, runAction, running] = useActionState(runTarget, initial)
  const [config, setConfig] = useState(
    JSON.stringify(
      {
        item_selector: 'article, li.result, tr',
        fields: [
          { name: 'url', from: 'attr', selector: 'a[href]', attribute: 'href', absolute: true },
          { name: 'title', from: 'text', selector: 'h2, h3, .title' },
        ],
        category_hint: categoryHint || 'other',
      },
      null,
      2,
    ),
  )
  const [url, setUrl] = useState(`https://${domain}/`)

  return (
    <section style={{ marginTop: 26 }}>
      <h2 style={{ fontSize: 18, margin: 0 }}>Configurations</h2>
      <p className="muted small" style={{ maxWidth: 680 }}>
        A configuration says which repeating block on the page is a record and which fields to read
        from it. Inspect a URL to get a proposal, adjust it if the page needs it, then test before
        approving.
      </p>

      {targets.length > 0 ? (
        <div className="stack" style={{ marginBottom: 18 }}>
          {targets.map((t) => (
            <div key={t.id} className="card">
              <div className="target-head">
                <div>
                  <strong>{t.label || 'Listing page'}</strong>
                  <div className="muted small">
                    {t.url} · {t.method} · v{t.config_version} ·{' '}
                    {t.config.item_selector ?? t.config.items_path ?? 'no selector'}
                  </div>
                </div>
                <div className="target-actions">
                  <Badge tone={t.is_active ? 'ok' : 'muted'}>
                    {t.is_active ? 'approved' : 'not approved'}
                  </Badge>
                  <form action={testAction}>
                    <input type="hidden" name="target_id" value={t.id} />
                    <input type="hidden" name="site_id" value={siteId} />
                    <button className="btn btn-ghost" type="submit" disabled={testing}>
                      Test (10)
                    </button>
                  </form>
                  {!t.is_active ? (
                    <form action={approveTarget}>
                      <input type="hidden" name="target_id" value={t.id} />
                      <input type="hidden" name="site_id" value={siteId} />
                      <button className="btn" type="submit">
                        Approve
                      </button>
                    </form>
                  ) : (
                    <form action={runAction}>
                      <input type="hidden" name="target_id" value={t.id} />
                      <input type="hidden" name="site_id" value={siteId} />
                      <button className="btn primary" type="submit" disabled={running}>
                        Run now
                      </button>
                    </form>
                  )}
                </div>
              </div>
              <details className="muted small">
                <summary>Configuration</summary>
                <pre className="code-block">{JSON.stringify(t.config, null, 2)}</pre>
              </details>
              {t.last_error ? <p className="callout warn small">{t.last_error}</p> : null}
            </div>
          ))}
        </div>
      ) : (
        <p className="muted">No configuration yet — inspect a URL below.</p>
      )}

      <div className="my-data-grid">
        <form action={inspectAction} className="card">
          <h3 style={{ marginTop: 0 }}>1 · Inspect a page</h3>
          <p className="muted small">
            We fetch the page once, look for a repeating structure, and propose fields. Nothing is
            saved.
          </p>
          <input type="hidden" name="site_id" value={siteId} />
          <div className="field">
            <label className="field-label" htmlFor="inspect-url">
              Listing URL on {domain}
            </label>
            <input
              id="inspect-url"
              name="url"
              type="url"
              value={url}
              onChange={(e) => setUrl(e.target.value)}
              required
            />
          </div>
          <button className="btn" type="submit" disabled={inspecting}>
            {inspecting ? 'Inspecting…' : 'Inspect'}
          </button>
          {inspectState.ok ? (
            <div className="callout ok small" role="status" style={{ marginTop: 12 }}>
              {inspectState.ok}
              {inspectState.preview ? <pre className="code-block">{inspectState.preview}</pre> : null}
            </div>
          ) : null}
          {inspectState.error ? (
            <div className="callout warn small" role="alert" style={{ marginTop: 12 }}>
              {inspectState.error}
            </div>
          ) : null}
        </form>

        <form action={addAction} className="card">
          <h3 style={{ marginTop: 0 }}>2 · Save the configuration</h3>
          <p className="muted small">
            Paste the proposal (or your own JSON). Saved configurations are inactive until approved.
          </p>
          <input type="hidden" name="site_id" value={siteId} />
          <div className="field">
            <label className="field-label" htmlFor="target-url">
              URL
            </label>
            <input id="target-url" name="url" type="url" defaultValue={`https://${domain}/`} required />
          </div>
          <div className="field">
            <label className="field-label" htmlFor="target-label">
              Label
            </label>
            <input id="target-label" name="label" type="text" placeholder="e.g. Plot listings" />
          </div>
          <div className="field">
            <label className="field-label" htmlFor="target-method">
              Method
            </label>
            <select id="target-method" name="method" defaultValue="html">
              <option value="html">HTML (CSS selectors)</option>
              <option value="json_api">JSON API</option>
              <option value="rss">RSS / Atom</option>
              <option value="xml">XML</option>
              <option value="csv">CSV</option>
              <option value="xlsx">Excel file</option>
              <option value="pdf_text">PDF (text layer)</option>
            </select>
          </div>
          <div className="field">
            <label className="field-label" htmlFor="target-config">
              Configuration (JSON)
            </label>
            <textarea
              id="target-config"
              name="config"
              rows={12}
              value={config}
              onChange={(e) => setConfig(e.target.value)}
              spellCheck={false}
            />
          </div>
          <button className="btn primary" type="submit" disabled={adding}>
            {adding ? 'Saving…' : 'Save configuration'}
          </button>
          {addState.ok ? (
            <div className="callout ok small" role="status" style={{ marginTop: 12 }}>
              {addState.ok}
            </div>
          ) : null}
          {addState.error ? (
            <div className="callout warn small" role="alert" style={{ marginTop: 12 }}>
              {addState.error}
            </div>
          ) : null}
        </form>
      </div>

      {testState.ok || testState.error || runState.ok || runState.error ? (
        <div className="card" style={{ marginTop: 16 }}>
          <h3 style={{ marginTop: 0 }}>Last action</h3>
          {testState.ok ? <p className="small">{testState.ok}</p> : null}
          {testState.preview ? <pre className="code-block">{testState.preview}</pre> : null}
          {testState.error ? <p className="callout warn small">{testState.error}</p> : null}
          {runState.ok ? <p className="small">{runState.ok}</p> : null}
          {runState.error ? <p className="callout warn small">{runState.error}</p> : null}
        </div>
      ) : null}
    </section>
  )
}
