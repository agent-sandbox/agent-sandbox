import { useSyncExternalStore } from 'react'

// Global auto-refresh interval (ms, 0 = off) shared by every page's queries.
const KEY = 'as.refreshMs'
const listeners = new Set<() => void>()

function read(): number {
  const raw = localStorage.getItem(KEY)
  const n = raw === null ? NaN : Number(raw)
  return Number.isFinite(n) && n >= 0 ? n : 10000
}

export function setRefreshMs(ms: number): void {
  localStorage.setItem(KEY, String(ms))
  listeners.forEach((l) => l())
}

export function useRefreshMs(): number {
  return useSyncExternalStore(
    (cb) => {
      listeners.add(cb)
      return () => listeners.delete(cb)
    },
    read,
  )
}
