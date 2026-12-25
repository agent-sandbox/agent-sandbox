export type Resources = { cpuMilli: number; memoryMiB: number; sandboxes: number }

export type WorkerInfo = {
  name: string
  node?: string
  state: string
  created?: string
  outdated?: boolean
  allocatable?: Resources
  allocated?: Resources
  unschedulableReasons?: string[]
  restarts?: number
  templateHash?: string
  imageCache?: { usedBytes: number; maxBytes: number; skipped?: string[] }
  images?: string[]
  emptyFor?: string
}

// GET /admin/v1/workers/metrics: each Worker's latest usage sample.
export type Pressure = { some: number; full: number }

export type WorkerMetrics = {
  timestamp: string
  cpu?: { limitMilli: number; usedMilli: number; sandboxesLimitMilli: number; sandboxesUsedMilli: number; sandboxesThrottledPct: number }
  memory?: { limitBytes: number; usedBytes: number; cacheBytes: number; sandboxesLimitBytes: number; sandboxesUsedBytes: number }
  disk?: {
    path: string
    totalBytes: number
    usedBytes: number
    availableBytes: number
    inodesTotal: number
    inodesUsed: number
    imageCacheBytes: number
    imageCacheMaxBytes: number
    sandboxesUsedBytes: number
  }
  network?: { rxBytes: number; txBytes: number; rxBytesPerSec: number; txBytesPerSec: number }
  pressure?: { cpu: Pressure; memory: Pressure; io: Pressure }
  workerlet: { goroutines: number; heapBytes: number; goMemoryLimitBytes?: number; openFDs: number; maxFDs?: number }
  sandboxes: { running: number; creating: number }
}

export type AdminWorkerMetrics = { worker: string; metrics?: WorkerMetrics; error?: string }

export type PoolStatus = {
  name: string
  config?: {
    minWorkers?: number
    maxWorkers?: number
    targetUtilizationPercent?: number
    minFree?: Resources
    scaleDownUnneededTime?: string
  }
  workers: Record<'total' | 'ready' | 'pending' | 'cordoned' | 'failed' | 'deleting' | 'outdated', number>
  capacity: Resources
  allocated: Resources
  free: Resources
  waiting: Resources
  utilizationPercent: { cpu: number; memory: number; sandboxes: number }
  desiredWorkers: number
  desiredReason?: string
  plan?: string
  templateHash?: string
  workerList?: WorkerInfo[]
}

export type ScalerAction = {
  time: string
  pool: string
  kind: string
  worker?: string
  reason?: string
  error?: string
}

export type LeaderInfo = {
  holder: string
  self: boolean
  since?: string
  renewedAt?: string
  transitions: number
}

export type LifecycleScan = {
  at: string
  tookMs: number
  records: number
  timedOut: number
  idleDeleted: number
  failed: number
}

export type ScalerStatus = {
  enabled: boolean
  leader: boolean
  leaderInfo?: LeaderInfo
  lifecycleScan?: LifecycleScan
  pools: PoolStatus[]
  recentActions?: ScalerAction[]
}

export type AdminSandbox = {
  sandboxID: string
  keyName: string
  template: string
  image?: string
  worker: string
  resources?: {
    cpuRequestMilli: number
    cpuLimitMilli: number
    memoryRequestMiB: number
    memoryLimitMiB: number
    ephemeralStorageLimitMiB?: number
  }
  state: string
  startedAt: string
  endAt?: string
  lastActiveAt?: string
  idleTimeoutSeconds?: number
  metadata?: Record<string, string>
}

export type SandboxPage = { items: AdminSandbox[]; total: number; page: number; pageSize: number }

export type SandboxFilter = {
  page: number
  pageSize: number
  worker?: string
  keyName?: string
  template?: string
  state?: string
}

export type ConfigDoc = {
  runtime?: Record<string, unknown>
  templates?: Record<string, Record<string, unknown>>
  workerScaler?: Record<string, unknown>
  apiKeys?: { name: string; key?: string; metadata?: Record<string, string> }[]
}
