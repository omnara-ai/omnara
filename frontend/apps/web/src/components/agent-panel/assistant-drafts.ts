import { AgentChatRetry } from '@omnara/react'
import { functionalUpdate } from '@tanstack/react-router'
import { createContext, type SetStateAction, use, useState } from 'react'

import type { ComposerDraft } from '../agents/AgentComposer'

type Selection = string | null | undefined

function emptyDraft(agentID: Selection) {
  const draft: ComposerDraft = { text: '', attachments: [] }
  return { owner: { agentID, retry: new AgentChatRetry() }, draft }
}

export const DraftContext = createContext<ReturnType<typeof useDraft> | null>(null)

export function useDraft(agentID: Selection) {
  const [state, setState] = useState(() => emptyDraft(agentID))
  const { owner, draft } = state
  if (agentID !== undefined && agentID !== owner.agentID) setState(emptyDraft(agentID))
  function setDraft(update: SetStateAction<ComposerDraft>) {
    setState((current) =>
      current.owner === owner ? { owner, draft: functionalUpdate(update, current.draft) } : current,
    )
  }
  return { draft: [draft, setDraft] as const, retry: owner.retry }
}

export function useAssistantDraft() {
  const context = use(DraftContext)
  if (!context) throw new Error('Missing assistant draft')
  return context
}
