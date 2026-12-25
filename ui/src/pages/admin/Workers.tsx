import { type ReactNode, useEffect, useRef, useState } from 'react'

import { Card, Empty, ErrorAlert, JsonBlock, Loading, Meter, Mono, PageHeader, StateBadge, Tooltip } from '../../components/ui'
import { formatBytes, formatMiB, formatMilli, formatTime, relativeTime } from '../../lib/format'
import { useSandboxes, useScaler, useWorkerMetrics } from '../../lib/queries'
import type { AdminWorkerMetrics, PoolStatus, WorkerInfo, WorkerMetrics } from '../../lib/types'

const STATES = ['ready', 'pending', 'cordoned', 'failed', 'deleting'] as const

// Left edge colour of a Worker tile, by state.
const EDGE: Record<string, string> = {
  ready: 'border-success',
  pending: 'border-info',
  cordoned: 'border-warning',
  deleting: 'border-warning',
  failed: 'border-error',
}

const pct = (a: number, b: number) => (b > 0 ? (a / b) * 100 : 0)

const rate = (bps: number) => `${formatBytes(bps)}/s`

const UNSCHEDULABLE_TIP: Record<string, string> = {
  MemoryPressure: 'Its sandboxes have used almost all memory. It takes new sandboxes again once memory is free',
}

// Why a Worker takes no new sandboxes for now, one badge per reason.
function UnschedulableBadges({ reasons }: { reasons?: string[] }) {
  return reasons?.map((r) => (
    <Tooltip key={r} tip={UNSCHEDULABLE_TIP[r] ?? 'It takes no new sandboxes for now'}>
      <span className="badge badge-warning badge-soft badge-xs">{r}</span>
    </Tooltip>
  ))
}

// Used CPU, memory and disk of a Worker, from its latest sample.
function UsageMeters({ m }: { m: WorkerMetrics }) {
  return (
    <>
      {m.cpu && (
        <Meter label="CPU" percent={pct(m.cpu.usedMilli, m.cpu.limitMilli)} detail={`${formatMilli(m.cpu.usedMilli)} / ${formatMilli(m.cpu.limitMilli)}`} />
      )}
      {m.memory && (
        <Meter label="Memory" percent={pct(m.memory.usedBytes, m.memory.limitBytes)} detail={`${formatBytes(m.memory.usedBytes)} / ${formatBytes(m.memory.limitBytes)}`} />
      )}
      {m.disk && (
        <Meter label="Node disk" percent={pct(m.disk.usedBytes, m.disk.totalBytes)} detail={`${formatBytes(m.disk.usedBytes)} / ${formatBytes(m.disk.totalBytes)}`} />
      )}
    </>
  )
}

