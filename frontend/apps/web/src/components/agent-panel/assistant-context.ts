import { useCreateAssistantAgent } from '@omnara/react'
import type { AgentPanelScope, AgentPanelSetup } from '@omnara/sdk'
import { createContext, useEffect, useRef } from 'react'

import type { PagePointer } from './page-actions'

export interface AssistantBootstrap {
  scope: AgentPanelScope
  model: AgentPanelSetup['model']
  creating: boolean
  error: Error | null
  retry: () => void
}

export type AssistantSender = (text: string) => Promise<void>

export interface AssistantSurface {
  bootstrap: AssistantBootstrap | null
  open: () => void
  ask: (text: string) => void
  registerSender: (sender: AssistantSender | null) => void
  setDock: (element: HTMLElement | null) => void
  hideLauncher: (hidden: boolean) => void
  point: (pointer: PagePointer | null) => void
  follow: () => void
}

export function createAskQueue() {
  let sender: AssistantSender | null = null
  const waiting: ((sender: AssistantSender) => void)[] = []
  let asked: Promise<unknown> = Promise.resolve()
  return {
    register: (next: AssistantSender | null) => {
      sender = next
      if (next == null) return
      for (const resolve of waiting.splice(0)) resolve(next)
    },
    ask: (text: string) => {
      asked = asked
        .then(async () => {
          const send =
            sender ??
            (await new Promise<AssistantSender>((resolve) => {
              waiting.push(resolve)
            }))
          await send(text)
        })
        .catch(() => undefined)
    },
  }
}

export const AssistantContext = createContext<AssistantSurface>({
  bootstrap: null,
  open: () => undefined,
  ask: () => undefined,
  registerSender: () => undefined,
  setDock: () => undefined,
  hideLauncher: () => undefined,
  point: () => undefined,
  follow: () => undefined,
})

function automaticRequest(setup: AgentPanelSetup, revision: number) {
  return {
    orgID: setup.scope.org_id,
    body: {
      project_id: setup.scope.project_id,
      expected_revision: revision,
      automatic: true,
    },
  }
}

export function useAutomaticAssistant(
  setup: AgentPanelSetup | undefined,
  revision: number,
  onCreated: () => void,
): AssistantBootstrap | null {
  const { mutate, isPending, error } = useCreateAssistantAgent()
  const attempted = useRef<string | null>(null)
  useEffect(() => {
    if (setup?.model !== 'available') return
    const key = `${setup.scope.project_id}:${String(revision)}`
    if (attempted.current === key) return
    attempted.current = key
    mutate(automaticRequest(setup, revision), { onSuccess: onCreated })
  }, [mutate, onCreated, revision, setup])

  if (setup == null) return null
  return {
    scope: setup.scope,
    model: setup.model,
    creating: error == null && (setup.model === 'available' || isPending),
    error,
    retry: () => {
      mutate(automaticRequest(setup, revision), { onSuccess: onCreated })
    },
  }
}
