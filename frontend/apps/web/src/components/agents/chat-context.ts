import type { Agent, TextContentBlock } from '@omnara/sdk'

export function webChatContext(
  agent: Pick<Agent, 'integration_target'> | undefined,
  page?: string,
): TextContentBlock[] {
  const blocks: TextContentBlock[] = []
  if (agent?.integration_target != null) {
    blocks.push({
      type: 'text',
      text: 'This message came from the Omnara web app. Reply with normal assistant text unless explicitly asked to send a message through an integration.',
    })
  }
  if (page) blocks.push({ type: 'text', text: page })
  return blocks
}
