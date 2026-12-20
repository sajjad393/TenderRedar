import Link from 'next/link'
import { NOTICE_LABELS, STATUS_LABELS, tenderQueryString, type TenderQuery } from '@/lib/api'

/**
 * What is currently narrowing the list, spelled out, each chip removable on its
 * own. A filter you cannot see is a filter you will blame on the data.
 */
export function FilterChips({
  query,
  categories,
}: {
  query: TenderQuery
  categories: { slug: string; name: string }[]
}) {
  const active: { key: keyof TenderQuery; label: string; value: string }[] = []

  const push = (key: keyof TenderQuery, label: string, value?: string | null) => {
    if (value) active.push({ key, label, value })
  }

  const categoryName = categories.find((c) => c.slug === query.category)?.name
  push('q', `“${query.q}”`, query.q)
  push('hq_city', `HQ ${query.hq_city}`, query.hq_city)
  push('category', categoryName ?? query.category ?? '', query.category)
  push('type', NOTICE_LABELS[query.type ?? ''] ?? query.type ?? '', query.type)
  push('status', STATUS_LABELS[query.status ?? ''] ?? query.status ?? '', query.status)

  if (active.length === 0) return null

  const remove = (key: keyof TenderQuery) => {
    const next = { ...query, page: undefined, cursor: undefined }
    delete next[key]
    return `/tenders${tenderQueryString(next)}`
  }

  return (
    <div className="chips">
      <span className="chips-label" id="active-filters">
        Filtered by
      </span>
      {/* A real list: an <a> cannot carry role="listitem", and a navigation
          landmark that announces "list of 3 items" only if it is one. */}
      <ul className="chips-list" aria-labelledby="active-filters">
        {active.map((f) => (
          <li key={f.key}>
            <Link className="chip removable" href={remove(f.key)} aria-label={`Remove filter ${f.label}`}>
              {f.label}
              <span aria-hidden="true">×</span>
            </Link>
          </li>
        ))}
      </ul>
      {active.length > 1 ? (
        <Link className="chip clear-all" href="/tenders">
          Clear all
        </Link>
      ) : null}
    </div>
  )
}
