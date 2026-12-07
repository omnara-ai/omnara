/** @vitest-environment happy-dom */

import { OmnaraClientProvider, type ToolCallUpdateListener } from '@omnara/react'
import {
  type AgentEvent,
  createOmnaraClient,
  schemas,
  type ToolCallState,
  type ToolCallUpdate,
} from '@omnara/sdk'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Link,
  RouterContextProvider,
} from '@tanstack/react-router'
import { act, type ReactNode, useEffect, useEffectEvent } from 'react'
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
const callPath = `/api/v1/orgs/${scope.orgID}/projects/${scope.projectID}/agents/${scope.agentID}/tool-calls/${toolCallID}`
const callsPath = callPath.slice(0, callPath.lastIndexOf('/'))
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
  turn_sequence: 2,
  event_kind: 'agent_input',
  is_opening_event: true,
  input_kind: 'content',
  actor_id: actorID,
  input_idempotency_key: 'sent-here',
  sequence: 1,
} as AgentEvent
// SAFETY: as above.
const made = {
  turn_id: turnID,
  turn_sequence: 2,
  event_kind: 'model_output',
  sequence: 2,
  content_blocks: [{ type: 'tool_call', tool_call_id: toolCallID }],
} as AgentEvent

const lateResult: AgentEvent = {
  ...asked,
  id: fakeId('evt'),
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

function Actions({
  events,
  subscribe,
  capture,
  loadOlder,
  enabled,
  surface,
}: {
  events: AgentEvent[]
  subscribe: Subscribe
  capture: (outline: string) => void
  enabled: boolean
  loadOlder?: () => void
  surface: { follow: () => void; point: () => void }
}) {
  const page = useAssistantPage((snapshot) => snapshot())
  const captureInput = useEffectEvent(() => {
    capture(page.context('sent-here'))
  })
  useEffect(() => {
    captureInput()
  }, [])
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
    actorID,
    page,
    enabled,
    surface,
  )
  return null
}

const dom = setupTestRoot()

afterEach(() => {
  vi.restoreAllMocks()
})

function mount(
  labels: readonly string[] = [call.input.target],
  recheck?: () => void,
  expiresInMs = 5000,
) {
  const root = createRootRoute()
  const models = createRoute({ getParentRoute: () => root, path: '/models' })
  const router = createRouter({
    routeTree: root.addChildren([models]),
    history: createMemoryHistory(),
  })
  const targets = new Map<string, string>()
  function capture(outline: string) {
    for (const [index, id] of [toolCallID, retryID].entries()) {
      const label = labels[index] ?? labels[0]
      const line = outline
        .split('\n')
        .find((line) => line.includes(`"${label}"`) && /\[e\d+\]$/.test(line))
      targets.set(id, line ?? 'unpublished')
    }
  }
  let state: ToolCallState = 'ready'
  const held = new Map<string, Promise<void>>()
  const failures = new Set<string>()
  const resultFailures = new Set<string>()
  const api = fakeApi(
    [toolCallID, retryID, nextID, pointID].flatMap((id) => {
      const path = callPath.replace(toolCallID, id)
      let reads = 0
      return [
        {
          method: 'GET',
          path,
          respond: async () => {
            if (failures.delete(id))
              return jsonResponse({ code: 'service_unavailable', message: 'Try again' }, 503)
            await held.get(id)
            if (++reads === 2) recheck?.()
            return jsonResponse({
              ...call,
              id,
              name: id === pointID ? pointAtTool : clickTool,
              input: { target: targets.get(id === pointID ? toolCallID : id) ?? 'unpublished' },
              state,
              expires_in_ms: expiresInMs,
            })
          },
        },
        {
          method: 'POST',
          path: `${path}/result`,
          respond: () => {
            if (resultFailures.delete(id)) return jsonResponse({}, 503)
            return jsonResponse(
              {
                tool_call: {
                  ...call,
                  id,
                  state: 'completed',
                  outcome: 'failed',
                  completed_at: stamp,
                },
                tool_result: {
                  event_id: fakeId('evt'),
                  agent_id: scope.agentID,
                  tool_call_id: id,
                  outcome: 'failed',
                  content_blocks: [{ type: 'text', text: 'Recorded.' }],
                  created_at: stamp,
                },
              },
              201,
            )
          },
        },
      ]
    }),
  )
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', maxRetries: 0 })
  client.setConfig({ fetch: api.fetch })
  let announce: ToolCallUpdateListener = () => undefined
  const surface = { follow: vi.fn(), point: vi.fn() }
  const subscribe: Subscribe = (listener) => {
    announce = listener
    return () => {
      announce = () => undefined
    }
  }
  const render = (
    events: AgentEvent[],
    loadOlder?: () => void,
    enabled = true,
    children?: ReactNode,
  ) => {
    act(() => {
      dom.root.render(
        <OmnaraClientProvider client={client}>
          <RouterContextProvider router={router}>
            {children}
            <Actions
              events={events}
              capture={capture}
              subscribe={subscribe}
              loadOlder={loadOlder}
              enabled={enabled}
              surface={surface}
            />
          </RouterContextProvider>
        </OmnaraClientProvider>,
      )
    })
  }
  return {
    api,
    router,
    ...surface,
    render,
    targets,
    reports: (id = toolCallID) => api.requestsTo('POST', `${callsPath}/${id}/result`),
    failNextRead: (id: string) => failures.add(id),
    failNextResult: (id = toolCallID) => resultFailures.add(id),
    hold: (id: string) => {
      let release!: () => void
      held.set(
        id,
        new Promise<void>((resolve) => {
          release = resolve
        }),
      )
      return release
    },
    setState: (next: ToolCallState) => {
      state = next
    },
    announce: async (update: ToolCallUpdate = ready) => {
      await act(async () => {
        announce(update)
        await new Promise((resolve) => setTimeout(resolve, 0))
      })
    },
  }
}

