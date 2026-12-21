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

function ancestorsOf(
  agent: Pick<Agent, 'parent_agent_id'>,
  nodes: readonly AgentSubagentTreeNode[],
): AgentSubagentTreeNode[] {
  const byId = new Map(nodes.map((entry) => [entry.id, entry]))
  const list: AgentSubagentTreeNode[] = []
  for (
    let cursor = agent.parent_agent_id ? byId.get(agent.parent_agent_id) : undefined;
    cursor;
    cursor = cursor.parent_agent_id ? byId.get(cursor.parent_agent_id) : undefined
  ) {
    list.unshift({ ...cursor, has_subagents: true })
  }
  return list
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
  const respond = (request: RecordedRequest) => {
    const build = () => {
      if (options.fail?.(request))
        return jsonResponse({ code: 'internal_error', message: 'boom' }, 500)
      const parentId = request.url.pathname.split('/').at(-2) ?? ''
      const limit = Number(request.url.searchParams.get('limit') ?? 20)
      const start = Number(request.url.searchParams.get('cursor') ?? 0)
      const children = childrenOf(parentId)
      const end = start + limit
      return Response.json({
        data: children.slice(start, end).map(withFlags),
        next_cursor: end < children.length ? `${end}` : null,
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
  let setState: ((next: { agent: Agent; ancestors: AgentSubagentTreeNode[] }) => void) | undefined
  function Harness() {
    const [state, update] = useState(() => ({ agent, ancestors: ancestorsOf(agent, nodes) }))
    setState = update
    return (
      <SidebarProvider>
        <AgentSubagentTree
          orgId={orgId}
          projectId={projectId}
          agent={state.agent}
          ancestors={state.ancestors}
          view="chat"
        />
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
  return {
    api,
    switchTo: async (next: Agent) => {
      await act(async () => {
        setState?.({ agent: next, ancestors: ancestorsOf(next, nodes) })
        await router.navigate({
          to: '/projects/$projectId/agents/$agentId/chat',
          params: { projectId, agentId: next.id },
        })
      })
    },
  }
}

const labels = () =>
  [...dom.container.querySelectorAll('[aria-label="Subagent tree"] a')].map((link) =>
    link.textContent.trim(),
  )

const parentIdsRequested = (api: ReturnType<typeof fakeServer>) =>
  api.requests.map((request) => request.url.pathname.split('/').at(-2) ?? '')

function click(label: string) {
  const button = [...dom.container.querySelectorAll<HTMLButtonElement>('button')].find(
    (candidate) =>
      candidate.getAttribute('aria-label') === label || candidate.textContent === label,
  )
  expect(button, `missing button ${label}`).toBeDefined()
  act(() => button?.click())
}

it('hides the section and does not poll when an active top-level agent has no subagents', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const solo = node('Solo', undefined, 'running')
  const { api } = await mount(toAgent(solo, 'running'), [solo])
  await vi.waitFor(() => {
    expect(api.requests).toHaveLength(1)
  })
  expect(dom.container.textContent).not.toContain('Subagents')
  await act(() => vi.advanceTimersByTimeAsync(6_000))
  expect(api.requests).toHaveLength(1)
})

it('renders a deep path in StrictMode, preserves view tab, and paginates with Show more', async () => {
  const root = node('Root')
  const lead = node('Lead', root)
  const viewed = node('Viewed', lead, 'running')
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
  await vi.waitFor(() => {
    expect(showMore()).toHaveLength(2)
    expect(showMore()[0]?.disabled).toBe(false)
  })
  act(() => showMore()[0]?.click())
  await vi.waitFor(() => {
    expect(labels().slice(22)).toEqual(workers.map((entry) => entry.name))
  })
  expect(showMore()).toHaveLength(1)
  click('Collapse subagents of Lead')
  expect(dom.container.querySelector('[aria-label="25 subagents"]')).not.toBeNull()
  expect(parentIdsRequested(api).filter((id) => id === lead.id).length).toBeGreaterThanOrEqual(2)
})

it('loads a collapsed branch only when expanded and keeps expansions/pages when navigating inside the tree', async () => {
  const root = node('Root')
  const lead = node('Lead', root)
  const worker = node('Worker', lead)
  const others = Array.from({ length: 21 }, (_, index) =>
    node(`Other ${String.fromCharCode(97 + index)}`, root),
  )
  const lastOther = others[20]
  expect(lastOther).toBeDefined()
  const { api, switchTo } = await mount(toAgent(root), [root, lead, worker, ...others])

  await vi.waitFor(() => {
    expect(labels()).toHaveLength(21)
  })
  expect(parentIdsRequested(api)).toEqual([root.id])

  click('Expand subagents of Lead')
  await vi.waitFor(() => {
    expect(labels()).toContain('Worker')
  })
  click('Show more')
  await vi.waitFor(() => {
    expect(labels()).toHaveLength(24)
  })

  if (lastOther) await switchTo(toAgent(lastOther))
  expect(labels()).toHaveLength(24)
  expect(labels()).toContain('Worker')
  expect(dom.container.querySelector('[aria-current="page"]')?.textContent).toBe(lastOther?.name)
})

it('starts polling an idle parent with subagents when it becomes active', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const root = node('Root')
  const helper = node('Helper', root)
  const { api, switchTo } = await mount(toAgent(root), [root, helper])
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Helper'])
  })

  await act(() => vi.advanceTimersByTimeAsync(6_000))
  expect(api.requests).toHaveLength(1)
  await switchTo(toAgent(root, 'running'))
  await act(() => vi.advanceTimersByTimeAsync(6_000))
  expect(api.requests.length).toBeGreaterThan(1)
})

it('retries after a failed load', async () => {
  const root = node('Root')
  const child = node('Child', root)
  let failing = true
  await mount(toAgent(root), [root, child], { fail: () => failing })
  await vi.waitFor(() => {
    expect(dom.container.textContent).toContain('Could not load the subagent tree.')
  })
  failing = false
  click('Retry')
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Child'])
  })
})

