import type { CurrentOrgMembership } from '@omnara/sdk'
import { createContext } from 'react'

export const AssistantLaunchContext = createContext<{
  membership: CurrentOrgMembership | undefined
  open: (invoker: HTMLElement) => void
} | null>(null)
