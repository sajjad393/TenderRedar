import Link from 'next/link'
import type { Metadata } from 'next'

import { Nav } from '@/components/ui'
import { getSession } from '@/lib/subscriber-api'
import { NewSiteForm } from './new-site-form'

export const metadata: Metadata = {
  title: 'Add a website · TenderRadar',
  robots: { index: false, follow: false },
}

export const dynamic = 'force-dynamic'

export default async function NewSitePage() {
  const session = await getSession()
  if (!session) {
    return (
      <main id="main" className="shell">
        <Nav />
        <div className="card" style={{ maxWidth: 520, margin: '40px auto' }}>
          <h1>Sign in first</h1>
          <p className="muted">Registering a website needs an account so the data has an owner.</p>
          <Link className="btn primary" href="/login?next=/my-data/new">
            Sign in
          </Link>
        </div>
      </main>
    )
  }

  return (
    <main id="main" className="shell">
      <Nav />
      <div id="main-content" tabIndex={-1} className="page-head">
        <div>
          <span className="eyebrow">Step 1 of 3</span>
          <h1>Add a website</h1>
          <p className="muted" style={{ maxWidth: 640, marginBottom: 0 }}>
            Give us the address of a page that lists things — properties, products, jobs, notices. The
            next step proposes a configuration, and nothing is collected on a schedule until you have
            tested and approved it.
          </p>
        </div>
      </div>
      <NewSiteForm />
    </main>
  )
}
