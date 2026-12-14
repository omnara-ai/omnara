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

import type { AssistantAccess } from './useAssistantDetails'
import type { SetupOrigin } from './useFloatingWindow'

export const AssistantSetupExpanded = createContext(true)

export interface AssistantLaunch {
  access: AssistantAccess
  membership: CurrentOrgMembership | undefined
  open: (invoker: HTMLElement) => void
  prepare: () => void
  send: Ask | null
  panelShown: boolean
  promptVisible: boolean
  setOverviewLauncher: (form: HTMLFormElement | null) => void
  creating: boolean
  activeSetupRef: RefObject<SetupOrigin | null>
  setup: ReactNode
  welcome: ReturnType<typeof useWelcome>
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
    !update.isSuccess &&
    (membership?.welcome_pending ?? (pending && creatingFromWelcome ? true : undefined))
  const canDismiss = welcomePending === true && !update.isPending
  const live = useRef(false)
  useLayoutEffect(() => {
    live.current = canDismiss
    return () => {
      live.current = false
    }
  }, [canDismiss, update.error])

  return {
    shown: overview && (welcomePending ?? (pending ? undefined : false)),
    saving: update.isPending,
    failed: update.isError,
    dismiss: () => {
      if (!live.current) return
      live.current = false
      update.mutate({ welcome_pending: false })
    },
  }
}
