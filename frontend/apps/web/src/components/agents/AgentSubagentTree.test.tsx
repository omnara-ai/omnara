/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import {
  type Agent,
  type AgentSubagentTreeNode,
  createOmnaraClient,
  type GetAgentSubagentsResponse,
} from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act, StrictMode, useState } from 'react'
import { expect, it, vi } from 'vitest'

import { AgentSubagentTree } from '@/components/agents/AgentSubagentTree'
import { buildSubagentTree } from '@/components/agents/subagentTree'
import { SidebarProvider } from '@/components/ui/sidebar'
import type { AgentViewMode } from '@/lib/agent-view-mode'
import { fakeApi, type FakeRoute, jsonResponse, neverResponds } from '@/test/fake-api'
import { setupTestRoot } from '@/test/react-act'

const orgId = `org_${'a'.repeat(26)}`
const projectId = `proj_${'a'.repeat(26)}`

const dom = setupTestRoot()

function agentId(suffix: string): string {
  return `agt_${suffix.padEnd(26, 'a')}`
}

function makeNode(
  id: string,
  overrides: {
    name?: string
    parent_agent_id?: string
    subagent_key?: string
    activityState?: AgentSubagentTreeNode['activity']['state']
    lastActivityAt?: string
    created_at?: string
    updated_at?: string
  } = {},
): AgentSubagentTreeNode {
  const createdAt = overrides.created_at ?? '2026-12-01T10:00:00Z'
  const updatedAt = overrides.updated_at ?? createdAt
  const activityState = overrides.activityState ?? 'idle'
  const node: AgentSubagentTreeNode = {
    id,
    project_id: projectId,
    name: overrides.name ?? 'Agent',
    state: activityState === 'archived' ? 'archived' : 'active',
    activity: {
      state: activityState,
      last_activity_at: overrides.lastActivityAt ?? updatedAt,
      open_interactions: { question_count: 0, permission_request_count: 0 },
      running_processes: { count: 0, process_ids: [] },
      working_subagents: { count: 0, agent_ids: [] },
    },
    created_at: createdAt,
    updated_at: updatedAt,
  }
  if (overrides.parent_agent_id !== undefined) node.parent_agent_id = overrides.parent_agent_id
  if (overrides.subagent_key !== undefined) node.subagent_key = overrides.subagent_key
  return node
}

function toAgent(node: AgentSubagentTreeNode): Agent {
  const agent: Agent = {
    id: node.id,
    org_id: orgId,
    project_id: node.project_id,
    state: node.state,
    name: node.name,
    activity: node.activity,
    created_at: node.created_at,
    updated_at: node.updated_at,
  }
  if (node.parent_agent_id !== undefined) agent.parent_agent_id = node.parent_agent_id
  if (node.subagent_key !== undefined) agent.subagent_key = node.subagent_key
  return agent
}

function treeResponse(
  rootAgentId: string,
  agents: AgentSubagentTreeNode[],
  options: { totalCount?: number; truncated?: boolean } = {},
): GetAgentSubagentsResponse {
  return {
    root_agent_id: rootAgentId,
    agents,
    total_count: options.totalCount ?? agents.length,
    truncated: options.truncated ?? false,
  }
}

