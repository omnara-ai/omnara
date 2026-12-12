/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, type CustomToolHandlerResult } from '@omnara/sdk'
import { getCurrentUserOptions } from '@omnara/sdk/tanstack'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRouter,
  Link,
  RouterProvider,
  useRouterState,
  useSearch,
} from '@tanstack/react-router'
import { act, type ComponentProps, type ReactNode, useState } from 'react'
import { expect, expectTypeOf, it, onTestFinished, vi } from 'vitest'

import { ProfileReferenceLink } from '@/components/agents/AgentReferenceLinks'
import { AgentsSection } from '@/components/agents/AgentsSection'
import { DataTable } from '@/components/data-table/DataTable'
import { NavigationLink } from '@/components/ui/navigation-link'
import { Sidebar, SidebarProvider, SidebarTrigger } from '@/components/ui/sidebar'
import type { PageRouter } from '@/lib/dashboard-page'
import { router as dashboard } from '@/router'
import { AgentConfigToggle } from '@/routes/AgentView'
import { fakeApi, jsonResponse } from '@/test/fake-api'
import { currentUser, currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'

import { cursorID } from './assistant-cursor'
import { clickTool, createPageTools, pointAtTool } from './page-actions'
import { capturePage, PageChanged, SnapshotChanged } from './page-view'
import { pageActionHost, type Surroundings } from './usePageActions'

const projectId = fakeId('proj')
const profileId = fakeId('aprf')
const agent = {
  id: fakeId('agt'),
  project_id: projectId,
  org_id: fakeId('org'),
  agent_profile_id: profileId,
  name: 'Reviewer',
  state: 'active' as const,
  created_at: '2026-01-01T00:00:00Z',
  updated_at: '2026-01-01T00:00:00Z',
}
const events = `/projects/${projectId}/agents/${agent.id}/events`
const configuration = `/projects/${projectId}/agent-profiles/${profileId}/configuration`

function ReferencePages() {
  const path = useRouterState({ select: (state) => state.location.pathname })
  if (path.endsWith('/events'))
    return (
      <ProfileReferenceLink projectId={projectId} profileId={profileId} name="Research profile" />
    )
  if (path.endsWith('/configuration')) return <h1>Profile settings</h1>
  return (
    <AgentsSection
      orgId={agent.org_id}
      projectId={projectId}
      profileId={profileId}
      canManage={false}
      emptyMessage="No agents"
    />
  )
}

const dom = setupTestRoot()

function giveElementsALayout() {
  const placed = new Map<Element, DOMRect>()
  let measured: Element | null = null
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockImplementation(function (this: Element) {
    return placed.get(this) ?? new DOMRect(0, 0, 10, 10)
  })
  Element.prototype.checkVisibility = () => true
  vi.spyOn(document, 'elementFromPoint').mockImplementation((x, y) => {
    const onTop = [...placed]
      .reverse()
      .find(([, box]) => x >= box.left && x <= box.right && y >= box.top && y <= box.bottom)
    return onTop?.[0] ?? measured
  })
  vi.stubGlobal(
    'IntersectionObserver',
    class {
      constructor(private readonly notify: (entries: { intersectionRect: DOMRect }[]) => void) {}
      observe(element: Element) {
        measured = element
        this.notify([{ intersectionRect: element.getBoundingClientRect() }])
      }
      disconnect = vi.fn()
    },
  )
  onTestFinished(() => {
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
  })
  return (element: Element | null, box: DOMRect) => {
    if (!element) throw new Error('Expected an element to place')
    placed.set(element, box)
  }
}

function appendEvent(text: string) {
  const event = document.createElement('p')
  event.textContent = text
  dom.container.before(event)
  onTestFinished(() => {
    event.remove()
  })
}

function targetLine(outline: string, label: string) {
  const line = outline
    .split('\n')
    .find((line) => line.includes(`"${label}"`) && /\[e\d+\]$/.test(line))
  if (!line) throw new Error(`Missing outlined target: ${label}`)
  return line
}

function resultText(result: CustomToolHandlerResult | undefined) {
  const block = result && 'content_blocks' in result ? result.content_blocks[0] : undefined
  if (block?.type !== 'text') throw new Error('Expected a text result')
  return block.text
}

function pageActions(location: () => string, router?: PageRouter, approaching?: () => void) {
  const page = capturePage(location)
  const scope = new AbortController()
  const point = vi.fn()
  const findingOwner = vi.fn()
  const read = vi.fn<Surroundings['read']>(() =>
    Promise.resolve().then(() => {
      approaching?.()
      return { ready: true, leftMs: 5000 }
    }),
  )
  const tools = createPageTools(
    pageActionHost({
      router,
      page: () => {
        findingOwner()
        return page
      },
      whose: () => ({ kind: 'ours', key: 'input' }),
      loadEarlierConversation: vi.fn(),
      read,
      point,
    }),
  )
  let callID = 0
  return {
    point,
    findingOwner,
    read,
    outline: page.outline,
    call: (name: typeof clickTool | typeof pointAtTool, target: string, answerBy?: Date) => {
      const toolCallID = String(++callID)
      return tools.inLine(toolCallID, scope.signal, () =>
        tools.tools[name]({
          agentID: agent.id,
          turnID: 'turn',
          name,
          input: { target },
          toolCallID,
          signal: scope.signal,
          answerBy,
        }),
      )
    },
  }
}

async function renderDashboard(path: string, Page: () => ReactNode) {
  const place = giveElementsALayout()
  const queryClient = new QueryClient()
  const api = fakeApi([
    {
      method: 'GET',
      path: `/api/v1/orgs/${agent.org_id}/projects/${projectId}/agents`,
      respond: () => jsonResponse({ data: [agent], next_cursor: null }),
    },
  ])
  const omnaraClient = createOmnaraClient({
    baseUrl: window.location.origin + '/api/v1',
    fetch: api.fetch,
  })
  queryClient.setQueryData(
    getCurrentUserOptions({ client: omnaraClient }).queryKey,
    currentUser([currentUserOrg()]),
  )
  const router = createRouter({
    routeTree: dashboard.routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
    context: { queryClient, omnaraClient },
    defaultPendingMs: 0,
  })
  const rootComponent = router.routeTree.options.component
  router.routeTree.update({ component: Page })
  let generation = 0
  const unsubscribe = router.history.subscribe(() => {
    generation++
  })
  onTestFinished(() => {
    router.routeTree.update({ component: rootComponent })
    unsubscribe()
  })
  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={omnaraClient}>
        <QueryClientProvider client={queryClient}>
          <RouterProvider router={router} />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await router.load()
  })
  const location = () => JSON.stringify([generation, router.history.location.href])
  return {
    router,
    location,
    place,
    capture: (approaching?: () => void) => pageActions(location, router, approaching),
  }
}

