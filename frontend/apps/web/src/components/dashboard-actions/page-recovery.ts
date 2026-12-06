import { type AgentChatScope, latestAgentTurnID } from '@omnara/react'
import {
  type AgentEvent,
  ApiError,
  type ModelOutputEvent,
  type OmnaraClient,
  sdk,
  type ToolCall,
  type ToolCallUpdate,
} from '@omnara/sdk'

import { wait } from './assistant-cursor'
import { clickTool, pointAtTool } from './page-actions'

export function pendingPageCalls(events: AgentEvent[]) {
  const turnID = latestAgentTurnID(events)
  const pending = new Map<string, ModelOutputEvent>()
  for (const event of events) {
    if (event.turn_id !== turnID) continue
    if (event.event_kind === 'tool_result') pending.delete(event.tool_call_id)
    if (event.event_kind !== 'model_output') continue
    for (const block of event.content_blocks) {
      if (block.type !== 'tool_call' || block.tool_type !== 'custom') continue
      if (block.name !== clickTool && block.name !== pointAtTool) continue
      pending.set(block.tool_call_id, event)
    }
  }
  return pending
}

async function waitForReadyCall(
  client: OmnaraClient,
  path: AgentChatScope,
  toolCallID: string,
  eligible: (id: string) => boolean,
  signal: AbortSignal,
): Promise<ToolCall | undefined> {
  while (!signal.aborted && eligible(toolCallID)) {
    try {
      const { data } = await sdk.getToolCall({ client, path: { ...path, toolCallID }, signal })
      if (data.caller !== 'model' || data.type !== 'custom') return undefined
      if (data.state === 'ready') return data
      if (data.state !== 'awaiting_authorization' && data.state !== 'awaiting_permission')
        return undefined
    } catch (error) {
      if (
        error instanceof ApiError &&
        error.status < 500 &&
        error.status !== 408 &&
        error.status !== 429
      )
        return undefined
    }
    await wait(500, signal)
  }
  return undefined
}

export async function recoverPageCalls(
  client: OmnaraClient,
  path: AgentChatScope,
  candidates: Map<string, ModelOutputEvent>,
  watching: AbortSignal,
  eligible: (id: string) => boolean,
  acceptReady: (id: string) => boolean,
  onReady: (update: ToolCallUpdate) => void,
) {
  const timeout = new AbortController()
  const timer = setTimeout(() => {
    timeout.abort()
  }, 5000)
  const signal = AbortSignal.any([watching, timeout.signal])
  try {
    let dispatched = Promise.resolve()
    for (const [id, proposal] of candidates) {
      const ready = waitForReadyCall(client, path, id, eligible, signal)
        .then((call) =>
          !watching.aborted && call?.turn_id === proposal.turn_id && eligible(id) && acceptReady(id)
            ? call
            : undefined,
        )
        .catch(() => undefined)
      dispatched = Promise.all([dispatched, ready]).then(([, call]) => {
        if (!watching.aborted && call != null && eligible(id)) {
          onReady({ ...proposal, tool_call_id: id, name: call.name, state: call.state })
        }
      })
    }
    await dispatched
  } finally {
    clearTimeout(timer)
  }
}
