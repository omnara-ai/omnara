/** @vitest-environment happy-dom */

import { OmnaraClientProvider, type ToolCallUpdateListener } from '@omnara/react'
import { type AgentEvent, createOmnaraClient, schemas, type ToolCallUpdate } from '@omnara/sdk'
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterContextProvider,
} from '@tanstack/react-router'
import { act, useEffect, useEffectEvent } from 'react'
import { afterEach, expect, it, vi } from 'vitest'

import { fakeApi, jsonResponse } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'

import { clickTool, pointAtTool } from './page-actions'
import { useAssistantPage, usePageActions } from './usePageActions'

const scope = { orgID: fakeId('org'), projectID: fakeId('proj'), agentID: fakeId('agt') }
const toolCallID = fakeId('tcl')
const retryID = `tcl_${'b'.repeat(26)}`
const nextID = `tcl_${'c'.repeat(26)}`
const pointID = `tcl_${'d'.repeat(26)}`
const turnID = fakeId('trn')
const actorID = fakeId('act')
const callsPath = `/api/v1/orgs/${scope.orgID}/projects/${scope.projectID}/agents/${scope.agentID}/tool-calls`
const agent = {
  org_id: scope.orgID,
  project_id: scope.projectID,
  agent_id: scope.agentID,
  agent_profile_id: null,
  parent_agent_id: null,
  root_agent_id: scope.agentID,
}
const ready: ToolCallUpdate = {
  ...agent,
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
  type: 'custom',
  created_at: stamp,
  timeout_seconds: 5,
}
const event = {
  ...agent,
  id: fakeId('evt'),
  created_at: stamp,
  turn_id: turnID,
  turn_sequence: 2,
}
const asked = {
  ...event,
  agent_input_id: fakeId('ain'),
  content_blocks: [],
  event_kind: 'agent_input',
  is_opening_event: true,
  input_kind: 'content',
  actor_id: actorID,
  input_idempotency_key: 'sent-here',
  sequence: 1,
} satisfies AgentEvent

const lateResult: AgentEvent = {
  ...event,
  turn_id: 'previous-turn',
  turn_sequence: 1,
  sequence: 2,
  is_opening_event: false,
  event_kind: 'tool_result',
  tool_call_id: retryID,
  outcome: 'succeeded',
  content_blocks: [],
}

type Subscribe = (listener: ToolCallUpdateListener) => () => void

function giveElementsALayout() {
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 10, 10))
  Element.prototype.checkVisibility = () => true
}

function setVisibility(state: DocumentVisibilityState) {
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue(state)
  document.dispatchEvent(new Event('visibilitychange'))
}

const dom = setupTestRoot()

afterEach(() => {
  vi.restoreAllMocks()
})

