/** @vitest-environment happy-dom */

import { OmnaraClientProvider, type ToolCallUpdateListener } from '@omnara/react'
import { type AgentEvent, createOmnaraClient, type ToolCallUpdate } from '@omnara/sdk'
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { expect, it, vi } from 'vitest'

import { fakeApi, jsonResponse } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { enableReactActEnvironment } from '@/test/react-act'

import { clickTool } from './page-actions'
import { pageActionHost, usePageActions } from './usePageActions'

const scope = { orgID: fakeId('org'), projectID: fakeId('proj'), agentID: fakeId('agt') }
const toolCallID = fakeId('tcl')
const turnID = fakeId('trn')
const actorID = fakeId('act')
const callPath = `/api/v1/orgs/${scope.orgID}/projects/${scope.projectID}/agents/${scope.agentID}/tool-calls/${toolCallID}`
const ready: ToolCallUpdate = {
  org_id: scope.orgID,
  project_id: scope.projectID,
  agent_id: scope.agentID,
  agent_profile_id: null,
  parent_agent_id: null,
  root_agent_id: scope.agentID,
  tool_call_id: toolCallID,
  state: 'ready',
  name: clickTool,
}
const stamp = '2026-01-01T00:00:00Z'
const call = {
  id: toolCallID,
  agent_id: scope.agentID,
  turn_id: turnID,
  provider_call_id: 'call_1',
  name: clickTool,
  input: { target: 'Nothing with this name' },
  type: 'custom',
  created_at: stamp,
  timeout_seconds: 5,
}
// SAFETY: deciding whose a call is reads only these fields of the two events.
const asked = {
  turn_id: turnID,
  event_kind: 'agent_input',
  input_kind: 'content',
  actor_id: actorID,
  input_idempotency_key: 'sent-here',
  sequence: 1,
} as AgentEvent
// SAFETY: as above.
const made = {
  turn_id: turnID,
  event_kind: 'model_output',
  sequence: 2,
  content_blocks: [{ type: 'tool_call', tool_call_id: toolCallID }],
} as AgentEvent

type Subscribe = (listener: ToolCallUpdateListener) => () => void

function Actions({
  enabled,
  events,
  subscribe,
  loadOlder,
}: {
  enabled: boolean
  events: AgentEvent[]
  subscribe: Subscribe
  /** Set while the conversation has events from before the ones given. */
  loadOlder?: () => void
}) {
  usePageActions(
    scope,
    {
      events,
      hasOlderMessages: loadOlder != null,
      isLoadingOlderMessages: false,
      loadOlderMessages: loadOlder ?? (() => undefined),
      sentInput: (key) => key === 'sent-here',
      subscribeToolCallUpdates: subscribe,
    },
    { enabled, actorId: actorID },
  )
  return null
}

function mount() {
  const restore = enableReactActEnvironment()
  const container = document.createElement('div')
  const root = createRoot(container)
  const api = fakeApi([
    {
      method: 'GET',
      path: callPath,
      respond: () => jsonResponse({ ...call, state: 'ready', expires_in_ms: 5000 }),
    },
    {
      method: 'POST',
      path: `${callPath}/result`,
      respond: () =>
        jsonResponse(
          {
            tool_call: { ...call, state: 'completed', outcome: 'failed', completed_at: stamp },
            tool_result: {
              event_id: fakeId('evt'),
              agent_id: scope.agentID,
              tool_call_id: toolCallID,
              outcome: 'failed',
              content_blocks: [{ type: 'text', text: 'Recorded.' }],
              created_at: stamp,
            },
          },
          201,
        ),
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', maxRetries: 0 })
  client.setConfig({ fetch: api.fetch })
  let announce: ToolCallUpdateListener = () => undefined
  // One subscription for the life of the conversation, as the chat session gives.
  const subscribe: Subscribe = (listener) => {
    announce = listener
    return () => undefined
  }
  const render = (enabled: boolean, events: AgentEvent[], loadOlder?: () => void) => {
    act(() => {
      root.render(
        <OmnaraClientProvider client={client}>
          <Actions enabled={enabled} events={events} subscribe={subscribe} loadOlder={loadOlder} />
        </OmnaraClientProvider>,
      )
    })
  }
  return {
    api,
    render,
    announce: async () => {
      await act(async () => {
        announce(ready)
        await new Promise((resolve) => setTimeout(resolve, 0))
      })
    },
    unmount: () => {
      act(() => {
        root.unmount()
      })
      container.remove()
      restore()
    },
  }
}

it.each([
  { whose: 'the viewer’s own assistant', enabled: true, reads: 1 },
  { whose: 'an agent someone else created', enabled: false, reads: 0 },
])('asks Omnara about a ready page call from $whose $reads time(s)', async ({ enabled, reads }) => {
  const page = mount()
  try {
    page.render(enabled, [])
    await page.announce()
    expect(page.api.requestsTo('GET', callPath)).toHaveLength(reads)
  } finally {
    page.unmount()
  }
})

it('carries out a call announced before the model output that made it has arrived', async () => {
  const page = mount()
  try {
    page.render(true, [asked])
    await page.announce()
    expect(page.api.requestsTo('GET', callPath)).toHaveLength(1)
    // The conversation catches up, and the call turns out to be this window's.
    page.render(true, [asked, made])
    // The target is given a moment to appear before the answer says it is not there.
    await vi.waitFor(
      () => {
        expect(
          page.api.requestsTo('POST', `${callPath}/result`).map(({ body }) => body),
        ).toMatchObject([{ outcome: 'failed' }])
      },
      { timeout: 4000 },
    )
  } finally {
    page.unmount()
  }
})

it('loads the start of a turn that began before the conversation on hand, then carries the call out', async () => {
  const page = mount()
  try {
    // Only the end of the turn is loaded, so who else spoke in it is not known yet.
    const loadOlder = vi.fn(() => {
      page.render(true, [asked, made])
    })
    page.render(true, [made], loadOlder)
    await page.announce()
    await vi.waitFor(
      () => {
        expect(
          page.api.requestsTo('POST', `${callPath}/result`).map(({ body }) => body),
        ).toMatchObject([{ outcome: 'failed' }])
      },
      { timeout: 4000 },
    )
    expect(loadOlder).toHaveBeenCalled()
  } finally {
    page.unmount()
  }
})

it('reports a click that happened even though the user stopped looking as it landed', async () => {
  // happy-dom has no layout, so nothing would count as shown.
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 10, 10))
  Element.prototype.checkVisibility = () => true
  const looking = new AbortController()
  const button = document.createElement('button')
  button.textContent = 'Open'
  button.addEventListener('click', () => {
    looking.abort()
  })
  document.body.append(button)
  try {
    const host = pageActionHost({
      router: {
        getMatchedRoutes: () => [null, null, null],
        history: { push: () => undefined },
        state: { isLoading: false },
      },
      looking: () => looking.signal,
      whose: () => 'ours',
      loadEarlier: () => undefined,
      read: () => Promise.resolve({ ready: true, leftMs: 5000 }),
      point: () => undefined,
      follow: () => undefined,
    })
    const clicked = host.click(button, {
      signal: looking.signal,
      deadline: Date.now() + 5000,
      stillWaiting: () => Promise.resolve(true),
    })
    await expect(clicked).resolves.toMatchObject({ outcome: 'clicked' })
    expect(looking.signal.aborted).toBe(true)
  } finally {
    button.remove()
    vi.restoreAllMocks()
  }
})
