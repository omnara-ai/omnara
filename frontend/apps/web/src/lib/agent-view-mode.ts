import { redirect } from '@tanstack/react-router'
import { useSyncExternalStore } from 'react'

import { readLocal, writeLocal } from '@/lib/storage'

export type AgentViewMode = 'events' | 'chat' | 'traces'

export const defaultAgentViewMode: AgentViewMode = 'events'

export const AGENT_VIEW_MODE_STORAGE_KEY = 'omnara-agent-view-mode'

export const agentViewPaths = {
  events: '/projects/$projectId/agents/$agentId/events',
  chat: '/projects/$projectId/agents/$agentId/chat',
  traces: '/projects/$projectId/agents/$agentId/traces',
} as const satisfies Record<AgentViewMode, string>

export type AgentViewPath = (typeof agentViewPaths)[AgentViewMode]

const listeners = new Set<() => void>()

function notifyListeners(): void {
  for (const listener of listeners) listener()
}

function handleStorage(event: StorageEvent): void {
  if (event.key === null || event.key === AGENT_VIEW_MODE_STORAGE_KEY) {
    notifyListeners()
  }
}

function subscribe(listener: () => void): () => void {
  if (listeners.size === 0) {
    window.addEventListener('storage', handleStorage)
  }
  listeners.add(listener)
  return () => {
    listeners.delete(listener)
    if (listeners.size === 0) {
      window.removeEventListener('storage', handleStorage)
    }
  }
}

export function isAgentViewMode(value: string | null): value is AgentViewMode {
  return value === 'events' || value === 'chat' || value === 'traces'
}

export function readAgentViewMode(): AgentViewMode {
  const stored = readLocal(AGENT_VIEW_MODE_STORAGE_KEY)
  return isAgentViewMode(stored) ? stored : defaultAgentViewMode
}

export function writeAgentViewMode(mode: AgentViewMode): void {
  writeLocal(AGENT_VIEW_MODE_STORAGE_KEY, mode)
  notifyListeners()
}

export function preferredAgentViewPath(): AgentViewPath {
  return agentViewPaths[readAgentViewMode()]
}

export function usePreferredAgentViewPath(): AgentViewPath {
  return agentViewPaths[
    useSyncExternalStore(subscribe, readAgentViewMode, () => defaultAgentViewMode)
  ]
}

export function redirectToPreferredAgentView({
  params,
  search,
}: {
  params: { projectId: string; agentId: string }
  search: { config?: boolean }
}): never {
  // eslint-disable-next-line @typescript-eslint/only-throw-error -- TanStack Router throws redirects.
  throw redirect({
    to: preferredAgentViewPath(),
    params,
    search: search.config ? { config: search.config } : undefined,
    replace: true,
  })
}
