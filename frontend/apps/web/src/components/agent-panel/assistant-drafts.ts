import { AgentChatRetry } from '@omnara/react'
import { functionalUpdate } from '@tanstack/react-router'
import { createContext, type SetStateAction, use, useState } from 'react'

import type { ComposerDraft } from '../agents/AgentComposer'

type Selection = string | null | undefined

function emptyDrafts(agentID: Selection) {
  const chat: ComposerDraft = { text: '', attachments: [] }
  return { owner: { agentID, retry: new AgentChatRetry() }, prompt: '', chat }
}

export const DraftContext = createContext<ReturnType<typeof useDrafts> | null>(null)

export function useDrafts(agentID: Selection) {
  const [drafts, setDrafts] = useState(() => emptyDrafts(agentID))
  if (agentID !== undefined && agentID !== drafts.owner.agentID) setDrafts(emptyDrafts(agentID))
  return { drafts, setDrafts }
}

export function useAssistantDrafts() {
  const context = use(DraftContext)
  if (!context) throw new Error('Missing assistant drafts')
  const { drafts, setDrafts } = context
  function fieldState<Field extends 'prompt' | 'chat'>(field: Field) {
    return [
      drafts[field],
      (update: SetStateAction<(typeof drafts)[Field]>) => {
        setDrafts((current) => {
          if (current.owner !== drafts.owner) return current
          return { ...current, [field]: functionalUpdate(update, current[field]) }
        })
      },
    ] as const
  }
  return { prompt: fieldState('prompt'), chat: fieldState('chat'), retry: drafts.owner.retry }
}