function UsageDetails({ usage }: { usage?: AdminWorkerMetrics }) {
  if (!usage) return <div className="text-xs text-base-content/50">No usage reported yet.</div>
  const m = usage.metrics
  if (!m) return <div className="text-xs text-error">{usage.error ?? 'No usage reported.'}</div>
  const facts: [string, ReactNode][] = []
  if (m.cpu) {
    facts.push(['Sandboxes CPU', `${formatMilli(m.cpu.sandboxesUsedMilli)} / ${formatMilli(m.cpu.sandboxesLimitMilli)}`])
    facts.push(['Sandboxes CPU throttled', <span key="t" className={m.cpu.sandboxesThrottledPct >= 10 ? 'text-warning' : ''}>{m.cpu.sandboxesThrottledPct}% of periods</span>])
  }
  if (m.memory) {
    facts.push(['Sandboxes memory', `${formatBytes(m.memory.sandboxesUsedBytes)} / ${formatBytes(m.memory.sandboxesLimitBytes)}`])
    facts.push(['Page cache', formatBytes(m.memory.cacheBytes)])
  }
  if (m.disk) {
    facts.push(['Image cache', `${formatBytes(m.disk.imageCacheBytes)} / ${formatBytes(m.disk.imageCacheMaxBytes)}`])
    facts.push(['Writable layers', formatBytes(m.disk.sandboxesUsedBytes)])
    facts.push(['Disk available', formatBytes(m.disk.availableBytes)])
    facts.push(['Inodes', `${m.disk.inodesUsed.toLocaleString()} / ${m.disk.inodesTotal.toLocaleString()}`])
  }
  if (m.network) {
    facts.push(['Network in', rate(m.network.rxBytesPerSec)])
    facts.push(['Network out', rate(m.network.txBytesPerSec)])
  }
  if (m.pressure) {
    const p = m.pressure
    facts.push(['Pressure (some / full, 10 s)', <span key="p" className="tabular-nums">cpu {p.cpu.some}/{p.cpu.full}% · mem {p.memory.some}/{p.memory.full}% · io {p.io.some}/{p.io.full}%</span>])
  }
  facts.push(['Sandboxes', `${m.sandboxes.running} running${m.sandboxes.creating ? `, ${m.sandboxes.creating} creating` : ''}`])
  facts.push(['Workerlet heap', `${formatBytes(m.workerlet.heapBytes)}${m.workerlet.goMemoryLimitBytes ? ` / ${formatBytes(m.workerlet.goMemoryLimitBytes)}` : ''}`])
  facts.push(['Workerlet', `${m.workerlet.goroutines} goroutines · ${m.workerlet.openFDs}${m.workerlet.maxFDs ? ` / ${m.workerlet.maxFDs}` : ''} files`])
  return (
    <>
      <div className="grid gap-3 sm:grid-cols-3">
        <UsageMeters m={m} />
      </div>
      <dl className="mt-3 grid grid-cols-2 gap-x-6 gap-y-2 text-sm sm:grid-cols-3">
        {facts.map(([k, v]) => (
          <div key={k}>
            <dt className="text-xs text-base-content/50">{k}</dt>
            <dd>{v}</dd>
          </div>
        ))}
      </dl>
      <p className="mt-1 text-xs text-base-content/50">
        Sampled <Tooltip tip={formatTime(m.timestamp)}>{relativeTime(m.timestamp)}</Tooltip>; CPU and network are averages over the last 10 s. Memory is the working set. Node disk is shared with other Pods on the node.
      </p>
    </>
  )
}

function ImageList({ worker }: { worker: WorkerInfo }) {
  const images = worker.images ?? []
  const skipped = worker.imageCache?.skipped ?? []
  const c = worker.imageCache
  return (
    <>
      {c && <Meter label="Cache" percent={pct(c.usedBytes, c.maxBytes)} detail={`${formatBytes(c.usedBytes)} / ${formatBytes(c.maxBytes)}`} />}
      <div className="mt-3 max-h-80 overflow-auto rounded-box border border-base-content/10">
        {images.length === 0 && skipped.length === 0 && <Empty>No images cached.</Empty>}
        <ul className="divide-y divide-base-200">
          {images.map((img, i) => (
            <li key={img} className="flex items-center gap-3 px-3 py-2">
              <span className="w-6 text-right text-xs tabular-nums text-base-content/40">{i + 1}</span>
              <Mono className="break-all">{img}</Mono>
            </li>
          ))}
          {skipped.map((img) => (
            <li key={`skipped-${img}`} className="flex items-center gap-3 px-3 py-2">
              <span className="w-6" />
              <Mono className="break-all text-base-content/60">{img}</Mono>
              <Tooltip tip="Not pre-pulled: the cache is at its cap" placement="left" className="ml-auto shrink-0">
                <span className="badge badge-warning badge-soft badge-xs">skipped</span>
              </Tooltip>
            </li>
          ))}
        </ul>
      </div>
      <p className="mt-1 text-xs text-base-content/50">
        Most recently used first{images.length >= 50 ? '; the Worker reports the first 50 only' : ''}.
      </p>
    </>
  )
}

