import { keepPreviousData, useQuery } from '@tanstack/react-query'

import { adminApi } from './admin-api'
import { useRefreshMs } from './refresh'
import type { SandboxFilter } from './types'

function useInterval() {
  const ms = useRefreshMs()
  return ms > 0 ? ms : false
}

export const useScaler = () =>
  useQuery({ queryKey: ['scaler'], queryFn: adminApi.workerscaler, refetchInterval: useInterval() })

export const useWorkerMetrics = () =>
  useQuery({ queryKey: ['workerMetrics'], queryFn: adminApi.workerMetrics, refetchInterval: useInterval() })

export const useSandboxes = (f: SandboxFilter) =>
  useQuery({
    queryKey: ['sandboxes', f],
    queryFn: () => adminApi.sandboxes(f),
    refetchInterval: useInterval(),
    placeholderData: keepPreviousData,
  })

export const useConfig = () => useQuery({ queryKey: ['config'], queryFn: adminApi.config })