it('continues from an agent link to its profile while new events arrive', async () => {
  const { router, capture } = await renderDashboard(`/projects/${projectId}/agents`, ReferencePages)
  await vi.waitFor(() => {
    expect(dom.container.querySelector('a')?.textContent).toBe('Reviewer')
  })
  const { call, outline } = capture(() => {
    if (router.state.location.pathname === events) appendEvent('Tool finished')
  })
  const first = await call(clickTool, targetLine(outline, 'Reviewer'))
  expect(first).toMatchObject({ outcome: 'succeeded' })
  expect(router.state.location.href).toBe(events)
  expect(JSON.stringify(first)).toContain('Research profile')
  appendEvent('Agent replied')
  const second = await call(clickTool, targetLine(resultText(first), 'Research profile'))
  expect(second).toMatchObject({ outcome: 'succeeded' })
  expect(router.state.location.href).toBe(configuration)
  expect(JSON.stringify(second)).toContain('Profile settings')
})

it('opens configuration in place and preserves the trace selection', async () => {
  const close = vi.fn()
  function AgentHeader() {
    const search = useSearch({ strict: false })
    return (
      <AgentConfigToggle
        open={search.config === true}
        view="traces"
        projectId={projectId}
        agentId={agent.id}
        onClose={close}
      />
    )
  }
  const traces = `/projects/${projectId}/agents/${agent.id}/traces?turn=turn-1&span=span-1`
  const { router, capture } = await renderDashboard(traces, AgentHeader)
  const entries = router.history.length
  const { call, outline } = capture()
  const opened = await call(clickTool, targetLine(outline, 'Agent configuration'))
  expect(opened).toMatchObject({ outcome: 'succeeded' })
  expect(router.state.location.href).toBe(`${traces}&config=true`)
  expect(router.history.length).toBe(entries)
  expect(JSON.stringify(opened)).toContain('button \\"Agent configuration\\"')
  appendEvent('Turn completed')
  const closing = await call(clickTool, targetLine(resultText(opened), 'Agent configuration'))
  expect(closing).toMatchObject({ outcome: 'failed' })
  expect(resultText(closing)).toContain('Agent configuration')
  expect(close).not.toHaveBeenCalled()
})

