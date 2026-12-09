import type { CurrentOrgMembership } from '@omnara/sdk'
import { createContext, type ReactNode } from 'react'

import type { Ask } from '@/components/agents/AgentComposer'

export const AssistantLaunchContext = createContext<{
  membership: CurrentOrgMembership | undefined
  open: (invoker: HTMLElement) => void
  prepare: () => void
  send: Ask | null
  promptVisible: boolean
  setOverviewLauncher: (form: HTMLFormElement | null) => void
  setup: ReactNode
} | null>(null)
