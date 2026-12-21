import { useMutation, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'

import { ErrorAlert, Empty, Loading, Mono, PageHeader, StateBadge, Card, Tooltip } from '../../components/ui'
import { adminApi } from '../../lib/admin-api'
import { formatMiB, formatMilli, formatTime, isPermanent, relativeTime } from '../../lib/format'
import { useSandboxes } from '../../lib/queries'
import type { AdminSandbox, SandboxFilter } from '../../lib/types'

const PAGE_SIZE = 30

function Detail({ sb, onClose }: { sb: AdminSandbox | null; onClose: () => void }) {
  const qc = useQueryClient()
  const [confirm, setConfirm] = useState(false)
  const del = useMutation({
    mutationFn: (id: string) => adminApi.deleteSandbox(id),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ['sandboxes'] })
      setConfirm(false)
      onClose()
    },
  })
  if (!sb) return null
  const r = sb.resources
  const rows: [string, React.ReactNode][] = [
    ['Sandbox ID', <Mono key="i">{sb.sandboxID}</Mono>],
    ['State', <StateBadge key="s" state={sb.state} />],
    ['API key', sb.keyName],
    ['Template', sb.template],
    ['Image', <Mono key="im">{sb.image ?? '—'}</Mono>],
    ['Worker', <Mono key="w">{sb.worker}</Mono>],
    ['Started', formatTime(sb.startedAt)],
    ['Expires', isPermanent(sb.endAt) || !sb.endAt ? 'never' : `${formatTime(sb.endAt)} (${relativeTime(sb.endAt)})`],
    ['Last active', sb.lastActiveAt ? `${formatTime(sb.lastActiveAt)} (${relativeTime(sb.lastActiveAt)})` : '—'],
    ['Idle timeout', sb.idleTimeoutSeconds ? `${sb.idleTimeoutSeconds}s` : 'off'],
    ['CPU (req / limit)', r ? `${formatMilli(r.cpuRequestMilli)} / ${formatMilli(r.cpuLimitMilli)} cores` : '—'],
    ['Memory (req / limit)', r ? `${formatMiB(r.memoryRequestMiB)} / ${formatMiB(r.memoryLimitMiB)}` : '—'],
    ['Disk limit', r?.ephemeralStorageLimitMiB ? formatMiB(r.ephemeralStorageLimitMiB) : '—'],
  ]
  return (
    <div className="modal modal-open" onClick={onClose}>
      <div className="modal-box max-w-2xl" onClick={(e) => e.stopPropagation()}>
        <h3 className="mb-4 text-lg font-semibold">Sandbox</h3>
        <dl className="grid grid-cols-[10rem_1fr] gap-x-4 gap-y-2 text-sm">
          {rows.map(([k, v]) => (
            <div key={k} className="contents">
              <dt className="text-base-content/60">{k}</dt>
              <dd className="min-w-0 break-all">{v}</dd>
            </div>
          ))}
          <dt className="text-base-content/60">Metadata</dt>
          <dd>
            {sb.metadata && Object.keys(sb.metadata).length > 0 ? (
              <div className="flex flex-wrap gap-1">
                {Object.entries(sb.metadata).map(([k, v]) => (
                  <span key={k} className="badge badge-ghost badge-sm font-mono">{k}={v}</span>
                ))}
              </div>
            ) : '—'}
          </dd>
        </dl>
        <ErrorAlert error={del.error} />
        <div className="modal-action">
          {confirm ? (
            <>
              <span className="mr-auto self-center text-sm text-error">Force-delete this sandbox?</span>
              <button className="btn btn-sm" onClick={() => setConfirm(false)}>Cancel</button>
              <button className="btn btn-sm btn-error" disabled={del.isPending} onClick={() => del.mutate(sb.sandboxID)}>
                {del.isPending && <span className="loading loading-spinner loading-xs" />}Delete
              </button>
            </>
          ) : (
            <>
              <button className="btn btn-sm btn-error btn-outline mr-auto" onClick={() => setConfirm(true)}>Delete…</button>
              <button className="btn btn-sm" onClick={onClose}>Close</button>
            </>
          )}
        </div>
      </div>
    </div>
  )
}

