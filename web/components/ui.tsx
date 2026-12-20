import Link from 'next/link'
import type { ReactNode } from 'react'
import {
  NOTICE_LABELS,
  STATUS_LABELS,
  closingLabel,
  daysUntil,
  formatDate,
  type TenderCard as TenderCardType,
} from '@/lib/api'

export function Nav({ active }: { active?: 'tenders' | 'organizations' | 'sources' }) {
  const items: Array<[string, string, 'tenders' | 'organizations' | 'sources']> = [
    ['/tenders', 'Tenders', 'tenders'],
    ['/organizations', 'Organizations', 'organizations'],
    ['/sources', 'Sources', 'sources'],
  ]
  return (
    <nav className="nav" aria-label="Primary">
      <a className="skip-link" href="#main-content">
        Skip to main content
      </a>
      <Link className="brand" href="/">
        <span className="mark" aria-hidden="true">
          <span />
        </span>
        TenderRadar
      </Link>
      <div className="nav-links">
        {items.map(([href, label, key]) => (
          <Link key={href} href={href} className={active === key ? 'nav-link on' : 'nav-link'}>
            {label}
          </Link>
        ))}
      </div>
      <div className="nav-right">
        <Link className="nav-link" href="/my-data">
          My data
        </Link>
        <Link className="nav-link" href="/alerts">
          Alerts
        </Link>
        <span className="scope-chip" title="Only organisations headquartered here are collected">
          Islamabad · Rawalpindi
        </span>
      </div>
    </nav>
  )
}

export function Badge({
  children,
  tone = 'neutral',
}: {
  children: ReactNode
  tone?: 'neutral' | 'ok' | 'warn' | 'info' | 'muted'
}) {
  return <span className={`badge ${tone}`}>{children}</span>
}

function statusTone(status: string): 'neutral' | 'ok' | 'warn' | 'info' | 'muted' {
  switch (status) {
    case 'open':
      return 'ok'
    case 'closing_soon':
      return 'warn'
    case 'upcoming':
      return 'info'
    case 'closed':
    case 'cancelled':
      return 'muted'
    default:
      return 'neutral'
  }
}

export function TenderRow({ t }: { t: TenderCardType }) {
  const days = daysUntil(t.closing_date)
  return (
    <Link href={`/tenders/${t.public_code}`} className="tender-row">
      <div className="tender-main">
        <div className="tender-badges">
          <Badge tone={statusTone(t.status)}>{STATUS_LABELS[t.status] ?? t.status}</Badge>
          <Badge>{NOTICE_LABELS[t.notice_type] ?? t.notice_type}</Badge>
          {t.closing_precision === 'unknown' && t.notice_type !== 'extension' ? (
            <Badge tone="muted">No published deadline</Badge>
          ) : null}
        </div>
        <h2 className="tender-title">{t.title}</h2>
        <p className="tender-meta">
          <span>{t.organization.name}</span>
          <span className="dot-sep" aria-hidden="true">
            ·
          </span>
          <span className="muted">HQ {t.organization.hq_city}</span>
          {t.project_location ? (
            <>
              <span className="dot-sep" aria-hidden="true">
                ·
              </span>
              <span className="muted">Project: {t.project_location}</span>
            </>
          ) : null}
        </p>
      </div>
      <div className="tender-side">
        <span className="code">{t.public_code}</span>
        <span className="closing">
          <strong>{closingLabel(t)}</strong>
          {days !== null && days >= 0 && t.status !== 'closed' ? (
            <small>{days === 0 ? 'closes today' : `${days} day${days === 1 ? '' : 's'} left`}</small>
          ) : (
            <small className="muted">published {formatDate(t.publication_date)}</small>
          )}
        </span>
      </div>
    </Link>
  )
}

export function EmptyState({
  title,
  hint,
  action,
}: {
  title: string
  hint: string
  action?: ReactNode
}) {
  return (
    <div className="empty">
      <div className="empty-mark" aria-hidden="true" />
      <h2>{title}</h2>
      <p className="muted">{hint}</p>
      {action}
    </div>
  )
}

export function Disclaimer() {
  return (
    <div className="disclaimer">
      <strong>Independent service.</strong> TenderRadar is not affiliated with PPRA or any government
      agency. Always verify notices, corrigenda and submission requirements on the official portal
      before bidding.
    </div>
  )
}

export function Kpi({
  label,
  value,
  hint,
}: {
  label: string
  value: number | string
  hint?: string
}) {
  return (
    <div className="kpi">
      <span className="kpi-label">{label}</span>
      <span className="kpi-value">{value}</span>
      {hint ? <span className="kpi-hint">{hint}</span> : null}
    </div>
  )
}
