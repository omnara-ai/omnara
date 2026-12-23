import { type AgentChatScope, type UseAgentChatResult, useAgentInteractions } from '@omnara/react'
import { useEffect, useState } from 'react'

const quietAnswerMs = 1_000
const unsavedAnswerMs = 10_000
const interactionsRefetchIntervalMs = 30_000

export function useChatWorking(
  chat: UseAgentChatResult,
  { orgID, projectID, agentID }: AgentChatScope,
) {
  const parts = chat.currentTurnMessage?.parts ?? []
  const steps = parts.filter(
    (part) => part.type === 'dynamic-tool' && part.state === 'input-available',
  )
  const interactions = useAgentInteractions(orgID, projectID, agentID, {
    refetchInterval: steps.length > 0 && interactionsRefetchIntervalMs,
  })
  const requested = new Set(interactions.data?.data.map((item) => item.tool_call_id))
  const waiting =
    steps.length > 0 &&
    (interactions.isPending || steps.every((step) => requested.has(step.toolCallId)))
  const answer = chat.liveText?.key
  const delayMs = chat.liveText?.finished ? unsavedAnswerMs : quietAnswerMs
  const [quietAnswer, setQuietAnswer] = useState<string>()
  useEffect(() => {
    const timer = setTimeout(() => {
      setQuietAnswer(answer)
    }, delayMs)
    return () => {
      clearTimeout(timer)
    }
  }, [answer, delayMs])
  const working =
    (chat.isWorking || chat.status === 'submitted') &&
    chat.streamError == null &&
    !waiting &&
    (answer == null || answer === quietAnswer)
  return { working, requested }
}