function mount() {
  giveElementsALayout()
  const root = createRootRoute()
  const router = createRouter({ routeTree: root, history: createMemoryHistory() })
  const clicked = vi.fn()
  const point = vi.fn()
  const targets = new Map<string, string>()
  let failedPost: string | undefined
  const api = fakeApi(
    [toolCallID, retryID, nextID, pointID].flatMap((id) => {
      const path = `${callsPath}/${id}`
      const tool = {
        ...call,
        id,
        name: id === pointID ? pointAtTool : clickTool,
        state: 'ready',
        expires_in_ms: 5000,
      }
      return [
        {
          method: 'GET',
          path,
          respond: () =>
            jsonResponse({ ...tool, input: { target: targets.get(id) ?? 'unpublished' } }),
        },
        {
          method: 'POST',
          path: `${path}/result`,
          respond: ({ body }) => {
            if (failedPost === id) {
              failedPost = undefined
              return jsonResponse({}, 503)
            }
            const result = schemas.zSubmitToolCallResultRequest.parse(body)
            return Response.json(
              {
                tool_call: {
                  ...tool,
                  input: {},
                  state: 'completed',
                  outcome: result.outcome,
                  completed_at: stamp,
                },
                tool_result: {
                  event_id: fakeId('evt'),
                  agent_id: scope.agentID,
                  tool_call_id: id,
                  ...result,
                  created_at: stamp,
                },
              },
              { status: 201 },
            )
          },
        },
      ]
    }),
  )
  const client = createOmnaraClient({
    baseUrl: 'https://omnara.test/api/v1',
    maxRetries: 0,
    fetch: api.fetch,
  })
  let announce: ToolCallUpdateListener | undefined
  const subscribe: Subscribe = (listener) => {
    announce = listener
    return () => {
      announce = undefined
    }
  }
  function Panel({
    events,
    enabled,
    loadOlder,
  }: {
    events: AgentEvent[]
    enabled: boolean
    loadOlder?: () => void
  }) {
    const page = useAssistantPage((snapshot) => snapshot())
    const captureInput = useEffectEvent(() => {
      const outline = page.context('sent-here')
      for (const [id, name] of [
        [toolCallID, 'Inspect'],
        [pointID, 'Inspect'],
        [retryID, 'Inspect details'],
      ] as const) {
        const line = outline.split('\n').find((line) => line.startsWith(`button "${name}"`))
        if (!line) throw new Error(`Missing ${name} in input outline`)
        targets.set(id, line)
      }
    })
    useEffect(() => {
      captureInput()
    }, [])
    usePageActions(
      scope,
      {
        events,
        subscribeToolCallUpdates: subscribe,
        sentInput: (key) => key === 'sent-here',
        hasOlderMessages: loadOlder != null,
        isLoadingOlderMessages: false,
        loadOlderMessages: loadOlder ?? (() => undefined),
      },
      actorID,
      page,
      enabled,
      { point, follow: () => undefined },
    )
    return (
      <>
        <button onClick={clicked}>Inspect</button>
        <button onClick={clicked}>Inspect details</button>
      </>
    )
  }
  function render(events: AgentEvent[], enabled = true, loadOlder?: () => void) {
    act(() => {
      dom.root.render(
        <OmnaraClientProvider client={client}>
          <RouterContextProvider router={router}>
            <Panel events={events} enabled={enabled} loadOlder={loadOlder} />
          </RouterContextProvider>
        </OmnaraClientProvider>,
      )
    })
  }
  render([asked])
  return {
    api,
    router,
    render,
    targets,
    clicked,
    point,
    failNextResult(id = toolCallID) {
      failedPost = id
    },
    reports: (id = toolCallID) => api.requestsTo('POST', `${callsPath}/${id}/result`),
    async announce(id = toolCallID, update: Partial<ToolCallUpdate> = {}) {
      await act(async () => {
        announce?.({
          ...ready,
          tool_call_id: id,
          name: id === pointID ? pointAtTool : clickTool,
          ...update,
        })
        await new Promise((done) => setTimeout(done, 0))
      })
    },
  }
}

function dashboardOutput(sequence: number, ...ids: string[]): AgentEvent {
  return {
    ...event,
    event_kind: 'model_output',
    is_opening_event: false,
    model_call_context_id: fakeId('mcc'),
    sequence,
    stop_reason: 'tool_use',
    content_blocks: ids.map((id) => ({
      type: 'tool_call',
      tool_call_id: id,
      tool_type: 'custom',
      name: id === pointID ? pointAtTool : clickTool,
      input: {},
    })),
  }
}
const proposed = dashboardOutput(2, toolCallID)

it('acts only on a live ready notification after the transcript changes or the listener reopens', async () => {
  const page = mount()
  page.render([asked, proposed])
  page.render([asked, proposed], false)
  await page.announce()
  page.render([asked, proposed])
  await act(() => new Promise((done) => setTimeout(done, 0)))
  expect(page.api.requests).toHaveLength(0)
  expect(page.clicked).not.toHaveBeenCalled()
  await page.announce()
  await expect.poll(() => page.reports()[0]?.body).toMatchObject({ outcome: 'succeeded' })
  expect(page.clicked).toHaveBeenCalledOnce()
})

it('ignores a hidden notification, unrelated tools and calls outside the assistant scope', async () => {
  const page = mount()
  page.render([asked, proposed])
  setVisibility('hidden')
  await page.announce()
  setVisibility('visible')
  await page.announce()
  for (const update of [
    { parent_tool_call_id: fakeId('tcl') },
    { name: 'unrelated' },
    { org_id: 'other' },
    { project_id: 'other' },
    { agent_id: 'other' },
  ])
    await page.announce(retryID, update)
  expect(page.api.requests).toHaveLength(0)
  expect(page.clicked).not.toHaveBeenCalled()
})

it('leaves a live call from a different tab’s input unanswered', async () => {
  const page = mount()
  page.render([{ ...asked, input_idempotency_key: 'other-tab' }, proposed])
  await page.announce()
  expect(page.api.requestsTo('GET', `${callsPath}/${toolCallID}`)).toHaveLength(1)
  expect(page.reports()).toHaveLength(0)
  expect(page.clicked).not.toHaveBeenCalled()
})

it('waits for ownership evidence for a live notification that arrived before its model output', async () => {
  const page = mount()
  page.render([asked, lateResult])
  await page.announce()
  expect(page.clicked).not.toHaveBeenCalled()
  page.render([asked, lateResult, dashboardOutput(3, toolCallID)])
  await expect.poll(() => page.reports()[0]?.body).toMatchObject({ outcome: 'succeeded' })
  expect(page.clicked).toHaveBeenCalledOnce()
})

