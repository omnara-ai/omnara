/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient } from '@omnara/sdk'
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
import type { NavigationLink } from '@/components/ui/navigation-link'
import type { PageRouter } from '@/lib/dashboard-page'
import { router as dashboard } from '@/router'
import { AgentConfigToggle } from '@/routes/AgentView'
import { fakeApi, jsonResponse } from '@/test/fake-api'
import { currentUser, currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'

import { cursorID } from './assistant-cursor'
import { clickTool, createPageTools, pointAtTool } from './page-actions'
import { capturePage, PageChanged, SnapshotChanged } from './page-view'
import { pageActionHost } from './usePageActions'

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
  vi.spyOn(Element.prototype, 'getBoundingClientRect').mockReturnValue(new DOMRect(0, 0, 10, 10))
  Element.prototype.checkVisibility = () => true
}

function appendEvent(text: string) {
  const event = document.createElement('p')
  event.textContent = text
  dom.container.before(event)
  onTestFinished(() => {
    event.remove()
  })
}

function pageActions(location: () => string, router?: PageRouter, approaching?: () => void) {
  const page = capturePage(location)
  const scope = new AbortController()
  const point = vi.fn()
  const follow = vi.fn()
  const tools = createPageTools(
    pageActionHost({
      router,
      page: () => page,
      looking: () => scope.signal,
      whose: () => ({ kind: 'ours', key: 'input' }),
      loadEarlierConversation: vi.fn(),
      read: () => {
        approaching?.()
        return Promise.resolve({ ready: true, leftMs: 5000 })
      },
      point,
      follow,
    }),
    new Map(),
  )
  return {
    point,
    follow,
    call: (name: typeof clickTool | typeof pointAtTool, target: string, answerBy?: Date) =>
      tools.inLine(target, () =>
        tools.tools[name]({
          agentID: agent.id,
          turnID: 'turn',
          name,
          input: { target },
          toolCallID: target,
          signal: scope.signal,
          answerBy,
        }),
      ),
  }
}

async function renderDashboard(path: string, Page: () => ReactNode) {
  giveElementsALayout()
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
    vi.restoreAllMocks()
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
    capture: (approaching?: () => void) => pageActions(location, router, approaching),
  }
}

it('continues from an agent link to its profile while new events arrive', async () => {
  const { router, capture } = await renderDashboard(`/projects/${projectId}/agents`, ReferencePages)
  await vi.waitFor(() => {
    expect(dom.container.querySelector('a')?.textContent).toBe('Reviewer')
  })
  const { call } = capture(() => {
    if (router.state.location.pathname === events) appendEvent('Tool finished')
  })
  const first = await call(clickTool, 'Reviewer')
  expect(first).toMatchObject({ outcome: 'succeeded' })
  expect(router.state.location.href).toBe(events)
  expect(JSON.stringify(first)).toContain('Research profile')
  appendEvent('Agent replied')
  const second = await call(clickTool, 'Research profile')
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
  const { call, follow } = capture()
  const opened = await call(clickTool, 'Agent configuration')
  expect(opened).toMatchObject({ outcome: 'succeeded' })
  expect(router.state.location.href).toBe(`${traces}&config=true`)
  expect(router.history.length).toBe(entries)
  expect(follow).not.toHaveBeenCalled()
  expect(JSON.stringify(opened)).toContain('button \\"Agent configuration\\"')
  appendEvent('Turn completed')
  const closing = await call(clickTool, 'button "Agent configuration"')
  expect(closing).toMatchObject({ outcome: 'failed' })
  expect(JSON.stringify(closing)).toContain('The page has changed')
  expect(close).not.toHaveBeenCalled()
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
  const controls = dom.container.querySelectorAll('a, button')
  expect(controls).toHaveLength(3)
  appendEvent('Agent replied')
  for (const control of controls) {
    expect(() => {
      page.checkTarget(control)
    }).toThrow(SnapshotChanged)
  }
  const result = await capture().call(clickTool, 'Show details')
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
  link.setAttribute(attribute, value)
  expect(() => {
    page.checkTarget(link)
  }).toThrow(SnapshotChanged)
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
  const original = dom.container.querySelector('a')
  act(() => dom.container.querySelector('button')?.click())
  const replacement = dom.container.querySelector('a')
  if (!replacement || !original) throw new Error('Expected the profile links')
  expect(replacement).not.toBe(original)
  expect(() => {
    page.checkTarget(replacement)
  }).toThrow(SnapshotChanged)
  page.refresh()
  router.history.push(router.history.location.href)
  expect(() => {
    page.checkTarget(replacement)
  }).toThrow(PageChanged)
})

it.each([clickTool, pointAtTool] as const)(
  'cancels %s when a dialog opens during cursor travel',
  async (tool) => {
    const { router, capture } = await renderDashboard(events, () => (
      <>
        <ReferencePages />
        <div id={cursorID} data-assistant-surface />
      </>
    ))
    const { call, point } = capture()
    const result = call(tool, 'Research profile')
    await vi.waitFor(() => {
      expect(document.getElementById(cursorID)?.dataset.state).toBe('moving')
    })
    const dialog = document.createElement('dialog')
    dialog.open = true
    dom.container.append(dialog)
    await expect(result).resolves.toMatchObject({ outcome: 'failed' })
    expect(router.state.location.href).toBe(events)
    expect(point).not.toHaveBeenCalled()
  },
)

it('keeps click behavior out of navigation links', () => {
  expectTypeOf<ComponentProps<typeof NavigationLink>>().not.toHaveProperty('onClick')
})

it.each(['timer', 'clock jump'])(
  'withdraws a traveling pointer when the deadline passes by %s',
  async (expiry) => {
    vi.useFakeTimers()
    try {
      giveElementsALayout()
      dom.container.innerHTML = `<button>Invite</button><div id="${cursorID}" data-assistant-surface></div>`
      const { call, point } = pageActions(() => '/members')
      const result = call(
        pointAtTool,
        'Invite',
        new Date(Date.now() + (expiry === 'timer' ? 800 : 5000)),
      )
      await vi.advanceTimersByTimeAsync(1)
      expect(document.getElementById(cursorID)?.dataset.state).toBe('moving')
      if (expiry === 'clock jump') vi.setSystemTime(Date.now() + 6000)
      await vi.advanceTimersByTimeAsync(700)
      await expect(result).resolves.toEqual({ outcome: 'deferred' })
      expect(point).not.toHaveBeenCalled()
    } finally {
      vi.restoreAllMocks()
      vi.useRealTimers()
    }
  },
)
