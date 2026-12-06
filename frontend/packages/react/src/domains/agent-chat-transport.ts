import {
  type AgentEvent,
  type AgentInput,
  ApiError,
  type OmnaraClient,
  openAgentEventStream,
  sdk,
} from '@omnara/sdk'
import { getAgentOptions } from '@omnara/sdk/tanstack'
import type { QueryClient } from '@tanstack/react-query'

import { latestAgentTurnID } from './agent-activity'
import type {
  AgentChatMessageInput,
  AgentChatScope,
  AgentChatSource,
  AgentChatTransport,
  LocalAgentInput,
} from './agent-chat-types'

const sourceLabels: Record<AgentChatSource, string> = { web: 'web app', cli: 'CLI' }

export function sourceHint(source: AgentChatSource): string {
  return `This message came from the Omnara ${sourceLabels[source]}. Reply with normal assistant text unless explicitly asked to send a message through an integration.`
}

export async function resolveAgentChatHint(
  client: OmnaraClient,
  queryClient: QueryClient,
  scope: AgentChatScope,
  source: AgentChatSource,
  context?: string,
): Promise<string | undefined> {
  const { agent } = await queryClient.query({
    ...getAgentOptions({ path: scope, client }),
    staleTime: 'static',
  })
  const sourceContext = agent.integration_target == null ? undefined : sourceHint(source)
  return [sourceContext, context].filter(Boolean).join('\n\n') || undefined
}

export const sdkAgentChatTransport: AgentChatTransport = {
  openAgentEventStream,
  createAgentInput: sdk.createAgentInput,
}

export function isDefiniteSendFailure(error: Error): boolean {
  if (!(error instanceof ApiError)) return false
  return error.status >= 400 && error.status < 500 && ![408, 429].includes(error.status)
}

export function sameMessage(
  previous: LocalAgentInput,
  message: Required<AgentChatMessageInput>,
): boolean {
  const previousAttachments = previous.attachments ?? []
  if (previous.text !== message.text || previousAttachments.length !== message.attachments.length) {
    return false
  }
  return previousAttachments.every((attachment, index) => {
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
  path: { orgID: string; projectID: string; agentID: string },
  id: string,
  message: Required<AgentChatMessageInput>,
  hint: string | undefined,
  signal?: AbortSignal,
): Promise<AgentInput> {
  const { data } = await transport.createAgentInput({
    client,
    path,
    headers: { 'Idempotency-Key': id },
    body: {
      content_blocks: [
        ...(hint == null
          ? []
          : [{ type: 'text' as const, text: hint, metadata: { omnara_hidden: 'true' } }]),
        ...(message.text === '' ? [] : [{ type: 'text' as const, text: message.text }]),
        ...message.attachments.map((attachment) => ({
          type: 'media' as const,
          media_type: attachment.mediaType,
          filename: attachment.filename,
          data: attachment.data,
        })),
      ],
    },
    signal,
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
