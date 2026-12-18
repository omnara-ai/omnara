/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { type Agent, createOmnaraClient } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
  useParams,
} from '@tanstack/react-router'
import { act, StrictMode } from 'react'
import { expect, it, vi } from 'vitest'

import { FetchedAgentReferenceLink } from '@/components/agents/AgentReferenceLinks'
import { AgentSubagentTree } from '@/components/agents/AgentSubagentTree'
import {
  compareSubagentsByMostRecent,
  mergeSubagentChildren,
} from '@/components/agents/subagentTree'
import { SidebarProvider } from '@/components/ui/sidebar'
import type { AgentViewMode } from '@/lib/agent-view-mode'
import { fakeApi, jsonResponse, type RecordedRequest } from '@/test/fake-api'
import { setupTestRoot } from '@/test/react-act'

const orgId = `org_${'a'.repeat(26)}`
const projectId = `proj_${'a'.repeat(26)}`
const agentsPath = `/api/v1/orgs/${orgId}/projects/${projectId}/agents`

const dom = setupTestRoot()

function agentId(suffix: string): string {
  return `agt_${suffix.padEnd(26, 'a')}`
}

type TestAgent = Omit<Agent, 'integration_target'>

function makeAgent(
  id: string,
  overrides: Partial<TestAgent> & {
    activityState?: NonNullable<Agent['activity']>['state']
    lastActivityAt?: string
  } = {},
): TestAgent {
  const { activityState, lastActivityAt, ...rest } = overrides
  const createdAt = rest.created_at ?? '2026-12-01T10:00:00Z'
  const updatedAt = rest.updated_at ?? createdAt
  const activity =
    rest.activity ??
    (activityState !== undefined || lastActivityAt !== undefined
      ? {
          state: activityState ?? 'idle',
          last_activity_at: lastActivityAt ?? updatedAt,
          open_interactions: { question_count: 0, permission_request_count: 0 },
          running_processes: { count: 0, process_ids: [] },
          working_subagents: { count: 0, agent_ids: [] },
        }
      : undefined)
  const record: TestAgent = {
    id,
    org_id: orgId,
    project_id: projectId,
    state: activityState === 'archived' ? 'archived' : 'active',
    name: 'Agent',
    created_at: createdAt,
    updated_at: updatedAt,
    ...rest,
  }
  if (activity !== undefined) record.activity = activity
  return record
}

function deferred<T>() {
  let resolve: (value: T) => void = () => undefined
  const promise = new Promise<T>((settle) => {
    resolve = settle
  })
  return { promise, resolve }
}

interface TreeFixture {
  agentsById: Map<string, TestAgent>
  /** Children by parent ID. List rows get `subagent_count` from this map, as the API reports it. */
  childrenByParent: Map<string, TestAgent[]>
  pagesByParent?: Map<string, { first: TestAgent[]; second: TestAgent[] }>
  /** Overrides an agent's list or detail response, e.g. to hold it pending or fail it. */
  respondList?: (parentId: string) => Promise<Response> | undefined
  respondDetail?: (agentId: string) => Promise<Response> | Response | undefined
}