export default function Sandboxes() {
  const [filter, setFilter] = useState<Omit<SandboxFilter, 'page' | 'pageSize'>>({})
  const [draft, setDraft] = useState(filter)
  const [page, setPage] = useState(1)
  const [selected, setSelected] = useState<AdminSandbox | null>(null)

  const q = useSandboxes({ ...filter, page, pageSize: PAGE_SIZE })
  const total = q.data?.total ?? 0
  const pages = Math.max(1, Math.ceil(total / PAGE_SIZE))

  const apply = (e: React.FormEvent) => {
    e.preventDefault()
    setFilter(draft)
    setPage(1)
  }
  const reset = () => {
    setDraft({})
    setFilter({})
    setPage(1)
  }
  const field = (k: 'keyName' | 'template' | 'worker', label: string) => (
    <input
      className="input input-sm w-40"
      placeholder={label}
      value={draft[k] ?? ''}
      onChange={(e) => setDraft({ ...draft, [k]: e.target.value })}
    />
  )

  return (
    <>
      <PageHeader title="Sandboxes" subtitle={`Every API key · ${total} matching`} />
      <Card className="">
        <form onSubmit={apply} className="flex flex-wrap items-center gap-2">
          {field('keyName', 'API key name')}
          {field('template', 'Template')}
          {field('worker', 'Worker')}
          <select
            className="select select-sm w-32"
            value={draft.state ?? ''}
            onChange={(e) => setDraft({ ...draft, state: e.target.value })}
          >
            <option value="">Any state</option>
            <option value="running">running</option>
            <option value="creating">creating</option>
          </select>
          <button className="btn btn-sm btn-primary" type="submit">Search</button>
          <button className="btn btn-sm btn-ghost" type="button" onClick={reset}>Reset</button>
        </form>

        <ErrorAlert error={q.error} />
        {q.isPending ? (
          <Loading />
        ) : q.data && q.data.items.length === 0 ? (
          <Empty>No sandboxes match.</Empty>
        ) : (
          <div className="overflow-x-auto">
            <table className="table table-sm">
              <thead>
                <tr>
                  <th>Sandbox</th><th>State</th><th>Key</th><th>Template</th><th>Worker</th>
                  <th>Started</th><th>Expires</th><th>Last active</th>
                </tr>
              </thead>
              <tbody>
                {q.data?.items.map((s) => (
                  <tr key={s.sandboxID} className="cursor-pointer hover:bg-base-200/60" onClick={() => setSelected(s)}>
                    <td><Mono>{s.sandboxID}</Mono></td>
                    <td><StateBadge state={s.state} /></td>
                    <td>{s.keyName}</td>
                    <td>{s.template}</td>
                    <td><Mono>{s.worker}</Mono></td>
                    <td className="whitespace-nowrap"><Tooltip tip={formatTime(s.startedAt)} placement="left">{relativeTime(s.startedAt)}</Tooltip></td>
                    <td className="whitespace-nowrap">
                      <Tooltip tip={formatTime(s.endAt)} placement="left">
                        {!s.endAt || isPermanent(s.endAt) ? 'never' : relativeTime(s.endAt)}
                      </Tooltip>
                    </td>
                    <td className="whitespace-nowrap">{relativeTime(s.lastActiveAt)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}

        <div className="flex items-center justify-between text-sm">
          <span className="text-base-content/60">Page {page} of {pages}</span>
          <div className="join">
            <button className="btn btn-sm join-item" disabled={page <= 1} onClick={() => setPage(page - 1)}>Prev</button>
            <button className="btn btn-sm join-item" disabled={page >= pages} onClick={() => setPage(page + 1)}>Next</button>
          </div>
        </div>
      </Card>
      <Detail sb={selected} onClose={() => setSelected(null)} />
    </>
  )
}
