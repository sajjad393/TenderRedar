import type { MetadataRoute } from 'next'

const SITE = process.env.NEXT_PUBLIC_SITE_URL ?? 'https://tenderradar.pk'

export default function robots(): MetadataRoute.Robots {
  return {
    rules: [
      { userAgent: '*', allow: '/', disallow: ['/api/'] },
      // Our own crawler identifies itself; it never touches the site.
      { userAgent: 'TenderRadarBot', allow: '/' },
    ],
    sitemap: `${SITE}/sitemap.xml`,
  }
}
