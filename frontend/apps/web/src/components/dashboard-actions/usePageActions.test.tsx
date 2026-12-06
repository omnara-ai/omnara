/** @vitest-environment happy-dom */

import { OmnaraClientProvider, type ToolCallUpdateListener } from '@omnara/react'
import { type AgentEvent, createOmnaraClient, type ToolCallUpdate } from '@omnara/sdk'
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterContextProvider,
} from '@tanstack/react-router'
import { act, useEffect } from 'react'
import { afterEach, expect, it, vi } from 'vitest'

import { fakeApi, jsonResponse } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'

import { clickTool } from './page-actions'
import { capturePage } from './page-view'
import { pageActionHost, useAssistantPage, usePageActions } from './usePageActions'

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
  caller: 'model',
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

function giveElementsALayout() {
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 10, 10))
  Element.prototype.checkVisibility = () => true
}

function Actions({
  events,
  subscribe,
  loadOlder,
}: {
  events: AgentEvent[]
  subscribe: Subscribe
  loadOlder?: () => void
}) {
  const page = useAssistantPage((snapshot) => snapshot())
  useEffect(() => {
    if (!page.inputs.has('sent-here')) page.context('sent-here')
  }, [page])
  usePageActions(
    scope,
    {
      events,
      isWorking: true,
      hasOlderMessages: loadOlder != null,
      isLoadingOlderMessages: false,
      loadOlderMessages: loadOlder ?? (() => undefined),
      sentInput: (key) => key === 'sent-here',
      subscribeToolCallUpdates: subscribe,
    },
    actorID,
    page,
    true,
    { point: () => undefined, follow: () => undefined },
  )
  return null
}

const dom = setupTestRoot()

afterEach(() => {
  vi.restoreAllMocks()
})

function mount(target = call.input.target, recheck?: () => void) {
  const router = createRouter({ routeTree: createRootRoute(), history: createMemoryHistory() })
  let reads = 0
  const api = fakeApi([
    {
      method: 'GET',
      path: callPath,
      respond: () => {
        if (++reads === 2) recheck?.()
        return jsonResponse({ ...call, input: { target }, state: 'ready', expires_in_ms: 5000 })
      },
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
  const subscribe: Subscribe = (listener) => {
    announce = listener
    return () => undefined
  }
  const render = (events: AgentEvent[], loadOlder?: () => void) => {
    act(() => {
      dom.root.render(
        <OmnaraClientProvider client={client}>
          <RouterContextProvider router={router}>
            <Actions events={events} subscribe={subscribe} loadOlder={loadOlder} />
          </RouterContextProvider>
        </OmnaraClientProvider>,
      )
    })
  }
  return {
    api,
    router,
    render,
    announce: async (update: ToolCallUpdate = ready) => {
      await act(async () => {
        announce(update)
        await new Promise((resolve) => setTimeout(resolve, 0))
      })
    },
  }
}

it('asks Omnara about a ready page call from the agent in the slot', async () => {
  const page = mount()
  page.render([])
  await page.announce()
  expect(page.api.requestsTo('GET', callPath)).toHaveLength(1)
})

it('carries out a call announced before the model output that made it has arrived', async () => {
  const page = mount()
  page.render([asked])
  await page.announce()
  expect(page.api.requestsTo('GET', callPath)).toHaveLength(1)
  page.render([asked, made])
  await vi.waitFor(
    () => {
      expect(
        page.api.requestsTo('POST', `${callPath}/result`).map(({ body }) => body),
      ).toMatchObject([{ outcome: 'failed' }])
    },
    { timeout: 4000 },
  )
})

it('loads the start of a turn that began before the conversation on hand, then carries the call out', async () => {
  const page = mount()
  const loadOlder = vi.fn(() => {
    page.render([asked, made])
  })
  page.render([made], loadOlder)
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
})

it('withholds the new page after the user stopped looking as the click landed', async () => {
  giveElementsALayout()
  const looking = new AbortController()
  const button = document.createElement('button')
  button.textContent = 'Open'
  button.addEventListener('click', () => {
    looking.abort()
  })
  dom.container.append(button)
  const page = capturePage(() => window.location.href)
  const host = pageActionHost({
    router: {
      getMatchedRoutes: () => [null, null, null],
      history: { push: () => undefined },
      state: { isLoading: false },
    },
    looking: () => looking.signal,
    whose: () => ({ kind: 'ours', key: 'sent-here' }),
    page: () => page,
    loadEarlierConversation: () => undefined,
    read: () => Promise.resolve({ ready: true, leftMs: 5000 }),
    point: () => undefined,
    follow: () => undefined,
  })
  const clicked = host.click(button, {
    signal: looking.signal,
    deadline: Date.now() + 5000,
    page: () => {
      looking.signal.throwIfAborted()
      return page
    },
    stillWaiting: () => Promise.resolve(true),
  })
  await expect(clicked).rejects.toThrow()
  expect(looking.signal.aborted).toBe(true)
})

it('ignores program, unrelated tool and wrong organization notifications before reading calls', async () => {
  const page = mount()
  page.render([asked, made])
  await page.announce({ ...ready, parent_tool_call_id: fakeId('tcl') })
  await page.announce({ ...ready, name: 'unrelated' })
  await page.announce({ ...ready, org_id: 'org_other' })
  expect(page.api.requestsTo('GET', callPath)).toHaveLength(0)
})

it.each(['before the call', 'during the readiness check', 'while the clicked page settles'])(
  'withholds the replacement page when navigation occurs %s',
  async (when) => {
    giveElementsALayout()
    const button = document.createElement('button')
    button.textContent = 'Inspect'
    dom.container.before(button)
    try {
      const page = mount('Inspect', () => {
        if (when === 'during the readiness check') navigate()
      })
      function navigate() {
        page.router.history.push('/other')
        button.textContent = 'Confidential replacement content'
      }
      const clicked = vi.fn(() => {
        if (when === 'while the clicked page settles') queueMicrotask(navigate)
      })
      button.addEventListener('click', clicked)
      page.render([asked, made])
      if (when === 'before the call') navigate()
      await page.announce()
      await vi.waitFor(() => {
        const results = page.api.requestsTo('POST', `${callPath}/result`)
        expect(results).toHaveLength(1)
        expect(results[0]?.body).toMatchObject({ outcome: 'failed' })
        expect(JSON.stringify(results[0]?.body)).not.toContain('Confidential')
      })
      expect(clicked).toHaveBeenCalledTimes(when === 'while the clicked page settles' ? 1 : 0)
    } finally {
      button.remove()
    }
  },
)

it('does not click a control repurposed in place after the input was sent', async () => {
  giveElementsALayout()
  const button = document.createElement('button')
  button.textContent = 'Inspect'
  dom.container.before(button)
  try {
    const page = mount('Inspect', () => {
      button.textContent = 'Delete'
    })
    const click = vi.fn()
    button.addEventListener('click', click)
    page.render([asked, made])
    await page.announce()
    await vi.waitFor(() => {
      expect(page.api.requestsTo('POST', `${callPath}/result`)[0]?.body).toMatchObject({
        outcome: 'failed',
      })
    })
    expect(click).not.toHaveBeenCalled()
  } finally {
    button.remove()
  }
})