async function renderTree(
  currentAgent: Agent,
  routes: FakeRoute[],
  options: { view?: AgentViewMode; strictMode?: boolean } = {},
) {
  const { view = 'events', strictMode = false } = options
  const api = fakeApi(routes)
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', maxRetries: 0 })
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

  const content = (
    <OmnaraClientProvider client={client}>
      <QueryClientProvider client={queryClient}>
        <RouterProvider router={router} />
      </QueryClientProvider>
    </OmnaraClientProvider>
  )

  await act(async () => {
    dom.root.render(strictMode ? <StrictMode>{content}</StrictMode> : content)
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  return { api, router }
}

function visibleTreeLinkLabels() {
  return [...dom.container.querySelectorAll('[aria-label="Subagent tree"] a')].map((link) =>
    link.textContent.trim(),
  )
}

it('preserves server activity order and overlays live currentAgent fields', () => {
  const root = makeNode(agentId('root'), { name: 'Root', lastActivityAt: '2026-12-01T12:00:00Z' })
  const first = makeNode(agentId('first'), {
    name: 'Most Recent',
    parent_agent_id: root.id,
    lastActivityAt: '2026-12-01T11:59:00Z',
  })
  const second = makeNode(agentId('second'), {
    name: 'Earlier',
    parent_agent_id: root.id,
    lastActivityAt: '2026-12-01T11:50:00Z',
  })

  const liveFirst = toAgent(makeNode(first.id, { ...first, name: 'Live Renamed' }))
  const built = buildSubagentTree(treeResponse(root.id, [root, first, second]), liveFirst)

  expect(built?.rootNode.id).toBe(root.id)
  expect(built?.childrenByParent.get(root.id)?.map((node) => node.name)).toEqual([
    'Live Renamed',
    'Earlier',
  ])
  expect([...(built?.ancestorIds ?? [])]).toEqual([root.id])
})

it('hides the subagents section when a top-level agent has no subagents', async () => {
  const solo = makeNode(agentId('solo'), { name: 'Solo Agent' })
  const { api } = await renderTree(toAgent(solo), [
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${solo.id}/subagents`,
      respond: () => Response.json(treeResponse(solo.id, [solo])),
    },
  ])

  await vi.waitFor(() => {
    expect(api.requests.length).toBe(1)
  })
  expect(dom.container.textContent).not.toContain('Subagents')
  expect(dom.container.querySelector('[aria-label="Subagent tree"]')).toBeNull()
})

it('renders a multi-level expandable tree from a single /subagents request', async () => {
  const root = makeNode(agentId('root'), {
    name: 'Coordinator',
    activityState: 'running',
    lastActivityAt: '2026-12-01T12:00:00Z',
  })
  const explorer = makeNode(agentId('childa'), {
    name: 'Explorer',
    parent_agent_id: root.id,
    subagent_key: 'researcher',
    lastActivityAt: '2026-12-01T11:59:00Z',
  })
  const authAudit = makeNode(agentId('grandb'), {
    name: 'Auth Audit',
    parent_agent_id: explorer.id,
    subagent_key: 'audit',
    lastActivityAt: '2026-12-01T11:58:00Z',
  })
  const reviewer = makeNode(agentId('childb'), {
    name: 'Reviewer',
    parent_agent_id: root.id,
    subagent_key: 'reviewer',
    activityState: 'waiting_on_interaction',
    lastActivityAt: '2026-12-01T11:50:00Z',
  })
  const dbAudit = makeNode(agentId('granda'), {
    name: 'DB Audit',
    parent_agent_id: explorer.id,
    subagent_key: 'audit',
    activityState: 'archived',
    lastActivityAt: '2026-12-01T11:40:00Z',
  })

  const { api } = await renderTree(toAgent(root), [
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${root.id}/subagents`,
      respond: () =>
        Response.json(treeResponse(root.id, [root, explorer, authAudit, reviewer, dbAudit])),
    },
  ])

  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Coordinator', 'Explorer', 'Reviewer'])
  })
  // Entire multi-level tree loaded in a single request.
  expect(api.requests).toHaveLength(1)

  const currentLink = dom.container.querySelector('[aria-current="page"]')
  expect(currentLink?.textContent.trim()).toBe('Coordinator')

  // Child with grandchildren shows a collapsed toggle and count pill.
  const expandExplorer = dom.container.querySelector<HTMLButtonElement>(
    'button[aria-label="Expand subagents of Explorer"]',
  )
  expect(expandExplorer?.getAttribute('aria-expanded')).toBe('false')
  expect(dom.container.querySelector('[aria-label="2 subagents"]')?.textContent).toBe('2')

  // Expanding Explorer reveals grandchildren in server order without any additional request.
  act(() => {
    expandExplorer?.click()
  })
  expect(visibleTreeLinkLabels()).toEqual([
    'Coordinator',
    'Explorer',
    'Auth Audit',
    'DB Audit',
    'Reviewer',
  ])
  expect(api.requests).toHaveLength(1)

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

it('shows the full tree from root in StrictMode and preserves the selected view tab when viewing a deep subagent', async () => {
  const root = makeNode(agentId('root'), {
    name: 'Root Orchestrator',
    lastActivityAt: '2026-12-01T12:00:00Z',
  })
  const parent = makeNode(agentId('parent'), {
    name: 'Middle Worker',
    parent_agent_id: root.id,
    subagent_key: 'worker',
    lastActivityAt: '2026-12-01T11:55:00Z',
  })
  const sibling = makeNode(agentId('sibling'), {
    name: 'Other Worker',
    parent_agent_id: root.id,
    subagent_key: 'worker',
    lastActivityAt: '2026-12-01T11:50:00Z',
  })
  const leaf = makeNode(agentId('leaf'), {
    name: 'Leaf Specialist',
    parent_agent_id: parent.id,
    subagent_key: 'specialist',
    activityState: 'running',
    lastActivityAt: '2026-12-01T12:01:00Z',
  })

  await renderTree(
    toAgent(leaf),
    [
      {
        method: 'GET',
        path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${leaf.id}/subagents`,
        respond: () => Response.json(treeResponse(root.id, [leaf, root, parent, sibling])),
      },
    ],
    { view: 'chat', strictMode: true },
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
  expect(currentLink?.textContent.trim()).toBe('Leaf Specialist')
  expect(currentLink?.getAttribute('href')).toBe(`/projects/${projectId}/agents/${leaf.id}/chat`)
})

it('shows an error with a Retry action when loading the tree fails', async () => {
  const root = makeNode(agentId('root'), { name: 'Coordinator' })
  const child = makeNode(agentId('child'), { name: 'Worker', parent_agent_id: root.id })
  let shouldFail = true

  await renderTree(toAgent(child), [
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${child.id}/subagents`,
      respond: () =>
        shouldFail
          ? jsonResponse({ code: 'internal_error', message: 'boom' }, 500)
          : Response.json(treeResponse(root.id, [root, child])),
    },
  ])

  await vi.waitFor(() => {
    expect(dom.container.textContent).toContain('Could not load the subagent tree.')
  })

  shouldFail = false
  const retry = [...dom.container.querySelectorAll('button')].find(
    (button) => button.textContent === 'Retry',
  )
  expect(retry).toBeDefined()
  act(() => {
    retry?.click()
  })

  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Coordinator', 'Worker'])
  })
})

