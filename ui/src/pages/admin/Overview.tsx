import { Link } from 'react-router-dom'

import { Card, Empty, ErrorAlert, Loading, Meter, PageHeader, Stat, StateBadge } from '../../components/ui'
import { formatMiB, formatMilli, relativeTime } from '../../lib/format'
import { useSandboxes, useScaler } from '../../lib/queries'
import type { LeaderInfo, LifecycleScan, PoolStatus } from '../../lib/types'

function LeaderCard({ info, scan }: { info?: LeaderInfo; scan?: LifecycleScan }) {
  if (!info && !scan) return null
  return (
    <div className="mb-6 flex flex-wrap gap-x-8 gap-y-1 rounded-box border border-base-content/10 bg-base-100 px-5 py-3 text-xs">
      {info && (
        <span>
          <span className="text-base-content/60">Leader </span>
          <span className="font-mono">{info.holder || 'none'}</span>
          {info.since && <span className="text-base-content/60"> · since {relativeTime(info.since)}</span>}
          <span className="text-base-content/60"> · {info.transitions} changes</span>
        </span>
      )}
      {scan && (
        <span>
          <span className="text-base-content/60">Last timeout scan </span>
          {relativeTime(scan.at)} · {scan.records} sandboxes checked
          {scan.timedOut + scan.idleDeleted > 0 && ` · ${scan.timedOut} expired, ${scan.idleDeleted} idle deleted`}
          {scan.failed > 0 && <span className="text-error"> · {scan.failed} failed</span>}
        </span>
      )}
    </div>
  )
}

const WORKER_STATES = ['ready', 'pending', 'cordoned', 'failed', 'deleting'] as const

function PoolCard({ pool }: { pool: PoolStatus }) {
  const w = pool.workers
  const unmanaged = pool.plan?.startsWith('not managed')
  return (
    <Card className="card-border bg-base-100 border-base-content/10 p-5"
      title={
        <span className="flex items-center gap-2">
          {pool.name}
          {unmanaged && <span className="badge badge-warning badge-soft badge-sm">unmanaged</span>}
        </span>
      }
      actions={
        <Link className="link link-hover text-xs" to="/admin/workers">
          Workers →
        </Link>
      }
    >
      <div className="flex flex-wrap gap-1.5 text-xs">
        {WORKER_STATES.filter((s) => w[s] > 0).map((s) => (
          <span key={s} className="flex items-center gap-1">
            <StateBadge state={s} /> {w[s]}
          </span>
        ))}
        {w.outdated > 0 && <span className="badge badge-warning badge-soft badge-sm">{w.outdated} outdated</span>}
        {w.total === 0 && <span className="text-base-content/50">no workers</span>}
      </div>

      <div className="space-y-3">
        <Meter
          label="CPU"
          percent={pool.utilizationPercent.cpu}
          detail={`${formatMilli(pool.allocated.cpuMilli)} / ${formatMilli(pool.capacity.cpuMilli)} cores`}
        />
        <Meter
          label="Memory"
          percent={pool.utilizationPercent.memory}
          detail={`${formatMiB(pool.allocated.memoryMiB)} / ${formatMiB(pool.capacity.memoryMiB)}`}
        />
        <Meter
          label="Sandboxes"
          percent={pool.utilizationPercent.sandboxes}
          detail={`${pool.allocated.sandboxes} / ${pool.capacity.sandboxes}`}
        />
      </div>

      <dl className="grid grid-cols-2 gap-x-4 gap-y-1 text-xs">
        <dt className="text-base-content/60">Desired workers</dt>
        <dd>
          {pool.desiredWorkers}
          {pool.desiredReason && <span className="text-base-content/50"> · {pool.desiredReason}</span>}
        </dd>
        <dt className="text-base-content/60">Next action</dt>
        <dd>{pool.plan ?? '—'}</dd>
        <dt className="text-base-content/60">Range</dt>
        <dd>
          {pool.config?.minWorkers ?? '—'} – {pool.config?.maxWorkers ?? '—'}
        </dd>
        {pool.waiting.sandboxes + pool.waiting.cpuMilli > 0 && (
          <>
            <dt className="text-warning">Waiting for capacity</dt>
            <dd className="text-warning">
              {formatMilli(pool.waiting.cpuMilli)} cores, {formatMiB(pool.waiting.memoryMiB)}
            </dd>
          </>
        )}
      </dl>
    </Card>
  )
}

export default function Overview() {
  const scaler = useScaler()
  const running = useSandboxes({ page: 1, pageSize: 1, state: 'running' })
  const creating = useSandboxes({ page: 1, pageSize: 1, state: 'creating' })

  if (scaler.isPending) return <Loading />
  const s = scaler.data
  const pools = s?.pools ?? []
  const sum = (k: keyof PoolStatus['workers']) => pools.reduce((a, p) => a + p.workers[k], 0)
  const failed = sum('failed')
  const outdated = sum('outdated')

  return (
    <>
      <PageHeader title="Overview" subtitle="Worker pools and sandboxes at a glance" />
      <ErrorAlert error={scaler.error} />
      {s && (
        <>
          <div className="mb-6 grid grid-cols-2 gap-3 lg:grid-cols-5 ">
            <Stat label="Sandboxes running" value={running.data?.total ?? '—'} hint={`${creating.data?.total ?? 0} creating`} />
            <Stat label="Workers ready" value={`${sum('ready')} / ${sum('total')}`} hint={`${sum('pending')} pending`} />
            <Stat label="Failed workers" value={failed} tone={failed > 0 ? 'error' : undefined} hint={outdated > 0 ? `${outdated} outdated` : undefined} />
            <Stat label="Pools" value={pools.length} />
            <Stat label="WorkerScaler" value={s.enabled ? 'On' : 'Off'} tone={s.enabled ? 'success' : 'warning'} />
          </div>

          <LeaderCard info={s.leaderInfo} scan={s.lifecycleScan} />

          {pools.length === 0 ? (
            <Empty>No pools configured.</Empty>
          ) : (
            <div className="grid gap-4 lg:grid-cols-2 xl:grid-cols-3">
              {pools.map((p) => (
                <PoolCard key={p.name} pool={p} />
              ))}
            </div>
          )}
        </>
      )}
    </>
  )
}
