import { functionalUpdate } from '@tanstack/react-router'
import { createContext, type SetStateAction, use, useState } from 'react'

type Selection = string | null | undefined

function emptyDrafts(agentID: Selection) {
  return { owner: { agentID }, prompt: '', chat: '' }
}

export const DraftContext = createContext<ReturnType<typeof useDrafts> | null>(null)

export function useDrafts(agentID: Selection) {
  const [drafts, setDrafts] = useState(() => emptyDrafts(agentID))
  if (agentID !== undefined && agentID !== drafts.owner.agentID) setDrafts(emptyDrafts(agentID))
  return { drafts, setDrafts }
}

export function useAssistantDraft(field: 'prompt' | 'chat') {
  const context = use(DraftContext)
  if (!context) throw new Error('Missing assistant drafts')
  const { drafts, setDrafts } = context
  return [
    drafts[field],
    (update: SetStateAction<string>) => {
      setDrafts((current) => {
        if (current.owner !== drafts.owner) return current
        const text = functionalUpdate(update, current[field])
        return { ...current, [field]: text }
      })
    },
  ] as const
}
