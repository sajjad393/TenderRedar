'use client'

import { useEffect, useRef, useState, useTransition } from 'react'
import { useRouter } from 'next/navigation'

/**
 * The search box is the first thing anyone touches on this page, so it behaves
 * like a search box and not like a form: typing replaces the URL after a pause
 * and the server re-renders the list. The URL stays the state — the page is
 * still server-rendered and shareable — but nobody has to press "Apply".
 *
 * Every other filter is preserved by copying the current query string and only
 * touching `q`; `page` is dropped because a new search starts at page one.
 */
export function SearchBox({
  initial,
  params,
}: {
  initial: string
  /** The other active filters, already serialised, e.g. "hq_city=Islamabad". */
  params: string
}) {
  const router = useRouter()
  const [value, setValue] = useState(initial)
  const [pending, startTransition] = useTransition()
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null)
  const lastSent = useRef(initial)

  const go = (q: string) => {
    if (q === lastSent.current) return
    lastSent.current = q
    const next = new URLSearchParams(params)
    next.delete('page')
    next.delete('cursor')
    if (q.trim()) next.set('q', q.trim())
    else next.delete('q')
    const qs = next.toString()
    startTransition(() => router.replace(`/tenders${qs ? `?${qs}` : ''}`, { scroll: false }))
  }

  // Debounce, and clean the timer up if the component goes away mid-pause.
  useEffect(() => {
    if (timer.current) clearTimeout(timer.current)
    if (value === lastSent.current) return
    timer.current = setTimeout(() => go(value), 350)
    return () => {
      if (timer.current) clearTimeout(timer.current)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [value])

  return (
    <div className="search">
      <input
        className="input grow"
        type="search"
        name="q"
        value={value}
        onChange={(e) => setValue(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === 'Enter') {
            if (timer.current) clearTimeout(timer.current)
            go(value)
          }
          if (e.key === 'Escape') setValue('')
        }}
        placeholder="Search a title, a reference number or TR-000043…"
        aria-label="Search tenders"
        autoComplete="off"
        // Server-rendered pages arrive with the query already applied.
        spellCheck={false}
      />
      {value ? (
        <button
          type="button"
          className="search-clear"
          onClick={() => setValue('')}
          aria-label="Clear the search"
        >
          ×
        </button>
      ) : null}
      <span className="search-state" aria-live="polite">
        {pending ? 'Searching…' : ''}
      </span>
    </div>
  )
}
