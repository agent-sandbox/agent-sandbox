import { useState } from 'react'

import { Card, Empty, ErrorAlert, JsonBlock, Loading, Mono, PageHeader } from '../../components/ui'
import { useConfig } from '../../lib/queries'

const TABS = ['templates', 'runtime', 'workerScaler', 'apiKeys'] as const
type Tab = (typeof TABS)[number]
const LABEL: Record<Tab, string> = { templates: 'Templates', runtime: 'Runtime', workerScaler: 'WorkerScaler', apiKeys: 'API keys' }

type Res = { cpu?: string; memory?: string; ephemeralStorage?: string }

function Templates({ data }: { data: Record<string, Record<string, unknown>> }) {
  const names = Object.keys(data).sort()
  if (names.length === 0) return <Empty>No templates.</Empty>
  return (
    <div className="overflow-x-auto">
      <table className="table table-sm">
        <thead>
          <tr><th>Name</th><th>Image</th><th>CPU (req / limit)</th><th>Memory (req / limit)</th><th>Disk</th><th>Ready ports</th></tr>
        </thead>
        <tbody>
          {names.map((n) => {
            const t = data[n]
            const req = (t.requests ?? {}) as Res
            const lim = (t.limits ?? {}) as Res
            const ports = (t.readyPorts as number[] | undefined) ?? []
            return (
              <tr key={n}>
                <td className="font-medium">{n}</td>
                <td><Mono className="break-all">{String(t.image ?? '')}</Mono></td>
                <td>{req.cpu || '—'} / {lim.cpu || '—'}</td>
                <td>{req.memory || '—'} / {lim.memory || '—'}</td>
                <td>{lim.ephemeralStorage || '—'}</td>
                <td>{ports.length ? ports.join(', ') : '—'}</td>
              </tr>
            )
          })}
        </tbody>
      </table>
    </div>
  )
}

export default function Config() {
  const { data, error, isPending } = useConfig()
  const [tab, setTab] = useState<Tab>('templates')

  return (
    <>
      <PageHeader title="Configuration" subtitle="Running configuration (read-only). Edit the ConfigMap or use the config API." />
      <ErrorAlert error={error} />
      {isPending ? (
        <Loading />
      ) : (
        data && (
          <Card className="card-border border-base-content/10 p-5">
            <div role="tablist" className="tabs tabs-border">
              {TABS.map((t) => (
                <button key={t} role="tab" className={`tab ${tab === t ? 'tab-active' : ''}`} onClick={() => setTab(t)}>
                  {LABEL[t]}
                </button>
              ))}
            </div>
            {tab === 'templates' && (
              <>
                <Templates data={data.templates ?? {}} />
                <details className="text-sm">
                  <summary className="cursor-pointer text-base-content/60">Raw JSON</summary>
                  <div className="mt-2"><JsonBlock value={data.templates} /></div>
                </details>
              </>
            )}
            {tab === 'runtime' && <JsonBlock value={data.runtime} />}
            {tab === 'workerScaler' && <JsonBlock value={data.workerScaler} />}
            {tab === 'apiKeys' &&
              ((data.apiKeys ?? []).length === 0 ? (
                <Empty>No API keys.</Empty>
              ) : (
                <table className="table table-sm">
                  <thead><tr><th>Name</th><th>Key</th><th>Metadata</th></tr></thead>
                  <tbody>
                    {data.apiKeys!.map((k) => (
                      <tr key={k.name}>
                        <td className="font-medium">{k.name}</td>
                        <td><Mono>{k.key ?? '—'}</Mono></td>
                        <td>
                          {k.metadata && Object.keys(k.metadata).length
                            ? Object.entries(k.metadata).map(([a, b]) => (
                                <span key={a} className="badge badge-ghost badge-sm mr-1 font-mono">{a}={b}</span>
                              ))
                            : '—'}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              ))}
          </Card>
        )
      )}
    </>
  )
}
