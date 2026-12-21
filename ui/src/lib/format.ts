export function formatMilli(m: number): string {
  return m % 1000 === 0 ? `${m / 1000}` : `${(m / 1000).toFixed(2)}`
}

export function formatMiB(m: number): string {
  return m >= 1024 ? `${(m / 1024).toFixed(m % 1024 === 0 ? 0 : 1)} GiB` : `${m} MiB`
}

export function formatBytes(b: number): string {
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let i = 0
  let v = b
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return `${v.toFixed(i === 0 ? 0 : 1)} ${units[i]}`
}

export function formatTime(iso?: string): string {
  if (!iso) return '—'
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString()
}

// "5m ago" / "in 3h"
export function relativeTime(iso?: string): string {
  if (!iso) return '—'
  const d = new Date(iso).getTime()
  if (Number.isNaN(d)) return iso
  const diff = Math.round((d - Date.now()) / 1000)
  const abs = Math.abs(diff)
  if (abs < 5) return 'just now'
  const [n, unit] =
    abs < 60 ? [abs, 's'] : abs < 3600 ? [Math.round(abs / 60), 'm'] : abs < 86400 ? [Math.round(abs / 3600), 'h'] : [Math.round(abs / 86400), 'd']
  return diff < 0 ? `${n}${unit} ago` : `in ${n}${unit}`
}

// A permanent sandbox has endAt ~100 years out.
export function isPermanent(iso?: string): boolean {
  return !!iso && new Date(iso).getFullYear() - new Date().getFullYear() > 50
}
