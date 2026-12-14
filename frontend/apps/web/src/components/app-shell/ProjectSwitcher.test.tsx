/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, type ListProjectsResponse, type OmnaraClient } from '@omnara/sdk'
import { getCurrentUserQueryKey, listVisibleProjectsInfiniteQueryKey } from '@omnara/sdk/tanstack'
import { focusManager, QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act, Suspense } from 'react'
import { expect, it, vi } from 'vitest'

import { ActiveOrgProvider } from '@/components/active-org/ActiveOrgProvider'
import { ProjectPageFrame } from '@/components/projects/ProjectPageFrame'
import { jsonResponse } from '@/test/fake-api'
import { currentUser, currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

import { ProjectSwitcher } from './ProjectSwitcher'

const org = currentUserOrg({ id: fakeId('org'), name: 'Acme' })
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

const dom = setupTestRoot()

it('names the current project even when it is not on the first page', async () => {
  const client = createOmnaraClient({
    baseUrl: 'https://omnara.test/api/v1',
    fetch: (input, init) => {
      const url = new URL(new Request(input, init).url)
      return Promise.resolve(
        url.searchParams.get('cursor') === 'page-2'
          ? jsonResponse({ data: [beta], next_cursor: null })
          : jsonResponse({ data: [alpha], next_cursor: 'page-2' }),
      )
    },
  })
  await renderSwitcher(client)
  await waitForUI(() => {
    expect(dom.container.querySelector('button')?.textContent).toBe('Beta')
  })
})

it('retries a failed refresh without following the cached cursor', async () => {
  const cursors: (string | null)[] = []
  const client = createOmnaraClient({
    baseUrl: 'https://omnara.test/api/v1',
    maxRetries: 0,
    fetch: (input, init) => {
      cursors.push(new URL(new Request(input, init).url).searchParams.get('cursor'))
      return Promise.resolve(
        cursors.length === 1
          ? jsonResponse({ error: 'unavailable' }, 503)
          : jsonResponse({ data: [beta], next_cursor: null }),
      )
    },
  })
  await renderSwitcher(client, { data: [alpha], next_cursor: 'old' })
  await selectItem('Retry projects')
  await waitForUI(() => {
    expect(dom.container.querySelector('button')?.textContent).toBe('Beta')
  })
  expect(cursors).toEqual([null, null])
})

it('rechecks the active organization before retrying a 401 on focus', async () => {
  const other = currentUserOrg({ id: `org_${'b'.repeat(26)}`, name: 'Other' })
  const list = `/api/v1/orgs/${org.id}/projects`
  const paths: string[] = []
  const client = createOmnaraClient({
    baseUrl: 'https://omnara.test/api/v1',
    fetch: (input, init) => {
      const { pathname } = new URL(new Request(input, init).url)
      paths.push(pathname)
      return Promise.resolve(
        pathname === list
          ? jsonResponse({ data: paths.length === 1 ? [] : [beta], next_cursor: null })
          : jsonResponse({ error: 'Session expired' }, 401),
      )
    },
  })
  await renderSwitcher(client, undefined, [org, other])
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  expect(dom.container.textContent).toContain('Could not load project')
  expect(paths).toHaveLength(2)
  await act(async () => {
    focusManager.onFocus()
    await vi.waitFor(() => {
      expect(paths).toEqual([list, `/api/v1/orgs/${other.id}/projects/${beta.id}`, list])
    })
  })
  expect(dom.container.querySelector('h1')?.textContent).toBe('Beta')
})

async function renderSwitcher(
  client: OmnaraClient,
  cachedPage?: ListProjectsResponse,
  orgs = [org],
) {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: 30_000 } },
  })
  if (cachedPage) {
    const path = { orgID: org.id }
    const key = listVisibleProjectsInfiniteQueryKey({ client, path })
    queryClient.setQueryData(key, { pages: [cachedPage], pageParams: [{ path }] }, { updatedAt: 1 })
  }
  queryClient.setQueryData(getCurrentUserQueryKey({ client }), currentUser(orgs))
  const rootRoute = createRootRoute()
  const shell = () => (
    <ActiveOrgProvider>
      <ProjectSwitcher />
      <ProjectPageFrame>{({ project }) => <h1>{project?.name}</h1>}</ProjectPageFrame>
    </ActiveOrgProvider>
  )
  const router = createRouter({
    routeTree: rootRoute.addChildren([
      createRoute({ getParentRoute: () => rootRoute, path: '/', component: shell }),
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/projects/$projectId',
        component: shell,
      }),
    ]),
    history: createMemoryHistory({ initialEntries: [`/projects/${beta.id}`] }),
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
    const client = createOmnaraClient({
      baseUrl: 'https://omnara.test/api/v1',
      fetch: () => Promise.resolve(jsonResponse({ data: [alpha, beta], next_cursor: null })),
    })
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    queryClient.setQueryData(getCurrentUserQueryKey({ client }), currentUser([org]))
    const rootRoute = createRootRoute()
    const shell = () => (
      <ActiveOrgProvider>
        <ProjectSwitcher />
      </ActiveOrgProvider>
    )
    const router = createRouter({
      routeTree: rootRoute.addChildren(
        [
          '/',
          '/integrations',
          '/projects/$projectId/agents',
          '/projects/$projectId/integrations',
          '/projects/$projectId/integrations/$integrationId',
          '/projects/$projectId/integrations/new',
          '/projects/$projectId/integrations/new/$integrationKind',
        ].map((path) => createRoute({ getParentRoute: () => rootRoute, path, component: shell })),
      ),
      history: createMemoryHistory({
        initialEntries: [`/projects/${alpha.id}/${source}`],
      }),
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
