/** @vitest-environment happy-dom */

import { cursorPaginated, OmnaraClientProvider, useAgent } from '@omnara/react'
import { createOmnaraClient, type CurrentUserOrg, type ListProjectsResponse } from '@omnara/sdk'
import {
  getAgentOptions,
  getCurrentUserQueryKey,
  listVisibleProjectsInfiniteOptions,
  listVisibleProjectsInfiniteQueryKey,
} from '@omnara/sdk/tanstack'
import { focusManager, QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
  useParams,
} from '@tanstack/react-router'
import { act, Suspense } from 'react'
import { expect, it, vi } from 'vitest'

import { ActiveOrgProvider } from '@/components/active-org/ActiveOrgProvider'
import { ProjectPageFrame } from '@/components/projects/ProjectPageFrame'
import { useActiveOrg } from '@/lib/use-active-org'
import { CreateAgentPage } from '@/routes/CreateAgentPage'
import { RootError } from '@/routes/RootError'
import { jsonResponse } from '@/test/fake-api'
import { currentUser, currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { button, waitForUI } from '@/test/secret-editor'

import { ProjectSwitcher } from './ProjectSwitcher'

const org = currentUserOrg({ id: fakeId('org'), name: 'Acme' })
const other = currentUserOrg({ id: `org_${'b'.repeat(26)}`, name: 'Other' })
const timestamp = '2026-01-01T00:00:00Z'

function project(id: string, name: string) {
  return {
    id,
    org_id: org.id,
    name,
    access: { can_read: true, can_manage: true, can_manage_access: true, can_operate: true },
    created_at: timestamp,
    updated_at: timestamp,
  }
}

const alpha = project(`proj_${'a'.repeat(26)}`, 'Alpha')
const beta = project(`proj_${'b'.repeat(26)}`, 'Beta')

const remoteProject = { ...beta, org_id: other.id }
const otherList = `/api/v1/orgs/${other.id}/projects`
const agentID = fakeId('agt')

const dom = setupTestRoot()

it('finds the current project when three pages resolve immediately', async () => {
  await renderSwitcher({
    initialEntry: `/projects/${beta.id}/agents`,
    respond: (url) => {
      const cursor = url.searchParams.get('cursor')
      if (!cursor) return jsonResponse({ data: [alpha], next_cursor: 'page-2' })
      if (cursor === 'page-2') {
        const gamma = project(`proj_${'c'.repeat(26)}`, 'Gamma')
        return jsonResponse({ data: [gamma], next_cursor: 'page-3' })
      }
      return jsonResponse({ data: [beta], next_cursor: null })
    },
  })
  await waitForUI(() => {
    expect(dom.container.querySelector('button')?.textContent).toBe('Beta')
  })
})

it.each([null, 'old'])(
  'retries a failed refresh from page one when the cached cursor is %s',
  async (cursor) => {
    const cursors: (string | null)[] = []
    await renderSwitcher({
      cachedPage: { data: [alpha], next_cursor: cursor },
      respond: (url) => {
        cursors.push(url.searchParams.get('cursor'))
        return cursors.length === 1
          ? jsonResponse({ error: 'unavailable' }, 503)
          : jsonResponse({ data: [beta], next_cursor: null })
      },
    })
    await selectItem('Retry projects')
    await waitForUI(() => {
      expect(dom.container.querySelector('button')?.textContent).toBe('Beta')
    })
    expect(cursors).toEqual([null, null])
  },
)

it('rechecks the active organization before retrying a 401 on focus', async () => {
  const list = `/api/v1/orgs/${org.id}/projects`
  const paths: string[] = []
  await renderSwitcher({
    orgs: [org, other],
    respond: ({ pathname }) => {
      paths.push(pathname)
      return pathname === list
        ? jsonResponse({ data: paths.length === 1 ? [] : [beta], next_cursor: null })
        : jsonResponse({ error: 'Session expired' }, 401)
    },
  })
  await expectHeading('Could not load project')
  expect(paths).toHaveLength(2)
  await act(async () => {
    focusManager.onFocus()
    await vi.waitFor(() => {
      expect(paths).toEqual([list, `/api/v1/orgs/${other.id}/projects/${beta.id}`, list])
    })
  })
  await expectHeading('Beta')
})

function renderSharedProject(initialEntry: string, respond: (path: string) => Response) {
  return renderSwitcher({
    initialEntry,
    orgs: [org, other],
    respond: ({ pathname }) => {
      if (pathname === `/api/v1/orgs/${org.id}/projects`)
        return jsonResponse({ data: [], next_cursor: null })
      if (pathname === `${otherList}/${beta.id}`) return jsonResponse(remoteProject)
      return respond(pathname)
    },
  })
}

it.each(['', '/agents/new'])(
  'refreshes stale projects when the ID changes on /projects/$projectId%s',
  async (suffix) => {
    const { router, queryClient, client } = await renderSharedProject(
      `/projects/${alpha.id}${suffix}`,
      () => jsonResponse({ error: 'not found' }, 404),
    )
    await expectHeading('Project not found')
    await act(async () => {
      await queryClient.invalidateQueries({
        queryKey: listVisibleProjectsInfiniteQueryKey({ client, path: { orgID: org.id } }),
        refetchType: 'none',
      })
      router.history.push(`/projects/${beta.id}${suffix}`)
    })
    await expectHeading('This project is in the Other organization')
  },
)

it('refreshes a destination list whose previous refresh failed', async () => {
  const list = vi
    .fn<(pathname: string) => Response>()
    .mockReturnValueOnce(jsonResponse({ data: [], next_cursor: null }))
    .mockReturnValueOnce(jsonResponse({ error: 'unavailable' }, 503))
    .mockReturnValueOnce(jsonResponse({ data: [remoteProject], next_cursor: null }))
  const { queryClient, client } = await renderSharedProject(`/projects/${beta.id}`, list)
  const options = cursorPaginated(
    listVisibleProjectsInfiniteOptions({ client, path: { orgID: other.id } }),
  )
  await queryClient.infiniteQuery(options)
  await queryClient.refetchQueries({ queryKey: options.queryKey })
  expect(queryClient.getQueryState(options.queryKey)?.status).toBe('error')
  await switchToOther('Beta')
  expect(list.mock.calls).toEqual([[otherList], [otherList], [otherList]])
})

function AgentDetail() {
  const { activeOrg } = useActiveOrg()
  const { projectId, agentId } = useParams({ strict: false })
  const { data } = useAgent(activeOrg.id, projectId ?? '', agentId ?? '')
  return <h1>{data.agent.name}</h1>
}

it('retries a cached agent 404 at the same URL after switching organizations', async () => {
  const link = `/projects/${beta.id}/agents/${agentID}?from=share#here`
  const path = { orgID: other.id, projectID: beta.id, agentID }
  let granted = false
  const { router, queryClient, client } = await renderSharedProject(link, (pathname) => {
    if (pathname === otherList) return jsonResponse({ data: [remoteProject], next_cursor: null })
    if (!granted || pathname !== `${otherList}/${beta.id}/agents/${agentID}`)
      return jsonResponse({ error: 'not found' }, 404)
    const agent = {
      id: agentID,
      org_id: other.id,
      project_id: beta.id,
      name: 'Inbox',
      state: 'active',
      created_at: timestamp,
      updated_at: timestamp,
    }
    return jsonResponse({ agent, managed: false, machine_ids: [], mcp_connections: [] })
  })
  await expect(queryClient.query(getAgentOptions({ client, path }))).rejects.toMatchObject({
    status: 404,
  })
  granted = true
  await switchToOther('Inbox')
  expect(router.state.location.href).toBe(link)
})

async function switchToOther(title: string) {
  await expectHeading('This project is in the Other organization')
  await act(async () => {
    button('Switch to Other').click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  await expectHeading(title)
}

async function expectHeading(title: string) {
  await vi.waitFor(async () => {
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 0))
    })
    expect(dom.container.querySelector('h1')?.textContent).toBe(title)
  })
}