it.each([clickTool, pointAtTool] as const)(
  'refuses labels, URLs and invented lines for %s',
  async (tool) => {
    const { router, capture } = await renderDashboard(events, ReferencePages)
    for (const invalid of ['Research profile', configuration, 'link "Wrong"']) {
      const { call, point, outline } = capture()
      const ref = /\[e\d+\]$/.exec(targetLine(outline, 'Research profile'))?.[0]
      const target = invalid === 'link "Wrong"' ? `${invalid} ${ref}` : invalid
      const result = await call(tool, target)
      expect(result).toMatchObject({ outcome: 'failed' })
      if (invalid === 'link "Wrong"') expect(resultText(result)).toContain('Copy the whole line')
      expect(point).not.toHaveBeenCalled()
      expect(router.state.location.href).toBe(events)
    }
  },
)

it('points to the selected duplicate link and clicks it using the same ref after log updates', async () => {
  const { router, capture } = await renderDashboard(events, () => (
    <table>
      <tbody>
        {['first', 'second'].map((turn) => (
          <tr key={turn}>
            <td>
              <NavigationLink
                to="/projects/$projectId/agents/$agentId/traces"
                params={{ projectId, agentId: agent.id }}
                search={{ turn }}
              >
                Review
              </NavigationLink>
            </td>
            <td>Running</td>
          </tr>
        ))}
      </tbody>
    </table>
  ))
  const { call, point, outline } = capture()
  const duplicate = outline.split('\n').filter((line) => line.startsWith('link "Review"'))
  expect(duplicate).toHaveLength(2)
  const ref = /\[(e\d+)\]$/.exec(duplicate[1] ?? '')?.[1]
  if (!ref) throw new Error('Missing second link ref')
  const link = dom.container.querySelector('a[href$="turn=second"]')
  appendEvent('New activity')
  await expect(call(pointAtTool, `[${ref}]`)).resolves.toMatchObject({ outcome: 'succeeded' })
  expect(point).toHaveBeenCalledWith(expect.objectContaining({ element: link }))
  const status = link?.closest('tr')?.lastElementChild
  if (!status) throw new Error('Missing turn status')
  status.textContent = 'Completed'
  await expect(call(clickTool, ref)).resolves.toMatchObject({ outcome: 'succeeded' })
  expect(router.state.location.href).toBe(
    `/projects/${projectId}/agents/${agent.id}/traces?turn=second`,
  )
})

