/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { type AgentPanel as Panel, createOmnaraClient, schemas } from '@omnara/sdk'
import {
  getAgentPanelQueryKey,
  getAgentQueryKey,
  getCurrentUserQueryKey,
} from '@omnara/sdk/tanstack'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from '@tanstack/react-router'
import { act, Suspense, useContext } from 'react'
import { expect, it, vi } from 'vitest'

import { ActiveOrgContext } from '@/lib/active-org-context'
import { fakeApi, jsonResponse, neverResponds } from '@/test/fake-api'
import { currentUser, currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

import { AgentPanel } from './AgentPanel'
import { AssistantContext } from './assistant-context'

const dom = setupTestRoot()

function Home() {
  const { setDock } = useContext(AssistantContext)
  return <section ref={setDock} aria-label="Home" />
}

async function mountPanel({
  actorsUnavailable = false,
  history,
}: {
  actorsUnavailable?: boolean
  history?: { inputKind: 'config_change' | 'control'; hasOlder: boolean }
} = {}) {
  const org = currentUserOrg()
  const projectID = fakeId('proj')
  const agentID = fakeId('agt')
  const projectPath = `/api/v1/orgs/${org.id}/projects/${projectID}`
  const agentPath = `${projectPath}/agents/${agentID}`
  const historyPath = `${agentPath}/events`
  const historyRequests: Request[] = []
  const inputRequests: Request[] = []
  const scope = {
    org_id: org.id,
    org_name: org.name,
    project_id: projectID,
    project_name: 'Default',
  }
  const connected: Panel = {
    state: 'ready',
    selection: {
      agent_id: agentID,
      name: 'Omnara assistant',
      can_operate: true,
      scope,
    },
  }
  let panel: Panel = connected
  let refreshStatus = 200
  let agentStatus = 200
  const panelPath = `/api/v1/orgs/${org.id}/me/agent-panel`
  const api = fakeApi([
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/agents`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: agentPath,
      respond: () =>
        agentStatus === 200
          ? jsonResponse({
              agent: {
                id: agentID,
                org_id: org.id,
                project_id: projectID,
                state: 'active',
                name: 'Omnara assistant',
                created_at: '2026-12-01T00:00:00Z',
                updated_at: '2026-12-01T00:00:00Z',
              },
              managed: true,
              machine_ids: [],
              mcp_connections: [],
            })
          : jsonResponse({ error: 'Refresh failed' }, agentStatus),
    },
    {
      method: 'POST',
      path: `${agentPath}/inputs`,
      respond: () =>
        jsonResponse(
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
        ),
    },
    {
      method: 'POST',
      path: `${agentPath}/cancel`,
      respond: () => jsonResponse({ event: null, runtime_cancel_requested: false, affected: true }),
    },
    ...[`${agentPath}/inputs`, `${agentPath}/interactions`].map((path) => ({
      method: 'GET',
      path,
      respond: neverResponds,
    })),
    {
      method: 'GET',
      path: historyPath,
      respond: () =>
        history == null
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
                  input_kind: history.inputKind,
                  content_blocks: [],
                  created_at: '2026-12-01T00:00:00Z',
                },
              ],
              next_after_sequence: 5,
              next_before_sequence: history.hasOlder ? 5 : null,
              has_more: history.hasOlder,
            }),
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
      path: `/api/v1/orgs/${org.id}/projects`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: panelPath,
      respond: () =>
        refreshStatus === 200
          ? jsonResponse(panel)
          : jsonResponse({ error: 'Refresh failed' }, refreshStatus),
    },
    {
      method: 'PATCH',
      path: panelPath,
      respond: ({ body }) => {
        schemas.zUpdateAgentPanelRequest.parse(body)
        panel = { state: 'empty' }
        return jsonResponse(panel)
      },
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', maxRetries: 0 })
  client.setConfig({
    fetch: (input, init) => {
      const request = new Request(input, init)
      if (new URL(request.url).pathname === historyPath) historyRequests.push(request)
      if (request.method === 'POST' && new URL(request.url).pathname === `${agentPath}/inputs`)
        inputRequests.push(request)
      return api.fetch(request)
    },
  })
  const cache = new QueryClient({
    defaultOptions: { queries: { staleTime: Infinity, retry: false } },
  })
  const panelKey = getAgentPanelQueryKey({ client, path: { orgID: org.id } })
  cache.setQueryData(panelKey, panel)
  cache.setQueryData(getCurrentUserQueryKey({ client }), currentUser([org]))
  cache.setQueryData(['web-config'], {})
  const rootRoute = createRootRoute({
    component: () => (
      <AgentPanel org={org}>
        <Outlet />
      </AgentPanel>
    ),
  })
  const page = createRoute({
    getParentRoute: () => rootRoute,
    path: '/',
    component: () => null,
  })
  const home = createRoute({ getParentRoute: () => rootRoute, path: '/home', component: Home })
  const router = createRouter({
    routeTree: rootRoute.addChildren([page, home]),
    history: createMemoryHistory(),
  })
  function button(label: string) {
    const match = [...dom.container.querySelectorAll('button')].find(
      (item) => item.textContent.trim() === label || item.getAttribute('aria-label') === label,
    )
    if (match == null) throw new Error(`Missing ${label}`)
    return match
  }
  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={cache}>
          <ActiveOrgContext value={{ activeOrg: org, orgs: [org], setActiveOrgId: vi.fn() }}>
            <Suspense fallback={null}>
              <RouterProvider router={router} />
            </Suspense>
          </ActiveOrgContext>
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await router.load()
  })
  const changeSlot = () => {
    act(() => {
      cache.setQueryData(panelKey, {
        ...connected,
        state: 'empty',
        selection: undefined,
      })
    })
  }
  const refreshPanel = async (status: number, resource: 'panel' | 'agent' = 'panel') => {
    if (resource === 'agent') agentStatus = status
    else refreshStatus = status
    const queryKey =
      resource === 'agent'
        ? getAgentQueryKey({ client, path: { orgID: org.id, projectID, agentID } })
        : panelKey
    await act(async () => {
      await cache.refetchQueries({ queryKey })
      await new Promise((resolve) => setTimeout(resolve, 0))
    })
  }
  const open = async () => {
    act(() => {
      button('Assistant').click()
    })
    await act(() => vi.dynamicImportSettled())
  }
  return {
    api,
    agentPath,
    inputRequests,
    historyRequests,
    button,
    router,
    changeSlot,
    refreshPanel,
    open,
  }
}

it.each([false, true])(
  'closes a local send after a detail refetch error (prior access denial: %s)',
  async (denied) => {
    const { api, agentPath, inputRequests, button, refreshPanel, open } = await mountPanel({
      history: { inputKind: 'config_change', hasOlder: false },
    })
    await open()
    await waitForUI(() => {
      expect(button('What is Omnara?').disabled).toBe(false)
    })
    act(() => {
      button('What is Omnara?').click()
    })
    await waitForUI(() => {
      expect(inputRequests).toHaveLength(1)
    })
    const key = inputRequests[0]?.headers.get('Idempotency-Key')
    expect(key).toBeTruthy()
    if (denied) await refreshPanel(403, 'agent')
    await refreshPanel(503, 'agent')
    await waitForUI(() => {
      expect(dom.container.querySelector('textarea')?.disabled).toBe(true)
    })
    act(() => {
      button('Close assistant').click()
    })
    await waitForUI(() => {
      expect(button('Assistant').getAttribute('aria-expanded')).toBe('false')
      const cancels = api.requestsTo('POST', `${agentPath}/cancel`)
      expect(cancels.map((request) => request.body)).toEqual(
        denied ? [] : [{ for_input_idempotency_key: key }],
      )
    })
  },
)

it.each([401, 403, 404])(
  'keeps chat mounted on a temporary refresh failure and drops it on a %i',
  async (denial) => {
    const { historyRequests, button, refreshPanel, open } = await mountPanel()
    await open()
    await waitForUI(() => {
      expect(historyRequests).toHaveLength(1)
    })
    const header = button('Assistant settings')
    await refreshPanel(503)
    expect(button('Assistant settings')).toBe(header)
    expect(historyRequests[0]?.signal.aborted).toBe(false)
    await refreshPanel(denial)
    await waitForUI(() => {
      expect(dom.container.querySelector('[aria-label="Assistant settings"]')).toBeNull()
      expect(historyRequests[0]?.signal.aborted).toBe(true)
    })
    await refreshPanel(503)
    expect(dom.container.querySelector('[aria-label="Assistant settings"]')).toBeNull()
    expect(historyRequests).toHaveLength(1)
    await refreshPanel(200)
    await waitForUI(() => {
      expect(button('Assistant settings')).toBeDefined()
    })
  },
)

it.each(['config_change', 'control'] as const)(
  'shows pagination without starter prompts for a partial %s history',
  async (inputKind) => {
    const { button, open } = await mountPanel({ history: { inputKind, hasOlder: true } })
    await open()
    await waitForUI(() => {
      expect(button('Load earlier messages')).toBeDefined()
    })
    expect(dom.container.textContent).not.toContain('How can I help?')
  },
)

it('offers starter prompts when setup is the entire history', async () => {
  const { open } = await mountPanel({ history: { inputKind: 'config_change', hasOlder: false } })
  await open()
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('How can I help?')
  })
})

it('loads chat only after opening and honors disconnect even when revalidation fails', async () => {
  const { api, historyRequests, button, refreshPanel, open } = await mountPanel()
  expect(api.requests).toHaveLength(0)
  await open()
  await waitForUI(() => {
    expect(historyRequests).toHaveLength(1)
  })
  expect(historyRequests[0]?.signal.aborted).toBe(false)
  act(() => {
    button('Assistant settings').click()
  })
  await act(() => vi.dynamicImportSettled())
  await waitForUI(() => {
    expect(button('Disconnect')).toBeDefined()
  })
  await refreshPanel(503)
  act(() => {
    button('Disconnect').click()
  })
  await waitForUI(() => {
    expect(historyRequests[0]?.signal.aborted).toBe(true)
  })
})

it('closes settings once the slot they were opened for has changed', async () => {
  const { button, changeSlot, open } = await mountPanel()
  await open()
  act(() => {
    button('Assistant settings').click()
  })
  expect(button('Assistant settings').getAttribute('aria-pressed')).toBe('true')
  changeSlot()
  await waitForUI(() => {
    expect(dom.container.querySelector('[aria-label="Assistant settings"]')).toBeNull()
  })
})

it('moves the conversation into a page that offers it a home and back to the corner without restarting it', async () => {
  const { historyRequests, button, router } = await mountPanel()
  await act(async () => {
    router.history.push('/home')
    await router.load()
  })
  await act(() => vi.dynamicImportSettled())
  const dock = dom.container.querySelector('section[aria-label="Home"]')
  await waitForUI(() => {
    expect(dock?.querySelector('[data-assistant-surface]')).not.toBeNull()
    expect(historyRequests).toHaveLength(1)
  })
  const conversation = dock?.querySelector('[data-assistant-surface]')
  expect(dom.container.querySelector('[data-floating-launcher]')).toBeNull()
  expect(dock?.querySelector('[aria-label="Close assistant"]')).toBeNull()

  await act(async () => {
    router.history.push('/')
    await router.load()
  })
  await waitForUI(() => {
    expect(button('Assistant').getAttribute('aria-expanded')).toBe('false')
  })
  expect(dom.container.querySelector('#agent-panel')?.firstElementChild).toBe(conversation)
  expect(historyRequests).toHaveLength(1)
})

it('keeps the agent picker accessible when the selected conversation fails to load', async () => {
  const { button, open } = await mountPanel({ actorsUnavailable: true })
  await open()
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Could not load your assistant.')
  })
  act(() => {
    button('Assistant settings').click()
  })
  await act(() => vi.dynamicImportSettled())
  await waitForUI(() => {
    expect(button('Connect existing').getAttribute('aria-pressed')).toBe('true')
    expect(dom.container.querySelector('[aria-label="Assistant history"]')).not.toBeNull()
  })
  expect(button('Disconnect')).toBeDefined()
})