it('retries only the failed next page and defers final settle refresh until Show more finishes', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const root = node('Root', undefined, 'running')
  const firstChild = node('Child Aa', root)
  const children = [
    firstChild,
    ...Array.from({ length: 21 }, (_, index) =>
      node(`Child ${String.fromCharCode(98 + index)}`, root),
    ),
  ]
  const nodes = [root, ...children]
  let failCursorPage = true
  let deferNextCursor = false
  let releaseDeferredPage: (() => void) | undefined
  const { api, switchTo } = await mount(toAgent(firstChild), nodes, {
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
  await switchTo(toAgent(firstChild))

  act(() => {
    releaseDeferredPage?.()
  })
  await vi.waitFor(() => {
    expect(labels()).toContain('Spawned')
    expect(labels()).toHaveLength(24)
  })
})

it('disables Show more during a pending final settle refresh so pagination cannot cancel it', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const root = node('Root', undefined, 'running')
  const firstChild = node('Child Aa', root)
  const children = [
    firstChild,
    ...Array.from({ length: 21 }, (_, index) =>
      node(`Child ${String.fromCharCode(98 + index)}`, root),
    ),
  ]
  const nodes = [root, ...children]
  let holdPageOneRefresh = false
  let releasePageOneRefresh: (() => void) | undefined
  const { api, switchTo } = await mount(toAgent(firstChild), nodes, {
    intercept: (request, respond) => {
      if (holdPageOneRefresh && !request.url.searchParams.has('cursor')) {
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

  holdPageOneRefresh = true
  nodes.splice(1, 0, node('Late Spawn', root))
  nodes[0] = { ...root, activity: { ...root.activity, state: 'idle' } }
  await switchTo(toAgent(firstChild))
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
    expect(labels()).toHaveLength(24)
  })
})

it('does not show the previous root’s children while a new root loads', async () => {
  const rootA = node('Root A')
  const childA = node('Child A', rootA)
  const rootB = node('Root B')
  const { switchTo } = await mount(toAgent(rootA), [rootA, childA, rootB])
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root A', 'Child A'])
  })
  await switchTo(toAgent(rootB))
  expect(labels()).toEqual([])
})

it('performs one final settle refresh for a previously empty active root so late spawns appear', async () => {
  const root = node('Root', undefined, 'running')
  const nodes: AgentSubagentTreeNode[] = [root]
  const { api, switchTo } = await mount(toAgent(root, 'running'), nodes)
  await vi.waitFor(() => {
    expect(api.requests).toHaveLength(1)
  })
  expect(dom.container.textContent).not.toContain('Subagents')

  const spawned = node('Spawned', root, 'idle')
  nodes.push(spawned)
  await switchTo(toAgent(root, 'idle'))

  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Spawned'])
  })
  expect(api.requests).toHaveLength(2)
})

