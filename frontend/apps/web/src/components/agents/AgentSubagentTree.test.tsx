/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import {
  type Agent,
  type AgentActivityState,
  type AgentSubagentTreeNode,
  createOmnaraClient,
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
import { afterEach, expect, it, vi } from 'vitest'

import { AgentSubagentTree } from '@/components/agents/AgentSubagentTree'
import { SidebarProvider } from '@/components/ui/sidebar'
import { fakeApi, jsonResponse, type RecordedRequest } from '@/test/fake-api'
import { setupTestRoot } from '@/test/react-act'

const orgId = `org_${'a'.repeat(26)}`
const projectId = `proj_${'a'.repeat(26)}`
const dom = setupTestRoot()

afterEach(() => {
  vi.useRealTimers()
})

function node(
  name: string,
  parent?: AgentSubagentTreeNode,
  activity: AgentActivityState = 'idle',
): AgentSubagentTreeNode {
  return {
    id: `agt_${name
      .toLowerCase()
      .replaceAll(/[^a-z]/g, '')
      .padEnd(26, 'a')}`,
    project_id: projectId,
    name,
    state: activity === 'archived' ? 'archived' : 'active',
    has_subagents: false,
    ...(parent && { parent_agent_id: parent.id, subagent_key: 'worker' }),
    activity: {
      state: activity,
      last_activity_at: '2026-12-01T10:00:00Z',
      open_interactions: { question_count: 0, permission_request_count: 0 },
      running_processes: { count: 0, process_ids: [] },
      working_subagents: { count: 0, agent_ids: [] },
    },
    created_at: '2026-12-01T10:00:00Z',
    updated_at: '2026-12-01T10:00:00Z',
  }
}

function toAgent(source: AgentSubagentTreeNode, activity?: AgentActivityState): Agent {
  return {
    ...source,
    org_id: orgId,
    activity: { ...source.activity, state: activity ?? source.activity.state },
  }
}

function fakeServer(
  nodes: AgentSubagentTreeNode[],
  options: {
    fail?: (request: RecordedRequest) => boolean
    intercept?: (request: RecordedRequest, respond: () => Response) => Response | Promise<Response>
  } = {},
) {
  const childrenOf = (id: string) => nodes.filter((entry) => entry.parent_agent_id === id)
  const withFlags = (entry: AgentSubagentTreeNode) => ({
    ...entry,
    has_subagents: childrenOf(entry.id).length > 0,
  })
  const page = (parentId: string, start: number, limit: number) => {
    const children = childrenOf(parentId)
    const end = start + limit
    return {
      agents: children.slice(start, end).map(withFlags),
      branch: { parent_agent_id: parentId, next_cursor: end < children.length ? `${end}` : null },
    }
  }
  const respond = (request: RecordedRequest) => {
    const build = () => {
      if (options.fail?.(request))
        return jsonResponse({ code: 'internal_error', message: 'boom' }, 500)
      const byId = new Map(nodes.map((entry) => [entry.id, entry]))
      const agentId = request.url.pathname.split('/').at(-2) ?? ''
      const limit = Number(request.url.searchParams.get('limit'))
      const parentId = request.url.searchParams.get('parent_agent_id')
      const lineage: AgentSubagentTreeNode[] = []
      for (
        let cursor = byId.get(agentId);
        cursor;
        cursor = byId.get(cursor.parent_agent_id ?? '')
      ) {
        lineage.unshift(cursor)
      }
      const pages = parentId
        ? [page(parentId, Number(request.url.searchParams.get('cursor') ?? 0), limit)]
        : lineage.map((entry) => page(entry.id, 0, limit))
      const agents = new Map<string, AgentSubagentTreeNode>()
      const emit = (entry: AgentSubagentTreeNode | undefined) => {
        if (entry && !agents.has(entry.id)) agents.set(entry.id, withFlags(entry))
      }
      if (!parentId) emit(lineage[0])
      pages.forEach((p, index) => {
        p.agents.forEach(emit)
        if (!parentId) emit(lineage[index + 1])
      })
      return Response.json({
        root_agent_id: lineage[0]?.id,
        agents: [...agents.values()],
        branches: pages.map((p) => p.branch),
      })
    }
    return options.intercept ? options.intercept(request, build) : build()
  }
  return fakeApi(
    nodes.map((entry) => ({
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${entry.id}/subagents`,
      respond,
    })),
  )
}

async function mount(
  agent: Agent,
  nodes: AgentSubagentTreeNode[],
  options: {
    strict?: boolean
    staleTime?: number
    fail?: (request: RecordedRequest) => boolean
    intercept?: (request: RecordedRequest, respond: () => Response) => Response | Promise<Response>
  } = {},
) {
  const api = fakeServer(nodes, { fail: options.fail, intercept: options.intercept })
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', maxRetries: 0 })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: options.staleTime ?? 0 } },
  })
  let setAgent: ((next: Agent) => void) | undefined
  function Harness() {
    const [current, setCurrent] = useState(agent)
    setAgent = setCurrent
    return (
      <SidebarProvider>
        <AgentSubagentTree orgId={orgId} projectId={projectId} agent={current} view="chat" />
      </SidebarProvider>
    )
  }
  const rootRoute = createRootRoute()
  const router = createRouter({
    routeTree: rootRoute.addChildren([
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/projects/$projectId/agents/$agentId/chat',
        component: Harness,
      }),
    ]),
    history: createMemoryHistory({
      initialEntries: [`/projects/${projectId}/agents/${agent.id}/chat`],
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
    dom.root.render(options.strict ? <StrictMode>{app}</StrictMode> : app)
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  const switchTo = (next: Agent) => {
    act(() => setAgent?.(next))
  }
  return { api, switchTo }
}

const labels = () =>
  [...dom.container.querySelectorAll('[aria-label="Subagent tree"] a')].map((link) =>
    link.textContent.trim(),
  )
const button = (label: string) =>
  [...dom.container.querySelectorAll<HTMLButtonElement>('button')].find(
    (candidate) =>
      candidate.textContent === label || candidate.getAttribute('aria-label') === label,
  )
const click = (label: string) => {
  act(() => button(label)?.click())
}
const subagentRequests = (api: { requests: RecordedRequest[] }) =>
  api.requests.map((request) => request.url.searchParams.get('parent_agent_id') ?? 'tree')

it('hides the section when a top-level agent has no subagents', async () => {
  const solo = node('Solo')
  const { api } = await mount(toAgent(solo), [solo])
  await vi.waitFor(() => {
    expect(api.requests).toHaveLength(1)
  })
  expect(dom.container.textContent).not.toContain('Subagents')
})

it('shows the viewed agent’s path from the root, lazy-loads collapsed branches, and pages with lower-bound counts', async () => {
  const root = node('Root')
  const lead = node('Lead', root)
  const viewed = node('Worker y', lead)
  const workers = [
    ...Array.from({ length: 24 }, (_, index) =>
      node(`Worker ${String.fromCharCode(97 + index)}`, lead),
    ),
    viewed,
  ]
  const helpers = Array.from({ length: 21 }, (_, index) =>
    node(`Helper ${String.fromCharCode(97 + index)}`, root),
  )
  const { api } = await mount(toAgent(viewed, 'running'), [root, ...helpers, lead, ...workers], {
    strict: true,
  })

  await vi.waitFor(() => {
    expect(labels()).toEqual([
      'Root',
      ...helpers.slice(0, 20).map((entry) => entry.name),
      'Lead',
      ...workers.slice(0, 20).map((entry) => entry.name),
      viewed.name,
    ])
  })
  const current = dom.container.querySelector('[aria-current="page"]')
  expect(current?.textContent).toBe(viewed.name)
  expect(current?.getAttribute('href')).toBe(`/projects/${projectId}/agents/${viewed.id}/chat`)

  click('Collapse subagents of Lead')
  expect(dom.container.querySelector('[aria-label="21+ subagents"]')).not.toBeNull()
  click('Expand subagents of Lead')

  const showMore = () =>
    [...dom.container.querySelectorAll<HTMLButtonElement>('button')].filter(
      (candidate) => candidate.textContent === 'Show more',
    )
  expect(showMore()).toHaveLength(2)
  act(() => showMore()[0]?.click())
  await vi.waitFor(() => {
    expect(labels().slice(22)).toEqual(workers.map((entry) => entry.name))
  })
  expect(showMore()).toHaveLength(1)
  click('Collapse subagents of Lead')
  expect(dom.container.querySelector('[aria-label="25 subagents"]')).not.toBeNull()
  expect(subagentRequests(api)).toEqual(['tree', lead.id])
})

it('loads a collapsed branch only when expanded', async () => {
  const root = node('Root')
  const lead = node('Lead', root)
  const worker = node('Worker', lead)
  const { api } = await mount(toAgent(root), [root, lead, worker])

  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Lead'])
  })
  expect(subagentRequests(api)).toEqual(['tree'])
  click('Expand subagents of Lead')
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Lead', 'Worker'])
  })
  expect(subagentRequests(api)).toEqual(['tree', lead.id])
})

it('revalidates a cached tree on browser Back despite a long default staleTime', async () => {
  const root = node('Root')
  const first = node('First', root)
  const second = node('Second', root)
  const nodes = [root, first, second]
  const { switchTo } = await mount(toAgent(first), nodes, { staleTime: 30_000 })
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'First', 'Second'])
  })

  nodes.splice(1, 0, node('Third', root))
  switchTo(toAgent(second))
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Third', 'First', 'Second'])
  })
  switchTo(toAgent(first))
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Third', 'First', 'Second'])
  })
})

it('starts polling an idle tree when the viewed agent becomes active', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const root = node('Root')
  const helper = node('Helper', root)
  const { api, switchTo } = await mount(toAgent(root), [root, helper])
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Helper'])
  })

  await act(() => vi.advanceTimersByTimeAsync(6_000))
  expect(api.requests).toHaveLength(1)
  switchTo(toAgent(root, 'running'))
  await act(() => vi.advanceTimersByTimeAsync(6_000))
  expect(api.requests.length).toBeGreaterThan(1)
})

it('retries after a failed load', async () => {
  const root = node('Root')
  const child = node('Child', root)
  let failing = true
  await mount(toAgent(child), [root, child], { fail: () => failing })
  await vi.waitFor(() => {
    expect(dom.container.textContent).toContain('Could not load the subagent tree.')
  })
  failing = false
  click('Retry')
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Child'])
  })
})

it('refreshes a paged branch when its non-selected parent spawns a child, retries only the failed page, and defers final settle refresh until Show more finishes', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const root = node('Root', undefined, 'running')
  const firstChild = node('Child Aa', root)
  const children = [
    firstChild,
    ...Array.from({ length: 41 }, (_, index) =>
      node(
        `Child ${String.fromCharCode(65 + Math.floor((index + 1) / 26))}${String.fromCharCode(97 + ((index + 1) % 26))}`,
        root,
      ),
    ),
  ]
  const nodes = [root, ...children]
  let failCursorPage = true
  let releaseDeferredPage: (() => void) | undefined
  let deferNextCursor = false
  const { api } = await mount(toAgent(firstChild), nodes, {
    fail: (request) => failCursorPage && request.url.searchParams.has('cursor'),
    intercept: (request, respond) => {
      if (deferNextCursor && request.url.searchParams.has('cursor')) {
        deferNextCursor = false
        return new Promise<Response>((resolve) => {
          releaseDeferredPage = () => {
            resolve(respond())
          }
        })
      }
      return respond()
    },
  })

  await vi.waitFor(() => {
    expect(labels()).toHaveLength(21)
  })
  click('Show more')
  await vi.waitFor(() => {
    expect(labels()).toHaveLength(41)
  })

  click('Show more')
  await vi.waitFor(() => {
    expect(dom.container.textContent).toContain('Could not load subagents.')
  })
  failCursorPage = false
  deferNextCursor = true
  const beforeRetry = api.requests.length
  click('Retry')
  await vi.waitFor(() => {
    expect(releaseDeferredPage).toBeDefined()
  })
  const retryRequests = api.requests.slice(beforeRetry)
  expect(retryRequests.every((request) => request.url.searchParams.has('cursor'))).toBe(true)

  nodes.splice(1, 0, node('Spawned', root))
  nodes[0] = { ...root, activity: { ...root.activity, state: 'idle' } }
  await act(() => vi.advanceTimersByTimeAsync(6_000))

  act(() => {
    releaseDeferredPage?.()
  })
  await vi.waitFor(() => {
    expect(labels()).toContain('Spawned')
    expect(labels()).toHaveLength(44)
  })
})

it('disables Show more during a pending final settle refresh so pagination cannot cancel it', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const root = node('Root', undefined, 'running')
  const firstChild = node('Child Aa', root)
  const children = [
    firstChild,
    ...Array.from({ length: 41 }, (_, index) =>
      node(
        `Child ${String.fromCharCode(65 + Math.floor((index + 1) / 26))}${String.fromCharCode(97 + ((index + 1) % 26))}`,
        root,
      ),
    ),
  ]
  const nodes = [root, ...children]
  let holdPageOneRefresh = false
  let releasePageOneRefresh: (() => void) | undefined
  const { api } = await mount(toAgent(firstChild), nodes, {
    intercept: (request, respond) => {
      const isBranchPageOne =
        request.url.searchParams.get('parent_agent_id') === root.id &&
        !request.url.searchParams.has('cursor')
      if (holdPageOneRefresh && isBranchPageOne) {
        holdPageOneRefresh = false
        return new Promise<Response>((resolve) => {
          releasePageOneRefresh = () => {
            resolve(respond())
          }
        })
      }
      return respond()
    },
  })

  await vi.waitFor(() => {
    expect(labels()).toHaveLength(21)
  })
  click('Show more')
  await vi.waitFor(() => {
    expect(labels()).toHaveLength(41)
  })

  holdPageOneRefresh = true
  nodes.splice(1, 0, node('Late Spawn', root))
  nodes[0] = { ...root, activity: { ...root.activity, state: 'idle' } }
  await act(() => vi.advanceTimersByTimeAsync(6_000))
  await vi.waitFor(() => {
    expect(releasePageOneRefresh).toBeDefined()
  })

  const showMoreButton = [...dom.container.querySelectorAll<HTMLButtonElement>('button')].find(
    (candidate) => candidate.textContent === 'Show more',
  )
  expect(showMoreButton?.disabled).toBe(true)
  const requestsDuringRefresh = api.requests.length
  act(() => {
    showMoreButton?.click()
  })
  expect(api.requests.slice(requestsDuringRefresh)).toHaveLength(0)

  act(() => {
    releasePageOneRefresh?.()
  })
  await vi.waitFor(() => {
    expect(labels()).toContain('Late Spawn')
    expect(showMoreButton?.disabled).toBe(false)
  })
  click('Show more')
  await vi.waitFor(() => {
    expect(labels()).toHaveLength(44)
  })
})

it('does not show the previous root’s children while a new root loads', async () => {
  const rootA = node('Root A')
  const childA = node('Child A', rootA)
  const rootB = node('Root B')
  const { switchTo } = await mount(toAgent(rootA), [rootA, childA])
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root A', 'Child A'])
  })
  switchTo(toAgent(rootB))
  expect(labels()).toEqual([])
})
