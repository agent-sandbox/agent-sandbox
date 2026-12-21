import { Navigate, createHashRouter } from 'react-router-dom'

import { Shell, type NavItem } from './components/Shell'
import { getCredential, type Role } from './lib/auth'
import Config from './pages/admin/Config'
import Overview from './pages/admin/Overview'
import Sandboxes from './pages/admin/Sandboxes'
import Workers from './pages/admin/Workers'
import Login from './pages/Login'
import UserHome from './pages/user/Home'

const adminNav: NavItem[] = [
  { to: '/admin/overview', label: 'Overview', icon: <span>▦</span> },
  { to: '/admin/sandboxes', label: 'Sandboxes', icon: <span>▣</span> },
  { to: '/admin/workers', label: 'Workers', icon: <span>☰</span> },
  { to: '/admin/config', label: 'Config', icon: <span>⚙</span> },
]
const userNav: NavItem[] = [{ to: '/user/sandboxes', label: 'My sandboxes', icon: <span>▣</span> }]

// Guard: send to the login page when the role has no credential.
function guarded(role: Role, el: React.ReactElement) {
  return getCredential(role) ? el : <Navigate to={`/login?role=${role}`} replace />
}

// The route table is built per navigation check via loader-less wrappers.
function Guard({ role, children }: { role: Role; children: React.ReactElement }) {
  return guarded(role, children)
}

export const router = createHashRouter([
  { path: '/login', element: <Login /> },
  {
    path: '/admin',
    element: (
      <Guard role="admin">
        <Shell role="admin" subtitle="Administrator" nav={adminNav} />
      </Guard>
    ),
    children: [
      { index: true, element: <Navigate to="overview" replace /> },
      { path: 'overview', element: <Overview /> },
      { path: 'sandboxes', element: <Sandboxes /> },
      { path: 'workers', element: <Workers /> },
      { path: 'pools', element: <Navigate to="../workers" replace /> },
      { path: 'config', element: <Config /> },
    ],
  },
  {
    path: '/user',
    element: (
      <Guard role="user">
        <Shell role="user" subtitle="User" nav={userNav} />
      </Guard>
    ),
    children: [
      { index: true, element: <Navigate to="sandboxes" replace /> },
      { path: 'sandboxes', element: <UserHome /> },
    ],
  },
  { path: '*', element: <Navigate to={getCredential('user') && !getCredential('admin') ? '/user' : '/admin'} replace /> },
])