function WorkerSandboxes({ worker }: { worker: string }) {
  const { data, error, isPending } = useSandboxes({ page: 1, pageSize: 20, worker })
  if (isPending) return <Loading />
  if (error) return <ErrorAlert error={error} />
  const items = data?.items ?? []
  if (items.length === 0) return <Empty>No sandboxes.</Empty>
  return (
    <div className="max-h-72 overflow-auto rounded-box border border-base-content/10">
      <table className="table table-xs whitespace-nowrap">
        <thead>
          <tr><th>Sandbox</th><th>Template</th><th>Key</th><th>State</th><th>Started</th></tr>
        </thead>
        <tbody>
          {items.map((sb) => (
            <tr key={sb.sandboxID}>
              <td><Mono>{sb.sandboxID}</Mono></td>
              <td>{sb.template}</td>
              <td>{sb.keyName}</td>
              <td><StateBadge state={sb.state} /></td>
              <td><Tooltip tip={formatTime(sb.startedAt)} placement="left">{relativeTime(sb.startedAt)}</Tooltip></td>
            </tr>
          ))}
        </tbody>
      </table>
      {(data?.total ?? 0) > items.length && (
        <div className="px-3 py-2 text-xs text-base-content/50">
          Showing {items.length} of {data?.total}; filter by this Worker on the Sandboxes page for all.
        </div>
      )}
    </div>
  )
}

function WorkerDialog({ worker, usage, pool, focusImages, onClose }: { worker: WorkerInfo; usage?: AdminWorkerMetrics; pool: string; focusImages: boolean; onClose: () => void }) {
  const imagesRef = useRef<HTMLElement>(null)
  useEffect(() => {
    if (focusImages) imagesRef.current?.scrollIntoView({ block: 'start' })
  }, [focusImages])
  const a = worker.allocated
  const cap = worker.allocatable
  const facts: [string, ReactNode][] = [
    ['Pool', pool],
    ['State', <span key="s" className="inline-flex flex-wrap items-center gap-1"><StateBadge state={worker.state} /><UnschedulableBadges reasons={worker.unschedulableReasons} /></span>],
    ['Node', <Mono key="n">{worker.node ?? '—'}</Mono>],
    ['Created', <Tooltip key="c" tip={relativeTime(worker.created)}>{formatTime(worker.created)}</Tooltip>],
    ['Template', <span key="t"><Mono>{worker.templateHash ?? '—'}</Mono>{worker.outdated && <span className="badge badge-warning badge-soft badge-xs ml-1">outdated</span>}</span>],
    ['Restarts', <span key="r" className={(worker.restarts ?? 0) > 0 ? 'text-warning' : ''}>{worker.restarts ?? 0}</span>],
    ['Empty for', worker.emptyFor ?? '—'],
  ]
  return (
    <dialog className="modal modal-open" onClose={onClose}>
      <div className="modal-box max-w-3xl">
        <div className="flex items-start justify-between gap-2">
          <div>
            <h3 className="font-mono text-lg font-semibold">{worker.name}</h3>
            <p className="text-sm text-base-content/60">Worker details</p>
          </div>
          <button className="btn btn-ghost btn-sm btn-square" onClick={onClose} aria-label="Close">✕</button>
        </div>

        <dl className="mt-4 grid grid-cols-2 gap-x-6 gap-y-2 text-sm sm:grid-cols-3">
          {facts.map(([k, v]) => (
            <div key={k}>
              <dt className="text-xs text-base-content/50">{k}</dt>
              <dd>{v}</dd>
            </div>
          ))}
        </dl>

        <section className="mt-5">
          <h4 className="mb-2 text-sm font-semibold">Allocation</h4>
          {a && cap ? (
            <div className="grid gap-3 sm:grid-cols-3">
              <Meter label="CPU" percent={pct(a.cpuMilli, cap.cpuMilli)} detail={`${formatMilli(a.cpuMilli)} / ${formatMilli(cap.cpuMilli)}`} />
              <Meter label="Memory" percent={pct(a.memoryMiB, cap.memoryMiB)} detail={`${formatMiB(a.memoryMiB)} / ${formatMiB(cap.memoryMiB)}`} />
              <Meter label="Sandboxes" percent={pct(a.sandboxes, cap.sandboxes)} detail={`${a.sandboxes} / ${cap.sandboxes}`} />
            </div>
          ) : (
            <div className="text-xs text-base-content/50">No capacity reported yet.</div>
          )}
        </section>

        <section className="mt-5">
          <h4 className="mb-2 text-sm font-semibold">Usage</h4>
          <UsageDetails usage={usage} />
        </section>

        <section className="mt-5 scroll-mt-4" ref={imagesRef}>
          <h4 className="mb-2 text-sm font-semibold">Cached images</h4>
          <ImageList worker={worker} />
        </section>

        <section className="mt-5">
          <h4 className="mb-2 text-sm font-semibold">Sandboxes</h4>
          <WorkerSandboxes worker={worker.name} />
        </section>

        <details className="mt-5">
          <summary className="cursor-pointer text-sm text-base-content/60">Raw status</summary>
          <div className="mt-2"><JsonBlock value={worker} /></div>
        </details>
      </div>
      <div className="modal-backdrop" onClick={onClose} />
    </dialog>
  )
}