it('loads the start of an incomplete turn only when a live call needs its owner', async () => {
  const page = mount()
  const recent = [lateResult, dashboardOutput(3, toolCallID)]
  const loadOlder = vi.fn(() => {
    page.render([asked, ...recent])
  })
  page.render(recent, true, loadOlder)
  expect(loadOlder).not.toHaveBeenCalled()
  await page.announce()
  await expect.poll(() => page.reports()[0]?.body).toMatchObject({ outcome: 'succeeded' })
  expect(loadOlder).toHaveBeenCalledOnce()
})

it.each([
  ['click', 'same page'],
  ['click', 'navigated'],
  ['click', 'hidden then visible'],
  ['point', 'navigated'],
])('replays a completed %s after a result POST fails (%s)', async (action, view) => {
  const page = mount()
  const id = action === 'point' ? pointID : toolCallID
  const performed = action === 'point' ? page.point : page.clicked
  const events = [asked, dashboardOutput(2, id)]
  page.failNextResult(id)
  page.render(events)
  await page.announce(id)
  const reports = () => page.reports(id)
  await expect.poll(reports, { timeout: 3000 }).toHaveLength(1)
  expect(performed).toHaveBeenCalledOnce()
  if (view === 'navigated') page.router.history.push('/models')
  if (view === 'hidden then visible') {
    setVisibility('hidden')
    setVisibility('visible')
  }
  page.render(events, false)
  page.render(events)
  await page.announce(id)
  await expect.poll(reports, { timeout: 3000 }).toHaveLength(2)
  expect(performed).toHaveBeenCalledOnce()
  expect(reports()[1]?.body).toMatchObject({ outcome: 'succeeded' })
  if (action === 'point') {
    expect(reports()[1]?.body).toEqual({
      outcome: 'succeeded',
      content_blocks: [{ type: 'text', text: 'Pointed at button "Inspect".' }],
    })
    return
  }
  const text = JSON.stringify(reports()[1]?.body)
  expect(text.includes('Latest page outline:')).toBe(view === 'same page')
  expect(text.includes('The outcome is unverified.')).toBe(view !== 'same page')
})

it.each(['stale ref', 'legacy label', 'successful point'])(
  'keeps the delivered sibling outline usable when a %s is redelivered after a 503',
  async (kind) => {
    const page = mount()
    const pointing = kind === 'successful point'
    const first = pointing ? pointID : toolCallID
    const outcome = pointing ? 'succeeded' : 'failed'
    if (!pointing) dom.container.querySelector('button')?.setAttribute('aria-label', 'Renamed')
    if (kind === 'legacy label') page.targets.set(toolCallID, 'Inspect')
    const { reports } = page
    page.failNextResult(first)
    const proposal = dashboardOutput(2, first, retryID)
    page.render([asked, proposal])
    await page.announce(first)
    await page.announce(retryID)
    await expect.poll(() => reports(retryID)).toHaveLength(1)
    expect(reports(first)[0]?.body).toMatchObject({ outcome })
    const result = schemas.zSubmitToolCallResultRequest.parse(reports(retryID)[0]?.body)
    expect(result.outcome).toBe(outcome)
    const block = result.content_blocks[0]
    const ref =
      block?.type === 'text' && /button "Inspect details" \[(e\d+)\]/.exec(block.text)?.[1]
    if (!ref) throw new Error('Missing the neighbor ref in the delivered sibling outline')
    const completed: AgentEvent = { ...lateResult, turn_id: turnID, turn_sequence: 2, outcome }
    const events = [asked, proposal, { ...completed, sequence: 3, tool_call_id: retryID }]
    page.render(events, false)
    page.render(events)
    await page.announce(first)
    await expect.poll(() => reports(first)).toHaveLength(2)
    expect(reports(first)[1]?.body).toMatchObject({ outcome })
    if (pointing) expect(reports(first)[1]?.body).toEqual(reports(first)[0]?.body)
    else expect(JSON.stringify(reports(first)[1]?.body)).toContain(ref)
    expect(page.clicked).toHaveBeenCalledTimes(pointing ? 1 : 0)
    page.targets.set(nextID, ref)
    page.render([
      ...events,
      { ...completed, sequence: 4, tool_call_id: first },
      dashboardOutput(5, nextID),
    ])
    await page.announce(nextID)
    await expect.poll(() => reports(nextID)[0]?.body).toMatchObject({ outcome: 'succeeded' })
    expect(page.clicked).toHaveBeenCalledTimes(pointing ? 2 : 1)
  },
)
