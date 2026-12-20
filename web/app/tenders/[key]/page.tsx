import Link from 'next/link'
import { notFound } from 'next/navigation'
import type { Metadata } from 'next'
import {
  NOTICE_LABELS,
  STATUS_LABELS,
  closingLabel,
  formatDate,
  formatDateTime,
  getTender,
} from '@/lib/api'
import { Badge, Disclaimer, Nav } from '@/components/ui'
import { getSession, listSaved } from '@/lib/subscriber-api'
import { toggleSaved } from '@/app/alerts/actions'

export const revalidate = 300

type Props = { params: Promise<{ key: string }> }

export async function generateMetadata(props: Props): Promise<Metadata> {
  const { key } = await props.params
  const t = await getTender(key)
  if (!t) return { title: 'Tender not found' }
  return {
    title: `${t.title} — ${t.public_code}`,
    description: `${NOTICE_LABELS[t.notice_type] ?? t.notice_type} from ${t.organization.name}, closing ${closingLabel(t)}.`,
    alternates: { canonical: `/tenders/${t.public_code}` },
  }
}

function sizeLabel(bytes?: number | null): string {
  if (!bytes || bytes <= 0) return ''
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${Math.round(bytes / 1024)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
}

export default async function TenderDetailPage(props: Props) {
  const { key } = await props.params
  const t = await getTender(key)
  if (!t) notFound()

  // The bookmark button has to know its own state on first paint, and a signed
  // out reader must still see it (it is a sign-up prompt, not a dead control).
  // Both lookups are cheap and fail soft: the page must render with neither.
  const session = await getSession()
  const saved = session ? ((await listSaved()) ?? []) : []
  const isSaved = saved.some((s) => s.public_code === t.public_code)

  return (
    <main id="main" className="shell">
      <Nav active="tenders" />

      <Link id="main-content" tabIndex={-1} href="/tenders" className="back">
        ← All tenders
      </Link>

      {/* BreadcrumbList is the only structured data used on tenders: never
          JobPosting, and no fabricated price/rating markup (spec §8). */}
      <script
        type="application/ld+json"
        dangerouslySetInnerHTML={{
          __html: JSON.stringify({
            '@context': 'https://schema.org',
            '@type': 'BreadcrumbList',
            itemListElement: [
              { '@type': 'ListItem', position: 1, name: 'Tenders', item: '/tenders' },
              {
                '@type': 'ListItem',
                position: 2,
                name: t.organization.name,
                item: `/organizations/${t.organization.slug}`,
              },
              { '@type': 'ListItem', position: 3, name: t.public_code },
            ],
          }),
        }}
      />

      <article className="detail">
        <header className="detail-head">
          <div className="tender-badges">
            <Badge tone={t.status === 'open' ? 'ok' : t.status === 'closing_soon' ? 'warn' : 'neutral'}>
              {STATUS_LABELS[t.status] ?? t.status}
            </Badge>
            <Badge>{NOTICE_LABELS[t.notice_type] ?? t.notice_type}</Badge>
            <span className="code">{t.public_code}</span>
          </div>
          <h1>{t.title}</h1>
          <p className="tender-meta">
            <Link href={`/organizations/${t.organization.slug}`} className="link">
              {t.organization.name}
            </Link>
            <span className="dot-sep">·</span>
            <Badge tone="info">HQ {t.organization.hq_city}</Badge>
            {t.project_location ? (
              <>
                <span className="dot-sep">·</span>
                <span className="muted">Project location: {t.project_location}</span>
              </>
            ) : null}
          </p>
        </header>

        {t.parent_tender ? (
          <div className="callout">
            This notice amends{' '}
            <Link className="link" href={`/tenders/${t.parent_tender.public_code}`}>
              {t.parent_tender.public_code} — {t.parent_tender.title}
            </Link>
            .
          </div>
        ) : null}

        <div className="cta-row">
          <a
            className="btn primary"
            href={t.original_source_url}
            target="_blank"
            rel="noopener noreferrer"
          >
            View Official Notice ↗
          </a>
          <form action={toggleSaved} className="save-button">
            <input type="hidden" name="code" value={t.public_code} />
            <input type="hidden" name="saved" value={String(isSaved)} />
            <input type="hidden" name="next" value={`/tenders/${t.public_code}`} />
            <button className="btn" type="submit">
              {isSaved ? '★ Saved — remove' : '☆ Save this notice'}
            </button>
          </form>
          <span className="muted small">
            Verified {formatDateTime(t.last_verified_at)} PKT · source {t.sources[0]?.source_code ?? '—'}
            {!session ? (
              <>
                {' · '}
                <Link className="link" href={`/login?next=/tenders/${t.public_code}`}>
                  Sign in to get alerts
                </Link>
              </>
            ) : null}
          </span>
        </div>

        <div className="detail-grid">
          <div className="card">
            <h2>Deadline</h2>
            <p className="big">{closingLabel(t)}</p>
            <p className="muted small">
              {t.closing_precision === 'exact'
                ? 'Exact time as published by the source, converted to PKT.'
                : t.closing_precision === 'date_only'
                  ? 'The source publishes a date but no time. Do not assume end of day.'
                  : 'The source does not publish this as text — it is usually inside the attached notice PDF.'}
            </p>
            {t.bid_opening_date ? (
              <p className="muted small">Bid opening: {formatDateTime(t.bid_opening_date)} PKT</p>
            ) : null}
          </div>

          <div className="card">
            <h2>Published</h2>
            <p className="big">{formatDate(t.publication_date)}</p>
            <p className="muted small">
              {t.reference_number ? `Reference ${t.reference_number}` : 'No reference number published'}
            </p>
            {t.issuing_office ? <p className="muted small">Office: {t.issuing_office}</p> : null}
          </div>

          <div className="card">
            <h2>Classification</h2>
            <p className="big">{NOTICE_LABELS[t.notice_type] ?? t.notice_type}</p>
            <p className="muted small">
              {t.procurement_type !== 'unknown'
                ? `Procurement type: ${t.procurement_type}`
                : 'Procurement type not stated by the source'}
              {t.category ? ` · ${t.category.name}` : ''}
            </p>
            <p className="muted small">
              Status evidence: {t.status_source.replaceAll('_', ' ')}
            </p>
          </div>

          {t.estimated_value ? (
            <div className="card">
              <h2>Estimated value</h2>
              <p className="big">
                {t.currency ?? 'PKR'} {Number(t.estimated_value).toLocaleString('en-PK')}
              </p>
              {t.bid_security_text ? <p className="muted small">Bid security: {t.bid_security_text}</p> : null}
            </div>
          ) : null}
        </div>

        {t.description ? (
          <section className="card">
            <h2>Description</h2>
            <p>{t.description}</p>
          </section>
        ) : null}

        <section className="card">
          <h2>Where this record came from</h2>
          <p className="muted small">
            One canonical tender can be corroborated by several portals. Each row keeps its own
            external id and link, so you can always reach the original.
          </p>
          <ul className="plain-list">
            {t.sources.map((s) => (
              <li key={`${s.source_code}-${s.external_id}`}>
                <a className="link" href={s.url} target="_blank" rel="noopener noreferrer">
                  {s.source_name} ↗
                </a>
                <span className="muted small">
                  {' '}
                  · id {s.external_id} · confidence {Math.round(s.match_confidence * 100)}% · seen{' '}
                  {formatDate(s.last_seen_at)}
                </span>
              </li>
            ))}
          </ul>
        </section>

        {t.documents.length > 0 ? (
          <section className="card">
            <h2>Documents</h2>
            <ul className="plain-list">
              {t.documents.map((d) => (
                <li key={d.id}>
                  {d.has_local_copy ? (
                    <a className="link" href={`/documents/${d.id}`}>
                      {d.title ?? d.original_url.split('/').pop()}
                      {sizeLabel(d.file_size_bytes) ? ` (${sizeLabel(d.file_size_bytes)})` : ''}
                    </a>
                  ) : (
                    <a className="link" href={d.original_url} target="_blank" rel="noopener noreferrer">
                      {d.title ?? d.original_url.split('/').pop()} ↗
                    </a>
                  )}
                  <span className="muted small">
                    {' '}
                    · {d.doc_type} ·{' '}
                    {d.has_local_copy ? 'archived copy' : 'hosted by the source'}
                    {d.has_local_copy ? ` · scan ${d.scan_status}` : ''}
                  </span>
                </li>
              ))}
            </ul>
            {t.documents.some((d) => d.ocr_status === 'unavailable') ? (
              <p className="muted small">
                Some notices are published as image-only scans. Their text could not be read
                automatically, so the closing date is shown only when the portal states it
                separately — we do not guess it.
              </p>
            ) : null}
          </section>
        ) : null}

        {t.changes.length > 0 ? (
          <section className="card">
            <h2>Change history</h2>
            <ul className="plain-list">
              {t.changes.map((c, i) => (
                <li key={`${c.field_name}-${i}`}>
                  <strong>{c.field_name.replaceAll('_', ' ')}</strong>{' '}
                  <span className="muted small">
                    {c.old_value ?? '—'} → {c.new_value ?? '—'} · {formatDate(c.detected_at)}
                  </span>
                </li>
              ))}
            </ul>
          </section>
        ) : null}

        <Disclaimer />
      </article>
    </main>
  )
}
