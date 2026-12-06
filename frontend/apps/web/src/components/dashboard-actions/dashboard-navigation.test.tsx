/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient } from '@omnara/sdk'
import { getCurrentUserOptions } from '@omnara/sdk/tanstack'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRouter,
  RouterProvider,
  useRouterState,
} from '@tanstack/react-router'
import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { ProfileReferenceLink } from '@/components/agents/AgentReferenceLinks'
import { AgentsSection } from '@/components/agents/AgentsSection'
import type { PageRouter } from '@/lib/dashboard-page'
import { router as dashboard } from '@/router'
import { fakeApi, jsonResponse } from '@/test/fake-api'
import { currentUser, currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'

import { cursorID } from './assistant-cursor'
import { clickTool, createPageTools, pointAtTool } from './page-actions'
import { capturePage } from './page-view'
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

function pageActions(location: () => string, router?: PageRouter) {
  const page = capturePage(location)
  const scope = new AbortController()
  const point = vi.fn()
  const tools = createPageTools(
    pageActionHost({
      router,
      page: () => page,
      looking: () => scope.signal,
      whose: () => ({ kind: 'ours', key: 'input' }),
      loadEarlierConversation: vi.fn(),
      read: () => Promise.resolve({ ready: true, leftMs: 5000 }),
      point,
      follow: vi.fn(),
    }),
    new Map(),
  )
  return {
    point,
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

it('continues from an agent link to its profile using the destination outline', async () => {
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
    history: createMemoryHistory({ initialEntries: [`/projects/${projectId}/agents`] }),
    context: { queryClient, omnaraClient },
    defaultPendingMs: 0,
  })
  const rootComponent = router.routeTree.options.component
  router.routeTree.update({ component: ReferencePages })
  let generation = 0
  const unsubscribe = router.history.subscribe(() => {
    generation++
  })
  try {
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
    await vi.waitFor(() => {
      expect(dom.container.querySelector('a')?.textContent).toBe('Reviewer')
    })
    const { call } = pageActions(
      () => JSON.stringify([generation, router.history.location.href]),
      router,
    )
    const events = `/projects/${projectId}/agents/${agent.id}/events`
    const first = await call(clickTool, 'Reviewer')
    expect(first).toMatchObject({ outcome: 'succeeded' })
    expect(router.state.location.href).toBe(events)
    expect(JSON.stringify(first)).toContain('Research profile')
    const configuration = `/projects/${projectId}/agent-profiles/${profileId}/configuration`
    const second = await call(clickTool, 'Research profile')
    expect(second).toMatchObject({ outcome: 'succeeded' })
    expect(router.state.location.href).toBe(configuration)
    expect(JSON.stringify(second)).toContain('Profile settings')
  } finally {
    router.routeTree.update({ component: rootComponent })
    unsubscribe()
    vi.restoreAllMocks()
  }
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