function WorkerTile({ w, usage, onOpen }: { w: WorkerInfo; usage?: AdminWorkerMetrics; onOpen: (images: boolean) => void }) {
  const a = w.allocated
  const cap = w.allocatable
  const n = w.images?.length ?? 0
  const skipped = w.imageCache?.skipped?.length ?? 0
  return (
    <div className={`rounded-box border border-base-content/10 bg-base-100 p-4 ${EDGE[w.state] ?? 'border-base-content/10'}`}>
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <Tooltip tip="Worker details" className="block max-w-full">
            <button className="link link-hover link-primary block max-w-full truncate text-left font-mono text-xs font-semibold" onClick={() => onOpen(false)}>
              {w.name}
            </button>
          </Tooltip>
          <Mono className="block truncate text-base-content/50">{w.node ?? '—'}</Mono>
        </div>
        <div className="flex shrink-0 items-center gap-1">
          {w.outdated && (
            <Tooltip tip={`template ${w.templateHash ?? '—'}`}>
              <span className="badge badge-warning badge-soft badge-xs">outdated</span>
            </Tooltip>
          )}
          <StateBadge state={w.state} />
        </div>
      </div>
      {!!w.unschedulableReasons?.length && (
        <div className="mt-2 flex flex-wrap gap-1">
          <UnschedulableBadges reasons={w.unschedulableReasons} />
        </div>
      )}

      <div className="mt-3 text-[0.65rem] font-semibold uppercase tracking-wide text-base-content/40">Allocated</div>
      {a && cap ? (
        <div className="mt-1 space-y-2">
          <Meter label="CPU" percent={pct(a.cpuMilli, cap.cpuMilli)} detail={`${formatMilli(a.cpuMilli)} / ${formatMilli(cap.cpuMilli)}`} />
          <Meter label="Memory" percent={pct(a.memoryMiB, cap.memoryMiB)} detail={`${formatMiB(a.memoryMiB)} / ${formatMiB(cap.memoryMiB)}`} />
          <Meter label="Sandboxes" percent={pct(a.sandboxes, cap.sandboxes)} detail={`${a.sandboxes} / ${cap.sandboxes}`} />
        </div>
      ) : (
        <div className="mt-1 text-xs text-base-content/50">No capacity reported yet.</div>
      )}

      <div className="mt-3 text-[0.65rem] font-semibold uppercase tracking-wide text-base-content/40">Used</div>
      {usage?.metrics ? (
        <div className="mt-1 space-y-2">
          <UsageMeters m={usage.metrics} />
        </div>
      ) : (
        <div className="mt-1 truncate text-xs text-base-content/50" title={usage?.error}>{usage?.error ? `No usage: ${usage.error}` : 'No usage reported yet.'}</div>
      )}

      <div className="mt-3 flex flex-wrap items-center gap-x-3 gap-y-1 border-t border-base-content/10 pt-2 text-xs text-base-content/60">
        <Tooltip tip="Cached images">
          <button className="link link-hover link-secondary tabular-nums" onClick={() => onOpen(true)}>
            {w.imageCache ? `${formatBytes(w.imageCache.usedBytes)} · ` : ''}
            {n} image{n === 1 ? '' : 's'}
            {skipped > 0 && <span className="ml-1 text-warning">({skipped} skipped)</span>}
          </button>
        </Tooltip>
        {w.created && <Tooltip tip={`Created ${formatTime(w.created)}`}>created {relativeTime(w.created)}</Tooltip>}
        {w.emptyFor && <Tooltip tip="Empty for">idle {w.emptyFor}</Tooltip>}
        {(w.restarts ?? 0) > 0 && <span className="text-warning">{w.restarts} restarts</span>}
      </div>
    </div>
  )
}

