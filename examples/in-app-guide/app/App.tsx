import { useCallback, useEffect, useState, type MouseEvent } from 'react'

import { Guide, openGuide } from '../guide/Guide'
import { MembersPage, ProjectsPage, SettingsPage } from './pages'
import { reset, useStore } from './store'
import { Toast } from './ui'

const PAGES = [
  { path: '/members', label: 'Members', Page: MembersPage },
  { path: '/projects', label: 'Projects', Page: ProjectsPage },
  { path: '/settings', label: 'Settings', Page: SettingsPage },
]

type Me = { configured: true; showOnly: boolean } | { configured: false; missing: string[] }

function usePath() {
  const [path, setPath] = useState(location.pathname)
  useEffect(() => {
    const onPop = () => setPath(location.pathname)
    window.addEventListener('popstate', onPop)
    return () => window.removeEventListener('popstate', onPop)
  }, [])
  const navigate = useCallback((to: string) => {
    history.pushState(null, '', to)
    setPath(to)
  }, [])
  return [path, navigate] as const
}

export function App() {
  const { workspaceName } = useStore()
  const [path, navigate] = usePath()
  const [toast, setToast] = useState<string | null>(null)
  const [me, setMe] = useState<Me | null>(null)
  const clearToast = useCallback(() => setToast(null), [])

  // Signs this browser in as an anonymous visitor (a cookie) before the guide mounts.
  useEffect(() => {
    fetch('/api/me', { method: 'POST' })
      .then((res) => res.json() as Promise<Me>)
      .then(setMe)
      .catch(() => setMe({ configured: false, missing: ['the /api routes'] }))
  }, [])

  const current = PAGES.find((p) => path.startsWith(p.path)) ?? PAGES[0]
  useEffect(() => {
    if (!PAGES.some((p) => path.startsWith(p.path))) history.replaceState(null, '', current.path)
    document.title = `${current.label} · ${workspaceName}`
  }, [path, current, workspaceName])

  const link = (to: string) => (e: MouseEvent<HTMLAnchorElement>) => {
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.button !== 0) return
    e.preventDefault()
    navigate(to)
  }

  return (
    <div className="shell">
      <nav className="sidebar" aria-label="Main">
        <div className="brand">
          <span className="logo" aria-hidden>
            A
          </span>
          <span>{workspaceName}</span>
        </div>
        <ul>
          {PAGES.map((p) => (
            <li key={p.path}>
              <a href={p.path} onClick={link(p.path)} aria-current={p === current ? 'page' : undefined}>
                {p.label}
              </a>
            </li>
          ))}
        </ul>
        <div className="sidebar-footer">
          {me?.configured && (
            <button className="link" onClick={openGuide}>
              Help
            </button>
          )}
          <button
            className="link"
            onClick={() => {
              reset()
              setToast('Demo data reset.')
            }}
          >
            Reset demo data
          </button>
          <div className="who">
            Demo visitor
            <small>Admin</small>
          </div>
        </div>
      </nav>

      <main>
        {me && !me.configured && (
          <div className="banner" role="alert">
            The guide is off: set {me.missing.join(', ')} on the server. See the README.
          </div>
        )}
        <current.Page notify={setToast} />
      </main>

      <Toast text={toast} onDone={clearToast} />
      {me?.configured && (
        <Guide
          endpoint="/api/guide"
          title="Ask Acme"
          accent="#4f46e5"
          showOnly={me.showOnly}
          suggestions={['How do I invite a teammate?', 'Create a project called Website redesign', 'Where do I change the time zone?']}
        />
      )}
    </div>
  )
}
