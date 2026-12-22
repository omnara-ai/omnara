import { type AgentChatScope, type UseAgentChatResult, useAgentInteractions } from '@omnara/react'
import { useEffect, useState } from 'react'

const quietAnswerMs = 1_000
const unsavedAnswerMs = 10_000

export function useChatWorking(
  chat: UseAgentChatResult,
  { orgID, projectID, agentID }: AgentChatScope,
) {
  const interactions = useAgentInteractions(orgID, projectID, agentID)
  const requested = new Set(interactions.data?.data.map((item) => item.tool_call_id))
  const parts = chat.currentTurnMessage?.parts ?? []
  const steps = parts.filter(
    (part) => part.type === 'dynamic-tool' && part.state === 'input-available',
  )
  const waiting =
    steps.length > 0 &&
    (interactions.isPending || steps.every((step) => requested.has(step.toolCallId)))
  const last = parts.filter((part) => part.type !== 'text' || part.text.trim() !== '').at(-1)
  const answer =
    last?.type === 'text' && chat.liveReply != null
      ? `${last.id}:${String(last.text.length)}`
      : undefined
  const delayMs = chat.liveReply === 'finished' ? unsavedAnswerMs : quietAnswerMs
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
