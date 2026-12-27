/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, type CurrentUserOrg, type VisibleProject } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act, Suspense } from 'react'
import { expect, it } from 'vitest'

import { SecretsSection } from '@/components/overview/SecretsSection'
import { ActiveOrgContext } from '@/lib/active-org-context'
import { SecretsPage } from '@/routes/SecretsPage'
import { fakeApi, jsonResponse } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { button, enter, field, waitForUI } from '@/test/secret-editor'

const orgId = fakeId('org')
const otherOrgId = `org_${'b'.repeat(26)}`
const timestamp = '2026-08-03T00:00:00Z'

function makeProject(
  id: string,
  name: string,
  access: Partial<VisibleProject['access']> = {},
): VisibleProject {
  return {
    id,
    org_id: orgId,
    name,
    access: {
      can_read: true,
      can_manage: true,
      can_manage_access: true,
      can_operate: true,
      ...access,
    },
    created_at: timestamp,
    updated_at: timestamp,
  }
}

const alpha = makeProject(`proj_${'a'.repeat(26)}`, 'Alpha')
const beta = makeProject(`proj_${'b'.repeat(26)}`, 'Beta')
const viewerOnly = makeProject(`proj_${'c'.repeat(26)}`, 'Viewer Project', {
  can_manage: false,
  can_manage_access: false,
})

const dom = setupTestRoot()

interface RenderOptions {
  role?: CurrentUserOrg['role']
  projects?: VisibleProject[]
  respondCreate?: () => Promise<Response>
  respondProjects?: (request: { url: URL }) => Response | Promise<Response>
}

