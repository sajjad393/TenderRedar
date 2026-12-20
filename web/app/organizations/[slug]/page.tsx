import Link from 'next/link'
import { notFound } from 'next/navigation'
import { getOrganizations, getTenders } from '@/lib/api'
import { Badge, Nav, TenderRow } from '@/components/ui'

export const revalidate = 300

type Props = { params: Promise<{ slug: string }> }

export async function generateMetadata(props: Props) {
  const { slug } = await props.params
  const orgs = await getOrganizations()
  const org = orgs?.items.find((o) => o.slug === slug)
  return { title: org ? `${org.name} — TenderRadar` : 'Organisation not found' }
}

export default async function OrganizationPage(props: Props) {
  const { slug } = await props.params
  const [orgs, tenders] = await Promise.all([
    getOrganizations(),
    getTenders({ limit: 20 }),
  ])
  const org = orgs?.items.find((o) => o.slug === slug)
  if (!org) notFound()

  const mine = (tenders?.items ?? []).filter((t) => t.organization.slug === slug)

  return (
    <main id="main" className="shell">
      <Nav active="organizations" />
      <Link id="main-content" tabIndex={-1} href="/organizations" className="back">
        ← All organisations
      </Link>

      <header className="page-head">
        <div className="tender-badges">
          <Badge tone="info">HQ {org.hq_city}</Badge>
          <Badge>{org.type}</Badge>
        </div>
        <h1>{org.name}</h1>
        <p className="lede">
          {org.active_tenders} active tender{org.active_tenders === 1 ? '' : 's'} in the directory.
          {org.procurement_url ? (
            <>
              {' '}
              Official procurement page:{' '}
              <a className="link" href={org.procurement_url} target="_blank" rel="noopener noreferrer">
                {org.procurement_url.replace(/^https?:\/\//, '')} ↗
              </a>
            </>
          ) : null}
        </p>
      </header>

      {mine.length > 0 ? (
        <div className="tender-list">
          {mine.map((t) => (
            <TenderRow key={t.id} t={t} />
          ))}
        </div>
      ) : (
        <div className="empty">
          <div className="empty-mark" aria-hidden="true" />
          <h2>No live tenders from this organisation</h2>
          <p className="muted">Historical notices stay available from the main tender list.</p>
        </div>
      )}
    </main>
  )
}