async function renderTree(
  currentAgentId: string,
  fixture: TreeFixture,
  options: { view?: AgentViewMode; strict?: boolean; withParentLink?: boolean } = {},
) {
  const { view = 'events', strict = false, withParentLink = false } = options
  const { agentsById, childrenByParent, pagesByParent } = fixture
  const listRow = (record: TestAgent): TestAgent => ({
    ...record,
    subagent_count: record.subagent_count ?? (childrenByParent.get(record.id) ?? []).length,
  })
  const api = fakeApi([
    {
      method: 'GET',
      path: agentsPath,
      respond: (request) => {
        const parentId = request.url.searchParams.get('parent_agent_id') ?? ''
        const override = fixture.respondList?.(parentId)
        if (override) return override
        const cursor = request.url.searchParams.get('cursor')
        const paged = pagesByParent?.get(parentId)
        if (paged) {
          return cursor === 'page2'
            ? jsonResponse({ data: paged.second.map(listRow), next_cursor: null })
            : jsonResponse({ data: paged.first.map(listRow), next_cursor: 'page2' })
        }
        const children = (childrenByParent.get(parentId) ?? []).map(listRow)
        return jsonResponse({ data: children, next_cursor: null })
      },
    },
    ...[...agentsById.keys()].map((id) => ({
      method: 'GET',
      path: `${agentsPath}/${id}`,
      respond: () => {
        const override = fixture.respondDetail?.(id)
        if (override) return override
        return jsonResponse({
          agent: agentsById.get(id) ?? null,
          managed: false,
          machine_ids: [],
          mcp_connections: [],
        })
      },
    })),
  ])

  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1' })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })

  function TreeRoute() {
    const params = useParams({ strict: false })
    const currentAgent = agentsById.get(params.agentId ?? '')
    if (!currentAgent) return null
    return (
      <SidebarProvider>
        {withParentLink && currentAgent.parent_agent_id && (
          <div data-testid="parent-link">
            <FetchedAgentReferenceLink
              orgId={orgId}
              projectId={projectId}
              agentId={currentAgent.parent_agent_id}
              view={view}
            />
          </div>
        )}
        <AgentSubagentTree orgId={orgId} projectId={projectId} agent={currentAgent} view={view} />
      </SidebarProvider>
    )
  }

  const rootRoute = createRootRoute()
  const router = createRouter({
    routeTree: rootRoute.addChildren(
      (['events', 'chat', 'traces'] as const).map((mode) =>
        createRoute({
          getParentRoute: () => rootRoute,
          path: `/projects/$projectId/agents/$agentId/${mode}`,
          component: TreeRoute,
        }),
      ),
    ),
    history: createMemoryHistory({
      initialEntries: [`/projects/${projectId}/agents/${currentAgentId}/${view}`],
    }),
  })

  const app = (
    <OmnaraClientProvider client={client}>
      <QueryClientProvider client={queryClient}>
        <RouterProvider router={router} />
      </QueryClientProvider>
    </OmnaraClientProvider>
  )
  await act(async () => {
    dom.root.render(strict ? <StrictMode>{app}</StrictMode> : app)
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  return { api, router, queryClient }
}

function visibleTreeLinkLabels() {
  return [...dom.container.querySelectorAll('[aria-label="Subagent tree"] a')].map((link) =>
    link.textContent.trim(),
  )
}

function childListRequests(requests: RecordedRequest[], parentId: string) {
  return requests.filter(
    (request) =>
      request.url.pathname === agentsPath &&
      request.url.searchParams.get('parent_agent_id') === parentId,
  )
}

function treeButton(label: string) {
  return dom.container.querySelector<HTMLButtonElement>(`button[aria-label="${label}"]`)
}

function byId(...agents: TestAgent[]) {
  return new Map(agents.map((item) => [item.id, item]))
}

it('orders siblings like the API: last activity to the microsecond, then ID in UUID order', () => {
  const active = makeAgent(agentId('older'), {
    name: 'Active Worker',
    created_at: '2026-12-01T10:00:00Z',
    lastActivityAt: '2026-12-01T10:30:00.000002Z',
  })
  const sameMillisecond = makeAgent(agentId('newer'), {
    name: 'Same Millisecond',
    created_at: '2026-12-01T10:20:00Z',
    lastActivityAt: '2026-12-01T10:30:00.000001Z',
  })
  // Without activity the API falls back to creation time, never updated_at.
  const createdOnly = makeAgent(agentId('fallback'), {
    name: 'Created Only',
    created_at: '2026-12-01T10:25:00Z',
    updated_at: '2026-12-01T11:00:00Z',
  })
  // Ties go to the larger UUID; base32 puts digits after letters, unlike string order.
  const digitId = makeAgent(agentId('tie2'), {
    name: 'Digit ID',
    lastActivityAt: '2026-12-01T10:10:00Z',
  })
  const letterId = makeAgent(agentId('tiez'), {
    name: 'Letter ID',
    lastActivityAt: '2026-12-01T10:10:00Z',
  })

  expect(
    [letterId, createdOnly, digitId, sameMillisecond, active]
      .sort(compareSubagentsByMostRecent)
      .map((item) => item.name),
  ).toEqual(['Active Worker', 'Same Millisecond', 'Created Only', 'Digit ID', 'Letter ID'])

  const liveCurrent = makeAgent(sameMillisecond.id, {
    name: 'Newer Live',
    created_at: '2026-12-01T10:20:00Z',
    lastActivityAt: '2026-12-01T10:40:00Z',
  })
  const merged = mergeSubagentChildren(
    [active, { ...sameMillisecond, subagent_count: 3 }],
    liveCurrent,
    liveCurrent,
  )
  expect(merged.map((item) => [item.name, item.subagent_count])).toEqual([
    ['Newer Live', 3],
    ['Active Worker', undefined],
  ])
})

it('hides the subagents section when a top-level agent has no subagents', async () => {
  const solo = makeAgent(agentId('solo'), { name: 'Solo Agent' })
  const { api } = await renderTree(solo.id, {
    agentsById: byId(solo),
    childrenByParent: new Map([[solo.id, []]]),
  })

  await vi.waitFor(() => {
    expect(api.requests.length).toBeGreaterThan(0)
  })
  expect(dom.container.textContent).not.toContain('Subagents')
  expect(dom.container.querySelector('[aria-label="Subagent tree"]')).toBeNull()
})

it('shows collapsed rows from their reported counts and lists children only once expanded', async () => {
  const root = makeAgent(agentId('root'), {
    name: 'Coordinator',
    activityState: 'running',
    lastActivityAt: '2026-12-01T12:00:00Z',
  })
  const olderActiveChild = makeAgent(agentId('childa'), {
    name: 'Explorer',
    parent_agent_id: root.id,
    subagent_key: 'researcher',
    created_at: '2026-12-01T10:00:00Z',
    updated_at: '2026-12-01T11:55:00Z',
    activityState: 'idle',
    lastActivityAt: '2026-12-01T11:59:00Z',
  })
  const newerLessActiveChild = makeAgent(agentId('childb'), {
    name: 'Reviewer',
    parent_agent_id: root.id,
    subagent_key: 'reviewer',
    created_at: '2026-12-01T11:50:00Z',
    updated_at: '2026-12-01T11:50:00Z',
    activityState: 'waiting_on_interaction',
    lastActivityAt: '2026-12-01T11:50:00Z',
  })
  const grandChildOlder = makeAgent(agentId('granda'), {
    name: 'DB Audit',
    parent_agent_id: olderActiveChild.id,
    subagent_key: 'audit',
    activityState: 'archived',
    lastActivityAt: '2026-12-01T11:40:00Z',
  })
  const grandChildRecent = makeAgent(agentId('grandb'), {
    name: 'Auth Audit',
    parent_agent_id: olderActiveChild.id,
    subagent_key: 'audit',
    activityState: 'idle',
    lastActivityAt: '2026-12-01T11:58:00Z',
  })

  const { api } = await renderTree(root.id, {
    agentsById: byId(
      root,
      olderActiveChild,
      newerLessActiveChild,
      grandChildOlder,
      grandChildRecent,
    ),
    childrenByParent: new Map([
      [root.id, [newerLessActiveChild, olderActiveChild]],
      [olderActiveChild.id, [grandChildOlder, grandChildRecent]],
    ]),
  })

  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Coordinator', 'Explorer', 'Reviewer'])
  })

  // The root list asks for the most recently active first and includes archived subagents.
  const [rootListRequest] = childListRequests(api.requests, root.id)
  expect(rootListRequest?.url.searchParams.get('sort')).toBe('-last_activity_at')
  expect(rootListRequest?.url.searchParams.get('include_archived')).toBe('true')

  const currentLink = dom.container.querySelector('[aria-current="page"]')
  expect(currentLink?.textContent).toContain('Coordinator')

  // Explorer's toggle and count come from the root's page; neither child lists its own children.
  const expandExplorer = treeButton('Expand subagents of Explorer')
  expect(expandExplorer?.getAttribute('aria-expanded')).toBe('false')
  expect(dom.container.querySelector('[aria-label="2 subagents"]')?.textContent).toBe('2')
  expect(treeButton('Expand subagents of Reviewer')).toBeNull()
  expect(childListRequests(api.requests, olderActiveChild.id)).toHaveLength(0)
  expect(childListRequests(api.requests, newerLessActiveChild.id)).toHaveLength(0)

  act(() => {
    expandExplorer?.click()
  })
  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual([
      'Coordinator',
      'Explorer',
      'Auth Audit',
      'DB Audit',
      'Reviewer',
    ])
  })
  expect(childListRequests(api.requests, olderActiveChild.id)).toHaveLength(1)
  // Leaves reported with no subagents never list children.
  expect(childListRequests(api.requests, grandChildOlder.id)).toHaveLength(0)
  expect(childListRequests(api.requests, grandChildRecent.id)).toHaveLength(0)

  const collapseRoot = treeButton('Collapse subagents of Coordinator')
  expect(collapseRoot?.getAttribute('aria-expanded')).toBe('true')
  act(() => {
    collapseRoot?.click()
  })
  expect(visibleTreeLinkLabels()).toEqual(['Coordinator'])
})

