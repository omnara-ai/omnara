/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, type Skill } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act, useState } from 'react'
import { expect, it } from 'vitest'

import { AgentConfigSkillsField } from '@/components/agents/AgentConfigSkillsField'
import { ActiveOrgContext } from '@/lib/active-org-context'
import { fakeApi, jsonResponse, neverResponds } from '@/test/fake-api'
import { currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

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

async function openPicker({ resolveAttached = true } = {}) {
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
      respond: (request) => {
        const name = request.url.searchParams.get('name')
        if (!resolveAttached && request.url.searchParams.get('limit') === '100') {
          return neverResponds()
        }
        return jsonResponse({
          data: [projectPdf, orgPdf, slides]
            .filter((item) => name === null || item.name === name)
            .map((item) => ({
              skill: item,
              project_id: projectId,
              availability: { source: 'direct' },
            })),
          next_cursor: null,
        })
      },
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1' })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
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
  await waitForUI(() => {
    expect(document.querySelector('button[aria-label="Add skill"]')).not.toBeNull()
  })
  click(document.querySelector('button[aria-label="Add skill"]'))
  await waitForUI(() => {
    expect(option('slides')).toBeDefined()
  })
  return changes
}

it('picks several skills, swaps a same-name skill, and detaches without closing', async () => {
  const changes = await openPicker()

  click(option('slides'))
  expect(changes.at(-1)).toEqual([projectPdf.id, slides.id])

  click(option('Replaces the attached project skill.'))
  expect(changes.at(-1)).toEqual([slides.id, orgPdf.id])

  click(option('slides'))
  expect(changes).toHaveLength(3)
  expect(changes.at(-1)).toEqual([orgPdf.id])
  expect(
    document.querySelector('input[aria-label="Search skills…"]')?.getAttribute('aria-expanded'),
  ).toBe('true')
})

it('swaps a same-name skill before the attached skills finish loading', async () => {
  const changes = await openPicker({ resolveAttached: false })
  expect(document.body.textContent).toContain('Loading skill…')

  click(option('Replaces the attached project skill.'))
  expect(changes).toEqual([[orgPdf.id]])
})