async function renderSwitcher({
  respond,
  cachedPage,
  orgs = [org],
  initialEntry = `/projects/${beta.id}`,
}: {
  respond: (url: URL) => Response
  cachedPage?: ListProjectsResponse
  orgs?: CurrentUserOrg[]
  initialEntry?: string
}) {
  window.localStorage.setItem('omnara-active-org', org.id)
  const client = createOmnaraClient({
    baseUrl: 'https://omnara.test/api/v1',
    maxRetries: 0,
    fetch: (input, init) => Promise.resolve(respond(new URL(new Request(input, init).url))),
  })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: 30_000 } },
  })
  if (cachedPage) {
    const path = { orgID: org.id }
    const key = listVisibleProjectsInfiniteQueryKey({ client, path })
    queryClient.setQueryData(key, { pages: [cachedPage], pageParams: [{ path }] }, { updatedAt: 1 })
  }
  queryClient.setQueryData(getCurrentUserQueryKey({ client }), currentUser(orgs))
  const rootRoute = createRootRoute({
    component: () => (
      <ActiveOrgProvider>
        <ProjectSwitcher />
        <Suspense fallback={null}>
          <Outlet />
        </Suspense>
      </ActiveOrgProvider>
    ),
  })
  const router = createRouter({
    routeTree: rootRoute.addChildren([
      ...[
        '/',
        '/integrations',
        '/projects/$projectId/agents',
        '/projects/$projectId/integrations',
        '/projects/$projectId/integrations/$integrationId',
        '/projects/$projectId/integrations/new',
        '/projects/$projectId/integrations/new/$integrationKind',
      ].map((path) => createRoute({ getParentRoute: () => rootRoute, path })),
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/projects/$projectId',
        component: () => (
          <ProjectPageFrame>{({ project }) => <h1>{project?.name}</h1>}</ProjectPageFrame>
        ),
      }),
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/projects/$projectId/agents/new',
        component: CreateAgentPage,
      }),
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/projects/$projectId/agents/$agentId',
        component: AgentDetail,
      }),
    ]),
    defaultErrorComponent: RootError,
    history: createMemoryHistory({ initialEntries: [initialEntry] }),
  })
  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <Suspense fallback={null}>
            <RouterProvider router={router} />
          </Suspense>
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  return { router, client, queryClient }
}

