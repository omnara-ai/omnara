import type { CurrentOrgMembership } from '@omnara/sdk'
import { useRouter, useRouterState } from '@tanstack/react-router'
import { createContext, type ReactNode, type RefObject, useState } from 'react'

import type { Ask } from '@/components/agents/AgentComposer'

export const AssistantSetupExpanded = createContext(true)

export interface AssistantLaunch {
  membership: CurrentOrgMembership | undefined
  open: (invoker: HTMLElement) => void
  prepare: () => void
  send: Ask | null
  promptVisible: boolean
  setOverviewLauncher: (form: HTMLFormElement | null) => void
  creating: boolean
  setupBoundsRef: RefObject<DOMRect | null>
  setup: ReactNode
}

export const AssistantLaunchContext = createContext<AssistantLaunch | null>(null)

function useLauncherHome(membership: CurrentOrgMembership | undefined) {
  const route = useRouterState({ select: (state) => state.matches.at(-1)?.fullPath })
  if (route !== '/' && route !== '/projects/$projectId') return 'orb'
  if (membership == null) return 'unknown'
  return membership.assistant == null ? 'none' : 'bar'
}

export function useOverviewPrompt(membership: CurrentOrgMembership | undefined) {
  const home = useLauncherHome(membership)
  const agentID = home === 'bar' ? membership?.assistant?.agent_id : undefined
  const router = useRouter()
  const idle = useRouterState({ select: (state) => state.status === 'idle' })
  const [preparedFor, setPreparedFor] = useState<string>()
  const [ask, setAsk] = useState<{ send: Ask } | null>(null)
  const prepared = preparedFor != null && preparedFor === agentID
  if (preparedFor != null && !prepared) setPreparedFor(undefined)

  const send: Ask | null =
    idle && ask != null
      ? (text, clearSource) => router.state.status === 'idle' && ask.send(text, clearSource)
      : null
  return {
    home,
    prepared,
    prepare: () => {
      setPreparedFor(agentID)
    },
    setAsk,
    send,
  } as const
}
