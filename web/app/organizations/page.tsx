import Link from 'next/link'
import { getOrganizations } from '@/lib/api'
import { Badge, Nav } from '@/components/ui'

export const revalidate = 300

export const metadata = {
  title: 'Organisations',
  description: 'Issuing organisations headquartered in Islamabad and Rawalpindi.',
}

export default async function OrganizationsPage() {
  const orgs = await getOrganizations()

  return (
    <main id="main" className="shell">
      <Nav active="organizations" />

      <header id="main-content" tabIndex={-1} className="page-head">
        <p className="eyebrow">Who publishes</p>
        <h1>Organisations</h1>
        <p className="lede">
          V1 scope is defined by the issuer's headquarters, never by where the project happens.
        </p>
      </header>

      <div className="org-grid">
        {(orgs?.items ?? []).map((o) => (
          <Link key={o.id} href={`/organizations/${o.slug}`} className="card org-card">
            <div className="tender-badges">
              <Badge tone="info">HQ {o.hq_city}</Badge>
              <Badge>{o.type}</Badge>
            </div>
            <h2>{o.name}</h2>
            <p className="muted small">
              {o.active_tenders} active tender{o.active_tenders === 1 ? '' : 's'}
            </p>
          </Link>
        ))}
      </div>

      {(orgs?.items.length ?? 0) === 0 ? (
        <div className="empty">
          <div className="empty-mark" aria-hidden="true" />
          <h2>No approved organisations yet</h2>
          <p className="muted">Organisations appear once their HQ city and official site are verified.</p>
        </div>
      ) : null}
    </main>
  )
}
