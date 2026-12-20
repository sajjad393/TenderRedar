import { ImageResponse } from 'next/og'
import { getTender } from '@/lib/api'

export const alt = 'TenderRadar — tender notice'
export const size = { width: 1200, height: 630 }
export const contentType = 'image/png'

/**
 * A shared tender should look like a tender, not like a generic link. This card
 * is rendered from the same API the page is, so the deadline on the image is
 * the deadline on the page (spec §7.6: OG images).
 */
export default async function Image({ params }: { params: Promise<{ key: string }> }) {
  const { key } = await params
  const tender = await getTender(key)

  const title = tender?.title ?? 'Tender notice'
  const org = tender?.organization?.name ?? 'TenderRadar'
  const code = tender?.public_code ?? ''
  // Rendered in PKT because that is the deadline the notice actually states;
  // a card that shows the reader their own timezone would be misleading.
  const closing = tender?.closing_date
    ? `${new Date(tender.closing_date).toLocaleString('en-GB', {
        timeZone: 'Asia/Karachi',
        day: '2-digit',
        month: 'short',
        year: 'numeric',
        hour: '2-digit',
        minute: '2-digit',
        hour12: false,
      })} PKT`
    : 'Closing date not published'
  const precision = tender?.closing_precision && tender.closing_precision !== 'exact'
    ? ` (${tender.closing_precision.replace(/_/g, ' ')})`
    : ''

  return new ImageResponse(
    (
      <div
        style={{
          width: '100%',
          height: '100%',
          display: 'flex',
          flexDirection: 'column',
          justifyContent: 'space-between',
          padding: 64,
          background: 'linear-gradient(140deg, #070b14 0%, #0d1526 55%, #0a2018 100%)',
          color: '#e6edf7',
          fontFamily: 'sans-serif',
        }}
      >
        <div style={{ display: 'flex', alignItems: 'center', gap: 18 }}>
          <div
            style={{
              width: 44,
              height: 44,
              borderRadius: 14,
              background: 'linear-gradient(135deg,#477bff,#16d6a2)',
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'center',
              fontSize: 24,
            }}
          >
            ◎
          </div>
          <div style={{ fontSize: 30, fontWeight: 700, letterSpacing: -0.5 }}>TenderRadar</div>
          <div style={{ marginLeft: 'auto', fontSize: 24, color: '#8ea0bd' }}>{code}</div>
        </div>

        <div style={{ display: 'flex', flexDirection: 'column', gap: 22 }}>
          <div style={{ fontSize: 54, fontWeight: 800, lineHeight: 1.15, letterSpacing: -1.4 }}>
            {title.length > 150 ? `${title.slice(0, 147)}…` : title}
          </div>
          <div style={{ fontSize: 30, color: '#9db0cc' }}>{org}</div>
        </div>

        <div style={{ display: 'flex', alignItems: 'center', gap: 22 }}>
          <div
            style={{
              display: 'flex',
              padding: '14px 24px',
              borderRadius: 999,
              background: 'rgba(22,214,162,0.14)',
              border: '1px solid rgba(22,214,162,0.4)',
              color: '#62f0c4',
              fontSize: 26,
            }}
          >
            {closing}
            {precision}
          </div>
          <div style={{ marginLeft: 'auto', fontSize: 24, color: '#7d8ba6' }}>
            Islamabad · Rawalpindi procurement
          </div>
        </div>
      </div>
    ),
    size,
  )
}
