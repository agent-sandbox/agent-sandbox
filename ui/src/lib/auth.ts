// Credentials for the two roles. Stored in localStorage for now; a safer
// scheme (server-issued session cookie) is planned.
export type Role = 'admin' | 'user'

const KEYS: Record<Role, string> = {
  admin: 'as.admin.token',
  user: 'as.user.key',
}

export function getCredential(role: Role): string {
  try {
    return (localStorage.getItem(KEYS[role]) ?? '').trim()
  } catch {
    return ''
  }
}

export function setCredential(role: Role, value: string): void {
  localStorage.setItem(KEYS[role], value.trim())
}

export function clearCredential(role: Role): void {
  localStorage.removeItem(KEYS[role])
}

// The header each role authenticates with.
export const AUTH_HEADER: Record<Role, string> = {
  admin: 'X-Agent-Sandbox-Token',
  user: 'X-API-Key',
}