it.each(['expand', 'already expanded', 'row handler', 'row action'] as const)(
  'checks the original row after more data arrives for %s',
  async (kind) => {
    const activated = vi.fn()
    function EventLog() {
      const [rows, setRows] = useState(['First event'])
      const columns = [{ id: 'event', header: 'Event', cell: (value: string) => value }]
      return (
        <>
          <style>{'.cursor-pointer { cursor: pointer }'}</style>
          <button
            onClick={() => {
              setRows([...rows, 'New event'])
            }}
          >
            Load more
          </button>
          <DataTable
            data={rows}
            getRowId={(value) => value}
            emptyMessage="No events"
            columns={
              kind === 'row action'
                ? [
                    ...columns,
                    {
                      id: 'actions',
                      header: 'Actions',
                      isActions: true,
                      cell: () => <button onClick={activated}>Review</button>,
                    },
                  ]
                : columns
            }
            rowExpanded={kind === 'row handler' ? undefined : (value) => `Details for ${value}`}
            onRowClick={kind === 'row handler' ? activated : undefined}
          />
        </>
      )
    }
    const { capture } = await renderDashboard(events, EventLog)
    const { call, outline } = capture()
    const target =
      kind === 'row action' ? targetLine(outline, 'Review') : targetLine(outline, 'First event')
    const row = dom.container.querySelector('tbody tr')
    const more = [...dom.container.querySelectorAll('button')].find(
      (button) => button.textContent === 'Load more',
    )
    if (!(row instanceof HTMLElement) || !more)
      throw new Error('Expected an event row and pagination')
    act(() => {
      if (kind === 'already expanded') row.click()
      more.click()
    })
    await expect(call(clickTool, target)).resolves.toMatchObject({
      outcome: kind === 'expand' ? 'succeeded' : 'failed',
    })
    expect(activated).not.toHaveBeenCalled()
    if (kind === 'expand' || kind === 'already expanded') {
      expect(dom.container.textContent).toContain('Details for First event')
    }
  },
)

it('leaves a button untouched if its action changes before the press', async () => {
  const pressed = vi.fn()
  const { capture } = await renderDashboard(events, () => <button onClick={pressed}>Pause</button>)
  const { call, outline } = capture(() => {
    dom.container.querySelector('button')?.setAttribute('aria-label', 'Resume')
  })
  const result = await call(clickTool, targetLine(outline, 'Pause'))
  expect(result).toMatchObject({ outcome: 'failed' })
  expect(pressed).not.toHaveBeenCalled()
})

it('leaves the button untouched when it cannot confirm the request is still active', async () => {
  const pressed = vi.fn()
  const { capture } = await renderDashboard(events, () => <button onClick={pressed}>Pause</button>)
  const { call, outline } = capture(() => {
    throw new Error('offline')
  })
  const result = await call(clickTool, targetLine(outline, 'Pause'))
  expect(pressed).not.toHaveBeenCalled()
  expect(result?.outcome).toBe('failed')
  expect(resultText(result)).toContain('Could not confirm the request was still active')
})

it('leaves the button untouched when its final ownership lookup runs past the deadline', async () => {
  const { capture } = await renderDashboard(events, () => <button>Pause</button>)
  const pointerDown = vi.fn()
  dom.container.querySelector('button')?.addEventListener('pointerdown', pointerDown)
  const answerBy = new Date(Date.now() + 5000)
  let arrived = false
  let hitTested = false
  const { call, outline, findingOwner } = capture(() => {
    arrived = true
  })
  const hits = vi.spyOn(document, 'elementFromPoint')
  const hitTest = hits.getMockImplementation()
  hits.mockImplementation((x, y) => {
    hitTested = arrived
    return hitTest?.(x, y) ?? null
  })
  findingOwner.mockImplementation(() => {
    if (hitTested) vi.spyOn(Date, 'now').mockReturnValue(answerBy.getTime() - 400)
  })
  const result = await call(clickTool, targetLine(outline, 'Pause'), answerBy)
  expect(result).toEqual({ outcome: 'deferred' })
  expect(pointerDown).not.toHaveBeenCalled()
})

