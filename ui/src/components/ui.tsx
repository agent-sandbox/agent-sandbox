import type { ReactNode } from 'react'

export function PageHeader({ title, subtitle, actions }: { title: string; subtitle?: ReactNode; actions?: ReactNode }) {
  return (
    <div className="mb-5 flex flex-wrap items-end justify-between gap-3">
      <div>
        <h1 className="text-2xl font-semibold">{title}</h1>
        {subtitle && <p className="mt-1 text-sm text-base-content/60">{subtitle}</p>}
      </div>
      {actions && <div className="flex items-center gap-2">{actions}</div>}
    </div>
  )
}

export function ErrorAlert({ error }: { error: unknown }) {
  if (!error) return null
  return (
    <div role="alert" className="alert alert-error alert-soft mb-4">
      <span>{error instanceof Error ? error.message : String(error)}</span>
    </div>
  )
}

export function Loading() {
  return (
    <div className="flex justify-center py-16">
      <span className="loading loading-spinner loading-md" />
    </div>
  )
}

export function Empty({ children }: { children: ReactNode }) {
  return <div className="py-12 text-center text-sm text-base-content/50">{children}</div>
}

export function Card({ title, actions, children, className = '' }: { title?: ReactNode; actions?: ReactNode; children: ReactNode; className?: string }) {
  return (
    <section className={`card   ${className}`}>
      <div className="card-body gap-3 p-1">
        {(title || actions) && (
          <div className="flex items-center justify-between gap-2">
            {title && <h2 className="card-title text-base">{title}</h2>}
            {actions}
          </div>
        )}
        {children}
      </div>
    </section>
  )
}

export function Stat({ label, value, hint, tone }: { label: string; value: ReactNode; hint?: ReactNode; tone?: 'warning' | 'error' | 'success' }) {
  const color = tone ? { warning: 'text-warning', error: 'text-error', success: 'text-success' }[tone] : ''
  return (
    <div className="rounded-box border border-base-content/10 bg-base-100 px-5 py-4">
      <div className="text-xs uppercase tracking-wide text-base-content/60">{label}</div>
      <div className={`mt-1 text-3xl font-semibold ${color}`}>{value}</div>
      {hint && <div className="mt-1 text-xs text-base-content/60">{hint}</div>}
    </div>
  )
}

// A labelled usage bar; turns warning/error as it fills up.
export function Meter({ label, percent, detail }: { label: string; percent: number; detail?: ReactNode }) {
  const p = Math.max(0, Math.min(100, percent))
  const tone = p >= 90 ? 'progress-error' : p >= 70 ? 'progress-warning' : 'progress-primary'
  return (
    <div>
      <div className="mb-1 flex justify-between text-xs">
        <span className="text-base-content/70">{label}</span>
        <span className="tabular-nums">
          {detail ? <span className="mr-2 text-base-content/50">{detail}</span> : null}
          {Math.round(percent)}%
        </span>
      </div>
      <progress className={`progress ${tone} h-1 w-full`} value={p} max={100} />
    </div>
  )
}

const STATE_TONE: Record<string, string> = {
  ready: 'badge-success',
  running: 'badge-success',
  pending: 'badge-info',
  creating: 'badge-info',
  cordoned: 'badge-warning',
  deleting: 'badge-warning',
  failed: 'badge-error',
  create: 'badge-success',
  delete: 'badge-error',
  cordon: 'badge-warning',
  uncordon: 'badge-info',
  cleanup: 'badge-ghost',
}

export function StateBadge({ state }: { state: string }) {
  return <span className={`badge badge-soft badge-sm ${STATE_TONE[state] ?? 'badge-ghost'}`}>{state}</span>
}

export function Mono({ children, className = '' }: { children: ReactNode; className?: string }) {
  return <span className={`font-mono text-xs ${className}`}>{children}</span>
}

export function JsonBlock({ value }: { value: unknown }) {
  return (
    <pre className="max-h-[32rem] overflow-auto rounded-box bg-base-200 p-4 text-xs leading-relaxed">
      {JSON.stringify(value, null, 2)}
    </pre>
  )
}

const TIP_PLACEMENT = { top: 'tooltip-top', bottom: 'tooltip-bottom', left: 'tooltip-left', right: 'tooltip-right' } as const

// Hover hint (daisyUI tooltip); use instead of the native title attribute.
export function Tooltip({ tip, placement = 'top', className = '', children }: { tip: string; placement?: keyof typeof TIP_PLACEMENT; className?: string; children: ReactNode }) {
  return (
    <span className={`tooltip ${TIP_PLACEMENT[placement]} ${className}`} data-tip={tip}>
      {children}
    </span>
  )
}
