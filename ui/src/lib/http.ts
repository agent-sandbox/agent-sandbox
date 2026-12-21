import { AUTH_HEADER, clearCredential, getCredential, type Role } from './auth'

export class ApiError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

// Paths are absolute from the host root ("/admin/v1/..."). The UI is served
// under a mount prefix (/ui/), so derive the prefix from the page URL.
function basePath(): string {
  return window.location.pathname.replace(/\/ui(\/.*)?$/, '').replace(/\/$/, '')
}

export async function request<T>(role: Role, path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers)
  const cred = getCredential(role)
  if (cred) headers.set(AUTH_HEADER[role], cred)
  if (init.body && !headers.has('Content-Type')) headers.set('Content-Type', 'application/json')

  let res: Response
  try {
    res = await fetch(basePath() + path, { ...init, headers })
  } catch (e) {
    throw new ApiError(0, `Network error: ${e instanceof Error ? e.message : String(e)}`)
  }

  if (res.status === 401) {
    clearCredential(role)
    window.location.hash = `#/login?role=${role}`
    throw new ApiError(401, 'Unauthorized')
  }
  if (res.status === 204) return undefined as T

  const text = await res.text()
  let body: unknown
  try {
    body = text ? JSON.parse(text) : undefined
  } catch {
    body = undefined
  }
  if (!res.ok) {
    const msg = (body as { message?: string } | undefined)?.message
    throw new ApiError(res.status, msg || `Request failed (${res.status})`)
  }
  return body as T
}

// The build version, from the unauthenticated /healthz (empty if unavailable).
export async function fetchVersion(): Promise<string> {
  try {
    const res = await fetch(basePath() + '/healthz')
    if (!res.ok) return ''
    const v = ((await res.json()) as { version?: string }).version?.trim() ?? ''
    return v
  } catch {
    return ''
  }
}
