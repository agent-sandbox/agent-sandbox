import { request } from './http'
import type { AdminWorkerMetrics, ConfigDoc, SandboxFilter, SandboxPage, ScalerStatus, AdminSandbox } from './types'

const call = <T,>(path: string, init?: RequestInit) => request<T>('admin', path, init)

export const adminApi = {
  workerscaler: () => call<ScalerStatus>('/admin/v1/workerscaler'),
  workerMetrics: () =>
    call<{ workers: AdminWorkerMetrics[] | null }>('/admin/v1/workers/metrics').then((r) => r.workers ?? []),

  sandboxes: (f: SandboxFilter) => {
    const q = new URLSearchParams({ page: String(f.page), pageSize: String(f.pageSize) })
    for (const k of ['worker', 'keyName', 'template', 'state'] as const) {
      const v = f[k]?.trim()
      if (v) q.set(k, v)
    }
    return call<SandboxPage>(`/admin/v1/sandboxes?${q}`).then((p) => ({ ...p, items: p.items ?? [] }))
  },
  sandbox: (id: string) => call<AdminSandbox>(`/admin/v1/sandboxes/${encodeURIComponent(id)}`),
  deleteSandbox: (id: string) =>
    call<void>(`/admin/v1/sandboxes/${encodeURIComponent(id)}`, { method: 'DELETE' }),

  config: () => call<ConfigDoc>('/api/v1/config'),
}
