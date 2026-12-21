import { useQueryClient, useIsFetching } from '@tanstack/react-query'
import { useEffect, useState, type ReactNode } from 'react'
import { NavLink, Outlet, useNavigate } from 'react-router-dom'

import { clearCredential, getCredential, type Role } from '../lib/auth'
import { fetchVersion } from '../lib/http'
import { setRefreshMs, useRefreshMs } from '../lib/refresh'
import { Tooltip } from './ui'
import { DARK_THEME, LIGHT_THEME, THEMES, applyTheme, getTheme, type Theme } from '../lib/theme'

export type NavItem = { to: string; label: string; icon: ReactNode }

const INTERVALS = [
  { ms: 0, label: 'Off' },
  { ms: 5000, label: '5s' },
  { ms: 10000, label: '10s' },
  { ms: 30000, label: '30s' },
  { ms: 60000, label: '1m' },
]

export function Shell({ role, subtitle, nav }: { role: Role; subtitle: string; nav: NavItem[] }) {
  const navigate = useNavigate()
  const qc = useQueryClient()
  const fetching = useIsFetching() > 0
  const refreshMs = useRefreshMs()
  const [theme, setTheme] = useState<Theme>(getTheme())

  const logout = () => {
    clearCredential(role)
    qc.clear()
    navigate(`/login?role=${role}`, { replace: true })
  }
  const changeTheme = (next: Theme) => {
    setTheme(next)
    applyTheme(next)
  }
  const [version, setVersion] = useState('unknown')
  useEffect(() => {
    void fetchVersion().then((v) => v && setVersion(v))
  }, [])
  const cred = getCredential(role)
  const credPreview = cred ? `${cred.substring(0, 10)}...` : 'N/A'

  return (
    <div className="flex min-h-screen bg-base-200 text-base-content">
      <aside className="sticky top-0 hidden h-screen w-65 shrink-0 flex-col  p-6 md:flex">
          <div className="mb-8 mt-3  aura aura-rainbow">
              <div className="bg-base-200  flex items-center gap-3 p-2 rounded-box" >
                  <img src={`${import.meta.env.BASE_URL}logo.png`} alt="" className="h-8 w-7 rounded"/>
                  <div>
                      <div className="font-semibold leading-tight">Agent-Sandbox</div>
                      <div className="text-xs text-base-content/60">{subtitle}</div>
                  </div>
              </div>
          </div>
          <ul className="menu w-full gap-1 p-0">
              {nav.map((n) => (
                  <li key={n.to}>
                      <NavLink to={n.to} className={({isActive }) => (isActive ? 'menu-active' : '')}>
                {n.icon}
                {n.label}
              </NavLink>
            </li>
          ))}
        </ul>
        <div className="mt-auto space-y-3">
          <div>
            <div className="mb-1 text-xs">Theme:</div>
            <div className="flex items-center gap-3">
              <Tooltip tip="Toggle light / dark" placement="right">
                <label className="flex cursor-pointer items-center gap-2">
                  <svg xmlns="http://www.w3.org/2000/svg" width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">
                    <circle cx="12" cy="12" r="5" />
                    <path d="M12 1v2M12 21v2M4.2 4.2l1.4 1.4M18.4 18.4l1.4 1.4M1 12h2M21 12h2M4.2 19.8l1.4-1.4M18.4 5.6l1.4-1.4" />
                  </svg>
                  <input
                    type="checkbox"
                    className="toggle toggle-xs"
                    checked={theme === DARK_THEME}
                    onChange={(e) => changeTheme(e.target.checked ? DARK_THEME : LIGHT_THEME)}
                  />
                  <svg xmlns="http://www.w3.org/2000/svg" width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round">
                    <path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z" />
                  </svg>
                </label>
              </Tooltip>
              <select className="select select-xs min-w-0 flex-1" value={theme} onChange={(e) => changeTheme(e.target.value as Theme)}>
                {THEMES.map((t) => (
                  <option key={t} value={t}>
                    {t}
                  </option>
                ))}
              </select>
            </div>
          </div>
          <button className="btn btn-sm btn-outline  w-full" onClick={logout}>
            Logout
          </button>
          <div className="text-center text-xs text-base-content/70">
            <span className="status status-info mr-1 align-baseline"/>
            {role === 'admin' ? 'Token' : 'Key'}: {credPreview}
          </div>
          <div className="text-center text-xs text-base-content/70">Agent-Sandbox Version v{version}</div>
        </div>
      </aside>

      <div className="flex min-w-0 flex-1 flex-col">
        <header className="sticky top-0 z-10 flex items-center justify-end gap-3 px-6 py-2 backdrop-blur">
          <label className="flex items-center gap-2 text-xs text-base-content/70">
            Auto refresh
            <select
              className="select select-xs w-20"
              value={refreshMs}
              onChange={(e) => setRefreshMs(Number(e.target.value))}
            >
              {INTERVALS.map((i) => (
                <option key={i.ms} value={i.ms}>
                  {i.label}
                </option>
              ))}
            </select>
          </label>
          <button className="btn btn-xs btn-outline" onClick={() => qc.invalidateQueries()} disabled={fetching}>
            {fetching ? <span className="loading loading-spinner loading-xs" /> : null}
            Refresh
          </button>
        </header>
        <main className="w-full flex-1 p-1 pl-15 pr-10">
          <Outlet />
        </main>
      </div>
    </div>
  )
}
