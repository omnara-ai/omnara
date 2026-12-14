/** @vitest-environment happy-dom */

import type { ToolCallUpdateListener } from '@omnara/react'
import { type AgentEvent, schemas, type ToolCallUpdate } from '@omnara/sdk'
import { act, useEffect, useEffectEvent } from 'react'
import { expect, it, vi } from 'vitest'

import { fakeApi, jsonResponse } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { renderIntegration } from '@/test/integration-render'
import { setupTestRoot } from '@/test/react-act'

import { clickTool, whoseCall } from './page-actions'
import { capturePage, releasePreviousPages } from './page-view'
import { giveElementsALayout } from './test-layout'
import { useAssistantPage, usePageActions } from './usePageActions'

const scope = { orgID: fakeId('org'), projectID: fakeId('proj'), agentID: fakeId('agt') }
const toolCallID = fakeId('tcl')
const nextID = `tcl_${'b'.repeat(26)}`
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
  tool_call_id: `tcl_${'c'.repeat(26)}`,
  outcome: 'succeeded',
  content_blocks: [],
}

type Subscribe = (listener: ToolCallUpdateListener) => () => void

function setVisibility(state: DocumentVisibilityState) {
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue(state)
  document.dispatchEvent(new Event('visibilitychange'))
}

const dom = setupTestRoot()