it('resumes discovery when working_subagents becomes positive and shows Retry if that refresh fails', async () => {
  const root = node('Root', undefined, 'running')
  const nodes: AgentSubagentTreeNode[] = [root]
  let failRefresh = false
  const { switchTo } = await mount(toAgent(root, 'running'), nodes, {
    fail: () => failRefresh,
  })
  await vi.waitFor(() => {
    expect(dom.container.textContent).not.toContain('Subagents')
  })

  const spawned = node('Worker', root, 'running')
  nodes.push(spawned)
  failRefresh = true
  const rootWithWorkingChild: Agent = {
    ...toAgent(root, 'running'),
    activity: {
      ...root.activity,
      state: 'running',
      working_subagents: { count: 1, agent_ids: [spawned.id] },
    },
  }
  await switchTo(rootWithWorkingChild)

  await vi.waitFor(() => {
    expect(dom.container.textContent).toContain('Could not load the subagent tree.')
  })
  failRefresh = false
  click('Retry')
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Worker'])
  })
})

it('loads children when selecting a sibling whose cached parent row still marked it as a leaf', async () => {
  const root = node('Root')
  const siblingA = node('Sibling A', root)
  const siblingB = node('Sibling B', root)
  const nodes: AgentSubagentTreeNode[] = [root, siblingA, siblingB]
  const { switchTo } = await mount(toAgent(siblingA), nodes)

  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Sibling A', 'Sibling B'])
  })

  // Visit Sibling B while it is still a leaf so its empty page is cached, then return to A.
  await switchTo(toAgent(siblingB))
  await switchTo(toAgent(siblingA))

  // Sibling B spawns Child C outside Sibling A's stream while Root's cached page stays stale.
  const childC = node('Child C', siblingB)
  nodes.push(childC)

  await switchTo(toAgent(siblingB))
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Sibling A', 'Sibling B', 'Child C'])
  })
})

it('renders Retry for a failed off-page selection probe and shows its children once Retry succeeds', async () => {
  const root = node('Root')
  const others = Array.from({ length: 21 }, (_, index) =>
    node(`Other ${String.fromCharCode(97 + index)}`, root),
  )
  const offPage = node('OffPage', root)
  const nested = node('Nested', offPage)
  let failOffPage = true
  await mount(toAgent(offPage), [root, ...others, offPage, nested], {
    fail: (request) => failOffPage && request.url.pathname.includes(`/agents/${offPage.id}/`),
  })

  await vi.waitFor(() => {
    expect(dom.container.textContent).toContain('Could not load subagents.')
  })
  failOffPage = false
  click('Retry')
  await vi.waitFor(() => {
    expect(labels()).toContain('Nested')
  })
})

it('preserves a manually expanded branch after visiting one of its children and then selecting a sibling', async () => {
  const root = node('Root')
  const lead = node('Lead', root)
  const worker = node('Worker', lead)
  const sibling = node('Sibling', root)
  const { switchTo } = await mount(toAgent(root), [root, lead, worker, sibling])

  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Lead', 'Sibling'])
  })

  click('Expand subagents of Lead')
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Lead', 'Worker', 'Sibling'])
  })

  await switchTo(toAgent(worker))
  await switchTo(toAgent(sibling))
  expect(labels()).toEqual(['Root', 'Lead', 'Worker', 'Sibling'])
})

it('refetches the selected path when navigating within the mounted tree', async () => {
  const root = node('Root')
  const siblingA = node('Sibling A', root)
  const siblingB = node('Sibling B', root)
  const nodes: AgentSubagentTreeNode[] = [root, siblingA, siblingB]
  const { api, switchTo } = await mount(toAgent(siblingA), nodes)

  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Sibling A', 'Sibling B'])
  })
  expect(new Set(parentIdsRequested(api))).toEqual(new Set([root.id, siblingA.id]))
  expect(api.requests).toHaveLength(2)

  nodes.push(node('Spawned', root))
  await switchTo(toAgent(root))
  await vi.waitFor(() => {
    expect(labels()).toEqual(['Root', 'Sibling A', 'Sibling B', 'Spawned'])
  })
  expect(parentIdsRequested(api).filter((id) => id === root.id)).toHaveLength(2)
})
