import { expect, it, vi } from 'vitest'

import { openAgentEventStream } from './agent-event-stream'
import { createOmnaraClient } from './client'
import { agentID, path, ready } from './custom-tool-worker-test-support'

it('streams frames even when the client defaults to data-only responses', async () => {
  const fetch = vi.fn<typeof globalThis.fetch>().mockResolvedValue(
    new Response(`data: ${JSON.stringify(ready)}\n\n`, {
      headers: { 'Content-Type': 'text/event-stream' },
    }),
  )
  const client = createOmnaraClient({ baseUrl: 'https://api.example.test', fetch })
  client.setConfig({ responseStyle: 'data' })
  const stream = openAgentEventStream({
    client,
    path: { ...path, agentID },
    onConnectionStateChange(state) {
      if (state.state === 'reconnecting') throw state.error
    },
  })
  try {
    await expect(stream.next()).resolves.toEqual({ value: ready, done: false })
    expect(fetch).toHaveBeenCalledOnce()
  } finally {
    await stream.return(undefined)
  }
})
