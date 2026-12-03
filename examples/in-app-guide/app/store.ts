// The demo's data. There is no database: each browser keeps its own copy in
// localStorage, so visitors can change things without affecting each other.
import { useSyncExternalStore } from 'react'

export type Role = 'Admin' | 'Member' | 'Viewer'
export type Member = { id: string; name: string; email: string; role: Role; status: 'Active' | 'Invited'; you?: boolean }
export type Project = { id: string; name: string; description: string; visibility: 'Private' | 'Workspace'; created: string }
export type ApiKey = { id: string; name: string; lastFour: string; created: string }
export type State = {
  workspaceName: string
  timeZone: string
  members: Member[]
  projects: Project[]
  apiKeys: ApiKey[]
}

const KEY = 'acme-demo-state'
const today = () => new Date().toISOString().slice(0, 10)

const seed = (): State => ({
  workspaceName: 'Acme demo',
  timeZone: 'UTC',
  members: [
    { id: 'm1', name: 'Demo visitor', email: 'you@acme.test', role: 'Admin', status: 'Active', you: true },
    { id: 'm2', name: 'Dana Whitfield', email: 'dana@acme.test', role: 'Admin', status: 'Active' },
    { id: 'm3', name: 'Ravi Patel', email: 'ravi@acme.test', role: 'Member', status: 'Active' },
    { id: 'm4', name: 'Lena Okafor', email: 'lena@acme.test', role: 'Viewer', status: 'Active' },
  ],
  projects: [
    { id: 'p1', name: 'Mobile app', description: 'iOS and Android release train.', visibility: 'Workspace', created: '2026-09-14' },
    { id: 'p2', name: 'Billing migration', description: 'Move invoices to the new provider.', visibility: 'Private', created: '2026-10-02' },
  ],
  apiKeys: [{ id: 'k1', name: 'CI pipeline', lastFour: '9f2c', created: '2026-08-30' }],
})

function load(): State {
  try {
    const saved = localStorage.getItem(KEY)
    if (saved) return JSON.parse(saved) as State
  } catch {
    // Fall through to the seed data.
  }
  return seed()
}

let state = load()
const listeners = new Set<() => void>()

export function update(change: (draft: State) => State) {
  state = change(state)
  localStorage.setItem(KEY, JSON.stringify(state))
  for (const listener of listeners) listener()
}

export function reset() {
  update(() => seed())
}

export function useStore() {
  return useSyncExternalStore(
    (listener) => {
      listeners.add(listener)
      return () => listeners.delete(listener)
    },
    () => state,
  )
}

export const newId = () => crypto.randomUUID().slice(0, 8)
export { today }
