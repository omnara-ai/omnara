import {
  type AgentInput,
  ApiError,
  type CreateAgentInputContentBlock,
  type OmnaraClient,
  openAgentEventStream,
  sdk,
} from '@omnara/sdk'

import type { AgentChatMessageInput, AgentChatScope, AgentChatTransport } from './agent-chat-types'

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
