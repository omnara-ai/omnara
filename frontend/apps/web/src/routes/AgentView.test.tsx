/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import {
  type Agent,
  type AgentActivity,
  type AgentSubagentTreeNode,
  createOmnaraClient,
  type UsageReport,
  type VisibleProject,
} from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from '@tanstack/react-router'
import { act, Suspense } from 'react'
import { afterEach, beforeEach, expect, it } from 'vitest'
import { z } from 'zod'

import { TooltipProvider } from '@/components/ui/tooltip'
import { ActiveOrgContext } from '@/lib/active-org-context'
import {
  AGENT_VIEW_MODE_STORAGE_KEY,
  readAgentViewMode,
  redirectToPreferredAgentView,
  writeAgentViewMode,
} from '@/lib/agent-view-mode'
import { AgentView } from '@/routes/AgentView'
import { fakeApi, type FakeRoute, jsonResponse, type RecordedRequest } from '@/test/fake-api'
import { currentUser, currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

const orgId = fakeId('org')
const projectId = fakeId('proj')
const parentId = fakeId('agt')
const childId = `agt_${'b'.repeat(26)}`
const siblingId = `agt_${'c'.repeat(26)}`
const timestamp = '2026-01-01T00:00:00Z'

const activeOrg = currentUserOrg({ id: orgId, role: 'admin' })
const project: VisibleProject = {
  id: projectId,
  org_id: orgId,
  name: 'Alpha',
  access: { can_read: true, can_manage: true, can_manage_access: true, can_operate: true },
  created_at: timestamp,
  updated_at: timestamp,
}

const parentAgent: Agent = {
  id: parentId,
  org_id: orgId,
  project_id: projectId,
  state: 'active',
  name: 'Coordinator',
  created_at: timestamp,
  updated_at: timestamp,
}

const childAgent: Agent = {
  id: childId,
  org_id: orgId,
  project_id: projectId,
  parent_agent_id: parentId,
  subagent_key: 'worker',
  state: 'active',
  name: 'Worker',
  created_at: timestamp,
  updated_at: timestamp,
}

const siblingAgent: Agent = {
  ...childAgent,
  id: siblingId,
  subagent_key: 'reviewer',
  name: 'Reviewer',
}

const emptyUsage: UsageReport = {
  totals: {
    model_calls: 0,
    tokens: {
      input_tokens_total: 0,
      uncached_input_tokens: 0,
      cache_read_input_tokens: 0,
      cache_write_input_tokens: 0,
      output_tokens_total: 0,
      reasoning_output_tokens: 0,
    },
    cost: {
      provider_reported_usd: '0',
      model_calls_with_reported_cost: 0,
      effective_usd: '0',
      model_calls_with_effective_cost: 0,
    },
  },
  by_model: [],
}

const dom = setupTestRoot()

beforeEach(() => {
  window.localStorage.clear()
})

afterEach(() => {
  window.localStorage.clear()
})

const idleActivity: AgentActivity = {
  state: 'idle',
  last_activity_at: timestamp,
  open_interactions: { question_count: 0, permission_request_count: 0 },
  running_processes: { count: 0, process_ids: [] },
  working_subagents: { count: 0, agent_ids: [] },
}

function buildApi(
  agents: Map<string, Agent>,
  usage: UsageReport = emptyUsage,
  machineUsage?: FakeRoute['respond'],
) {
  const emptyEvents = jsonResponse({
    data: [],
    has_more: false,
    next_after_sequence: 0,
    next_before_sequence: null,
  })

  return fakeApi([
    { method: 'GET', path: '/api/v1/me', respond: () => jsonResponse(currentUser([activeOrg])) },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/budgets`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects`,
      respond: () => jsonResponse({ data: [project], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/actors`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents`,
      respond: ({ url }) => {
        const parentFilter = url.searchParams.get('parent_agent_id')
        const matching = [...agents.values()].filter(
          (candidate) => parentFilter === null || candidate.parent_agent_id === parentFilter,
        )
        return Response.json({ data: matching, next_cursor: null })
      },
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/cron-triggers`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    ...[...agents.keys()].flatMap((agentId) => [
      {
        method: 'GET',
        path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${agentId}`,
        respond: ({ url }: RecordedRequest) => {
          const current = agents.get(agentId)
          const ancestors: AgentSubagentTreeNode[] = []
          for (
            let cursor = current?.parent_agent_id ? agents.get(current.parent_agent_id) : undefined;
            cursor;
            cursor = cursor.parent_agent_id ? agents.get(cursor.parent_agent_id) : undefined
          ) {
            ancestors.unshift({
              id: cursor.id,
              project_id: cursor.project_id,
              name: cursor.name,
              state: cursor.state,
              has_subagents: true,
              activity: cursor.activity ?? idleActivity,
              created_at: cursor.created_at,
              updated_at: cursor.updated_at,
              ...(cursor.parent_agent_id !== undefined && {
                parent_agent_id: cursor.parent_agent_id,
              }),
              ...(cursor.subagent_key !== undefined && { subagent_key: cursor.subagent_key }),
            })
          }
          return Response.json({
            agent: current,
            ...(url.searchParams.get('include_ancestors') === 'true' && { ancestors }),
            machine_ids: [],
            mcp_connections: [],
            managed: false,
          })
        },
      },
      {
        method: 'GET',
        path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${agentId}/subagents`,
        respond: () => {
          const children = [...agents.values()]
            .filter((candidate) => candidate.parent_agent_id === agentId)
            .sort((left, right) => right.id.localeCompare(left.id))
          return Response.json({
            data: children.map((candidate): AgentSubagentTreeNode => ({
              id: candidate.id,
              project_id: candidate.project_id,
              name: candidate.name,
              state: candidate.state,
              has_subagents: [...agents.values()].some(
                (other) => other.parent_agent_id === candidate.id,
              ),
              activity: candidate.activity ?? idleActivity,
              created_at: candidate.created_at,
              updated_at: candidate.updated_at,
              ...(candidate.parent_agent_id !== undefined && {
                parent_agent_id: candidate.parent_agent_id,
              }),
              ...(candidate.subagent_key !== undefined && {
                subagent_key: candidate.subagent_key,
              }),
            })),
            next_cursor: null,
          })
        },
      },
      {
        method: 'GET',
        path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${agentId}/events`,
        respond: () => emptyEvents.clone(),
      },
      {
        method: 'GET',
        path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${agentId}/events/stream`,
        respond: () => new Promise<Response>(() => undefined),
      },
      {
        method: 'GET',
        path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${agentId}/interactions`,
        respond: () => jsonResponse({ data: [] }),
      },
      {
        method: 'GET',
        path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${agentId}/usage`,
        respond: () => Response.json(usage),
      },
      {
        method: 'GET',
        path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${agentId}/machine-usage`,
        respond:
          machineUsage ?? (() => jsonResponse({ totals: { awake_ms: 3600000, asleep_ms: 0 } })),
      },
      {
        method: 'GET',
        path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${agentId}/turns`,
        respond: () => jsonResponse({ data: [], next_cursor: null }),
      },
    ]),
  ])
}

function mountAgentView(
  initialEntry: string,
  extraAgents: Agent[] = [],
  options: { staleTime?: number; usage?: UsageReport; machineUsage?: FakeRoute['respond'] } = {},
) {
  const agents = new Map<string, Agent>([
    [parentId, parentAgent],
    [childId, childAgent],
    ...extraAgents.map((agent): [string, Agent] => [agent.id, agent]),
  ])
  const api = buildApi(agents, options.usage, options.machineUsage)
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', fetch: api.fetch })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: options.staleTime ?? 0 } },
  })
  queryClient.setQueryDefaults(['web-config'], { enabled: false })
  queryClient.setQueryData(['web-config'], {
    apiURL: 'https://omnara.test/api/v1',
    publicURL: 'https://omnara.test',
  })

  const rootRoute = createRootRoute({ component: Outlet })
  const agentRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/projects/$projectId/agents/$agentId',
    validateSearch: z.object({ config: z.boolean().optional().catch(undefined) }),
    component: AgentView,
  })
  const agentIndexRoute = createRoute({
    getParentRoute: () => agentRoute,
    path: '/',
    beforeLoad: redirectToPreferredAgentView,
  })
  const agentEventsRoute = createRoute({ getParentRoute: () => agentRoute, path: '/events' })
  const agentChatRoute = createRoute({ getParentRoute: () => agentRoute, path: '/chat' })
  const agentTracesRoute = createRoute({
    getParentRoute: () => agentRoute,
    path: '/traces',
    validateSearch: z.object({
      turn: z.string().trim().min(1).optional().catch(undefined),
      span: z.string().trim().min(1).optional().catch(undefined),
    }),
  })
  const router = createRouter({
    routeTree: rootRoute.addChildren([
      agentRoute.addChildren([agentIndexRoute, agentEventsRoute, agentChatRoute, agentTracesRoute]),
    ]),
    history: createMemoryHistory({ initialEntries: [initialEntry] }),
  })

  act(() => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <TooltipProvider>
            <ActiveOrgContext.Provider
              value={{ orgs: [activeOrg], activeOrg, setActiveOrgId: () => undefined }}
            >
              <Suspense fallback={null}>
                <RouterProvider router={router} />
              </Suspense>
            </ActiveOrgContext.Provider>
          </TooltipProvider>
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
  })
  return { router, api, agents }
}

function unmountView() {
  act(() => {
    dom.root.render(null)
  })
}

function findButton(label: string) {
  const button = [...dom.container.querySelectorAll('button')].find(
    (candidate) => candidate.textContent.trim() === label,
  )
  if (!button) throw new Error(`Missing button: ${label}`)
  return button
}

function findLink(label: string) {
  const link = [...dom.container.querySelectorAll('a')].find(
    (candidate) => candidate.textContent.trim() === label,
  )
  if (!link) throw new Error(`Missing link: ${label}`)
  return link
}

it('preserves the selected tab across parent/subagent navigation and persists it as the default across reloads', async () => {
  const firstSession = mountAgentView(`/projects/${projectId}/agents/${parentId}`)

  await waitForUI(() => {
    expect(firstSession.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${parentId}/events`,
    )
    expect(dom.container.textContent).toContain('Worker')
  })

  // Switch to Chat on the parent agent and navigate down to the subagent.
  act(() => {
    findButton('Chat').click()
  })
  await waitForUI(() => {
    expect(firstSession.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${parentId}/chat`,
    )
  })
  expect(readAgentViewMode()).toBe('chat')

  act(() => {
    findLink('Worker').click()
  })
  await waitForUI(() => {
    expect(firstSession.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${childId}/chat`,
    )
    expect(dom.container.textContent).toContain('Coordinator')
  })

  // Switch to Traces on the subagent and navigate back up to the parent.
  act(() => {
    findButton('Traces').click()
  })
  await waitForUI(() => {
    expect(firstSession.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${childId}/traces`,
    )
  })
  expect(readAgentViewMode()).toBe('traces')

  act(() => {
    findLink('Coordinator').click()
  })
  await waitForUI(() => {
    expect(firstSession.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${parentId}/traces`,
    )
  })

  // Simulate a full page reload to a bare agent URL: the stored Traces choice becomes the default.
  expect(window.localStorage.getItem(AGENT_VIEW_MODE_STORAGE_KEY)).toBe('traces')
  unmountView()
  const reloadedSession = mountAgentView(`/projects/${projectId}/agents/${childId}`)
  await waitForUI(() => {
    expect(reloadedSession.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${childId}/traces`,
    )
  })

  // Switching back to Event log updates the persisted default for subsequent reloads.
  act(() => {
    findButton('Event log').click()
  })
  await waitForUI(() => {
    expect(reloadedSession.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${childId}/events`,
    )
  })
  expect(readAgentViewMode()).toBe('events')

  // Modifier-clicking the empty Event log's Chat CTA does not overwrite the stored default.
  await waitForUI(() => {
    expect(findLink('Chat').getAttribute('href')).toBe(
      `/projects/${projectId}/agents/${childId}/chat`,
    )
  })
  act(() => {
    findLink('Chat').dispatchEvent(
      new MouseEvent('click', { bubbles: true, cancelable: true, metaKey: true, button: 0 }),
    )
  })
  expect(readAgentViewMode()).toBe('events')
  expect(reloadedSession.router.state.location.pathname).toBe(
    `/projects/${projectId}/agents/${childId}/events`,
  )

  // An unmodified primary click navigates to Chat and persists it as the default.
  act(() => {
    findLink('Chat').click()
  })
  await waitForUI(() => {
    expect(reloadedSession.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${childId}/chat`,
    )
  })
  expect(readAgentViewMode()).toBe('chat')
})

it('preserves the active URL tab across hierarchy links even when localStorage stores a different default', async () => {
  writeAgentViewMode('chat')

  const session = mountAgentView(
    `/projects/${projectId}/agents/${parentId}/traces?turn=trn_1&span=spn_1`,
  )
  await waitForUI(() => {
    expect(session.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${parentId}/traces`,
    )
    expect(dom.container.textContent).toContain('Worker')
  })

  // Navigating from parent to subagent preserves Traces and clears the parent's turn/span params.
  act(() => {
    findLink('Worker').click()
  })
  await waitForUI(() => {
    expect(session.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${childId}/traces`,
    )
    expect(dom.container.textContent).toContain('Coordinator')
  })
  expect(session.router.state.location.searchStr).toBe('')
  expect(readAgentViewMode()).toBe('chat')

  // Navigating back up to the parent preserves Traces too, without overwriting localStorage.
  act(() => {
    findLink('Coordinator').click()
  })
  await waitForUI(() => {
    expect(session.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${parentId}/traces`,
    )
  })
  expect(readAgentViewMode()).toBe('chat')

  // Opening a bare agent URL still resolves to the saved Chat preference.
  unmountView()
  const bareSession = mountAgentView(`/projects/${projectId}/agents/${childId}`)
  await waitForUI(() => {
    expect(bareSession.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${childId}/chat`,
    )
  })
  expect(readAgentViewMode()).toBe('chat')

  // Opening a bare ?config=true URL resolves to the saved Chat tab and opens configuration.
  unmountView()
  const configSession = mountAgentView(`/projects/${projectId}/agents/${parentId}?config=true`)
  await waitForUI(() => {
    expect(configSession.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${parentId}/chat`,
    )
    expect(dom.container.textContent).toContain('Agent configuration')
  })
  expect(configSession.router.state.location.search).toMatchObject({ config: true })
  expect(readAgentViewMode()).toBe('chat')
})

function subagentTreeLinks() {
  return [...dom.container.querySelectorAll('[aria-label="Subagent tree"] a')].map((link) =>
    link.textContent.trim(),
  )
}

it('reveals the opened agent in the subagent tree after browser Back, despite a collapse made elsewhere', async () => {
  const session = mountAgentView(`/projects/${projectId}/agents/${childId}/events`, [siblingAgent])
  await waitForUI(() => {
    expect(subagentTreeLinks()).toEqual(['Coordinator', 'Reviewer', 'Worker'])
    expect(dom.container.querySelector('[aria-current="page"]')?.textContent).toBe('Worker')
  })

  act(() => {
    findLink('Reviewer').click()
  })
  await waitForUI(() => {
    expect(session.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${siblingId}/events`,
    )
    expect(dom.container.querySelector('[aria-current="page"]')?.textContent).toBe('Reviewer')
  })

  const collapseRoot = dom.container.querySelector<HTMLButtonElement>(
    'button[aria-label="Collapse subagents of Coordinator"]',
  )
  act(() => {
    collapseRoot?.click()
  })
  expect(subagentTreeLinks()).toEqual(['Coordinator'])

  act(() => {
    session.router.history.back()
  })
  await waitForUI(() => {
    expect(session.router.state.location.pathname).toBe(
      `/projects/${projectId}/agents/${childId}/events`,
    )
    expect(subagentTreeLinks()).toEqual(['Coordinator', 'Reviewer', 'Worker'])
    expect(dom.container.querySelector('[aria-current="page"]')?.textContent).toBe('Worker')
  })
})

it('reuses the immediate ancestor for the Parent link without fetching the parent agent detail', async () => {
  const { api } = mountAgentView(`/projects/${projectId}/agents/${childId}/events`)
  await waitForUI(() => {
    expect(findLink('Coordinator').getAttribute('href')).toBe(
      `/projects/${projectId}/agents/${parentId}/events`,
    )
  })
  const parentDetailPath = `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${parentId}`
  expect(api.requests.filter((request) => request.url.pathname === parentDetailPath)).toHaveLength(
    0,
  )
})

it('revalidates a cached active agent when its parent list reports it archived after navigating back within staleTime', async () => {
  const { router, agents } = mountAgentView(
    `/projects/${projectId}/agents/${childId}/chat`,
    [siblingAgent],
    { staleTime: 30_000 },
  )
  await waitForUI(() => {
    expect(subagentTreeLinks()).toEqual(['Coordinator', 'Reviewer', 'Worker'])
    expect(dom.container.textContent).not.toContain('This agent is archived')
  })

  act(() => {
    findLink('Reviewer').click()
  })
  await waitForUI(() => {
    expect(router.state.location.pathname).toBe(`/projects/${projectId}/agents/${siblingId}/chat`)
  })

  agents.set(childId, {
    ...childAgent,
    state: 'archived',
    activity: { ...idleActivity, state: 'archived' },
  })

  act(() => {
    findLink('Worker').click()
  })
  await waitForUI(() => {
    expect(router.state.location.pathname).toBe(`/projects/${projectId}/agents/${childId}/chat`)
    expect(dom.container.textContent).toContain('This agent is archived')
  })
})

it('loads machine totals only when expanded if the agent has model calls', async () => {
  const path = `/projects/${projectId}/agents/${parentId}`
  let finish!: (response: Response) => void
  const pending = new Promise<Response>((resolve) => {
    finish = resolve
  })
  const { api } = mountAgentView(path, [], {
    machineUsage: () => pending,
    usage: { ...emptyUsage, totals: { ...emptyUsage.totals, model_calls: 1 } },
  })
  const machinesPath = `/api/v1/orgs/${orgId}${path}/machine-usage`
  const details = () =>
    dom.container.querySelector<HTMLButtonElement>('button[aria-label="Show usage details"]')
  await waitForUI(() => {
    expect(details()).toBeTruthy()
  })
  expect(api.requestsTo('GET', machinesPath)).toHaveLength(0)
  act(() => details()?.click())
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Loading machine time…')
  })
  act(() => {
    finish(jsonResponse({ totals: { awake_ms: 3600000, asleep_ms: 0 } }))
  })
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Machines awake')
  })
  expect(api.requestsTo('GET', machinesPath)[0]?.url.searchParams.get('include_subagents')).toBe(
    'true',
  )
})

it('shows machine time in the collapsed sidebar when there are no model calls', async () => {
  mountAgentView(`/projects/${projectId}/agents/${parentId}`)
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('1 hr awake')
  })
})

it('keeps agent usage visible during a subagent toggle and clears it on failure', async () => {
  let finish!: (response: Response) => void
  const next = new Promise<Response>((resolve) => {
    finish = resolve
  })
  mountAgentView(`/projects/${projectId}/agents/${parentId}`, [], {
    machineUsage: ({ url }) =>
      url.searchParams.get('include_subagents') === 'true'
        ? jsonResponse({ totals: { awake_ms: 3600000, asleep_ms: 0 } })
        : next,
  })
  const details = () => dom.container.querySelector('button[aria-label="Show usage details"]')
  await waitForUI(() => {
    expect(details()?.textContent).toContain('1 hr awake')
  })
  act(() => {
    dom.container
      .querySelector<HTMLButtonElement>('button[aria-label="Exclude subagents"]')
      ?.click()
  })
  await waitForUI(() => {
    expect(details()?.closest('[aria-busy="true"]')).toBeTruthy()
    expect(details()?.textContent).toContain('1 hr awake')
  })
  act(() => {
    finish(jsonResponse({ code: 'invalid_request', error: 'machine usage unavailable' }, 400))
  })
  await waitForUI(() => {
    expect(dom.container.querySelector('[role="alert"]')).toBeTruthy()
    expect(details()).toBeNull()
  })
})