it('does not show the previous root’s children while a new root is loading', async () => {
  const rootA = makeNode(agentId('roota'), { name: 'Root A' })
  const childA = makeNode(agentId('childa'), { name: 'Child A', parent_agent_id: rootA.id })
  const rootB = makeNode(agentId('rootb'), { name: 'Root B' })

  const api = fakeApi([
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${rootA.id}/subagents`,
      respond: () => Response.json(treeResponse(rootA.id, [rootA, childA])),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${rootB.id}/subagents`,
      respond: () => neverResponds(),
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', maxRetries: 0 })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })

  let switchAgent: ((next: Agent) => void) | undefined
  function Harness() {
    const [current, setCurrent] = useState<Agent>(() => toAgent(rootA))
    switchAgent = setCurrent
    return (
      <SidebarProvider>
        <AgentSubagentTree orgId={orgId} projectId={projectId} agent={current} view="events" />
      </SidebarProvider>
    )
  }

  const rootRoute = createRootRoute()
  const router = createRouter({
    routeTree: rootRoute.addChildren([
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/projects/$projectId/agents/$agentId/events',
        component: Harness,
      }),
    ]),
    history: createMemoryHistory({
      initialEntries: [`/projects/${projectId}/agents/${rootA.id}/events`],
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

  await vi.waitFor(() => {
    expect(visibleTreeLinkLabels()).toEqual(['Root A', 'Child A'])
  })

  act(() => {
    switchAgent?.(toAgent(rootB))
  })

  expect(visibleTreeLinkLabels()).toEqual([])
  expect(dom.container.textContent).not.toContain('Child A')
})

it('shows a truncation summary when the server caps the tree response', async () => {
  const root = makeNode(agentId('root'), { name: 'Coordinator' })
  const child = makeNode(agentId('child'), { name: 'Worker', parent_agent_id: root.id })

  await renderTree(toAgent(root), [
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${root.id}/subagents`,
      respond: () =>
        Response.json(treeResponse(root.id, [root, child], { totalCount: 520, truncated: true })),
    },
  ])

  await vi.waitFor(() => {
    expect(dom.container.textContent).toContain('Showing 2 most recent of 520 agents.')
  })
})
