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
} from '@tanstack/react-router'
import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { AgentSubagentTree } from '@/components/agents/AgentSubagentTree'
import {
  compareSubagentsByMostRecent,
  mergeSubagentChildren,
} from '@/components/agents/subagentTree'
import { SidebarProvider } from '@/components/ui/sidebar'
import type { AgentViewMode } from '@/lib/agent-view-mode'
import { fakeApi, jsonResponse } from '@/test/fake-api'
import { setupTestRoot } from '@/test/react-act'

const orgId = `org_${'a'.repeat(26)}`
const projectId = `proj_${'a'.repeat(26)}`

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

async function renderTree(
  currentAgent: TestAgent,
  agentsById: Map<string, TestAgent>,
  childrenByParent: Map<string, TestAgent[]>,
  options: {
    pagesByParent?: Map<string, { first: TestAgent[]; second: TestAgent[] }>
    view?: AgentViewMode
  } = {},
) {
  const { pagesByParent, view = 'events' } = options
  const api = fakeApi([
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents`,
      respond: (request) => {
        const parentId = request.url.searchParams.get('parent_agent_id') ?? ''
        const cursor = request.url.searchParams.get('cursor')
        const paged = pagesByParent?.get(parentId)
        if (paged) {
          return cursor === 'page2'
            ? jsonResponse({ data: paged.second, next_cursor: null })
            : jsonResponse({ data: paged.first, next_cursor: 'page2' })
        }
        return jsonResponse({ data: childrenByParent.get(parentId) ?? [], next_cursor: null })
      },
    },
    ...[...agentsById.values()].map((record) => ({
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${record.id}`,
      respond: () =>
        jsonResponse({ agent: record, managed: false, machine_ids: [], mcp_connections: [] }),
    })),
  ])

  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1' })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })

  const rootRoute = createRootRoute()
  const treeComponent = () => (
    <SidebarProvider>
      <AgentSubagentTree orgId={orgId} projectId={projectId} agent={currentAgent} view={view} />
    </SidebarProvider>
  )
  const router = createRouter({
    routeTree: rootRoute.addChildren([
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/projects/$projectId/agents/$agentId/events',
        component: treeComponent,
      }),
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/projects/$projectId/agents/$agentId/chat',
        component: treeComponent,
      }),
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/projects/$projectId/agents/$agentId/traces',
        component: treeComponent,
      }),
    ]),
    history: createMemoryHistory({
      initialEntries: [`/projects/${projectId}/agents/${currentAgent.id}/${view}`],
    }),
  })

  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <RouterProvider router={router} />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  return { api, router }
}

function visibleTreeLinkLabels() {
  return [...dom.container.querySelectorAll('[aria-label="Subagent tree"] a')].map((link) =>
    link.textContent.trim(),
  )
}

it('orders sibling subagents by most recent activity and merges live current agent', () => {
  const olderCreatedButActive = makeAgent(agentId('older'), {
    name: 'Active Worker',
    created_at: '2026-12-01T10:00:00Z',
    updated_at: '2026-12-01T10:00:00Z',
    lastActivityAt: '2026-12-01T10:30:00Z',
  })
  const newerCreatedButIdle = makeAgent(agentId('newer'), {
    name: 'Newer Idle',
    created_at: '2026-12-01T10:20:00Z',
    updated_at: '2026-12-01T10:20:00Z',
    lastActivityAt: '2026-12-01T10:20:00Z',
  })
  const fallbackUpdatedOnly = makeAgent(agentId('fallback'), {
    name: 'Updated Only',
    created_at: '2026-12-01T10:00:00Z',
    updated_at: '2026-12-01T10:25:00Z',
  })

  expect(
    [newerCreatedButIdle, fallbackUpdatedOnly, olderCreatedButActive]
      .sort(compareSubagentsByMostRecent)
      .map((item) => item.name),
  ).toEqual(['Active Worker', 'Updated Only', 'Newer Idle'])

  const liveCurrent = makeAgent(newerCreatedButIdle.id, {
    name: 'Newer Live',
    created_at: '2026-12-01T10:20:00Z',
    updated_at: '2026-12-01T10:40:00Z',
    lastActivityAt: '2026-12-01T10:40:00Z',
  })
  const merged = mergeSubagentChildren([olderCreatedButActive], liveCurrent, liveCurrent)
  expect(merged.map((item) => item.name)).toEqual(['Newer Live', 'Active Worker'])
})

