import { OmnaraClientProvider } from '@omnara/react'
import {
  createOmnaraClient,
  type CurrentOrgMembership,
  schemas,
  type VisibleProject,
} from '@omnara/sdk'
import {
  getAgentQueryKey,
  getCurrentOrgMembershipQueryKey,
  getCurrentUserQueryKey,
  getProjectQueryKey,
} from '@omnara/sdk/tanstack'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createControlledPromise,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from '@tanstack/react-router'
import { act, Suspense } from 'react'
import { afterEach, expect, vi } from 'vitest'

import { AssistantSlot } from '@/components/overview/AssistantSlot'
import { ActiveOrgContext } from '@/lib/active-org-context'
import { useActiveOrg } from '@/lib/use-active-org'
import { Overview } from '@/routes/Overview'
import { fakeApi, jsonResponse, neverResponds } from '@/test/fake-api'
import {
  agentConfigModel,
  currentUser,
  currentUserOrg,
  fakeId,
  projectModelGrant,
} from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

import { AgentPanel } from './AgentPanel'
import { AssistantPromptBar } from './AssistantPromptBar'

export const dom = setupTestRoot()
export const nextUserID = `usr_${'b'.repeat(26)}`

afterEach(() => {
  sessionStorage.clear()
})

export async function mountPanel({
  actorsUnavailable = false,
  archived = false,
  history = 'pending',
  savedWindow,
  overview = false,
  welcome = false,
}: {
  actorsUnavailable?: boolean
  archived?: boolean
  history?: 'pending' | 'initial' | 'partial'
  savedWindow?: string
  overview?: boolean
  welcome?: boolean | 'setup'
} = {}) {
  const org = currentUserOrg()
  const otherOrg = currentUserOrg({ id: `org_${'b'.repeat(26)}`, name: 'Org 2' })
  const user = currentUser([org, otherOrg])
  const windowKey = `omnara:assistant-window:${user.user.id}:${org.id}`
  if (savedWindow != null) sessionStorage.setItem(windowKey, savedWindow)
  const projectID = fakeId('proj')
  const agentID = fakeId('agt')
  const agent = {
    id: agentID,
    current_config_id: fakeId('acfg'),
    name: 'Omnara assistant',
    org_id: org.id,
    project_id: projectID,
    state: archived ? 'archived' : 'active',
    created_at: '2026-12-01T00:00:00Z',
    updated_at: '2026-12-01T00:00:00Z',
  }
  const otherAgent = { ...agent, id: `agt_${'b'.repeat(26)}`, name: 'Another assistant' }
  const projectsPath = `/api/v1/orgs/${org.id}/projects`
  const projectPath = `${projectsPath}/${projectID}`
  const agentPath = `${projectPath}/agents/${agentID}`
  const historyPath = `${agentPath}/events`
  const project: VisibleProject = {
    id: projectID,
    org_id: org.id,
    name: 'Default',
    created_at: '2026-12-01T00:00:00Z',
    updated_at: '2026-12-01T00:00:00Z',
    access: {
      can_read: true,
      can_manage: true,
      can_manage_access: true,
      can_operate: true,
    },
  }
  const connected: CurrentOrgMembership = {
    org_id: org.id,
    user_id: fakeId('usr'),
    role: org.role,
    created_at: '2026-12-01T00:00:00Z',
    assistant: { agent_id: agentID, project_id: projectID },
    assistant_setup_pending: false,
    welcome_pending: Boolean(welcome),
  }
  const disconnected = { ...connected, assistant: null }
  let membership = welcome === 'setup' ? disconnected : connected
  let signedIn = user
  const delay = {
    me: Promise.resolve(),
    membership: Promise.resolve(),
    patch: Promise.resolve(),
    input: Promise.resolve(),
  }
  const status = {
    me: 200,
    membership: 200,
    dismiss: 200,
    agent: 200,
    project: 200,
    history: 200,
    input: 201,
  }
  const membershipPath = `/api/v1/orgs/${org.id}/members/me`
  const api = fakeApi([
    {
      method: 'GET',
      path: `${projectPath}/agent-configs/${agent.current_config_id}`,
      respond: () =>
        jsonResponse({
          id: agent.current_config_id,
          org_id: org.id,
          project_id: projectID,
          created_at: agent.created_at,
          effective_definition_hash: 'hash',
          model: agentConfigModel(),
          compiled_definition: {
            instruction: 'Help',
            model: { configured_model_id: fakeId('mdl') },
          },
        }),
    },
    {
      method: 'GET',
      path: `${projectPath}/model-grants`,
      respond: () => jsonResponse({ data: [projectModelGrant()], next_cursor: null }),
    },
    {
      method: 'POST',
      path: `/api/v1/orgs/${org.id}/assistant-agents`,
      respond: () => {
        membership = connected
        return jsonResponse({ agent_id: agentID })
      },
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/agents`,
      respond: () => jsonResponse({ data: [otherAgent], next_cursor: null }),
    },
    {
      method: 'GET',
      path: agentPath,
      respond: () =>
        status.agent === 200
          ? jsonResponse({
              agent,
              managed: true,
              machine_ids: [],
              mcp_connections: [],
            })
          : jsonResponse({ error: 'Refresh failed' }, status.agent),
    },
    {
      method: 'POST',
      path: `${agentPath}/inputs`,
      respond: async () => {
        await delay.input
        if (status.input === 503) return jsonResponse({ error: 'Response lost' }, 503)
        if (status.input === 409)
          return jsonResponse({ code: 'agent_backlog_full', error: 'Backlog full' }, 409)
        return jsonResponse(
          {
            agent_input: {
              id: fakeId('ain'),
              agent_id: agentID,
              state: 'received',
              input_kind: 'content',
              delivery_mode: 'queued',
              queued_at: '2026-12-01T00:00:00Z',
            },
          },
          201,
        )
      },
    },
    {
      method: 'POST',
      path: `${agentPath}/cancel`,
      respond: () => jsonResponse({ event: null, runtime_cancel_requested: false, affected: true }),
    },
    ...[`${agentPath}/inputs/backlog`, `${agentPath}/interactions`, `${historyPath}/stream`].map(
      (path) => ({
        method: 'GET',
        path,
        respond: neverResponds,
      }),
    ),
    {
      method: 'GET',
      path: historyPath,
      respond: () => {
        if (status.history !== 200) return jsonResponse({ error: 'Refresh failed' }, status.history)
        return history === 'pending'
          ? neverResponds()
          : jsonResponse({
              data: [
                {
                  id: fakeId('evt'),
                  org_id: org.id,
                  project_id: projectID,
                  agent_id: agentID,
                  agent_profile_id: null,
                  parent_agent_id: null,
                  root_agent_id: agentID,
                  turn_id: fakeId('trn'),
                  turn_sequence: 1,
                  is_opening_event: true,
                  sequence: 5,
                  event_kind: 'agent_input',
                  agent_input_id: fakeId('ain'),
                  input_kind: 'config_change',
                  content_blocks: [],
                  created_at: '2026-12-01T00:00:00Z',
                },
              ],
              next_after_sequence: 5,
              next_before_sequence: history === 'partial' ? 5 : null,
              has_more: history === 'partial',
            })
      },
    },
    {
      method: 'GET',
      path: `${projectPath}/actors`,
      respond: () =>
        actorsUnavailable
          ? jsonResponse({ code: 'forbidden', message: 'Project access lost' }, 403)
          : jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: projectPath,
      respond: () =>
        status.project === 200
          ? jsonResponse(project)
          : jsonResponse({ error: 'Refresh failed' }, status.project),
    },
    {
      method: 'GET',
      path: projectsPath,
      respond: () => jsonResponse({ data: [project], next_cursor: null }),
    },
    {
      method: 'GET',
      path: '/api/v1/me',
      respond: async () => {
        await delay.me
        return status.me === 200
          ? jsonResponse(signedIn)
          : jsonResponse({ error: 'Refresh failed' }, status.me)
      },
    },
    {
      method: 'GET',
      path: membershipPath,
      respond: async () => {
        await delay.membership
        return status.membership === 200
          ? jsonResponse(membership)
          : jsonResponse({ error: 'Refresh failed' }, status.membership)
      },
    },
    {
      method: 'PATCH',
      path: membershipPath,
      respond: async ({ body }) => {
        const update = schemas.zUpdateCurrentOrgMembershipRequest.parse(body)
        if (update.welcome_pending === false && status.dismiss !== 200)
          return jsonResponse({ error: 'Could not save' }, status.dismiss)
        if (update.welcome_pending === false) membership = { ...membership, welcome_pending: false }
        if (update.assistant_agent_id !== undefined)
          membership = {
            ...membership,
            assistant:
              update.assistant_agent_id == null
                ? null
                : { project_id: projectID, agent_id: update.assistant_agent_id },
          }
        const response = jsonResponse(membership)
        await delay.patch
        return response
      },
    },
  ])
  const client = createOmnaraClient({
    baseUrl: 'https://omnara.test/api/v1',
    maxRetries: 0,
    fetch: api.fetch,
  })
  const cache = new QueryClient({
    defaultOptions: { queries: { staleTime: Infinity, retry: false } },
  })
  const keys = {
    me: getCurrentUserQueryKey({ client }),
    membership: getCurrentOrgMembershipQueryKey({ client, path: { orgID: org.id } }),
    agent: getAgentQueryKey({ client, path: { orgID: org.id, projectID, agentID } }),
    project: getProjectQueryKey({ client, path: { orgID: org.id, projectID } }),
  }
  cache.setQueryData(keys.membership, membership)
  cache.setQueryData(keys.me, user)
  cache.setQueryData(['web-config'], {})
  const rootRoute = createRootRoute({
    component: function PanelRoute() {
      const { activeOrg } = useActiveOrg()
      return (
        <AgentPanel key={activeOrg.id} org={activeOrg}>
          <Outlet />
          <AssistantPromptBar />
        </AgentPanel>
      )
    },
  })
  const page = createRoute({
    getParentRoute: () => rootRoute,
    path: '/',
    component: welcome ? Overview : AssistantSlot,
  })
  const agents = createRoute({
    getParentRoute: () => rootRoute,
    path: '/agents',
    component: () => <h1>Agents</h1>,
  })
  const projectOverview = createRoute({
    getParentRoute: () => rootRoute,
    path: '/projects/$projectId',
    component: () => <h1>Project</h1>,
  })
  const router = createRouter({
    routeTree: rootRoute.addChildren([page, agents, projectOverview]),
    history: createMemoryHistory({ initialEntries: [overview ? '/' : '/agents'] }),
  })
  function button(label: string) {
    const match = [...dom.container.querySelectorAll('button')].find(
      (item) => item.textContent.trim() === label || item.getAttribute('aria-label') === label,
    )
    if (match == null) throw new Error(`Missing ${label}`)
    return match
  }
  function render(activeOrg: typeof org) {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={cache}>
          <ActiveOrgContext value={{ activeOrg, orgs: user.orgs, setActiveOrgId: vi.fn() }}>
            <Suspense fallback={null}>
              <RouterProvider router={router} />
            </Suspense>
          </ActiveOrgContext>
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
  }
  await act(async () => {
    render(org)
    await router.load()
  })
  const setConnected = (selected: boolean) => {
    membership = selected ? connected : disconnected
  }
  const refreshPanel = async (code: number, resource: keyof typeof keys = 'membership') => {
    status[resource] = code
    await act(async () => {
      await cache.refetchQueries({ queryKey: keys[resource] })
      await new Promise((resolve) => setTimeout(resolve, 0))
    })
  }
  const open = async () => {
    act(() => {
      button('Assistant').click()
    })
    await act(() => vi.dynamicImportSettled())
  }
  async function holdMembershipUpdate(
    action = () => {
      button('Skip to dashboard').click()
    },
  ) {
    const writes = () => api.requestsTo('PATCH', membershipPath)
    const previousWrites = writes().length
    const ack = createControlledPromise<undefined>()
    delay.patch = ack
    act(action)
    await waitForUI(() => {
      expect(writes()).toHaveLength(previousWrites + 1)
    })
    return async () => {
      const reads = () =>
        api.requestsTo('GET', membershipPath).length + api.requestsTo('GET', '/api/v1/me').length
      const previous = reads()
      const confirmation = createControlledPromise<undefined>()
      delay.membership = confirmation
      ack.resolve(undefined)
      await waitForUI(() => {
        expect(reads()).toBeGreaterThan(previous)
      })
      await act(() => new Promise<void>((resolve) => setTimeout(resolve, 0)))
      return () => {
        confirmation.resolve(undefined)
      }
    }
  }

  const signInElsewhere = () => {
    signedIn = { ...user, user: { ...user.user, id: nextUserID } }
    membership = { ...connected, user_id: nextUserID }
  }
  return {
    api,
    delay,
    switchOrg: () => {
      cache.setQueryData(
        getCurrentOrgMembershipQueryKey({ client, path: { orgID: otherOrg.id } }),
        { ...connected, org_id: otherOrg.id },
      )
      act(() => {
        render(otherOrg)
      })
    },
    expireProject: () =>
      act(() => cache.invalidateQueries({ queryKey: keys.project, refetchType: 'none' })),
    resetMembership: () => act(() => cache.resetQueries({ queryKey: keys.membership })),
    org,
    project,
    agentPath,
    projectPath,
    projectsPath,
    membershipPath,
    otherAgent,
    historyRequests: () => api.requestsTo('GET', historyPath),
    button,
    router,
    holdMembershipUpdate,
    setConnected,
    signInElsewhere,
    status,
    refreshPanel,
    retry: () => {
      act(() => {
        button('Try again').click()
      })
    },
    open,
  }
}
