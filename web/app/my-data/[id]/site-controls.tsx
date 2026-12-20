'use client'

import { deleteSite, exportData, setSiteState } from '../actions'

/** Pause/resume and delete for the site header. */
export function SiteControls({ siteId, status }: { siteId: string; status: string }) {
  const paused = status === 'paused'
  return (
    <div className="target-actions">
      <form action={setSiteState}>
        <input type="hidden" name="site_id" value={siteId} />
        <input type="hidden" name="action" value={paused ? 'resume' : 'pause'} />
        <button className="btn btn-ghost small" type="submit">
          {paused ? 'Resume schedule' : 'Pause schedule'}
        </button>
      </form>
      <form action={deleteSite}>
        <input type="hidden" name="site_id" value={siteId} />
        <button className="btn btn-ghost small" type="submit">
          Delete site
        </button>
      </form>
    </div>
  )
}

/**
 * The export bar sends the filters currently on screen to the backend, which
 * builds the file server-side in the requested format.
 */
export function ExportBar({
  siteId,
  q,
  category,
  next,
}: {
  siteId: string
  q?: string
  category?: string
  next: string
}) {
  return (
    <div className="target-actions">
      {(['pdf', 'csv', 'xlsx'] as const).map((format) => (
        <form key={format} action={exportData}>
          <input type="hidden" name="site_id" value={siteId} />
          <input type="hidden" name="format" value={format} />
          <input type="hidden" name="q" value={q ?? ''} />
          <input type="hidden" name="category" value={category ?? ''} />
          <input type="hidden" name="next" value={next} />
          <button className="btn btn-ghost small" type="submit">
            Export {format.toUpperCase()}
          </button>
        </form>
      ))}
    </div>
  )
}
