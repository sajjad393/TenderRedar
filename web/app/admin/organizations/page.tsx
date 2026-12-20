import { adminFetch, type OrgRow } from '@/lib/admin-api'
import { AliasForm } from './alias-form'

export const dynamic = 'force-dynamic'

export default async function AdminOrgsPage() {
  const data = await adminFetch<{ items: OrgRow[] }>('/admin/organizations')

  return (
    <>
      <div className="page-head">
        <div>
          <span className="eyebrow">Organisations</span>
          <h1>{data.items.length} in the directory</h1>
          <p className="muted">
            An alias is how you teach the resolver a new spelling of a body&apos;s name — it is the
            repair for an <code className="code">unknown_organization</code> review. Adding the alias
            here means the next sync matches it automatically.
          </p>
        </div>
      </div>

      <div className="list">
        {data.items.map((o) => (
          <article className="card" key={o.id}>
            <div className="section-head">
              <div>
                <h2 style={{ marginBottom: 4 }}>{o.name}</h2>
                <span className="muted small">
                  {o.organization_type} · {o.headquarters_city} · {o.tender_count} tender
                  {o.tender_count === 1 ? '' : 's'} · <code className="code">{o.slug}</code>
                </span>
              </div>
              <div className="tender-badges">
                <span className={`badge ${o.v1_approved ? 'badge-ok' : 'badge-warn'}`}>
                  {o.v1_approved ? 'in v1 scope' : 'not approved'}
                </span>
                <span className={`badge ${o.is_active ? '' : 'badge-danger'}`}>
                  {o.is_active ? 'active' : 'inactive'}
                </span>
                <span className="badge">verified: {o.verification_status}</span>
              </div>
            </div>

            {o.aliases.length > 0 ? (
              <p className="small" style={{ marginTop: 0 }}>
                <span className="muted">aliases: </span>
                {o.aliases.map((a) => (
                  <span className="tag" key={a} style={{ marginRight: 6 }}>
                    {a}
                  </span>
                ))}
              </p>
            ) : (
              <p className="muted small" style={{ marginTop: 0 }}>
                No aliases yet.
              </p>
            )}

            <AliasForm slug={o.slug} />
          </article>
        ))}
      </div>
    </>
  )
}