it('shows the full tree from the root agent and expands the path when viewing a deep subagent', async () => {
  const root = makeAgent(agentId('root'), {
    name: 'Root Orchestrator',
    activityState: 'idle',
    lastActivityAt: '2026-12-01T12:00:00Z',
  })
  const parent = makeAgent(agentId('parent'), {
    name: 'Middle Worker',
    parent_agent_id: root.id,
    subagent_key: 'worker',
    activityState: 'idle',
    lastActivityAt: '2026-12-01T11:55:00Z',
  })
  const sibling = makeAgent(agentId('sibling'), {
    name: 'Other Worker',
    parent_agent_id: root.id,
    subagent_key: 'worker',
    activityState: 'idle',
    lastActivityAt: '2026-12-01T11:50:00Z',
  })
  const currentGrandchild = makeAgent(agentId('leaf'), {
    name: 'Leaf Specialist',
    parent_agent_id: parent.id,
    subagent_key: 'specialist',
    activityState: 'running',
    lastActivityAt: '2026-12-01T12:01:00Z',
  })

  const { api } = await renderTree(
    currentGrandchild.id,
    {
      agentsById: byId(root, parent, sibling, currentGrandchild),
      childrenByParent: new Map([
        [root.id, [parent, sibling]],
        [parent.id, [currentGrandchild]],
      ]),
    },
    { view: 'chat' },
  )

  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual([
      'Root Orchestrator',
      'Middle Worker',
      'Leaf Specialist',
      'Other Worker',
    ])
  })

  const currentLink = dom.container.querySelector('[aria-current="page"]')
  expect(currentLink?.textContent).toContain('Leaf Specialist')
  expect(currentLink?.getAttribute('href')).toBe(
    `/projects/${projectId}/agents/${currentGrandchild.id}/chat`,
  )
  // The current leaf and the collapsed sibling report no subagents, so neither lists children.
  expect(childListRequests(api.requests, currentGrandchild.id)).toHaveLength(0)
  expect(childListRequests(api.requests, sibling.id)).toHaveLength(0)
})

