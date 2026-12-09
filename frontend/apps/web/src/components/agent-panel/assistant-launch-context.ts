import type { CurrentOrgMembership } from '@omnara/sdk'
import { createContext } from 'react'

export const AssistantLaunchContext = createContext<{
  membership: CurrentOrgMembership | undefined
  open: (invoker: HTMLElement) => void
  prepare: () => void
  send: ((text: string) => boolean) | null
  promptVisible: boolean
  setOverviewLauncher: (form: HTMLFormElement | null) => void
} | null>(null)
