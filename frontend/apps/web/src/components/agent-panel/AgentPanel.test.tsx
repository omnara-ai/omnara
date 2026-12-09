/** @vitest-environment happy-dom */

// The chat import starts after the detail queries resolve, potentially after dynamicImportSettled.
import './AgentPanelChat'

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
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
} from '@tanstack/react-router'
import { act, Suspense } from 'react'
import { afterEach, expect, it, vi } from 'vitest'

import { AssistantSlot } from '@/components/overview/AssistantSlot'
import { ActiveOrgContext } from '@/lib/active-org-context'
import { fakeApi, jsonResponse, neverResponds } from '@/test/fake-api'
import { currentUser, currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

import { AgentPanel } from './AgentPanel'

const dom = setupTestRoot()
const nextUserID = `usr_${'b'.repeat(26)}`
interface PanelHistory {
  inputKind: 'config_change' | 'control'
  hasOlder: boolean
}

function overviewPrompt() {
  const field = dom.container.querySelector<HTMLInputElement>('input[placeholder="Ask Omnara…"]')
  if (!field?.form) throw new Error('Missing Overview assistant form')
  return { field, form: field.form }
}

function fill(field: HTMLInputElement | HTMLTextAreaElement, value: string) {
  const prototype =
    field instanceof HTMLInputElement ? HTMLInputElement.prototype : HTMLTextAreaElement.prototype
  act(() => {
    Object.getOwnPropertyDescriptor(prototype, 'value')?.set?.call(field, value)
    field.dispatchEvent(new Event('input', { bubbles: true }))
  })
}

afterEach(() => {
  sessionStorage.clear()
})

async function mountPanel({
  actorsUnavailable = false,
  archived = false,
  history,
  canOperate = true,
  savedWindow,
  overview = false,
}: {
  actorsUnavailable?: boolean
  archived?: boolean
  history?: PanelHistory | Promise<PanelHistory>
  canOperate?: boolean
  savedWindow?: string
  overview?: boolean
} = {}) {
  const org = currentUserOrg()
  const user = currentUser([org])
  const windowKey = `omnara:assistant-window:${user.user.id}:${org.id}`
  if (savedWindow != null) sessionStorage.setItem(windowKey, savedWindow)
  const projectID = fakeId('proj')
  const agentID = fakeId('agt')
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
      can_operate: canOperate,
    },
  }
  const connected: CurrentOrgMembership = {
    org_id: org.id,
    user_id: fakeId('usr'),
    role: org.role,
    created_at: '2026-12-01T00:00:00Z',
    assistant: { agent_id: agentID, project_id: projectID },
    assistant_setup_pending: false,
  }
  const disconnected = { ...connected, assistant: null }
  let membership = connected
  let signedIn = user
  const status = { me: 200, membership: 200, agent: 200, project: 200 }
  const membershipPath = `/api/v1/orgs/${org.id}/members/me`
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
        status.agent === 200
          ? jsonResponse({
              agent: {
                id: agentID,
                org_id: org.id,
                project_id: projectID,
                state: archived ? 'archived' : 'active',
                name: 'Omnara assistant',
                created_at: '2026-12-01T00:00:00Z',
                updated_at: '2026-12-01T00:00:00Z',
              },
              managed: true,
              machine_ids: [],
              mcp_connections: [],
            })
          : jsonResponse({ error: 'Refresh failed' }, status.agent),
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
      respond: async () => {
        const page = await history
        return page == null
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
                  input_kind: page.inputKind,
                  content_blocks: [],
                  created_at: '2026-12-01T00:00:00Z',
                },
              ],
              next_after_sequence: 5,
              next_before_sequence: page.hasOlder ? 5 : null,
              has_more: page.hasOlder,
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
      respond: () =>
        status.me === 200
          ? jsonResponse(signedIn)
          : jsonResponse({ error: 'Refresh failed' }, status.me),
    },
    {
      method: 'GET',
      path: membershipPath,
      respond: () =>
        status.membership === 200
          ? jsonResponse(membership)
          : jsonResponse({ error: 'Refresh failed' }, status.membership),
    },
    {
      method: 'PATCH',
      path: membershipPath,
      respond: ({ body }) => {
        schemas.zUpdateCurrentOrgMembershipRequest.parse(body)
        membership = disconnected
        return jsonResponse(membership)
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
  cache.setQueryData(keys.membership, connected)
  cache.setQueryData(keys.me, user)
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
    component: AssistantSlot,
  })
  const agents = createRoute({
    getParentRoute: () => rootRoute,
    path: '/agents',
    component: () => <h1>Agents</h1>,
  })
  const router = createRouter({
    routeTree: rootRoute.addChildren([page, agents]),
    history: createMemoryHistory({ initialEntries: [overview ? '/' : '/agents'] }),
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
  const signInElsewhere = () => {
    signedIn = { ...user, user: { ...user.user, id: nextUserID } }
    membership = { ...connected, user_id: nextUserID }
  }
  return {
    api,
    org,
    agentPath,
    projectPath,
    projectsPath,
    membershipPath,
    historyRequests: () => api.requestsTo('GET', historyPath),
    titles: () => [...dom.container.querySelectorAll('header p')].map((line) => line.textContent),
    button,
    router,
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

it.each([undefined, 'agent', 'project'] as const)(
  'closes a local send after a detail refetch error (prior access denial: %s)',
  async (denied) => {
    const { api, agentPath, button, refreshPanel, open } = await mountPanel({
      history: { inputKind: 'config_change', hasOlder: false },
    })
    await open()
    await waitForUI(() => {
      expect(button('What is Omnara?').disabled).toBe(false)
    })
    act(() => {
      button('What is Omnara?').click()
    })
    const inputs = () => api.requestsTo('POST', `${agentPath}/inputs`)
    await waitForUI(() => {
      expect(inputs()).toHaveLength(1)
    })
    const key = inputs()[0]?.headers.get('Idempotency-Key')
    expect(key).toBeTruthy()
    if (denied != null) await refreshPanel(403, denied)
    await refreshPanel(503, 'agent')
    await waitForUI(() => {
      if (denied != null) {
        expect(dom.container.querySelector('textarea')).toBeNull()
      } else {
        expect(dom.container.querySelector('textarea')?.disabled).toBe(true)
      }
    })
    act(() => {
      button('Close assistant').click()
    })
    await waitForUI(() => {
      expect(button('Assistant').getAttribute('aria-expanded')).toBe('false')
      const cancels = api.requestsTo('POST', `${agentPath}/cancel`)
      expect(cancels.map((request) => request.body)).toEqual(
        denied == null ? [{ for_input_idempotency_key: key }] : [],
      )
    })
  },
)

it('loads the selected assistant and its project directly', async () => {
  const { api, projectPath, projectsPath, titles, open } = await mountPanel()
  await open()
  await waitForUI(() => {
    expect(titles()).toEqual(['Omnara assistant'])
  })
  expect(api.requestsTo('GET', projectPath)).toHaveLength(1)
  expect(api.requestsTo('GET', projectsPath)).toHaveLength(0)
})

it('keeps the conversation read-only in a project the member cannot operate', async () => {
  const { titles, open } = await mountPanel({
    canOperate: false,
    history: { inputKind: 'config_change', hasOlder: false },
  })
  await open()
  await waitForUI(() => {
    expect(titles()).toEqual(['Omnara assistant'])
    expect(dom.container.textContent).toContain('How can I help?')
  })
  expect(dom.container.querySelector('textarea')?.disabled).toBe(true)
})

it.each(['project', 'agent'] as const)(
  'gates sending on the %s read and preserves the draft during a failed refresh',
  async (resource) => {
    const { status, button, refreshPanel, retry, open } = await mountPanel({
      history: { inputKind: 'config_change', hasOlder: false },
    })
    status[resource] = 503
    await open()
    await waitForUI(() => {
      expect(button('Try again')).toBeDefined()
      expect(dom.container.querySelector('textarea:enabled')).toBeNull()
    })
    status[resource] = 200
    retry()
    await waitForUI(() => {
      expect(dom.container.querySelector('textarea')?.disabled).toBe(false)
    })
    const composer = dom.container.querySelector('textarea')
    if (!composer) throw new Error('Missing composer')
    fill(composer, 'My draft')
    await refreshPanel(503, resource)
    await waitForUI(() => {
      expect(composer.isConnected).toBe(true)
      expect(composer.disabled).toBe(true)
      expect(composer.placeholder).toBe('Message the agent…')
      expect(button('Try again')).toBeDefined()
    })
    status[resource] = 200
    retry()
    await waitForUI(() => {
      expect(dom.container.querySelector('textarea')?.value).toBe('My draft')
      expect(composer.disabled).toBe(false)
    })
  },
)

it('keeps the history of an archived assistant available', async () => {
  const { historyRequests, open } = await mountPanel({ archived: true })
  await open()
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('This agent is archived.')
    expect(historyRequests()).toHaveLength(1)
  })
  expect(dom.container.querySelector('textarea')).toBeNull()
})

it.each([
  ['agent', 403],
  ['agent', 404],
  ['project', 403],
] as const)(
  'offers setup after one membership refresh when the selected %s answers %i',
  async (resource, denial) => {
    const { api, membershipPath, status, setConnected, open } = await mountPanel()
    setConnected(false)
    status[resource] = denial
    await open()
    await waitForUI(() => {
      expect(dom.container.querySelector('dialog h2')?.textContent).toBe('Set up your assistant')
    })
    expect(api.requestsTo('GET', membershipPath)).toHaveLength(1)
  },
)

it.each([
  { resource: 'agent', other: 'project', denial: 403 },
  { resource: 'project', other: 'agent', denial: 404 },
] as const)(
  'unmounts chat when $resource returns $denial until both reads succeed',
  async ({ resource, other, denial }) => {
    const { status, historyRequests, button, refreshPanel, retry, open } = await mountPanel()
    await open()
    await waitForUI(() => {
      expect(historyRequests()).toHaveLength(1)
    })
    await refreshPanel(denial, resource)
    await waitForUI(() => {
      expect(historyRequests()[0]?.signal.aborted).toBe(true)
    })
    await refreshPanel(503, resource)
    expect(historyRequests()).toHaveLength(1)
    await refreshPanel(403, other)
    await refreshPanel(200, resource)
    expect(historyRequests()).toHaveLength(1)
    expect(button('Try again')).toBeDefined()
    status[other] = 200
    retry()
    await waitForUI(() => {
      expect(historyRequests()).toHaveLength(2)
    })
  },
)

it('retries membership and returns to setup when the missing assistant was disconnected', async () => {
  const { status, historyRequests, button, refreshPanel, setConnected, retry, open } =
    await mountPanel()
  await open()
  await waitForUI(() => {
    expect(historyRequests()).toHaveLength(1)
  })
  await refreshPanel(503)
  await refreshPanel(404, 'agent')
  await waitForUI(() => {
    expect(historyRequests()[0]?.signal.aborted).toBe(true)
    expect(button('Try again')).toBeDefined()
  })
  setConnected(false)
  status.membership = 200
  retry()
  await waitForUI(() => {
    expect(dom.container.querySelector('dialog h2')?.textContent).toBe('Set up your assistant')
  })
  expect(historyRequests()).toHaveLength(1)
})

it.each([401, 403, 404])(
  'keeps chat mounted on a temporary refresh failure and drops it on a %i',
  async (denial) => {
    const { historyRequests, button, refreshPanel, open } = await mountPanel()
    await open()
    await waitForUI(() => {
      expect(historyRequests()).toHaveLength(1)
    })
    const header = button('Assistant settings')
    await refreshPanel(503)
    expect(button('Assistant settings')).toBe(header)
    expect(historyRequests()[0]?.signal.aborted).toBe(false)
    await refreshPanel(denial)
    await waitForUI(() => {
      expect(dom.container.querySelector('[aria-label="Assistant settings"]')).toBeNull()
      expect(historyRequests()[0]?.signal.aborted).toBe(true)
    })
    await refreshPanel(503)
    expect(dom.container.querySelector('[aria-label="Assistant settings"]')).toBeNull()
    expect(historyRequests()).toHaveLength(1)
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

it('opens the conversation from Overview and returns focus to its launcher', async () => {
  const { button, setConnected, refreshPanel } = await mountPanel({ overview: true })
  const launch = button('Open assistant')
  act(() => {
    launch.click()
  })
  const dialog = dom.container.querySelector('dialog')
  expect(dialog?.open).toBe(true)
  expect(overviewPrompt().form.closest('[inert]')).not.toBeNull()
  act(() => {
    button('Close assistant').click()
  })
  await waitForUI(() => {
    expect(dialog?.open).toBe(false)
  })
  expect(document.activeElement).toBe(launch)
  setConnected(false)
  await refreshPanel(200)
  await waitForUI(() => {
    expect(button('Set up assistant')).toBeDefined()
    expect(dom.container.querySelector('[placeholder="Ask Omnara…"]')).toBeNull()
  })
})

it('sends the Overview question once with the current page context', async () => {
  const { api, agentPath, router } = await mountPanel({
    overview: true,
    history: { inputKind: 'config_change', hasOlder: false },
  })
  const { field, form } = overviewPrompt()
  fill(field, '  ')
  act(() => {
    form.requestSubmit()
  })
  expect(dom.container.querySelector('dialog')?.open).toBe(false)

  fill(field, '  Show me  my usage.  ')
  act(() => {
    form.requestSubmit()
  })
  await act(() => vi.dynamicImportSettled())
  const inputs = () => api.requestsTo('POST', `${agentPath}/inputs`)
  await waitForUI(() => {
    expect(inputs()).toHaveLength(1)
    const { content_blocks: blocks } = schemas.zCreateAgentInputRequest.parse(inputs()[0]?.body)
    const [context, ...messages] = blocks
    expect(context).toMatchObject({ type: 'text', metadata: { omnara_hidden: 'true' } })
    expect(context?.type === 'text' && context.text).toContain('"pathname":"/"')
    expect(messages).toEqual([{ type: 'text', text: 'Show me  my usage.' }])
  })
  await act(() => router.navigate({ to: '/agents' }))
  expect(dom.container.querySelector('dialog')?.open).toBe(true)
  expect(dom.container.querySelector('[placeholder="Ask Omnara…"]')).toBeNull()
  expect(inputs()).toHaveLength(1)
})

it('keeps the Overview draft if the user closes chat before history loads', async () => {
  let loadHistory!: (page: PanelHistory) => void
  const history = new Promise<PanelHistory>((resolve) => {
    loadHistory = resolve
  })
  const { api, agentPath, button, historyRequests } = await mountPanel({ overview: true, history })
  const { field, form } = overviewPrompt()
  fill(field, 'Show me  my usage.')
  act(() => {
    form.requestSubmit()
  })
  await act(() => vi.dynamicImportSettled())
  await waitForUI(() => {
    expect(historyRequests()).toHaveLength(1)
  })
  act(() => {
    button('Close assistant').click()
  })
  await waitForUI(() => {
    expect(dom.container.querySelector('dialog')?.open).toBe(false)
  })
  expect(overviewPrompt().field.value).toBe('Show me  my usage.')
  loadHistory({ inputKind: 'config_change', hasOlder: false })
  act(() => {
    button('Open assistant').click()
  })
  await waitForUI(() => {
    expect(button('What is Omnara?').disabled).toBe(false)
  })
  expect(api.requestsTo('POST', `${agentPath}/inputs`)).toHaveLength(0)
})

it.each(['icon', 'header'])(
  'restores a resized window without taking focus, then resets it using the %s',
  async (source) => {
    const { button } = await mountPanel({
      savedWindow: JSON.stringify({
        open: true,
        position: null,
        size: { width: 360, height: 420 },
      }),
    })
    const dialog = dom.container.querySelector('dialog')
    expect(dialog?.open).toBe(true)
    expect(dialog?.style.height).toBe('420px')
    expect(document.activeElement).toBe(document.body)
    const reset = button('Reset size and position')
    expect(reset.textContent.trim()).toBe('')
    act(() => {
      if (source === 'icon') reset.click()
      else button('Move assistant').dispatchEvent(new MouseEvent('dblclick', { bubbles: true }))
    })
    expect(reset.isConnected).toBe(false)
    expect(document.activeElement).toBe(button('Move assistant'))
    expect(dialog?.style.cssText).toBe('')
  },
)

it.each([
  ['me', 'membership'],
  ['membership', 'me'],
] as const)(
  'gives the next user on this tab their own panel when the %s read shows the switch first',
  async (first, other) => {
    const { api, org, membershipPath, status, signInElsewhere, refreshPanel, retry } =
      await mountPanel({
        history: { inputKind: 'config_change', hasOlder: false },
        savedWindow: JSON.stringify({
          open: true,
          position: null,
          size: { width: 360, height: 420 },
        }),
      })
    sessionStorage.setItem(
      `omnara:assistant-window:${nextUserID}:${org.id}`,
      JSON.stringify({ open: true, position: null, size: null }),
    )
    const panel = () => dom.container.querySelector('dialog')
    const composer = () => dom.container.querySelector('textarea')
    await waitForUI(() => {
      expect(composer()?.disabled).toBe(false)
    })
    const field = composer()
    if (!field) throw new Error('Missing composer')
    fill(field, 'My draft')
    signInElsewhere()
    status[other] = 503
    await refreshPanel(200, first)
    await waitForUI(() => {
      expect(panel()?.textContent).toContain('Could not load your assistant.')
    })
    status[other] = 200
    retry()
    await waitForUI(() => {
      expect(composer()?.disabled).toBe(false)
    })
    expect(composer()?.value).toBe('')
    expect(panel()?.style.height).toBe('')
    const reads = { me: '/api/v1/me', membership: membershipPath }
    expect(api.requestsTo('GET', reads[first])).toHaveLength(3)
    expect(api.requestsTo('GET', reads[other])).toHaveLength(2)
  },
)

it('starts closed when the saved window is unreadable', async () => {
  const { button } = await mountPanel({ savedWindow: '{"open":true' })
  expect(button('Assistant').getAttribute('aria-expanded')).toBe('false')
})

it('loads chat only after opening and honors disconnect even when revalidation fails', async () => {
  const { api, historyRequests, button, refreshPanel, open } = await mountPanel()
  expect(api.requests).toHaveLength(0)
  await open()
  await waitForUI(() => {
    expect(historyRequests()).toHaveLength(1)
  })
  expect(historyRequests()[0]?.signal.aborted).toBe(false)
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
    expect(historyRequests()[0]?.signal.aborted).toBe(true)
  })
})

it('closes settings once the slot they were opened for has changed', async () => {
  const { button, setConnected, refreshPanel, open } = await mountPanel()
  await open()
  act(() => {
    button('Assistant settings').click()
  })
  expect(button('Assistant settings').getAttribute('aria-pressed')).toBe('true')
  setConnected(false)
  await refreshPanel(200)
  await waitForUI(() => {
    expect(dom.container.querySelector('[aria-label="Assistant settings"]')).toBeNull()
  })
  setConnected(true)
  await refreshPanel(200)
  await waitForUI(() => {
    expect(button('Assistant settings').getAttribute('aria-pressed')).toBe('false')
  })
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
