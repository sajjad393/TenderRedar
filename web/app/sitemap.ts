import type { MetadataRoute } from 'next'
import { getCategories, getOrganizations, getTenders } from '@/lib/api'

const SITE = process.env.NEXT_PUBLIC_SITE_URL ?? 'https://tenderradar.pk'

/**
 * Only non-empty pages are listed (spec §8): published tenders, organisations
 * with at least one active tender, and categories that actually have content.
 * Empty stubs and excluded notice types never enter the sitemap.
 */
export default async function sitemap(): Promise<MetadataRoute.Sitemap> {
  const [tenders, orgs, cats] = await Promise.all([
    getTenders({ limit: 50, sort: 'newest' }),
    getOrganizations(),
    getCategories(),
  ])

  const now = new Date()
  const entries: MetadataRoute.Sitemap = [
    { url: `${SITE}/`, lastModified: now, changeFrequency: 'hourly', priority: 1 },
    { url: `${SITE}/tenders`, lastModified: now, changeFrequency: 'hourly', priority: 0.9 },
    { url: `${SITE}/organizations`, lastModified: now, changeFrequency: 'weekly', priority: 0.6 },
    { url: `${SITE}/sources`, lastModified: now, changeFrequency: 'weekly', priority: 0.5 },
  ]

  for (const t of tenders?.items ?? []) {
    entries.push({
      url: `${SITE}/tenders/${t.public_code}`,
      lastModified: new Date(t.last_verified_at),
      changeFrequency: 'daily',
      priority: 0.8,
    })
  }
  for (const o of orgs?.items ?? []) {
    if (o.active_tenders === 0) continue
    entries.push({
      url: `${SITE}/organizations/${o.slug}`,
      changeFrequency: 'weekly',
      priority: 0.5,
    })
  }
  for (const c of cats?.items ?? []) {
    if (c.active_tenders === 0) continue
    entries.push({
      url: `${SITE}/tenders?category=${c.slug}`,
      changeFrequency: 'daily',
      priority: 0.4,
    })
  }
  return entries
}