it('keeps activity order across a page boundary even when update order disagrees', async () => {
  const root = makeAgent(agentId('root'), { name: 'Root' })
  // Oldest update but newest event: the API pages it first under -last_activity_at.
  const recentEvent = makeAgent(agentId('first'), {
    name: 'Recent Event',
    parent_agent_id: root.id,
    updated_at: '2026-12-01T09:00:00Z',
    lastActivityAt: '2026-12-01T12:00:00Z',
  })
  const middle = makeAgent(agentId('middle'), {
    name: 'Middle',
    parent_agent_id: root.id,
    updated_at: '2026-12-01T10:00:00Z',
    lastActivityAt: '2026-12-01T11:30:00Z',
  })
  // Newest update but oldest event: the API pages it last.
  const recentUpdate = makeAgent(agentId('second'), {
    name: 'Recent Update',
    parent_agent_id: root.id,
    updated_at: '2026-12-01T12:30:00Z',
    lastActivityAt: '2026-12-01T11:00:00Z',
  })

  await renderTree(root.id, {
    agentsById: byId(root, recentEvent, middle, recentUpdate),
    childrenByParent: new Map([[root.id, [recentEvent, middle, recentUpdate]]]),
    pagesByParent: new Map([[root.id, { first: [recentEvent, middle], second: [recentUpdate] }]]),
  })

  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Root', 'Recent Event', 'Middle'])
  })

  const showMore = [...dom.container.querySelectorAll('button')].find(
    (button) => button.textContent === 'Show more',
  )
  expect(showMore).toBeDefined()
  act(() => {
    showMore?.click()
  })

  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Root', 'Recent Event', 'Middle', 'Recent Update'])
  })
})

it("reveals a child's newly spawned subagents when the parent's page reports them", async () => {
  const root = makeAgent(agentId('root'), { name: 'Root', activityState: 'running' })
  const child = makeAgent(agentId('child'), {
    name: 'Worker',
    parent_agent_id: root.id,
    activityState: 'running',
  })
  const firstGrandchild = makeAgent(agentId('grandone'), {
    name: 'First Helper',
    parent_agent_id: child.id,
    lastActivityAt: '2026-12-01T11:00:00Z',
  })
  const secondGrandchild = makeAgent(agentId('grandtwo'), {
    name: 'Second Helper',
    parent_agent_id: child.id,
    lastActivityAt: '2026-12-01T12:00:00Z',
  })
  const childrenByParent = new Map<string, TestAgent[]>([[root.id, [child]]])
  const { api, queryClient } = await renderTree(root.id, {
    agentsById: byId(root, child, firstGrandchild, secondGrandchild),
    childrenByParent,
  })
  const refetchRootList = () =>
    act(async () => {
      await queryClient.refetchQueries({
        predicate: (query) => JSON.stringify(query.queryKey).includes(`"${root.id}"`),
      })
    })

  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Root', 'Worker'])
  })
  expect(treeButton('Expand subagents of Worker')).toBeNull()

  // The child's spawn only shows up in the root's page, as a new count.
  childrenByParent.set(child.id, [firstGrandchild])
  await refetchRootList()
  await vi.waitFor(() => {
    expect(treeButton('Expand subagents of Worker')).not.toBeNull()
  })
  expect(dom.container.querySelector('[aria-label="1 subagents"]')?.textContent).toBe('1')
  expect(childListRequests(api.requests, child.id)).toHaveLength(0)

  act(() => {
    treeButton('Expand subagents of Worker')?.click()
  })
  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Root', 'Worker', 'First Helper'])
  })

  // While expanded, a changed count reloads the child's list.
  childrenByParent.set(child.id, [firstGrandchild, secondGrandchild])
  await refetchRootList()
  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Root', 'Worker', 'Second Helper', 'First Helper'])
  })
  expect(childListRequests(api.requests, child.id)).toHaveLength(2)
})