function mount({ loseFirstResult = false } = {}) {
  giveElementsALayout()
  const clicked = vi.fn()
  let target = ''
  const api = fakeApi(
    [toolCallID, nextID].flatMap((id) => {
      const path = `${callsPath}/${id}`
      const tool = {
        ...call,
        id,
        state: 'ready',
        expires_in_ms: 5000,
      }
      return [
        {
          method: 'GET',
          path,
          respond: () => jsonResponse({ ...tool, input: { target } }),
        },
        {
          method: 'POST',
          path: `${path}/result`,
          respond: ({ body }) => {
            if (loseFirstResult && id === toolCallID) return jsonResponse({}, 503)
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
  let announce: ToolCallUpdateListener | undefined
  const subscribe: Subscribe = (listener) => {
    announce = listener
    return () => {
      announce = undefined
    }
  }
  interface RenderOptions {
    enabled?: boolean
    loadOlder?: () => void
    inputKey?: string
  }
  function Panel({
    events,
    enabled = true,
    inputKey = 'sent-here',
    loadOlder,
  }: { events: AgentEvent[] } & RenderOptions) {
    const page = useAssistantPage((snapshot) => snapshot())
    const captureInput = useEffectEvent((key: string) => {
      const line = page
        .context(key)
        .split('\n')
        .find((line) => line.startsWith('button "Inspect"'))
      if (!line) throw new Error('Missing Inspect button in the input outline')
      target = line
    })
    useEffect(() => {
      captureInput(inputKey)
    }, [inputKey])
    usePageActions(
      scope,
      {
        events,
        subscribeToolCallUpdates: subscribe,
        sentInput: (key) => key === inputKey,
        hasOlderMessages: loadOlder != null,
        isLoadingOlderMessages: false,
        loadOlderMessages: loadOlder ?? (() => undefined),
      },
      actorID,
      page,
      enabled,
      () => undefined,
    )
    return <button onClick={clicked}>Inspect</button>
  }
  const { rerender, router } = renderIntegration(dom.root, api, <Panel events={[asked]} />)
  function render(events: AgentEvent[], options: RenderOptions = {}) {
    rerender(<Panel events={events} {...options} />)
  }
  return {
    api,
    router,
    render,
    clicked,
    reports: (id = toolCallID) => api.requestsTo('POST', `${callsPath}/${id}/result`),
    async announce(id = toolCallID, update: Partial<ToolCallUpdate> = {}) {
      await act(async () => {
        announce?.({
          ...ready,
          tool_call_id: id,
          ...update,
        })
        await new Promise((done) => setTimeout(done, 0))
      })
    },
  }
}

function dashboardOutput(sequence: number, id = toolCallID): AgentEvent {
  return {
    ...event,
    event_kind: 'model_output',
    is_opening_event: false,
    model_call_context_id: fakeId('mcc'),
    sequence,
    stop_reason: 'tool_use',
    content_blocks: [
      {
        type: 'tool_call',
        tool_call_id: id,
        tool_type: 'custom',
        name: clickTool,
        input: {},
      },
    ],
  }
}
const proposed = dashboardOutput(2)

it('acts only on a live ready notification after the transcript changes or the listener reopens', async () => {
  const page = mount()
  page.render([asked, proposed])
  page.render([asked, proposed], { enabled: false })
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
    await page.announce(nextID, update)
  expect(page.api.requests).toHaveLength(0)
  expect(page.clicked).not.toHaveBeenCalled()
  page.render([asked, proposed, dashboardOutput(3, nextID)])
  await page.announce(nextID)
  await expect.poll(() => page.reports(nextID)[0]?.body).toMatchObject({ outcome: 'succeeded' })
  expect(page.clicked).toHaveBeenCalledOnce()
})

it('rejects a click from an earlier visit to the same URL', async () => {
  const page = mount()
  page.render([asked, proposed])
  const { history } = page.router
  const original = history.location.href
  history.push('/models')
  history.back()
  expect(history.location.href).toBe(original)
  await page.announce()
  await expect.poll(() => page.reports()[0]?.body).toMatchObject({ outcome: 'failed' })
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

it.each(['visible', 'hidden while waiting'])(
  'waits for a live call’s model output before acting (%s)',
  async (visibility) => {
    const page = mount()
    page.render([asked, lateResult])
    await page.announce()
    expect(page.clicked).not.toHaveBeenCalled()
    const events = [asked, lateResult, dashboardOutput(3)]
    if (visibility === 'hidden while waiting') {
      setVisibility('hidden')
      setVisibility('visible')
      page.render([...events, dashboardOutput(4, nextID)])
      await page.announce(nextID)
      await expect.poll(() => page.reports(nextID)[0]?.body).toMatchObject({ outcome: 'succeeded' })
      expect(page.reports()).toHaveLength(0)
    } else {
      page.render(events)
      await expect.poll(() => page.reports()[0]?.body).toMatchObject({ outcome: 'succeeded' })
    }
    expect(page.clicked).toHaveBeenCalledOnce()
  },
)

it('loads the start of an incomplete turn only when a live call needs its owner', async () => {
  const page = mount()
  const recent = [lateResult, dashboardOutput(3)]
  const loadOlder = vi.fn(() => {
    page.render([asked, ...recent])
  })
  page.render(recent, { loadOlder })
  expect(loadOlder).not.toHaveBeenCalled()
  await page.announce()
  await expect.poll(() => page.reports()[0]?.body).toMatchObject({ outcome: 'succeeded' })
  expect(loadOlder).toHaveBeenCalledOnce()
})

it('never repeats a click or its failed result submission when the listener reopens', async () => {
  const page = mount({ loseFirstResult: true })
  const events = [asked, proposed]
  page.render(events)
  await page.announce()
  await expect.poll(() => page.reports()[0]?.body).toMatchObject({ outcome: 'succeeded' })
  expect(page.clicked).toHaveBeenCalledOnce()
  const firstRequests = page.api.requests.length

  page.render(events, { enabled: false })
  page.render(events)
  await page.announce()
  expect(page.api.requests).toHaveLength(firstRequests)
  expect(page.clicked).toHaveBeenCalledOnce()

  const followup = {
    ...asked,
    sequence: 3,
    is_opening_event: false,
    input_idempotency_key: 'follow-up',
  }
  page.render([...events, followup, dashboardOutput(4, nextID)], { inputKey: 'follow-up' })
  await page.announce(nextID)
  await expect.poll(() => page.reports(nextID)[0]?.body).toMatchObject({ outcome: 'succeeded' })
  expect(page.reports()).toHaveLength(1)
  expect(page.clicked).toHaveBeenCalledTimes(2)
})

it('rejects calls from a mixed-actor turn or before the local input', () => {
  const asker = { actorID, sent: (key?: string) => key === 'sent-here' }
  const ref = { turnID, toolCallID }
  const foreign = { ...asked, actor_id: fakeId('usr'), input_idempotency_key: 'other' }
  const local = { ...asked, sequence: 2, is_opening_event: false }
  expect(whoseCall([foreign, local, dashboardOutput(3)], ref, asker, false)).toEqual({
    kind: 'another',
  })
  expect(whoseCall([proposed, { ...local, sequence: 3 }], ref, asker, false)).toEqual({
    kind: 'another',
  })
})

it('releases the previous turn’s page without losing queued inputs', () => {
  const pages = new Map(['old', 'sent-here', 'queued'].map((key) => [key, capturePage(() => '/')]))
  releasePreviousPages(pages, [
    { ...asked, turn_id: 'previous-turn', turn_sequence: 1, input_idempotency_key: 'old' },
    asked,
    lateResult,
  ])
  expect([...pages.keys()]).toEqual(['sent-here', 'queued'])
})
