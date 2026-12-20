import Link from 'next/link'
import { notFound } from 'next/navigation'
import type { Metadata } from 'next'

import { Badge, Nav } from '@/components/ui'
import { getSession } from '@/lib/subscriber-api'
import {
  CATEGORY_LABELS,
  getSite,
  pickTableFields,
  listExports,
  listJobs,
  listRecords,
  listTargets,
  statusTone,
} from '@/lib/my-data-api'
import { TargetPanel } from './target-panel'
import { SiteControls, ExportBar } from './site-controls'

export const metadata: Metadata = {
  title: 'Site workspace · TenderRadar',
  robots: { index: false, follow: false },
}

export const dynamic = 'force-dynamic'

function when(iso?: string | null): string {
  if (!iso) return 'never'
  return new Date(iso).toLocaleString('en-GB', { dateStyle: 'medium', timeStyle: 'short' })
}

export default async function SitePage({
  params,
  searchParams,
}: {
  params: Promise<{ id: string }>
  searchParams: Promise<{
    q?: string
    category?: string
    page?: string
    sort?: string
    export?: string
    matched?: string
    max?: string
  }>
}) {
  const { id } = await params
  const sp = await searchParams
  const session = await getSession()
  if (!session) {
    return (
      <main id="main" className="shell">
        <Nav />
        <div className="card" style={{ maxWidth: 520, margin: '40px auto' }}>
          <h1>Sign in to open this site</h1>
          <Link className="btn primary" href={`/login?next=/my-data/${id}`}>
            Sign in
          </Link>
        </div>
      </main>
    )
  }

  const site = await getSite(id)
  if (!site) notFound()

  const [targets, jobs, exports] = await Promise.all([listTargets(id), listJobs(id), listExports(id)])
  const page = Math.max(1, Number(sp.page ?? '1') || 1)
  const { records, total, columns } = await listRecords({
    site: id,
    q: sp.q,
    category: sp.category,
    sort: sp.sort,
    page,
    pageSize: 25,
  })

  const pages = Math.max(1, Math.ceil(total / 25))
  const hasFilters = Boolean(sp.q || sp.category)
  const qs = (over: Record<string, string | undefined>) => {
    const p = new URLSearchParams()
    const merged = { q: sp.q, category: sp.category, sort: sp.sort, page: String(page), ...over }
    for (const [k, v] of Object.entries(merged)) if (v) p.set(k, v)
    return p.toString()
  }

  // Four likely-useful field columns make a readable table; everything else is
  // in the record view and in the export. Showing every dynamic field would be a
  // wall of empty cells, since a JSONB dataset has no fixed schema.
  const shown = pickTableFields(columns, 4)

  return (
    <main id="main" className="shell">
      <Nav />

      <div id="main-content" tabIndex={-1} className="page-head">
        <div>
          <span className="eyebrow">
            <Link className="link" href="/my-data">
              My extracted data
            </Link>{' '}
            / site
          </span>
          <h1>{site.name}</h1>
          <p className="muted" style={{ marginBottom: 0 }}>
            <a className="link" href={site.base_url} target="_blank" rel="noopener noreferrer nofollow">
              {site.domain}
            </a>{' '}
            · {CATEGORY_LABELS[site.category_hint] ?? 'classified per record'} ·{' '}
            {site.record_count} record{site.record_count === 1 ? '' : 's'} · checks every{' '}
            {site.poll_interval_minutes >= 60
              ? `${Math.round(site.poll_interval_minutes / 60)}h`
              : `${site.poll_interval_minutes}m`}
          </p>
        </div>
        <div style={{ display: 'grid', gap: 8, justifyItems: 'end' }}>
          <Badge tone={statusTone(site.status)}>{site.status}</Badge>
          <SiteControls siteId={site.id} status={site.status} />
        </div>
      </div>

      {sp.export === 'too_large' ? (
        <div className="callout warn" role="alert">
          <strong>That export is too large.</strong>{' '}
          {sp.matched ? (
            <>
              {Number(sp.matched).toLocaleString('en-GB')} records match these filters, but one file
              holds at most {sp.max ? Number(sp.max).toLocaleString('en-GB') : '20,000'}.
            </>
          ) : (
            <>More records match these filters than a single file can hold.</>
          )}{' '}
          Narrow your filters — add a search term or a category above, or export one site at a time —
          and try again. Nothing was generated, so you are not looking at a partial file.
        </div>
      ) : null}

      {sp.export === 'failed' ? (
        <div className="callout warn" role="alert">
          <strong>The export could not be generated.</strong> Try a different format, or narrow the
          filters. If it keeps failing, the job history below may show why.
        </div>
      ) : null}

      {site.last_error ? (
        <div className="callout warn" role="status">
          <strong>Last run reported:</strong> {site.last_error}
        </div>
      ) : null}

      <TargetPanel siteId={site.id} domain={site.domain} targets={targets} categoryHint={site.category_hint} />

      <section style={{ marginTop: 34 }}>
        <div className="toolbar">
          <div>
            <h2 style={{ fontSize: 18, margin: 0 }}>Records</h2>
            <p className="muted small" style={{ margin: '4px 0 0' }}>
              {total} record{total === 1 ? '' : 's'}
              {hasFilters ? ' matching these filters' : ''} · page {page} of {pages}
            </p>
          </div>
          <ExportBar siteId={site.id} q={sp.q} category={sp.category} next={`/my-data/${site.id}`} />
        </div>

        <form className="filter-bar" action={`/my-data/${site.id}`} method="get" role="search">
          <input
            type="search"
            name="q"
            defaultValue={sp.q ?? ''}
            placeholder="Search titles and field values"
            aria-label="Search records"
          />
          <select name="category" defaultValue={sp.category ?? ''} aria-label="Category">
            <option value="">All categories</option>
            {Object.entries(CATEGORY_LABELS).map(([value, label]) => (
              <option key={value} value={value}>
                {label}
              </option>
            ))}
          </select>
          <select name="sort" defaultValue={sp.sort ?? 'newest'} aria-label="Sort">
            <option value="newest">Newest first</option>
            <option value="oldest">Oldest first</option>
            <option value="title">Title A–Z</option>
            <option value="updated">Recently changed</option>
          </select>
          <button className="btn" type="submit">
            Apply
          </button>
          {hasFilters ? (
            <Link className="link small" href={`/my-data/${site.id}`}>
              Clear
            </Link>
          ) : null}
        </form>

        {records.length === 0 ? (
          <div className="empty">
            <div className="empty-mark" aria-hidden="true" />
            <h2>{hasFilters ? 'Nothing matches those filters' : 'No records yet'}</h2>
            <p className="muted">
              {hasFilters
                ? 'Try a broader search, or clear the filters.'
                : 'Approve a configuration above and run it. Records appear here as soon as a job finishes.'}
            </p>
          </div>
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th scope="col" className="num">
                    #
                  </th>
                  <th scope="col">Title</th>
                  <th scope="col">Category</th>
                  {shown.map((name) => (
                    <th key={name} scope="col">
                      {name}
                    </th>
                  ))}
                  <th scope="col">First seen</th>
                  <th scope="col">Source</th>
                </tr>
              </thead>
              <tbody>
                {records.map((rec, i) => (
                  <tr key={rec.id}>
                    <td className="num muted">{(page - 1) * 25 + i + 1}</td>
                    <td>
                      <Link className="link" href={`/my-data/${site.id}/record/${rec.id}`}>
                        {rec.title || '(untitled)'}
                      </Link>
                      <div className="muted small">
                        {rec.status === 'pending_classification' ? 'awaiting classification' : ''}
                        {rec.tender_id ? 'promoted to the tender directory' : ''}
                      </div>
                    </td>
                    <td>
                      <Badge tone={rec.category === 'tender' ? 'info' : 'muted'}>
                        {CATEGORY_LABELS[rec.category] ?? rec.category}
                      </Badge>
                    </td>
                    {shown.map((name) => (
                      <td key={name} className="cell-clip">
                        {String(rec.fields[name] ?? '—').slice(0, 60)}
                      </td>
                    ))}
                    <td className="muted small">{when(rec.first_seen_at)}</td>
                    <td className="cell-clip">
                      <a
                        className="link small"
                        href={rec.canonical_url || rec.source_url}
                        target="_blank"
                        rel="noopener noreferrer nofollow"
                      >
                        {rec.domain ?? site.domain}
                      </a>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}

        {pages > 1 ? (
          <nav className="pager" aria-label="Pagination">
            {page > 1 ? (
              <Link className="btn" href={`/my-data/${site.id}?${qs({ page: String(page - 1) })}`}>
                Previous
              </Link>
            ) : null}
            <span className="muted small">
              Page {page} of {pages}
            </span>
            {page < pages ? (
              <Link className="btn" href={`/my-data/${site.id}?${qs({ page: String(page + 1) })}`}>
                Next
              </Link>
            ) : null}
          </nav>
        ) : null}
      </section>

      <section style={{ marginTop: 34 }}>
        <h2 style={{ fontSize: 18, marginBottom: 10 }}>Run history</h2>
        {jobs.length === 0 ? (
          <p className="muted">No runs yet.</p>
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th scope="col">Started</th>
                  <th scope="col">Trigger</th>
                  <th scope="col">Status</th>
                  <th scope="col" className="num">
                    Pages
                  </th>
                  <th scope="col" className="num">
                    Seen
                  </th>
                  <th scope="col" className="num">
                    New
                  </th>
                  <th scope="col" className="num">
                    Changed
                  </th>
                  <th scope="col" className="num">
                    Failed
                  </th>
                </tr>
              </thead>
              <tbody>
                {jobs.map((job) => (
                  <tr key={job.id}>
                    <td className="muted small">{when(job.started_at ?? job.created_at)}</td>
                    <td className="muted small">{job.triggered_by}</td>
                    <td>
                      <Badge tone={statusTone(job.status)}>{job.status.replace('_', ' ')}</Badge>
                      {job.error ? <div className="muted small">{job.error.slice(0, 100)}</div> : null}
                    </td>
                    <td className="num">{job.pages_fetched}</td>
                    <td className="num">{job.records_seen}</td>
                    <td className="num">{job.records_created}</td>
                    <td className="num">{job.records_updated}</td>
                    <td className="num">{job.records_failed}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      {exports.length > 0 ? (
        <section style={{ marginTop: 34 }}>
          <h2 style={{ fontSize: 18, marginBottom: 10 }}>Export files</h2>
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th scope="col">Created</th>
                  <th scope="col">Format</th>
                  <th scope="col" className="num">
                    Records
                  </th>
                  <th scope="col">Download</th>
                </tr>
              </thead>
              <tbody>
                {exports.map((ex) => (
                  <tr key={ex.id}>
                    <td className="muted small">{when(ex.created_at)}</td>
                    <td>{ex.format.toUpperCase()}</td>
                    <td className="num">{ex.record_count}</td>
                    <td>
                      <a className="link small" href={`/api/export-download/${ex.id}`}>
                        Download
                      </a>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </section>
      ) : null}
    </main>
  )
}
