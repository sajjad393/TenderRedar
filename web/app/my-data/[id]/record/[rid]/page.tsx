import Link from 'next/link'
import { notFound } from 'next/navigation'
import type { Metadata } from 'next'

import { Badge, Nav } from '@/components/ui'
import { getSession, subscriberFetch } from '@/lib/subscriber-api'
import { CATEGORY_LABELS, getRecord, statusTone } from '@/lib/my-data-api'

export const metadata: Metadata = {
  title: 'Extracted record · TenderRadar',
  robots: { index: false, follow: false },
}

export const dynamic = 'force-dynamic'

type Change = {
  id: string
  field: string
  old_value?: string | null
  new_value?: string | null
  detected_at: string
}

function when(iso?: string | null): string {
  if (!iso) return '—'
  return new Date(iso).toLocaleString('en-GB', { dateStyle: 'medium', timeStyle: 'short' })
}

export default async function RecordPage({
  params,
}: {
  params: Promise<{ id: string; rid: string }>
}) {
  const { id, rid } = await params
  const session = await getSession()
  if (!session) {
    return (
      <main id="main" className="shell">
        <Nav />
        <div className="card" style={{ maxWidth: 520, margin: '40px auto' }}>
          <h1>Sign in to view this record</h1>
          <Link className="btn primary" href={`/login?next=/my-data/${id}`}>
            Sign in
          </Link>
        </div>
      </main>
    )
  }

  const record = await getRecord(rid)
  if (!record) notFound()

  const changes = await subscriberFetch<{ changes: Change[] }>(`/me/records/${rid}/changes`)
    .then((b) => b?.changes ?? [])
    .catch(() => [] as Change[])

  const fields = Object.entries(record.fields ?? {}).sort(([a], [b]) => a.localeCompare(b))

  return (
    <main id="main" className="shell">
      <Nav />
      <div id="main-content" tabIndex={-1} className="page-head">
        <div>
          <span className="eyebrow">
            <Link className="link" href="/my-data">
              My extracted data
            </Link>{' '}
            / <Link className="link" href={`/my-data/${id}`}>site</Link> / record
          </span>
          <h1 style={{ fontSize: 'clamp(22px, 3vw, 30px)' }}>{record.title || '(untitled)'}</h1>
          <p className="muted" style={{ marginBottom: 0 }}>
            {record.site_name ? `${record.site_name} · ` : ''}
            first seen {when(record.first_seen_at)} · last seen {when(record.last_seen_at)} · version{' '}
            {record.status}
          </p>
        </div>
        <div style={{ display: 'grid', gap: 8, justifyItems: 'end' }}>
          <Badge tone={record.category === 'tender' ? 'info' : 'muted'}>
            {CATEGORY_LABELS[record.category] ?? record.category}
          </Badge>
          <Badge tone={statusTone(record.status)}>{record.status.replace('_', ' ')}</Badge>
        </div>
      </div>

      <div className="card">
        <h2 style={{ marginTop: 0, fontSize: 16 }}>Provenance</h2>
        <dl className="kv">
          <dt>Source page</dt>
          <dd>
            <a
              className="link"
              href={record.canonical_url || record.source_url}
              target="_blank"
              rel="noopener noreferrer nofollow"
            >
              {record.canonical_url || record.source_url}
            </a>
          </dd>
          <dt>Found on</dt>
          <dd className="muted">{record.source_url}</dd>
          <dt>Classification</dt>
          <dd>
            {record.category}
            {record.confidence != null ? ` · confidence ${(record.confidence * 100).toFixed(0)}%` : ''} ·{' '}
            {record.classified_by}
          </dd>
          {record.tender_id ? (
            <>
              <dt>Tender</dt>
              <dd>Promoted to the tender directory</dd>
            </>
          ) : null}
        </dl>
      </div>

      <div className="card" style={{ marginTop: 16 }}>
        <h2 style={{ marginTop: 0, fontSize: 16 }}>Fields</h2>
        {fields.length === 0 ? (
          <p className="muted">This record has no stored fields.</p>
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th scope="col">Field</th>
                  <th scope="col">Value</th>
                </tr>
              </thead>
              <tbody>
                {fields.map(([name, value]) => (
                  <tr key={name}>
                    <td className="muted small">{name}</td>
                    <td style={{ wordBreak: 'break-word' }}>{String(value ?? '—')}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>

      <div className="card" style={{ marginTop: 16 }}>
        <h2 style={{ marginTop: 0, fontSize: 16 }}>Change history</h2>
        {changes.length === 0 ? (
          <p className="muted">No field has changed since this record was first collected.</p>
        ) : (
          <div className="table-wrap">
            <table className="table">
              <thead>
                <tr>
                  <th scope="col">When</th>
                  <th scope="col">Field</th>
                  <th scope="col">Was</th>
                  <th scope="col">Now</th>
                </tr>
              </thead>
              <tbody>
                {changes.map((c) => (
                  <tr key={c.id}>
                    <td className="muted small">{when(c.detected_at)}</td>
                    <td>{c.field}</td>
                    <td className="muted small">{c.old_value ?? '—'}</td>
                    <td>{c.new_value ?? '—'}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
    </main>
  )
}
