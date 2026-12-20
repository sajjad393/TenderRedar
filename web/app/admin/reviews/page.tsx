import Link from 'next/link'

import { adminFetch, type Review } from '@/lib/admin-api'
import { ResolveForm } from './resolve-form'

export const dynamic = 'force-dynamic'

const TYPE_HELP: Record<string, { blurb: string; action: string }> = {
  missing_closing_date: {
    blurb: 'No closing date in the source data. Open the notice and type the deadline it states.',
    action: 'Enter the closing date from the notice',
  },
  unknown_organization: {
    blurb: 'The issuing body is not in the directory, so the record is quarantined.',
    action: 'Link it to an organisation (or add an alias first)',
  },
  duplicate_candidate: {
    blurb: 'Two records look like the same tender but the match was not strong enough to merge.',
    action: 'Approve to merge the candidate into this record, or reject to keep them separate',
  },
  conflicting_amendment: {
    blurb: 'The document text and the structured data disagree about the deadline.',
    action: 'Confirm which date is correct',
  },
  conflicting_reference: { blurb: 'Two different reference numbers for one tender.', action: 'Resolve after checking the notice' },
  invalid_document_link: { blurb: 'A document link no longer works.', action: 'Confirm and the next sync will re-link' },
  uncertain_status: { blurb: 'The tender status could not be inferred.', action: 'Confirm the status after reading the notice' },
}

export default async function ReviewsPage({
  searchParams,
}: {
  searchParams: Promise<{ status?: string; type?: string }>
}) {
  const params = await searchParams
  const status = params.status ?? 'open'
  const type = params.type ?? ''
  const qs = new URLSearchParams({ status, limit: '100' })
  if (type) qs.set('type', type)

  const data = await adminFetch<{ items: Review[]; count: number }>(`/admin/reviews?${qs}`)

  return (
    <>
      <div className="page-head">
        <div>
          <span className="eyebrow">Review queue</span>
          <h1>{data.count} {status === 'open' ? 'open' : status} item{data.count === 1 ? '' : 's'}</h1>
          <p className="muted">
            Every resolution needs a note and is written to the audit log with your email. Nothing
            here is guesswork: the queue exists so that a human reads the notice.
          </p>
        </div>
      </div>

      <div className="pills" style={{ marginBottom: 16 }}>
        {['open', 'approved', 'rejected', 'resolved', 'ignored'].map((s) => (
          <Link
            key={s}
            className={`chip${s === status ? ' is-active' : ''}`}
            href={`/admin/reviews?status=${s}${type ? `&type=${type}` : ''}`}
          >
            {s}
          </Link>
        ))}
      </div>

      {data.count === 0 ? (
        <div className="empty">
          <p>
            <strong>Queue clear.</strong>
          </p>
          <p className="muted">
            Nothing is waiting for a human. New items appear when a sync quarantines an unknown
            issuer, a document cannot be read, or a duplicate needs a decision.
          </p>
        </div>
      ) : (
        <div className="list">
          {data.items.map((r) => {
            const help = TYPE_HELP[r.review_type]
            return (
              <article className="card" key={r.id}>
                <div className="section-head">
                  <div>
                    <span className="badge badge-warn">{r.review_type.replaceAll('_', ' ')}</span>{' '}
                    {r.source_code ? <span className="badge">{r.source_code}</span> : null}
                    <h2 style={{ marginTop: 10, marginBottom: 4 }}>
                      {r.tender_public_code ? (
                        <Link className="link" href={`/tenders/${r.tender_public_code}`}>
                          {r.tender_title ?? r.tender_public_code}
                        </Link>
                      ) : (
                        r.external_id ?? 'Record'
                      )}
                    </h2>
                    <span className="muted small">
                      raised {new Date(r.created_at).toLocaleString('en-GB', { timeZone: 'Asia/Karachi' })} PKT
                      {r.tender_public_code ? ` · ${r.tender_public_code}` : ''}
                    </span>
                  </div>
                </div>

                {help ? (
                  <p className="muted small" style={{ marginTop: 0 }}>
                    {help.blurb}
                  </p>
                ) : null}

                <details className="small">
                  <summary className="muted">Context captured when this was raised</summary>
                  <pre className="code" style={{ whiteSpace: 'pre-wrap', fontSize: 12 }}>
                    {JSON.stringify(r.payload, null, 2)}
                  </pre>
                </details>

                {r.status === 'open' ? (
                  <ResolveForm
                    id={r.id}
                    reviewType={r.review_type}
                    actionHint={help?.action}
                    documentURL={typeof r.payload?.document_url === 'string' ? r.payload.document_url : undefined}
                  />
                ) : (
                  <p className="small">
                    <span className="badge">{r.status}</span>{' '}
                    <span className="muted">{r.resolution_note}</span>
                  </p>
                )}
              </article>
            )
          })}
        </div>
      )}
    </>
  )
}