async function selectItem(name: string) {
  await act(async () => {
    dom.container
      .querySelector('button')
      ?.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  const item = () =>
    [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find(
      (candidate) => candidate.textContent === name,
    )
  await waitForUI(() => {
    expect(item()).toBeDefined()
  })
  await act(async () => {
    item()?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

it.each([
  { source: 'agents?tab=instances', destination: 'agents', search: { tab: 'instances' } },
  { source: 'integrations/itg_example', destination: 'integrations', search: {} },
])(
  'keeps the section when switching projects from $source',
  async ({ source, destination, search }) => {
    const { router } = await renderSwitcher({
      respond: () => jsonResponse({ data: [alpha, beta], next_cursor: null }),
      initialEntry: `/projects/${alpha.id}/${source}`,
    })
    await waitForUI(() => {
      expect(dom.container.querySelector('button')?.textContent).toBe('Alpha')
    })

    await selectItem('Beta')

    await waitForUI(() => {
      expect(router.state.location.pathname).toBe(`/projects/${beta.id}/${destination}`)
    })
    expect(router.state.location.search).toEqual(search)

    if (destination === 'integrations') {
      await selectItem('All projects')
      // All projects lands on the org-level picker that asks which project to open.
      await waitForUI(() => {
        expect(router.state.location.pathname).toBe('/integrations')
      })
    }
  },
)