it('requires a fresh outline for ordinary links and commands', async () => {
  const changeContent = () => {
    appendEvent('Command ran')
  }
  const { location, capture } = await renderDashboard(events, () => (
    <>
      <a href={configuration}>Profile</a>
      <Link to="/projects/$projectId/agents" params={{ projectId }} onClick={changeContent}>
        Show agents
      </Link>
      <button onClick={changeContent}>Show details</button>
    </>
  ))
  const page = capturePage(location)
  const targets = ['Profile', 'Show agents', 'Show details'].map((name) =>
    targetLine(page.outline, name),
  )
  appendEvent('Agent replied')
  for (const target of targets) {
    expect(() => page.resolve(target, 'click')).toThrow('The surrounding page changed')
  }
  const fresh = capture()
  const result = await fresh.call(clickTool, targetLine(fresh.outline, 'Show details'))
  expect(result).toMatchObject({ outcome: 'succeeded' })
  expect(JSON.stringify(result)).toContain('Command ran')
})

it.each([
  ['href', `${configuration}?tab=secrets`],
  ['aria-label', 'Archived profile'],
  ['aria-current', 'page'],
  ['aria-hidden', 'true'],
])('requires a fresh outline when a navigation link changes its %s', async (attribute, value) => {
  const { location } = await renderDashboard(events, ReferencePages)
  const link = dom.container.querySelector('a')
  if (!link) throw new Error('Expected the profile link')
  const page = capturePage(location)
  const target = targetLine(page.outline, 'Research profile')
  link.setAttribute(attribute, value)
  expect(() => page.resolve(target, 'click')).toThrow(SnapshotChanged)
})

it('rejects an identical replacement link and a later visit to the same URL', async () => {
  function ProfilePage() {
    const [version, setVersion] = useState(0)
    return (
      <>
        <ReferencePages key={version} />
        <button
          onClick={() => {
            setVersion(version + 1)
          }}
        >
          Reload profile
        </button>
      </>
    )
  }
  const { router, location } = await renderDashboard(events, ProfilePage)
  const page = capturePage(location)
  const target = targetLine(page.outline, 'Research profile')
  const original = page.resolve(target, 'click')
  act(() => dom.container.querySelector('button')?.click())
  const replacement = dom.container.querySelector('a')
  expect(replacement).not.toBeNull()
  expect(replacement).not.toBe(original)
  expect(() => page.resolve(target, 'click')).toThrow(SnapshotChanged)
  const fresh = targetLine(page.refresh(), 'Research profile')
  expect(page.resolve(fresh, 'click')).toBe(replacement)
  router.history.push(router.history.location.href)
  expect(() => page.resolve(fresh, 'click')).toThrow(PageChanged)
})

it('cancels a click when a dialog opens during cursor travel', async () => {
  const { router, capture } = await renderDashboard(events, () => (
    <>
      <ReferencePages />
      <div id={cursorID} data-assistant-surface />
    </>
  ))
  const { call, point, outline } = capture()
  const result = call(clickTool, targetLine(outline, 'Research profile'))
  await vi.waitFor(() => {
    expect(document.getElementById(cursorID)?.dataset.state).toBe('moving')
  })
  const dialog = document.createElement('dialog')
  dialog.open = true
  dom.container.append(dialog)
  await expect(result).resolves.toMatchObject({ outcome: 'failed' })
  expect(router.state.location.href).toBe(events)
  expect(point).not.toHaveBeenCalled()
})

it('leaves a sidebar link unopened when the user collapses the sidebar during cursor travel', async () => {
  const { router, capture } = await renderDashboard(events, () => (
    <SidebarProvider>
      <Sidebar side="right" collapsible="offcanvas">
        <ReferencePages />
      </Sidebar>
      <SidebarTrigger />
      <div id={cursorID} data-assistant-surface />
    </SidebarProvider>
  ))
  const link = dom.container.querySelector('a')
  const trigger = dom.container.querySelector<HTMLButtonElement>('[data-sidebar="trigger"]')
  if (!link || !trigger) throw new Error('Expected the sidebar link and toggle')
  const clicked = vi.fn()
  link.addEventListener('click', clicked)
  const { call, outline } = capture()
  const result = call(clickTool, targetLine(outline, 'Research profile'))
  await vi.waitFor(() => {
    expect(document.getElementById(cursorID)?.dataset.state).toBe('moving')
  })
  act(() => {
    trigger.click()
  })
  await expect(result).resolves.toMatchObject({ outcome: 'failed' })
  expect(clicked).not.toHaveBeenCalled()
  expect(router.state.location.href).toBe(events)
  act(() => {
    trigger.click()
  })
  expect(link.closest('[inert]')).toBeNull()
})

