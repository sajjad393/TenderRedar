import Link from 'next/link'
import { redirect } from 'next/navigation'
import {
  NOTICE_LABELS,
  STATUS_LABELS,
  getCategories,
  getTenders,
  tenderQueryString,
  type TenderQuery,
} from '@/lib/api'
import { EmptyState, Nav, TenderRow } from '@/components/ui'
import { SearchBox } from './search-box'
import { FilterChips } from './filter-chips'

export const revalidate = 60

type SearchParams = Record<string, string | string[] | undefined>

function first(v: string | string[] | undefined): string | undefined {
  if (Array.isArray(v)) return v[0]
  return v
}

export default async function TendersPage(props: { searchParams: Promise<SearchParams> }) {
  const sp = await props.searchParams
  // A text search defaults to relevance; "closing_soon" stays available because
  // "what can I still bid on" is a different question from "what did I mean".
  const sortParam = first(sp.sort)
  const sort =
    sortParam === 'closing_soon' || sortParam === 'newest' ? sortParam : 'relevance'
  const query: TenderQuery = {
    q: first(sp.q),
    hq_city: first(sp.hq_city),
    category: first(sp.category),
    type: first(sp.type),
    status: first(sp.status),
    sort,
    limit: 20,
    cursor: first(sp.cursor),
  }
  // Canonical URL: the default sort is implied (relevance when searching,
  // newest otherwise) and empty parameters are noise. One canonical form per
  // result set keeps caches, shares and the sitemap talking about one URL.
  const urlQuery: TenderQuery = {
    ...query,
    sort: sort === 'newest' || sort === 'relevance' ? undefined : sort,
    // Page size is the server's default and page 1 is the absence of a page:
    // neither belongs in a URL a person might share.
    limit: undefined,
    page: query.page && query.page > 1 ? query.page : undefined,
  }
  const incoming = new URLSearchParams(
    Object.entries(sp).flatMap(([k, v]) =>
      v === undefined ? [] : Array.isArray(v) ? v.map((x) => [k, x]) : [[k, v]],
    ),
  ).toString()
  const canonical = tenderQueryString(urlQuery).replace(/^\?/, '')
  if (incoming && incoming !== canonical) {
    redirect(`/tenders${canonical ? `?${canonical}` : ''}`)
  }

  const [page, categories] = await Promise.all([getTenders(query), getCategories()])
  const searching = Boolean(query.q)
  // Everything except q/page/cursor, so the search box can rebuild the URL
  // without dropping the filters the visitor already chose.
  const otherParams = tenderQueryString({
    ...urlQuery,
    q: undefined,
    page: undefined,
    cursor: undefined,
  }).replace(/^\?/, '')

  // Suggest something concrete when a search comes back empty, instead of a
  // dead end: the busiest categories are the honest guess at what they wanted.
  const suggestions = (categories?.items ?? [])
    .filter((c) => c.active_tenders > 0)
    .sort((a, b) => b.active_tenders - a.active_tenders)
    .slice(0, 4)

  // Pagination links must preserve every active filter.
  const link = (overrides: Partial<TenderQuery>) =>
    `/tenders${tenderQueryString({ ...urlQuery, cursor: undefined, ...overrides })}`

  return (
    <main id="main" className="shell">
      <Nav active="tenders" />

      <header id="main-content" tabIndex={-1} className="page-head">
        <p className="eyebrow">Procurement opportunities</p>
        <h1>Tenders</h1>
        <p className="lede">
          Every notice from an organisation headquartered in Islamabad or Rawalpindi. Project
          locations can be anywhere in Pakistan — the HQ decides what is collected.
        </p>
      </header>

      <form className="filters" action="/tenders" method="get">
        <SearchBox initial={query.q ?? ''} params={otherParams} />
        {/* Hidden fields keep the other filters alive when the form is submitted
            with Enter before the debounce lands. */}
        {query.hq_city ? <input type="hidden" name="hq_city" value={query.hq_city} /> : null}
        {query.category ? <input type="hidden" name="category" value={query.category} /> : null}
        {query.type ? <input type="hidden" name="type" value={query.type} /> : null}
        {query.status ? <input type="hidden" name="status" value={query.status} /> : null}
        <select className="input" name="hq_city" defaultValue={query.hq_city ?? ''} aria-label="HQ city">
          <option value="">All HQ cities</option>
          <option value="Islamabad">Islamabad</option>
          <option value="Rawalpindi">Rawalpindi</option>
        </select>
        <select className="input" name="category" defaultValue={query.category ?? ''} aria-label="Category">
          <option value="">All categories</option>
          {(categories?.items ?? []).map((c) => (
            <option key={c.slug} value={c.slug}>
              {c.name}
              {c.active_tenders ? ` (${c.active_tenders})` : ''}
            </option>
          ))}
        </select>
        <select className="input" name="type" defaultValue={query.type ?? ''} aria-label="Notice type">
          <option value="">All notice types</option>
          {Object.entries(NOTICE_LABELS).map(([value, label]) => (
            <option key={value} value={value}>
              {label}
            </option>
          ))}
        </select>
        <select className="input" name="sort" defaultValue={sort} aria-label="Sort">
          <option value="relevance">{searching ? 'Best match' : 'Newest first'}</option>
          <option value="newest">Newest first</option>
          <option value="closing_soon">Closing soonest</option>
        </select>
        <button className="btn primary" type="submit">
          Apply
        </button>
      </form>

      <FilterChips query={urlQuery} categories={categories?.items ?? []} />

      {page === null ? (
        <EmptyState
          title="The catalogue is unavailable"
          hint="The API did not answer. This page retries on the next request."
        />
      ) : (
        <>
          {page.relaxed ? (
            <p className="near-match">
              Nothing matched “{query.q}” exactly. These are the closest notices — check the
              spelling, or browse everything for that word.
            </p>
          ) : null}

          <div className="result-bar">
            <span>
              <strong>{page.facets.total}</strong>
              {searching ? (
                <>
                  {' '}
                  {page.facets.total === 1 ? 'notice' : 'notices'} for “{query.q}”
                </>
              ) : (
                ' matching tenders'
              )}
              {Object.keys(page.facets.by_city).length > 0 ? (
                <span className="muted">
                  {' '}
                  ·{' '}
                  {Object.entries(page.facets.by_city)
                    .map(([city, n]) => `${city} ${n}`)
                    .join(' · ')}
                </span>
              ) : null}
            </span>
            <span className="facets">
              {Object.entries(page.facets.by_status)
                .sort((a, b) => b[1] - a[1])
                .map(([status, n]) => (
                  <span className="chip" key={status}>
                    {STATUS_LABELS[status] ?? status} {n}
                  </span>
                ))}
            </span>
          </div>

          {page.items.length === 0 ? (
            <div className="empty-wrap">
              <EmptyState
                title={searching ? `Nothing matches “${query.q}”` : 'No tenders match these filters'}
                hint={
                  searching
                    ? 'Deadlines and exact spellings are strict. Try fewer words, or a reference number like CDA/PROC/2026/9002.'
                    : sort === 'closing_soon'
                      ? 'Nothing currently has a confirmed future deadline. Try “newest first”.'
                      : 'Try removing a filter, or search a reference number.'
                }
                action={
                  <Link className="btn" href="/tenders">
                    {searching ? 'Search all tenders' : 'Reset filters'}
                  </Link>
                }
              />
              {suggestions.length > 0 ? (
                <p className="suggest">
                  Or start from a category:{' '}
                  {suggestions.map((c, i) => (
                    <span key={c.slug}>
                      {i > 0 ? ' · ' : ''}
                      <Link href={`/tenders?category=${encodeURIComponent(c.slug)}`}>
                        {c.name} ({c.active_tenders})
                      </Link>
                    </span>
                  ))}
                </p>
              ) : null}
            </div>
          ) : (
            <div className="tender-list">
              {page.items.map((t) => (
                <TenderRow key={t.id} t={t} />
              ))}
            </div>
          )}

          <div className="pager">
            {sort === 'closing_soon' ? (
              page.next_cursor ? (
                <Link
                  className="btn"
                  href={`/tenders${tenderQueryString({
                    ...urlQuery,
                    cursor: Buffer.from(JSON.stringify(page.next_cursor)).toString('base64url'),
                  })}`}
                >
                  More deadlines →
                </Link>
              ) : (
                <span className="muted">End of the deadline queue.</span>
              )
            ) : (
              <>
                {page.page > 1 ? (
                  <Link className="btn" href={link({ page: page.page - 1 })}>
                    ← Previous
                  </Link>
                ) : (
                  <span />
                )}
                {page.has_more ? (
                  <Link className="btn" href={link({ page: page.page + 1 })}>
                    Next →
                  </Link>
                ) : null}
              </>
            )}
          </div>
        </>
      )}
    </main>
  )
}
