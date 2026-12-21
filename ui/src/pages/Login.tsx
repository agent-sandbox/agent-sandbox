import { useState, type FormEvent } from 'react'
import { Navigate, useNavigate, useSearchParams } from 'react-router-dom'

import { getCredential, setCredential, type Role } from '../lib/auth'

const COPY: Record<Role, { label: string; placeholder: string; hint: string }> = {
  admin: {
    label: 'Internal token',
    placeholder: 'Internal token',
    hint: 'The ApiServer internalToken (sent as X-Agent-Sandbox-Token).',
  },
  user: {
    label: 'API key',
    placeholder: 'e2b_…',
    hint: 'Your API key (sent as X-API-Key). Only your own sandboxes are shown.',
  },
}

export default function Login() {
  const [params] = useSearchParams()
  const navigate = useNavigate()
  const [role, setRole] = useState<Role>(params.get('role') === 'user' ? 'user' : 'admin')
  const [value, setValue] = useState('')

  if (getCredential(role) && params.get('role') === null) {
    return <Navigate to={`/${role}`} replace />
  }

  const submit = (e: FormEvent) => {
    e.preventDefault()
    if (!value.trim()) return
    setCredential(role, value)
    navigate(`/${role}`, { replace: true })
  }

  const c = COPY[role]
  return (
    <div className="flex min-h-screen items-center justify-center bg-base-200 p-4">
      <form onSubmit={submit} className="card card-border w-full max-w-sm bg-base-100">
        <div className="card-body gap-4">
          <div className="flex items-center gap-3">
            <img src={`${import.meta.env.BASE_URL}logo.png`} alt="" className="h-9 w-8 rounded" />
            <div>
              <h1 className="text-lg font-semibold">Agent Sandbox</h1>
              <p className="text-xs text-base-content/60">Sign in</p>
            </div>
          </div>

          <div role="tablist" className="tabs tabs-box">
            {(['admin', 'user'] as Role[]).map((r) => (
              <button
                key={r}
                type="button"
                role="tab"
                className={`tab flex-1 ${role === r ? 'tab-active' : ''}`}
                onClick={() => {
                  setRole(r)
                  setValue('')
                }}
              >
                {r === 'admin' ? 'Administrator' : 'User'}
              </button>
            ))}
          </div>

          <label className="form-control">
            <span className="mb-1 block text-sm">{c.label}</span>
            <input
              type="password"
              autoFocus
              autoComplete="off"
              className="input w-full"
              placeholder={c.placeholder}
              value={value}
              onChange={(e) => setValue(e.target.value)}
            />
            <span className="mt-1 block text-xs text-base-content/60">{c.hint}</span>
          </label>
          <button className="btn btn-primary" type="submit" disabled={!value.trim()}>
            Sign in
          </button>
        </div>
      </form>
    </div>
  )
}