async function renderSecretsPage(initialEntry: string, options: RenderOptions = {}) {
  const { role = 'owner', projects = [alpha, beta], respondProjects } = options
  const api = fakeApi([
    {
      method: 'GET',
      path: `/api/v1/orgs/${otherOrgId}/projects`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'POST',
      path: `/api/v1/orgs/${orgId}/secrets`,
      respond:
        options.respondCreate ??
        (() => {
          throw new Error('Unexpected create')
        }),
    },
    ...[orgId, otherOrgId].map((id) => ({
      method: 'GET',
      path: `/api/v1/orgs/${id}/secrets`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    })),
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects`,
      respond: respondProjects ?? (() => jsonResponse({ data: projects, next_cursor: null })),
    },
  ])
  const client = createOmnaraClient({
    baseUrl: 'https://omnara.test/api/v1',
    fetch: api.fetch,
    maxRetries: 0,
  })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const rootRoute = createRootRoute()
  const projectRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/projects/$projectId/secrets',
    component: function ProjectSecrets() {
      const { projectId } = projectRoute.useParams()
      return <SecretsSection owner={{ kind: 'project', project_id: projectId }} canManage />
    },
  })
  const router = createRouter({
    routeTree: rootRoute.addChildren([
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/secrets',
        component: SecretsPage,
      }),
      projectRoute,
    ]),
    history: createMemoryHistory({ initialEntries: [initialEntry] }),
  })

  async function renderOrg(id: string) {
    await act(async () => {
      dom.root.render(
        <OmnaraClientProvider client={client}>
          <QueryClientProvider client={queryClient}>
            <ActiveOrgContext
              value={{
                orgs: [],
                activeOrg: { id, name: 'Acme', role, created_at: timestamp },
                setActiveOrgId: () => undefined,
              }}
            >
              <Suspense fallback={null}>
                <RouterProvider router={router} />
              </Suspense>
            </ActiveOrgContext>
          </QueryClientProvider>
        </OmnaraClientProvider>,
      )
      await new Promise((resolve) => setTimeout(resolve, 0))
    })
  }
  await renderOrg(orgId)
  return { router, queryClient, renderOrg }
}

function findButton(label: string) {
  return [...dom.container.querySelectorAll<HTMLButtonElement>('button')].find(
    (btn) => btn.textContent.trim() === label,
  )
}

function findTab(label: string) {
  return [...dom.container.querySelectorAll<HTMLElement>('[role="tab"]')].find(
    (tab) => tab.textContent.trim() === label,
  )
}

function findMenuItem(label: string) {
  return [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find(
    (item) => item.textContent.trim() === label,
  )
}

it('shows a Project tab on the org view with a prompt to select a project', async () => {
  const { router, queryClient } = await renderSecretsPage('/secrets')

  await waitForUI(() => {
    const tabs = [...dom.container.querySelectorAll<HTMLElement>('[role="tab"]')].map((tab) =>
      tab.textContent.trim(),
    )
    expect(tabs).toEqual(['User', 'Organization', 'Project'])
    expect(dom.container.textContent).toContain('No secrets yet.')
  })

  const projectTab = findTab('Project')
  if (!projectTab) throw new Error('Missing Project tab')

  await act(async () => {
    projectTab.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.href).toBe('/secrets?owner=project')
    expect(dom.container.textContent).toContain('Select a project to see its secrets')
    expect(findButton('Select project')).toBeDefined()
  })

  const picker = findButton('Select project')
  if (!picker) throw new Error('Missing Select project button')

  await act(async () => {
    picker.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  await act(async () => {
    const betaOption = findMenuItem('Beta')
    if (!betaOption) throw new Error('Missing Beta project menu item')
    betaOption.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.pathname).toBe(`/projects/${beta.id}/secrets`)
  })
  queryClient.clear()
})

it('preserves keyboard focus when arrowing across User, Organization, and Project tabs', async () => {
  const { router, queryClient } = await renderSecretsPage('/secrets')

  await waitForUI(() => {
    expect(findTab('User')).toBeDefined()
  })

  const userTab = findTab('User')
  if (!userTab) throw new Error('Missing User tab')

  await act(async () => {
    userTab.focus()
    userTab.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.href).toBe('/secrets?owner=organization')
    expect(document.activeElement).toBe(findTab('Organization'))
  })

  await act(async () => {
    document.activeElement?.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }),
    )
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.href).toBe('/secrets?owner=project')
    expect(document.activeElement).toBe(findTab('Project'))
  })
  queryClient.clear()
})

it('names the only manageable project when linking directly to its secrets', async () => {
  const { router, queryClient } = await renderSecretsPage('/secrets?owner=project', {
    projects: [alpha],
  })

  await waitForUI(() => {
    const link = [...dom.container.querySelectorAll<HTMLAnchorElement>('a')].find(
      (anchor) => anchor.textContent.trim() === 'Open Alpha',
    )
    expect(link).toBeDefined()
    expect(findButton('Select project')).toBeUndefined()
  })

  const link = [...dom.container.querySelectorAll<HTMLAnchorElement>('a')].find(
    (anchor) => anchor.textContent.trim() === 'Open Alpha',
  )
  if (!link) throw new Error('Missing Open Alpha link')

  await act(async () => {
    link.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.pathname).toBe(`/projects/${alpha.id}/secrets`)
  })
  queryClient.clear()
})

it('opens directly on the Project tab with a create action for org owners when there are no projects', async () => {
  const { queryClient } = await renderSecretsPage('/secrets?owner=project', {
    role: 'owner',
    projects: [],
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain(
      'No projects yet. Create a project to manage project secrets.',
    )
    expect(findButton('Create a project')).toBeDefined()
    expect(findTab('Project')?.getAttribute('data-state')).toBe('active')
  })
  queryClient.clear()
})

it('explains missing permissions for an org member with only non-manageable projects', async () => {
  const { queryClient } = await renderSecretsPage('/secrets?owner=project', {
    role: 'member',
    projects: [viewerOnly],
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain(
      'You don’t have permission to view secrets in any projects.',
    )
    expect(dom.container.textContent).not.toContain('Select a project to see its secrets')
    expect(findButton('Select project')).toBeUndefined()
    expect(findButton('Create a project')).toBeUndefined()
  })
  queryClient.clear()
})

it('explains when an org member has no visible projects', async () => {
  const { queryClient } = await renderSecretsPage('/secrets?owner=project', {
    role: 'member',
    projects: [],
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('There are no projects whose secrets you can view.')
    expect(findButton('Select project')).toBeUndefined()
    expect(findButton('Create a project')).toBeUndefined()
  })
  queryClient.clear()
})

it('keeps page-1 projects usable when page 2 fails and loads page 2 on retry', async () => {
  let page2Attempts = 0
  const { router, queryClient } = await renderSecretsPage('/secrets?owner=project', {
    respondProjects: ({ url }) => {
      const cursor = url.searchParams.get('cursor')
      if (!cursor) {
        return jsonResponse({ data: [alpha], next_cursor: 'page-2' })
      }
      page2Attempts += 1
      if (page2Attempts === 1) {
        return jsonResponse({ code: 'unavailable', error: 'Try again' }, 503)
      }
      return jsonResponse({ data: [beta], next_cursor: null })
    },
  })

  await waitForUI(() => {
    expect(findButton('Select project')).toBeDefined()
  })

  const picker = findButton('Select project')
  if (!picker) throw new Error('Missing Select project button')

  await act(async () => {
    picker.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(findMenuItem('Alpha')).toBeDefined()
    expect(findMenuItem('Load more projects')).toBeDefined()
  })

  await act(async () => {
    findMenuItem('Load more projects')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(document.body.textContent).toContain('Couldn’t load more projects.')
    expect(findMenuItem('Alpha')).toBeDefined()
    expect(findMenuItem('Retry loading more')).toBeDefined()
  })

  await act(async () => {
    findMenuItem('Retry loading more')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(findMenuItem('Alpha')).toBeDefined()
    expect(findMenuItem('Beta')).toBeDefined()
    expect(findMenuItem('Retry loading more')).toBeUndefined()
  })

  await act(async () => {
    findMenuItem('Beta')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.pathname).toBe(`/projects/${beta.id}/secrets`)
  })
  queryClient.clear()
})

it('offers Load more and Retry when page 1 has only non-manageable projects', async () => {
  let page2Attempts = 0
  const { queryClient } = await renderSecretsPage('/secrets?owner=project', {
    role: 'member',
    respondProjects: ({ url }) => {
      const cursor = url.searchParams.get('cursor')
      if (!cursor) {
        return jsonResponse({ data: [viewerOnly], next_cursor: 'page-2' })
      }
      page2Attempts += 1
      if (page2Attempts === 1) {
        return jsonResponse({ code: 'unavailable', error: 'Try again' }, 503)
      }
      return jsonResponse({ data: [beta], next_cursor: null })
    },
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain(
      'No projects whose secrets you can view on the loaded pages yet.',
    )
    expect(findButton('Load more projects')).toBeDefined()
  })

  await act(async () => {
    findButton('Load more projects')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Couldn’t load more projects.')
    expect(findButton('Retry')).toBeDefined()
  })

  await act(async () => {
    findButton('Retry')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    const link = [...dom.container.querySelectorAll<HTMLAnchorElement>('a')].find(
      (anchor) => anchor.textContent.trim() === 'Open Beta',
    )
    expect(link).toBeDefined()
  })
  queryClient.clear()
})

it('shows an error and retries when the initial project fetch fails', async () => {
  let attempts = 0
  const { queryClient } = await renderSecretsPage('/secrets?owner=project', {
    respondProjects: () => {
      attempts += 1
      if (attempts === 1) {
        return jsonResponse({ code: 'unavailable', error: 'Try again' }, 503)
      }
      return jsonResponse({ data: [alpha, beta], next_cursor: null })
    },
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Couldn’t load projects.')
    expect(findButton('Retry')).toBeDefined()
  })

  await act(async () => {
    findButton('Retry')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Select a project to see its secrets')
    expect(findButton('Select project')).toBeDefined()
  })
  queryClient.clear()
})

it.each(['page-2', null])(
  'retries a failed refresh from page one with next cursor %s',
  async (cursor) => {
    const cursors: (string | null)[] = []
    let failRefresh!: (response: Response) => void
    const refresh = new Promise<Response>((resolve) => {
      failRefresh = resolve
    })
    const { queryClient } = await renderSecretsPage('/secrets?owner=project', {
      respondProjects: ({ url }) => {
        cursors.push(url.searchParams.get('cursor'))
        if (cursors.length === 1) return jsonResponse({ data: [viewerOnly], next_cursor: cursor })
        if (cursors.length === 2) return refresh
        return jsonResponse({
          data: [makeProject(viewerOnly.id, viewerOnly.name)],
          next_cursor: null,
        })
      },
    })
    await waitForUI(() => {
      expect(dom.container.textContent).toContain(cursor ? 'Load more projects' : 'permission')
    })
    act(() => {
      void queryClient.refetchQueries()
    })
    if (cursor)
      await waitForUI(() => {
        expect(button('Loading…').disabled).toBe(true)
      })
    failRefresh(jsonResponse({ code: 'unavailable', error: 'Try again' }, 503))
    await waitForUI(() => {
      expect(dom.container.textContent).toContain('Couldn’t load projects.')
    })
    act(() => {
      button('Retry').click()
    })
    await waitForUI(() => {
      expect(dom.container.textContent).toContain('Open Viewer Project')
    })
    expect(cursors).toEqual([null, null, null])
    queryClient.clear()
  },
)

async function openSecretDialog() {
  await waitForUI(() => {
    expect(findButton('New secret')).toBeDefined()
  })
  act(() => {
    button('New secret').click()
  })
  await waitForUI(() => {
    expect(document.querySelector('[role="dialog"]')).not.toBeNull()
  })
}

async function closeSecretDialog() {
  act(() => {
    button('Close').click()
  })
  await waitForUI(() => {
    expect(document.querySelector('[role="dialog"]')).toBeNull()
  })
}

it.each(['open', 'closed'])(
  'discards the %s draft when the active organization changes',
  async (state) => {
    const { queryClient, renderOrg } = await renderSecretsPage('/secrets?owner=organization')
    await openSecretDialog()
    await enter('Value', 'draft-value')
    if (state === 'closed') await closeSecretDialog()
    await renderOrg(otherOrgId)
    await waitForUI(() => {
      expect(document.querySelector('[role="dialog"]')).toBeNull()
    })
    await openSecretDialog()
    expect(field('Value').value).toBe('')
    await closeSecretDialog()
    queryClient.clear()
  },
)

it('discards the project draft when switching projects within the same org', async () => {
  const { router, queryClient } = await renderSecretsPage(`/projects/${alpha.id}/secrets`)
  await openSecretDialog()
  await enter('Value', 'draft-value')
  await act(async () => {
    await router.navigate({ href: `/projects/${beta.id}/secrets` })
  })
  await waitForUI(() => {
    expect(document.querySelector('[role="dialog"]')).toBeNull()
  })
  await openSecretDialog()
  expect(field('Value').value).toBe('')
  await closeSecretDialog()
  queryClient.clear()
})

it('keeps the new dialog open when a submission from another tab finishes', async () => {
  let finishCreate!: (response: Response) => void
  const pending = new Promise<Response>((resolve) => {
    finishCreate = resolve
  })
  const { router, queryClient } = await renderSecretsPage('/secrets?owner=organization', {
    respondCreate: () => pending,
  })
  await openSecretDialog()
  await enter('Name', 'token')
  await enter('Value', 'draft-value')
  act(() => {
    button('Create secret').click()
  })
  await waitForUI(() => {
    expect(queryClient.isMutating()).toBe(1)
  })
  await act(async () => {
    await router.navigate({ href: '/secrets' })
  })
  await openSecretDialog()
  await enter('Name', 'personal')
  finishCreate(
    jsonResponse({
      id: fakeId('sec'),
      org_id: orgId,
      name: 'token',
      management_kind: 'tenant',
      owner: { kind: 'org' },
      kind: 'generic',
      metadata: {},
      payload_keys: ['value'],
      current_version_number: 1,
      created_at: timestamp,
      updated_at: timestamp,
    }),
  )
  await waitForUI(() => {
    expect(queryClient.getMutationCache().getAll()[0]?.state.status).toBe('success')
  })
  expect(field('Name').value).toBe('personal')
  await closeSecretDialog()
  queryClient.clear()
})

it('does not reopen the organization dialog after Back and Forward', async () => {
  const { router, queryClient } = await renderSecretsPage('/secrets')
  await act(async () => {
    await router.navigate({ href: '/secrets?owner=organization' })
  })
  await openSecretDialog()
  act(() => {
    router.history.back()
  })
  await waitForUI(() => {
    expect(findTab('User')?.getAttribute('data-state')).toBe('active')
    expect(document.querySelector('[role="dialog"]')).toBeNull()
  })
  act(() => {
    router.history.forward()
  })
  await waitForUI(() => {
    expect(findTab('Organization')?.getAttribute('data-state')).toBe('active')
    expect(document.querySelector('[role="dialog"]')).toBeNull()
  })
  queryClient.clear()
})

it('shows New secret only for manageable owner tabs and opens the create dialog', async () => {
  const { queryClient } = await renderSecretsPage('/secrets', { role: 'member' })
  await openSecretDialog()
  await closeSecretDialog()

  const orgTab = findTab('Organization')
  if (!orgTab) throw new Error('Missing Organization tab')

  await act(async () => {
    orgTab.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('You don’t have permission to view secrets here.')
    expect(findButton('New secret')).toBeUndefined()
  })

  const projectTab = findTab('Project')
  if (!projectTab) throw new Error('Missing Project tab')

  await act(async () => {
    projectTab.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(findButton('New secret')).toBeUndefined()
    expect(findButton('Select project')).toBeDefined()
  })
  queryClient.clear()
})