it.each(['partly covered', 'covered', 'covered during travel'] as const)(
  'presses only where the assistant window leaves the control exposed when %s',
  async (overlap) => {
    const pressed = vi.fn()
    const { place, capture } = await renderDashboard(events, () => (
      <>
        <button onClick={pressed}>Pause</button>
        <div data-assistant-surface>
          <dialog open aria-label="Assistant" />
        </div>
        <div id={cursorID} data-assistant-surface />
      </>
    ))
    const button = dom.container.querySelector('button')
    const assistant = dom.container.querySelector('dialog')
    const cursor = document.getElementById(cursorID)
    if (!button || !cursor) throw new Error('Expected the button and the cursor')
    const pressedAt: [number, number][] = []
    button.addEventListener('pointerdown', (event) =>
      pressedAt.push([event.clientX, event.clientY]),
    )
    place(button, new DOMRect(0, 0, 100, 20))
    const covering = { 'partly covered': 60, covered: 100, 'covered during travel': 0 }[overlap]
    place(assistant, new DOMRect(0, 0, covering, 20))
    const { call, outline } = capture()
    const result = call(clickTool, targetLine(outline, 'Pause'))
    if (overlap === 'covered during travel') {
      await vi.waitFor(() => {
        expect(cursor.dataset.state).toBe('moving')
      })
      place(assistant, new DOMRect(0, 0, 100, 20))
    }
    const report = await result
    if (overlap === 'partly covered') {
      expect(report?.outcome).toBe('succeeded')
      expect(pressed).toHaveBeenCalledOnce()
      const [x = -1, y = -1] = pressedAt[0] ?? []
      expect(document.elementFromPoint(x, y)).toBe(button)
      expect(cursor.style.transform).toBe(`translate(${String(x)}px, ${String(y)}px)`)
      return
    }
    expect(report?.outcome).toBe('failed')
    expect(resultText(report)).toContain('Ask the user to move the window')
    expect(pressedAt).toEqual([])
    expect(pressed).not.toHaveBeenCalled()
    if (overlap === 'covered') expect(cursor.dataset.state).toBeUndefined()
  },
)

it('keeps click behavior out of navigation links', () => {
  expectTypeOf<ComponentProps<typeof NavigationLink>>().not.toHaveProperty('onClick')
})

it.each([
  { href: 'https://other.example/models' },
  { href: '/outside-dashboard' },
  { href: '/models', target: '_blank' },
  { href: '/models', download: 'models' },
])('leaves a link to another browsing context untouched, %o', async ({ href, ...attributes }) => {
  const pressed = vi.fn()
  const { router, capture } = await renderDashboard(events, () => (
    <a href={href} {...attributes} onClick={pressed}>
      Manage models
    </a>
  ))
  const { call, outline } = capture()
  await expect(call(clickTool, targetLine(outline, 'Manage models'))).resolves.toMatchObject({
    outcome: 'failed',
  })
  expect(pressed).not.toHaveBeenCalled()
  expect(router.history.location.pathname).toBe(events)
})

