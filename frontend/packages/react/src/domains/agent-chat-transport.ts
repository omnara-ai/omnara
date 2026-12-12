import {
  type AgentEvent,
  type AgentInput,
  ApiError,
  type CreateAgentInputContentBlock,
  type OmnaraClient,
  openAgentEventStream,
  sdk,
} from '@omnara/sdk'

import { latestAgentTurnID } from './agent-activity'
import type {
  AgentChatMessageInput,
  AgentChatScope,
  AgentChatTransport,
  LocalAgentInput,
} from './agent-chat-types'

export const sdkAgentChatTransport: AgentChatTransport = {
  openAgentEventStream,
  createAgentInput: sdk.createAgentInput,
}

export function isDefiniteSendFailure(error: Error): boolean {
  if (!(error instanceof ApiError)) return false
  return error.status >= 400 && error.status < 500 && ![408, 429].includes(error.status)
}

interface FailedSend {
  id: string
  scope: AgentChatScope
  message: Required<AgentChatMessageInput>
  context: readonly CreateAgentInputContentBlock[]
}

export class AgentChatRetry {
  private failed?: FailedSend
  private latest?: { id: string; confirmed: boolean }

  begin(scope: AgentChatScope, message: Required<AgentChatMessageInput>) {
    const previous = this.failed
    this.failed = undefined
    const retry =
      previous?.scope.orgID === scope.orgID &&
      previous.scope.projectID === scope.projectID &&
      previous.scope.agentID === scope.agentID &&
      sameMessage(previous.message, message)
        ? previous
        : undefined
    const id = retry?.id ?? crypto.randomUUID()
    const attempt = { id, confirmed: false }
    this.latest = attempt
    return {
      id,
      context: retry?.context,
      confirmed: () => attempt.confirmed,
      remember: (context: readonly CreateAgentInputContentBlock[]) => {
        if (this.latest === attempt) this.failed = { id, scope, message, context }
      },
    }
  }

  confirm(id: string | undefined) {
    if (id == null || id !== this.latest?.id) return false
    this.latest.confirmed = true
    const recovered = this.failed != null
    this.failed = undefined
    return recovered
  }
}

function sameMessage(
  previous: Required<AgentChatMessageInput>,
  message: Required<AgentChatMessageInput>,
): boolean {
  if (
    previous.text !== message.text ||
    previous.attachments.length !== message.attachments.length
  ) {
    return false
  }
  return previous.attachments.every((attachment, index) => {
    const candidate = message.attachments[index]
    return (
      attachment.data === candidate?.data &&
      attachment.mediaType === candidate.mediaType &&
      attachment.filename === candidate.filename
    )
  })
}

export async function createAgentChatInput(
  transport: AgentChatTransport,
  client: OmnaraClient,
  path: AgentChatScope,
  id: string,
  message: Required<AgentChatMessageInput>,
  context: readonly CreateAgentInputContentBlock[],
): Promise<AgentInput> {
  const { data } = await transport.createAgentInput({
    client,
    path,
    headers: { 'Idempotency-Key': id },
    body: {
      content_blocks: [
        ...context,
        ...(message.text === '' ? [] : [{ type: 'text' as const, text: message.text }]),
        ...message.attachments.map((attachment) => ({
          type: 'media' as const,
          media_type: attachment.mediaType,
          filename: attachment.filename,
          data: attachment.data,
        })),
      ],
    },
  })
  return data.agent_input
}

export class LocalChatSubmissions {
  private sent = new Set<string>()
  private conversation?: { key: string; settled: Promise<void> }

  sentInput = (key: string | undefined) => key != null && this.sent.has(key)

  submit(key: string, placement: LocalAgentInput['placement'], send: () => Promise<void>) {
    this.sent.add(key)
    const request = send()
    if (placement === 'conversation') {
      this.conversation = { key, settled: request }
    }
    return request
  }

  async localTurnInputKey(events: AgentEvent[], streamed: AgentEvent[], isWorking: boolean) {
    const turnID = latestAgentTurnID(events)
    if (isWorking && turnID != null) {
      const inTurn = (event: AgentEvent) =>
        event.turn_id === turnID &&
        event.event_kind === 'agent_input' &&
        event.input_kind !== 'config_change'
      const input = events.filter(inTurn).at(-1) ?? streamed.filter(inTurn).at(-1)
      if (
        input?.event_kind === 'agent_input' &&
        input.input_kind === 'content' &&
        this.sentInput(input.input_idempotency_key)
      ) {
        return input.input_idempotency_key
      }
    }
    const sent = this.conversation
    if (sent == null) return undefined
    const echoed = (event: AgentEvent) =>
      event.event_kind === 'agent_input' && event.input_idempotency_key === sent.key
    if (events.some(echoed) || streamed.some(echoed)) return undefined
    try {
      await sent.settled
    } catch (error) {
      if (error instanceof Error && isDefiniteSendFailure(error)) return undefined
    }
    return sent.key
  }
}
