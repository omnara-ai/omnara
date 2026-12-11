import { useUpdateCurrentOrgMembership } from '@omnara/react'
import type { CurrentOrgMembership } from '@omnara/sdk'
import { useRouter, useRouterState } from '@tanstack/react-router'
import {
  createContext,
  type ReactNode,
  type RefObject,
  useLayoutEffect,
  useRef,
  useState,
} from 'react'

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
  welcome: ReturnType<typeof useWelcome>
  fullPage: boolean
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

export function useWelcome(
  orgID: string,
  membership: CurrentOrgMembership | undefined,
  pending: boolean,
  creatingFromWelcome: boolean,
) {
  const overview = useRouterState({ select: (state) => state.matches.at(-1)?.fullPath === '/' })
  const update = useUpdateCurrentOrgMembership(orgID)
  const welcomePending =
    membership?.welcome_pending ?? (pending && creatingFromWelcome ? true : undefined)
  const live = useRef<boolean>(undefined)
  useLayoutEffect(() => {
    live.current = welcomePending && !update.isPending
    return () => {
      live.current = undefined
    }
  })

  return {
    shown: overview && !update.isSuccess && (welcomePending ?? (pending ? undefined : false)),
    saving: update.isPending,
    failed: update.isError,
    dismiss: () => {
      if (!live.current) return false
      live.current = false
      update.mutate({ welcome_pending: false })
      return true
    },
  }
}

export function useFullPageChat(
  open: boolean,
  agentID: string | undefined,
  welcome: ReturnType<typeof useWelcome>,
) {
  const overview = useRouterState({ select: (state) => state.matches.at(-1)?.fullPath === '/' })
  const activeAgent = overview ? agentID : undefined
  const [visit, setVisit] = useState({ agentID: activeAgent, fullPage: false })
  if (visit.agentID !== activeAgent || (visit.fullPage && !open)) {
    setVisit({ agentID: activeAgent, fullPage: false })
  }

  return {
    fullPage: visit.fullPage,
    onSent: () => {
      if (!welcome.dismiss() || activeAgent == null) return
      setVisit((current) => (current === visit ? { ...visit, fullPage: true } : current))
    },
  }
}