it.each([
  { kind: 'ordinary link', destination: '/models' },
  { kind: 'prevented', destination: events },
  { kind: 'blocked', destination: events },
  { kind: 'async approval', destination: '/models' },
  { kind: 'immediate redirect', destination: '/members' },
  { kind: 'async redirect', destination: '/members' },
])('respects $kind navigation', async ({ kind, destination }) => {
  const hasBlocker = kind === 'blocked' || kind === 'async approval'
  function redirect() {
    router.history.push('/members')
    appendEvent('Private destination')
  }
  const handler = vi.fn((event: React.MouseEvent) => {
    if (kind === 'prevented' || destination === '/members') event.preventDefault()
    if (kind === 'immediate redirect') redirect()
    if (kind === 'async redirect') queueMicrotask(redirect)
  })
  const { router, capture } = await renderDashboard(events, () =>
    hasBlocker ? (
      <Link to="/models" onClick={handler}>
        Manage models
      </Link>
    ) : (
      <a href="/models" onClick={handler}>
        Manage models
      </a>
    ),
  )
  if (hasBlocker) router.history.block({ blockerFn: () => Promise.resolve(kind === 'blocked') })
  const { call, outline } = capture()
  const report = await call(clickTool, targetLine(outline, 'Manage models'))
  expect(handler).toHaveBeenCalledOnce()
  expect(report?.outcome).toBe('succeeded')
  expect(router.history.location.pathname).toBe(destination)
  if (destination === '/members' || kind === 'async approval') {
    expect(resultText(report)).toContain('The outcome is unverified.')
    expect(resultText(report)).not.toContain('Private destination')
  }
})

it('abandons a click if the user navigates during its last readiness check', async () => {
  const pressed = vi.fn()
  const { router, capture } = await renderDashboard(events, () => (
    <button onClick={pressed}>Inspect</button>
  ))
  const { call, outline } = capture(() => {
    router.history.push('/members')
    appendEvent('Private destination')
  })
  const report = await call(clickTool, targetLine(outline, 'Inspect'))
  expect(pressed).not.toHaveBeenCalled()
  expect(report?.outcome).toBe('failed')
  expect(resultText(report)).not.toContain('Private destination')
})

it('withholds the outline while a clicked destination is still loading', async () => {
  const { router, capture } = await renderDashboard(events, () => (
    <Link
      to="/models"
      onClick={() => {
        dom.container.insertAdjacentHTML(
          'afterbegin',
          '<main><div class="state-loading">Private pending text</div></main>',
        )
      }}
    >
      Manage models
    </Link>
  ))
  const { call, outline } = capture()
  const report = await call(
    clickTool,
    targetLine(outline, 'Manage models'),
    new Date(Date.now() + 2300),
  )
  expect(router.history.location.pathname).toBe('/models')
  expect(report?.outcome).toBe('succeeded')
  expect(resultText(report)).toContain('The outcome is unverified.')
  expect(resultText(report)).not.toContain('Private pending text')
})

function pointingPage(reducedMotion = false) {
  vi.useFakeTimers()
  onTestFinished(() => {
    vi.useRealTimers()
  })
  const place = giveElementsALayout()
  const media = window.matchMedia('(prefers-reduced-motion: reduce)')
  Object.defineProperty(media, 'matches', { value: reducedMotion })
  vi.spyOn(window, 'matchMedia').mockReturnValue(media)
  dom.container.innerHTML = `<button>Invite</button><div id="pager"><button disabled style="pointer-events: none">Previous</button></div><div data-assistant-surface><dialog open></dialog></div><div id="${cursorID}" data-assistant-surface></div>`
  const cursor = document.getElementById(cursorID)
  const actions = pageActions(() => '/members')
  return {
    ...actions,
    cursor,
    place,
    moveWindow: (box: DOMRect) => {
      place(dom.container.querySelector('dialog'), box)
    },
    pointAtInvite: (answerBy = new Date(Date.now() + 3000)) =>
      actions.call(pointAtTool, targetLine(actions.outline, 'Invite'), answerBy),
  }
}

it('highlights a point only after the cursor glides there', async () => {
  const { cursor, point, pointAtInvite } = pointingPage()
  const result = pointAtInvite()
  await vi.advanceTimersByTimeAsync(699)
  expect(cursor?.dataset.state).toBe('moving')
  expect(cursor?.style.transform).toBe('translate(5px, 5px)')
  expect(point).not.toHaveBeenCalled()
  await vi.advanceTimersByTimeAsync(1)
  await expect(result).resolves.toMatchObject({ outcome: 'succeeded' })
  expect(point).toHaveBeenCalledOnce()
  expect(cursor?.dataset.state).toBe('moving')
  expect(cursor?.style.transitionDuration).toBe('700ms')
})

