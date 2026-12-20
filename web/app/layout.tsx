import type { Metadata, Viewport } from 'next'
import './globals.css'

// Every relative URL in a page's metadata (canonical, og:image, sitemap entries)
// is resolved against this, so a crawler is handed an absolute canonical URL.
// Without it Next emits <link rel="canonical" href="/tenders/TR-000733"> and
// Lighthouse (rightly) refuses to call that a valid canonical.
const SITE = process.env.NEXT_PUBLIC_SITE_URL ?? 'https://tenderradar.pk'

export const metadata: Metadata = {
  metadataBase: new URL(SITE),
  title: 'TenderRadar — Find Opportunities. Stay Ahead.',
  description:
    'Procurement intelligence for tenders issued by organizations headquartered in Islamabad and Rawalpindi. Normalised, de-duplicated and linked to the official source.',
  robots: { index: true, follow: true },
}

export const viewport: Viewport = {
  themeColor: '#080D18',
  width: 'device-width',
  initialScale: 1,
}

export default function RootLayout({ children }: { children: React.ReactNode }) {
  return (
    <html lang="en" data-theme="dark">
      <body>{children}</body>
    </html>
  )
}
