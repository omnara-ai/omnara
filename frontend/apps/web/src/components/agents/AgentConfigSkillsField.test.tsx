/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, type Skill } from '@omnara/sdk'
import { listProjectAvailableSkillsInfiniteQueryKey } from '@omnara/sdk/tanstack'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act, useState } from 'react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { AgentConfigSkillsField } from '@/components/agents/AgentConfigSkillsField'
import { ActiveOrgContext } from '@/lib/active-org-context'
import { fakeApi, jsonResponse } from '@/test/fake-api'
import { currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'

const orgId = fakeId('org')
const projectId = fakeId('proj')
const activeOrg = currentUserOrg({ id: orgId })

function skill(name: string, id: string, owner: Skill['owner']): Skill {
  return {
    id,
    org_id: orgId,
    owner,
    name,
    revision_id: fakeId('skr'),
    revision: 1,
    description: `Does ${name} things.`,
    created_at: '2026-09-28T00:00:00Z',
    updated_at: '2026-09-28T00:00:00Z',
  }
}

const projectPdf = skill('pdf', `skl_${'b'.repeat(26)}`, { kind: 'project', project_id: projectId })
const orgPdf = skill('pdf', `skl_${'c'.repeat(26)}`, { kind: 'org' })
const slides = skill('slides', `skl_${'d'.repeat(26)}`, { kind: 'project', project_id: projectId })

const dom = setupTestRoot()

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] })
})

afterEach(() => {
  vi.useRealTimers()
})

function page(results: Skill[]) {
  return {
    data: results.map((item) => ({
      skill: item,
      project_id: projectId,
      availability: { source: 'direct' as const },
    })),
    next_cursor: null,
  }
}

async function settle() {
  await act(() => vi.advanceTimersByTimeAsync(300))
}

function option(text: string) {
  return [...document.querySelectorAll('[role="option"]')].find((item) =>
    item.textContent.includes(text),
  )
}

function click(element: Element | null | undefined) {
  act(() => {
    element?.dispatchEvent(new MouseEvent('click', { bubbles: true }))
  })
}

async function openPicker(
  attachedLoaded: Promise<void> = Promise.resolve(),
  cachedSkills?: Skill[],
) {
  const changes: string[][] = []
  function Field() {
    const [ids, setIds] = useState([projectPdf.id])
    return (
      <ActiveOrgContext.Provider
        value={{ orgs: [activeOrg], activeOrg, setActiveOrgId: () => undefined }}
      >
        <AgentConfigSkillsField
          orgId={orgId}
          projectId={projectId}
          selectedIds={ids}
          onSelectedIdsChange={(next) => {
            changes.push(next)
            setIds(next)
          }}
          onUnavailableIdsChange={() => undefined}
        />
      </ActiveOrgContext.Provider>
    )
  }
  const api = fakeApi([
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/skills`,
      respond: async (request) => {
        const name = request.url.searchParams.get('name')
        if (request.url.searchParams.get('limit') === '100') await attachedLoaded
        return jsonResponse(
          page([projectPdf, orgPdf, slides].filter((item) => name === null || item.name === name)),
        )
      },
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1' })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  if (cachedSkills) {
    const path = { orgID: orgId, projectID: projectId }
    const queryKey = listProjectAvailableSkillsInfiniteQueryKey({
      path,
      query: { sort: 'name', limit: 100 },
      client,
    })
    queryClient.setQueryData(queryKey, { pages: [page(cachedSkills)], pageParams: [{ path }] })
    await queryClient.invalidateQueries({ queryKey, refetchType: 'none' })
  }
  const router = createRouter({
    routeTree: createRootRoute({ component: Field }),
    history: createMemoryHistory(),
  })
  act(() => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <RouterProvider router={router} />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
  })
  await settle()
  click(document.querySelector('button[aria-label="Add skill"]'))
  await settle()
  return { changes, queryClient }
}

it('picks several skills, swaps a same-name skill in place, and detaches without closing', async () => {
  const { changes } = await openPicker()

  click(option('slides'))
  expect(changes.at(-1)).toEqual([projectPdf.id, slides.id])

  click(option('Replaces the attached project skill.'))
  expect(changes.at(-1)).toEqual([orgPdf.id, slides.id])

  click(option('Replaces the attached organization skill.'))
  expect(changes.at(-1)).toEqual([projectPdf.id, slides.id])

  click(option('slides'))
  expect(changes).toHaveLength(4)
  expect(changes.at(-1)).toEqual([projectPdf.id])
  expect(
    document.querySelector('input[aria-label="Search skills…"]')?.getAttribute('aria-expanded'),
  ).toBe('true')
})

it.each([
  { label: 'uncached', cachedSkills: undefined },
  { label: 'cached without the attached skill', cachedSkills: [orgPdf, slides] },
])('waits for the attached skills before offering picks ($label)', async ({ cachedSkills }) => {
  let loadAttached = (): void => undefined
  const { changes, queryClient } = await openPicker(
    new Promise((resolve) => {
      loadAttached = resolve
    }),
    cachedSkills,
  )
  expect(queryClient.isFetching()).toBe(1)
  expect(document.body.textContent).toContain('Searching…')
  expect(document.querySelector('[role="listbox"]')?.getAttribute('aria-busy')).toBe('true')
  expect(option('slides')).toBeUndefined()

  loadAttached()
  await settle()
  expect(document.querySelector('[role="listbox"]')?.getAttribute('aria-busy')).toBe('false')
  click(option('Replaces the attached project skill.'))
  expect(changes).toEqual([[orgPdf.id]])
})