it('hides the subagents section when a top-level agent has no subagents', async () => {
  const solo = makeAgent(agentId('solo'), { name: 'Solo Agent' })
  const { api } = await renderTree(solo, new Map([[solo.id, solo]]), new Map([[solo.id, []]]))

  await vi.waitFor(() => {
    expect(api.requests.length).toBeGreaterThan(0)
  })
  expect(dom.container.textContent).not.toContain('Subagents')
  expect(dom.container.querySelector('[aria-label="Subagent tree"]')).toBeNull()
})

it('renders an expandable multi-level tree ordered by most recently active', async () => {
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

  const agentsById = new Map(
    [root, olderActiveChild, newerLessActiveChild, grandChildOlder, grandChildRecent].map(
      (item) => [item.id, item],
    ),
  )
  const childrenByParent = new Map<string, TestAgent[]>([
    [root.id, [newerLessActiveChild, olderActiveChild]],
    [olderActiveChild.id, [grandChildOlder, grandChildRecent]],
    [newerLessActiveChild.id, []],
    [grandChildOlder.id, []],
    [grandChildRecent.id, []],
  ])

  const { api } = await renderTree(root, agentsById, childrenByParent)

  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Coordinator', 'Explorer', 'Reviewer'])
  })

  // API request asks for newest updated_at first and includes archived subagents.
  const rootListRequest = api.requests.find(
    (request) => request.url.searchParams.get('parent_agent_id') === root.id,
  )
  expect(rootListRequest?.url.searchParams.get('sort')).toBe('-updated_at')
  expect(rootListRequest?.url.searchParams.get('include_archived')).toBe('true')

  // Current agent is marked with aria-current="page".
  const currentLink = dom.container.querySelector('[aria-current="page"]')
  expect(currentLink?.textContent).toContain('Coordinator')

  // Child with grandchildren shows a collapsed toggle button and count pill until expanded.
  await vi.waitFor(() => {
    expect(
      dom.container.querySelector('button[aria-label="Expand subagents of Explorer"]'),
    ).not.toBeNull()
  })
  const expandExplorer = dom.container.querySelector<HTMLButtonElement>(
    'button[aria-label="Expand subagents of Explorer"]',
  )
  expect(expandExplorer?.getAttribute('aria-expanded')).toBe('false')
  expect(dom.container.querySelector('[aria-label="2 subagents"]')?.textContent).toBe('2')

  // Expanding Explorer shows grandchildren ordered by most recently active.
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

  // Collapsing the root hides all descendants.
  const collapseRoot = dom.container.querySelector<HTMLButtonElement>(
    'button[aria-label="Collapse subagents of Coordinator"]',
  )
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

  const agentsById = new Map(
    [root, parent, sibling, currentGrandchild].map((item) => [item.id, item]),
  )
  const childrenByParent = new Map<string, TestAgent[]>([
    [root.id, [parent, sibling]],
    [parent.id, [currentGrandchild]],
    [sibling.id, []],
    [currentGrandchild.id, []],
  ])

  await renderTree(currentGrandchild, agentsById, childrenByParent, { view: 'chat' })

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
})

it('loads additional subagents when clicking Show more', async () => {
  const root = makeAgent(agentId('root'), { name: 'Root' })
  const firstChild = makeAgent(agentId('first'), {
    name: 'Recent Child',
    parent_agent_id: root.id,
    lastActivityAt: '2026-12-01T12:00:00Z',
  })
  const secondChild = makeAgent(agentId('second'), {
    name: 'Earlier Child',
    parent_agent_id: root.id,
    lastActivityAt: '2026-12-01T11:00:00Z',
  })

  await renderTree(
    root,
    new Map([
      [root.id, root],
      [firstChild.id, firstChild],
      [secondChild.id, secondChild],
    ]),
    new Map([
      [firstChild.id, []],
      [secondChild.id, []],
    ]),
    { pagesByParent: new Map([[root.id, { first: [firstChild], second: [secondChild] }]]) },
  )

  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Root', 'Recent Child'])
  })

  const showMore = [...dom.container.querySelectorAll('button')].find(
    (button) => button.textContent === 'Show more',
  )
  expect(showMore).toBeDefined()
  act(() => {
    showMore?.click()
  })

  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Root', 'Recent Child', 'Earlier Child'])
  })
})