function PoolSection({ pool, usage, onOpen }: { pool: PoolStatus; usage: Map<string, AdminWorkerMetrics>; onOpen: (w: WorkerInfo, images: boolean) => void }) {
  const list = pool.workerList ?? []
  const unmanaged = pool.plan?.startsWith('not managed')
  return (
    <Card
      title={
        <span className="flex flex-wrap items-center gap-2">
          {pool.name}
          {unmanaged && <span className="badge badge-warning badge-soft badge-sm">unmanaged</span>}
          <span className="text-xs font-normal text-base-content/60">
            {pool.workers.ready}/{pool.workers.total} ready · template <Mono>{pool.templateHash ?? '—'}</Mono>
          </span>
        </span>
      }
      actions={
        <div className="flex flex-wrap gap-1.5 text-xs">
          {STATES.filter((s) => pool.workers[s] > 0).map((s) => (
            <span key={s} className="flex items-center gap-1">
              <StateBadge state={s} /> {pool.workers[s]}
            </span>
          ))}
        </div>
      }
    >
      {list.length === 0 ? (
        <Empty>No workers.</Empty>
      ) : (
        <div className="grid grid-cols-1 gap-3 md:grid-cols-2 xl:grid-cols-3 2xl:grid-cols-4">
          {list.map((w) => (
            <WorkerTile key={w.name} w={w} usage={usage.get(w.name)} onOpen={(images) => onOpen(w, images)} />
          ))}
        </div>
      )}
    </Card>
  )
}

export default function Workers() {
  const { data, error, isPending } = useScaler()
  const metrics = useWorkerMetrics()
  const usage = new Map((metrics.data ?? []).map((u) => [u.worker, u]))
  const [selected, setSelected] = useState<{ name: string; images: boolean } | null>(null)
  if (isPending) return <Loading />
  const actions = data?.recentActions ?? []
  // Look the Worker up on every refresh so the dialog shows live data.
  const pool = selected ? data?.pools.find((p) => p.workerList?.some((w) => w.name === selected.name)) : undefined
  const worker = pool?.workerList?.find((w) => w.name === selected?.name)

  return (
    <>
      <PageHeader title="Workers" subtitle="Worker state, allocation, usage, image cache and scaling activity, by pool" />
      <ErrorAlert error={error} />
      <div className="space-y-4">
        {data?.pools.map((p) => <PoolSection key={p.name} pool={p} usage={usage} onOpen={(w, images) => setSelected({ name: w.name, images })} />)}

        <Card className="border-base-content/10" title="Recent scaling actions" actions={<span className="text-xs text-base-content/50">last {actions.length} of 100</span>}>
          {actions.length === 0 && <Empty>No actions yet.</Empty>}
          {actions.length > 0 && (
            <div className="overflow-x-auto">
              <table className="table table-sm">
                <thead>
                  <tr><th>Time</th><th>Pool</th><th>Action</th><th>Worker</th><th>Reason</th></tr>
                </thead>
                <tbody>
                  {[...actions].reverse().map((a, i) => (
                    <tr key={i}>
                      <td className="whitespace-nowrap"><Tooltip tip={formatTime(a.time)} placement="right">{relativeTime(a.time)}</Tooltip></td>
                      <td>{a.pool}</td>
                      <td><StateBadge state={a.kind} /></td>
                      <td><Mono>{a.worker ?? '—'}</Mono></td>
                      <td>
                        {a.reason}
                        {a.error && <span className="ml-2 text-error">{a.error}</span>}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </Card>
      </div>
      {worker && pool && selected && (
        <WorkerDialog worker={worker} usage={usage.get(worker.name)} pool={pool.name} focusImages={selected.images} onClose={() => setSelected(null)} />
      )}
    </>
  )
}