it("never shows the previous root's children while the next root's list is pending", async () => {
  const rootA = makeAgent(agentId('roota'), { name: 'Root A' })
  const childA = makeAgent(agentId('childa'), { name: 'Child of A', parent_agent_id: rootA.id })
  const rootB = makeAgent(agentId('rootb'), { name: 'Root B' })
  const childB = makeAgent(agentId('childb'), { name: 'Child of B', parent_agent_id: rootB.id })
  const heldRootB = deferred<Response>()

  const { router } = await renderTree(childA.id, {
    agentsById: byId(rootA, childA, rootB, childB),
    childrenByParent: new Map([
      [rootA.id, [childA]],
      [rootB.id, [childB]],
    ]),
    respondList: (parentId) => (parentId === rootB.id ? heldRootB.promise : undefined),
  })
  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Root A', 'Child of A'])
  })

  await act(async () => {
    await router.navigate({ to: `/projects/${projectId}/agents/${childB.id}/events` })
  })
  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Root B', 'Child of B'])
  })
  expect(dom.container.textContent).not.toContain('Child of A')

  await act(async () => {
    heldRootB.resolve(jsonResponse({ data: [{ ...childB, subagent_count: 0 }], next_cursor: null }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  expect(visibleTreeLinkLabels()).toEqual(['Root B', 'Child of B'])
})

it('resolves the true root on a cold StrictMode load alongside the Parent link', async () => {
  const root = makeAgent(agentId('root'), { name: 'Root Orchestrator' })
  const parent = makeAgent(agentId('parent'), { name: 'Middle Worker', parent_agent_id: root.id })
  const current = makeAgent(agentId('leaf'), { name: 'Leaf', parent_agent_id: parent.id })
  // Keep the parent's detail in flight across StrictMode's unmount and remount.
  const slowDetail = (id: string) =>
    id === parent.id
      ? new Promise<Response>((resolve) =>
          setTimeout(() => {
            resolve(
              jsonResponse({ agent: parent, managed: false, machine_ids: [], mcp_connections: [] }),
            )
          }, 20),
        )
      : undefined

  await renderTree(
    current.id,
    {
      agentsById: byId(root, parent, current),
      childrenByParent: new Map([
        [root.id, [parent]],
        [parent.id, [current]],
      ]),
      respondDetail: slowDetail,
    },
    { strict: true, withParentLink: true },
  )

  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Root Orchestrator', 'Middle Worker', 'Leaf'])
  })
  expect(dom.container.querySelector('[data-testid="parent-link"]')?.textContent).toBe(
    'Middle Worker',
  )
})

it('offers a retry instead of guessing the root when an ancestor fails to load', async () => {
  const root = makeAgent(agentId('root'), { name: 'Root Orchestrator' })
  const parent = makeAgent(agentId('parent'), { name: 'Middle Worker', parent_agent_id: root.id })
  const current = makeAgent(agentId('leaf'), { name: 'Leaf', parent_agent_id: parent.id })
  let rootFails = true

  await renderTree(current.id, {
    agentsById: byId(root, parent, current),
    childrenByParent: new Map([
      [root.id, [parent]],
      [parent.id, [current]],
    ]),
    respondDetail: (id) =>
      id === root.id && rootFails
        ? jsonResponse({ code: 'forbidden', message: 'Access denied.' }, 403)
        : undefined,
  })

  await vi.waitFor(() => {
    expect(dom.container.textContent).toContain('Could not load the subagent tree.')
  })
  expect(dom.container.querySelector('[aria-label="Subagent tree"]')).toBeNull()

  rootFails = false
  const retry = [...dom.container.querySelectorAll('button')].find(
    (button) => button.textContent === 'Retry',
  )
  act(() => {
    retry?.click()
  })
  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Root Orchestrator', 'Middle Worker', 'Leaf'])
  })
})