it('shows the cursor at the point at once with reduced motion', async () => {
  const { cursor, point, pointAtInvite } = pointingPage(true)
  await expect(pointAtInvite()).resolves.toMatchObject({ outcome: 'succeeded' })
  expect(point).toHaveBeenCalledOnce()
  expect(cursor?.dataset.state).toBe('moving')
  expect(cursor?.style.transform).toBe('translate(5px, 5px)')
  expect(cursor?.style.transitionDuration).toBe('0ms')
})

it.each([
  { change: 'the target changes meaning', says: 'The target changed' },
  { change: 'another tab stops the request', says: 'Could not confirm the request' },
])('withholds the highlight if $change during the glide', async ({ change, says }) => {
  const { point, read, pointAtInvite } = pointingPage()
  const result = pointAtInvite()
  await vi.advanceTimersByTimeAsync(350)
  if (change === 'another tab stops the request')
    read.mockResolvedValue({ ready: false, leftMs: undefined })
  else dom.container.querySelector('button')?.setAttribute('aria-label', 'Remove')
  await vi.advanceTimersByTimeAsync(350)
  const report = await result
  expect(report?.outcome).toBe('failed')
  expect(resultText(report)).toContain(says)
  expect(point).not.toHaveBeenCalled()
})

it.each([
  { motion: 'stays put', outcome: 'succeeded' },
  { motion: 'moves away', outcome: 'failed' },
])(
  'points at a disabled button through its parent only where the button still is when it $motion',
  async ({ motion, outcome }) => {
    const { call, outline, place, point } = pointingPage()
    const previous = dom.container.querySelector('#pager button')
    place(previous, new DOMRect(300, 10, 80, 20))
    place(previous?.parentElement ?? null, new DOMRect(0, 0, 400, 40))
    const result = call(pointAtTool, targetLine(outline, 'Previous'), new Date(Date.now() + 3000))
    await vi.advanceTimersByTimeAsync(350)
    if (motion === 'moves away') place(previous, new DOMRect(260, 10, 80, 20))
    await vi.advanceTimersByTimeAsync(350)
    await expect(result).resolves.toMatchObject({ outcome })
    expect(point).toHaveBeenCalledTimes(outcome === 'succeeded' ? 1 : 0)
  },
)

it('leaves the highlight off if the final ownership lookup runs past the deadline', async () => {
  const { point, findingOwner, pointAtInvite } = pointingPage()
  const answerBy = new Date(Date.now() + 3000)
  const result = pointAtInvite(answerBy)
  await vi.advanceTimersByTimeAsync(699)
  vi.spyOn(document, 'elementFromPoint').mockImplementation(() => {
    findingOwner.mockImplementation(() => vi.setSystemTime(answerBy))
    return dom.container.querySelector('button')
  })
  await vi.advanceTimersByTimeAsync(1)
  await expect(result).resolves.toEqual({ outcome: 'deferred' })
  expect(point).not.toHaveBeenCalled()
})

it('withholds the highlight when the window covers the point or the deadline passes during the glide', async () => {
  const { call, cursor, point, moveWindow, pointAtInvite } = pointingPage()
  const covered = pointAtInvite()
  await vi.advanceTimersByTimeAsync(350)
  moveWindow(new DOMRect(0, 0, 10, 10))
  await vi.advanceTimersByTimeAsync(350)
  const report = await covered
  expect(report?.outcome).toBe('failed')
  expect(resultText(report)).toContain('Ask the user to move the window')

  moveWindow(new DOMRect(500, 500, 10, 10))
  const fresh = targetLine(resultText(report), 'Invite')
  const expiring = call(pointAtTool, fresh, new Date(Date.now() + 800))
  await vi.advanceTimersByTimeAsync(700)
  await expect(expiring).resolves.toEqual({ outcome: 'deferred' })
  expect(cursor?.dataset.state).toBe('hidden')
  expect(point).not.toHaveBeenCalled()
})