function mountButton(label = 'Inspect', ...siblings: string[]) {
  giveElementsALayout()
  const labels = [label, ...siblings]
  const page = mount(labels)
  const clicked = vi.fn()
  const target = labels.map((name) => (
    <button key={name} onClick={clicked}>
      {name}
    </button>
  ))
  const render = (events: AgentEvent[], enabled = true) => {
    page.render(events, undefined, enabled, target)
  }
  render([asked])
  return { ...page, clicked, render }
}

function dashboardOutput(sequence: number, ...ids: string[]): AgentEvent {
  return {
    ...made,
    ...ready,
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
const siblings = dashboardOutput(2, toolCallID, retryID)

it.each([
  'permission restored',
  'authorization without a notification',
  'authorization while the tab was hidden',
  'concurrent ready notification',
] as const)('recovers a local ready click after %s', async (when) => {
  const page = mountButton()
  if (when !== 'permission restored') {
    page.setState('awaiting_authorization')
    page.render([asked, proposed])
    await vi.waitFor(() => {
      expect(page.api.requestsTo('GET', callPath)).toHaveLength(1)
    })
    if (when === 'authorization while the tab was hidden') {
      setVisibility('hidden')
      setVisibility('visible')
    }
    page.setState('ready')
    if (when !== 'authorization without a notification') await page.announce()
  } else {
    page.render([asked, proposed], false)
    await page.announce()
    expect(page.api.requestsTo('GET', callPath)).toHaveLength(0)
    page.render([asked, proposed])
  }
  await expect
    .poll(() => page.reports(), { timeout: 4000 })
    .toMatchObject([{ body: { outcome: 'succeeded' } }])
  expect(page.clicked).toHaveBeenCalledOnce()
})

it.each(['hidden', 'hidden before ready', 'foreign', 'completed'] as const)(
  'skips recovery of a %s proposal',
  async (why) => {
    const page = mount()
    page.render([asked])
    if (why === 'hidden' || why === 'hidden before ready') {
      setVisibility('hidden')
      if (why === 'hidden') await page.announce()
      setVisibility('visible')
    }
    const input = why === 'foreign' ? { ...asked, input_idempotency_key: 'another-tab' } : asked
    const events = [input, proposed]
    if (why === 'completed')
      events.push({ ...lateResult, turn_id: turnID, turn_sequence: 2, tool_call_id: toolCallID })
    page.render(events)
    await act(() => new Promise((resolve) => setTimeout(resolve, 0)))
    expect(page.api.requestsTo('GET', callPath)).toHaveLength(0)
    expect(page.api.requestsTo('GET', callsPath)).toHaveLength(0)
    if (why === 'hidden') {
      await page.announce()
      expect(page.api.requestsTo('GET', callPath)).toHaveLength(0)
      const next = dashboardOutput(3, retryID)
      page.render([...events, next])
      await page.announce({ ...ready, tool_call_id: retryID })
      await vi.waitFor(
        () => {
          expect(page.api.requestsTo('POST', `${callsPath}/${retryID}/result`)).toHaveLength(1)
        },
        { timeout: 3000 },
      )
    }
  },
)

it('abandons an already-ready sibling when the tab hides before its turn in line', async () => {
  const page = mountButton()
  const release = page.hold(toolCallID)
  page.render([asked, siblings])
  const sibling = `${callsPath}/${retryID}`
  await vi.waitFor(() => {
    expect(page.api.requestsTo('GET', sibling)).toHaveLength(1)
  })
  setVisibility('hidden')
  release()
  setVisibility('visible')
  await page.announce({ ...ready, tool_call_id: retryID })
  expect(page.api.requestsTo('GET', sibling)).toHaveLength(1)
  expect(page.clicked).not.toHaveBeenCalled()
})

it('stops checking a proposal that keeps waiting for permission', async () => {
  vi.useFakeTimers()
  try {
    const page = mount()
    page.setState('awaiting_permission')
    page.render([asked])
    page.render([asked, proposed])
    await vi.advanceTimersByTimeAsync(6000)
    const checks = page.api.requestsTo('GET', callPath).length
    expect(checks).toBeGreaterThan(1)
    expect(checks).toBeLessThanOrEqual(11)
    await vi.advanceTimersByTimeAsync(30000)
    expect(page.api.requestsTo('GET', callPath)).toHaveLength(checks)
  } finally {
    vi.useRealTimers()
  }
})

it.each(['slow first read', 'first read fails', 'slow second read'])(
  'recovers sibling calls in proposal order after a %s',
  async (when) => {
    const page = mountButton('Inspect', 'Inspect details')
    let release: (() => void) | undefined
    if (when === 'first read fails') page.failNextRead(toolCallID)
    else release = page.hold(when === 'slow first read' ? toolCallID : retryID)
    page.render([asked, siblings])
    await vi.waitFor(() => {
      expect(page.api.requestsTo('GET', `${callsPath}/${retryID}`)).toHaveLength(1)
    })
    if (when === 'slow second read') {
      await expect.poll(() => page.reports(), { timeout: 2000 }).toHaveLength(1)
    }
    release?.()
    await vi.waitFor(
      () => {
        const posts = page.api.requests.filter(({ method }) => method === 'POST')
        expect(posts.map(({ url }) => url.pathname)).toEqual([
          `${callPath}/result`,
          `${callsPath}/${retryID}/result`,
        ])
      },
      { timeout: 4500 },
    )
    expect(page.reports()[0]?.body).toMatchObject({ outcome: 'succeeded' })
    expect(page.reports(retryID)[0]?.body).toMatchObject({ outcome: 'failed' })
    expect(page.clicked).toHaveBeenCalledTimes(1)
  },
)

it.each(['local', 'foreign'])(
  'loads the missing %s opening before checking for ready calls',
  async (owner) => {
    const page = mount()
    page.render([asked])
    const start = owner === 'local' ? asked : { ...asked, input_idempotency_key: 'another-tab' }
    const load = vi.fn(() => {
      page.render([start, proposed])
    })
    page.render([proposed], load)
    expect(load).toHaveBeenCalledTimes(1)
    if (owner === 'local') {
      await vi.waitFor(
        () => {
          expect(page.api.requestsTo('POST', `${callPath}/result`)).toHaveLength(1)
        },
        { timeout: 3000 },
      )
    } else {
      expect(page.api.requestsTo('GET', callsPath)).toHaveLength(0)
      expect(page.api.requestsTo('GET', callPath)).toHaveLength(0)
    }
  },
)

it.each([
  ['plain link', '/models'],
  ['router link', '/models'],
  ['preventDefault', '/'],
  ['router blocker', '/'],
  ['approved async blocker', '/models'],
  ['sync redirect', '/other'],
  ['async redirect', '/other'],
])('activates a dashboard %s through its click handlers', async (kind, destination) => {
  giveElementsALayout()
  const page = mount(['Manage models'])
  const push = vi.spyOn(page.router.history, 'push')
  const hasBlocker = kind === 'router blocker' || kind === 'approved async blocker'
  const blocker = vi.fn(() => Promise.resolve(kind === 'router blocker'))
  if (hasBlocker) page.router.history.block({ blockerFn: blocker })
  function redirect() {
    page.router.history.push('/other')
    dom.container.insertAdjacentHTML('afterbegin', '<h2>Private destination</h2>')
  }
  const clicked = vi.fn((event: React.MouseEvent) => {
    if (kind === 'preventDefault' || destination === '/other') event.preventDefault()
    if (kind === 'sync redirect') redirect()
    if (kind === 'async redirect') queueMicrotask(redirect)
  })
  const link =
    kind === 'router link' || hasBlocker ? (
      <Link to="/models" onClick={clicked}>
        Manage models
      </Link>
    ) : (
      <a href="/models" onClick={clicked}>
        Manage models
      </a>
    )
  page.render([asked, made], undefined, true, link)
  await page.announce()
  await vi.waitFor(() => {
    const result = page.api.requestsTo('POST', `${callPath}/result`)[0]?.body
    expect(result).toMatchObject({ outcome: 'succeeded' })
    expect(JSON.stringify(result)).toContain('Clicked link')
    expect(JSON.stringify(result)).not.toContain('Private destination')
    const freshMessage = kind === 'approved async blocker' || destination === '/other'
    expect(JSON.stringify(result).includes('What the user sees')).toBe(!freshMessage)
    expect(JSON.stringify(result).includes('send a new message')).toBe(freshMessage)
  })
  expect(page.router.history.location.href).toBe(destination)
  expect(clicked).toHaveBeenCalledTimes(1)
  expect(push).toHaveBeenCalledTimes(kind === 'preventDefault' ? 0 : 1)
  expect(blocker).toHaveBeenCalledTimes(hasBlocker ? 1 : 0)
  expect(page.follow).toHaveBeenCalledTimes(kind === 'plain link' || kind === 'router link' ? 1 : 0)
})

it('follows a committed link while the destination loads and withholds an unverified outline', async () => {
  giveElementsALayout()
  const page = mount(['Manage models'], undefined, 2200)
  page.render(
    [asked, made],
    undefined,
    true,
    <Link
      to="/models"
      onClick={() => {
        dom.container.insertAdjacentHTML(
          'afterbegin',
          '<main><div class="state-loading">Loading private models</div></main>',
        )
      }}
    >
      Manage models
    </Link>,
  )
  await page.announce()
  await vi.waitFor(() => {
    expect(page.router.history.location.href).toBe('/models')
    expect(page.follow).toHaveBeenCalledTimes(1)
    expect(page.api.requestsTo('POST', `${callPath}/result`)).toHaveLength(0)
  })
  await vi.waitFor(
    () => {
      const result = page.api.requestsTo('POST', `${callPath}/result`)[0]?.body
      expect(result).toMatchObject({ outcome: 'succeeded' })
      expect(JSON.stringify(result)).toContain('Clicked link')
      expect(JSON.stringify(result)).not.toContain('What the user sees')
      expect(JSON.stringify(result)).not.toContain('Loading private models')
    },
    { timeout: 2500 },
  )
  expect(page.follow).toHaveBeenCalledTimes(1)
})

it.each([
  { href: 'https://other.example/models' },
  { href: '/outside-dashboard' },
  { href: '/models', target: '_blank' },
  { href: '/models', target: 'second-window' },
  { href: '/models', download: 'models' },
])('refuses a link that would leave the dashboard view, %o', async ({ href, ...attributes }) => {
  giveElementsALayout()
  const page = mount(['Manage models'])
  const clicked = vi.fn()
  page.render(
    [asked, made],
    undefined,
    true,
    <a href={href} {...attributes} onClick={clicked}>
      Manage models
    </a>,
  )
  await page.announce()
  await vi.waitFor(() => {
    expect(page.api.requestsTo('POST', `${callPath}/result`)[0]?.body).toMatchObject({
      outcome: 'failed',
    })
  })
  expect(clicked).not.toHaveBeenCalled()
  expect(page.router.history.location.href).toBe('/')
})

it('asks Omnara about a ready page call from the agent in the slot', async () => {
  const page = mount()
  page.render([])
  await page.announce()
  expect(page.api.requestsTo('GET', callPath)).toHaveLength(1)
})

it('handles a click after an older turn’s late result and before its own model output arrives', async () => {
  const page = mountButton()
  page.render([asked, lateResult])
  await page.announce()
  expect(page.api.requestsTo('GET', callPath)).toHaveLength(1)
  page.render([asked, lateResult, { ...made, sequence: 3 }])
  await expect
    .poll(() => page.reports(), { timeout: 4000 })
    .toMatchObject([{ body: { outcome: 'succeeded' } }])
  expect(page.clicked).toHaveBeenCalledOnce()
})

it('loads the start of a turn that began before the conversation on hand, then carries the call out', async () => {
  const page = mount()
  const recent = [lateResult, { ...made, sequence: 3 }]
  const loadOlder = vi.fn(() => {
    page.render([asked, ...recent])
  })
  page.render(recent, loadOlder)
  await page.announce()
  await expect
    .poll(() => page.reports(), { timeout: 4000 })
    .toMatchObject([{ body: { outcome: 'failed' } }])
  expect(loadOlder).toHaveBeenCalled()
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
      const page = mount(['Inspect'], () => {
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
        const pressed = when === 'while the clicked page settles'
        expect(results[0]?.body).toMatchObject({ outcome: pressed ? 'succeeded' : 'failed' })
        if (pressed) expect(JSON.stringify(results[0]?.body)).toContain('Clicked button')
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
  const clicked = vi.fn()
  const page = mount(['Inspect'], () =>
    dom.container.querySelector('button')?.setAttribute('aria-label', 'Inspect details'),
  )
  page.render([asked, made], undefined, true, <button onClick={clicked}>Inspect</button>)
  await page.announce()
  await vi.waitFor(() => {
    const result = page.api.requestsTo('POST', `${callPath}/result`)[0]?.body
    expect(result).toMatchObject({ outcome: 'failed' })
    expect(JSON.stringify(result)).toContain('Inspect details')
  })
  expect(clicked).not.toHaveBeenCalled()
})

it.each(['hidden tab', 'loading page'])(
  'reports the press without an outline for a %s',
  async (state) => {
    giveElementsALayout()
    const main = document.createElement('main')
    const button = document.createElement('button')
    button.textContent = 'Create'
    main.append(button)
    dom.container.before(main)
    try {
      const clicked = vi.fn(() => {
        const loading = document.createElement('div')
        loading.className = 'state-loading'
        loading.textContent = 'Private new page text'
        main.append(loading)
        if (state === 'hidden tab') setVisibility('hidden')
      })
      button.addEventListener('click', clicked)
      const page = mount(['Create'], undefined, 2400)
      page.failNextResult()
      page.render([asked, made])
      await page.announce()
      await vi.waitFor(
        () => {
          const response = page.api.requestsTo('POST', `${callPath}/result`)[0]?.body
          expect(response).toMatchObject({ outcome: 'succeeded' })
          expect(JSON.stringify(response)).toContain('Clicked button')
          expect(JSON.stringify(response)).not.toContain('Private new page')
        },
        { timeout: 3200 },
      )
      page.render([asked, made], undefined, false)
      page.render([asked, made])
      await page.announce()
      await vi.waitFor(() => {
        expect(page.api.requestsTo('POST', `${callPath}/result`)[1]?.body).toMatchObject({
          outcome: 'succeeded',
        })
      })
      expect(clicked).toHaveBeenCalledTimes(1)
    } finally {
      main.remove()
    }
  },
)

it.each([
  ['click', 'same page'],
  ['click', 'navigated'],
  ['click', 'hidden then visible'],
  ['point', 'navigated'],
])('replays a completed %s after a result POST fails (%s)', async (action, view) => {
  const now = Date.now
  let offset = 0
  vi.spyOn(Date, 'now').mockImplementation(() => now() + offset)
  const page = mountButton('Create')
  const id = action === 'point' ? pointID : toolCallID
  const performed = action === 'point' ? page.point : page.clicked
  const events = [asked, dashboardOutput(2, id)]
  page.failNextResult(id)
  page.render(events)
  const reports = () => page.reports(id)
  await expect.poll(reports, { timeout: 3000 }).toHaveLength(1)
  expect(performed).toHaveBeenCalledOnce()
  offset = 60_000
  if (view === 'navigated') page.router.history.push('/models')
  if (view === 'hidden then visible') {
    setVisibility('hidden')
    setVisibility('visible')
  }
  page.render(events, false)
  page.render(events)
  await page.announce({
    ...ready,
    tool_call_id: id,
    name: action === 'point' ? pointAtTool : clickTool,
  })
  await expect.poll(reports, { timeout: 3000 }).toHaveLength(2)
  expect(performed).toHaveBeenCalledOnce()
  expect(reports()[1]?.body).toMatchObject({ outcome: 'succeeded' })
  if (action === 'point') {
    expect(reports()[1]?.body).toEqual({
      outcome: 'succeeded',
      content_blocks: [{ type: 'text', text: 'Pointed at button "Create".' }],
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
    const page = mountButton('Inspect', 'Inspect details')
    const pointing = kind === 'successful point'
    const first = pointing ? pointID : toolCallID
    const outcome = pointing ? 'succeeded' : 'failed'
    if (!pointing) dom.container.querySelector('button')?.setAttribute('aria-label', 'Renamed')
    if (kind === 'legacy label') page.targets.set(toolCallID, 'Inspect')
    const { reports } = page
    page.failNextResult(first)
    const proposal = dashboardOutput(2, first, retryID)
    page.render([asked, proposal])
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
    await expect.poll(() => reports(nextID)[0]?.body).toMatchObject({ outcome: 'succeeded' })
    expect(page.clicked).toHaveBeenCalledTimes(pointing ? 2 : 1)
  },
)
