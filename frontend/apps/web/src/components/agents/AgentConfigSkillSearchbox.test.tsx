/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, type Skill } from '@omnara/sdk'
import { listProjectAvailableSkillsInfiniteQueryKey } from '@omnara/sdk/tanstack'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act } from 'react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { AgentConfigSkillSearchbox } from '@/components/agents/AgentConfigSkillSearchbox'
import type { ResourceComboboxQuery } from '@/components/ui/resource-combobox-core'
import { fakeApi, jsonResponse } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'

const orgId = fakeId('org')
const projectId = fakeId('proj')

function skill(
  name: string,
  id: string,
  owner: Skill['owner'] = { kind: 'project', project_id: projectId },
): Skill {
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

const attachedSkill = skill('attached', `skl_${'a'.repeat(26)}`)

const skills = [
  attachedSkill,
  skill('attached', `skl_${'d'.repeat(26)}`, { kind: 'org' }),
  skill('pdf-tools', `skl_${'b'.repeat(26)}`),
  skill('slides', `skl_${'c'.repeat(26)}`),
]

const dom = setupTestRoot()

function page(results: readonly Skill[]) {
  return {
    data: results.map((item) => ({
      skill: item,
      project_id: projectId,
      availability: { source: 'direct' as const },
    })),
    next_cursor: null,
  }
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] })
})

afterEach(() => {
  vi.useRealTimers()
})

async function render({
  canCreate = true,
  expanded = true,
  attachedQuery,
  cachedSearch = false,
}: {
  canCreate?: boolean
  expanded?: boolean
  attachedQuery?: ResourceComboboxQuery
  cachedSearch?: boolean
} = {}) {
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', maxRetries: 0 })
  let finishSearch: (status?: number) => void = () => undefined
  const searchStatus = new Promise<number>((resolve) => {
    finishSearch = (status = 200) => {
      resolve(status)
    }
  })
  client.setConfig({
    fetch: fakeApi([
      {
        method: 'GET',
        path: `/api/v1/orgs/${orgId}/projects/${projectId}/skills`,
        respond: async (request) => {
          if (request.url.searchParams.get('name') !== '*sli*') {
            return jsonResponse({ code: 'not_found', message: 'Not found' }, 404)
          }
          const status = await searchStatus
          return status === 200
            ? jsonResponse(page(skills.filter((item) => item.name === 'slides')))
            : jsonResponse({ code: 'internal', message: 'Search failed' }, status)
        },
      },
    ]).fetch,
  })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  })
  const path = { orgID: orgId, projectID: projectId }
  const searchKey = (name?: string) =>
    listProjectAvailableSkillsInfiniteQueryKey({
      path,
      query: { name, sort: 'name', limit: 25 },
      client,
    })
  for (const [name, results] of [
    [undefined, skills],
    ['*zzz*', []],
    ...(cachedSearch ? ([['*sli*', []]] as const) : []),
  ] as const) {
    queryClient.setQueryData(searchKey(name), { pages: [page(results)], pageParams: [{ path }] })
  }
  if (cachedSearch) {
    await queryClient.invalidateQueries({ queryKey: searchKey('*sli*'), refetchType: 'none' })
  }
  const onToggle = vi.fn()
  const onCreateSkill = vi.fn()
  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <AgentConfigSkillSearchbox
            orgId={orgId}
            projectId={projectId}
            selectedIds={new Set([attachedSkill.id])}
            attachedSkills={[attachedSkill]}
            attachedQuery={attachedQuery}
            active
            expanded={expanded}
            onToggle={onToggle}
            onCreateSkill={canCreate ? onCreateSkill : undefined}
          />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await Promise.resolve()
  })
  return { onToggle, onCreateSkill, finishSearch }
}

function input() {
  return document.querySelector<HTMLInputElement>('input[aria-label="Search skills…"]')
}

function options() {
  return [...document.querySelectorAll('[role="option"]')]
}

function optionNames() {
  return options().map((option) => option.querySelector('.font-medium')?.textContent)
}

function checked() {
  return options().map((option) => option.getAttribute('aria-selected') === 'true')
}

async function pressEnter() {
  await act(async () => {
    input()?.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
    await Promise.resolve()
  })
}

async function waitForResults() {
  await act(() => vi.advanceTimersByTimeAsync(300))
  await act(() => vi.advanceTimersByTimeAsync(0))
}

async function type(value: string) {
  await act(async () => {
    const descriptor = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')
    descriptor?.set?.call(input(), value)
    input()?.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertText' }))
    await Promise.resolve()
  })
}

function click(element: Element | undefined) {
  act(() => {
    element?.dispatchEvent(new MouseEvent('click', { bubbles: true }))
  })
}

it('opens focused with Create skill first and attached skills checked', async () => {
  await render()
  expect(document.activeElement).toBe(input())
  expect(optionNames()).toEqual(['Create skill', 'attached', 'attached', 'pdf-tools', 'slides'])
  expect(checked()).toEqual([false, true, false, false, false])
})

it('says which attached skill a same-name skill replaces', async () => {
  const ctx = await render()
  expect(options()[1]?.textContent).not.toContain('Replaces')
  expect(options()[2]?.textContent).toContain('Replaces the attached project skill.')
  click(options()[2])
  expect(ctx.onToggle).toHaveBeenCalledWith(skills[1])
})

it.each([true, false])(
  'waits for search results before Enter toggles the highlighted match (canCreate: %s)',
  async (canCreate) => {
    const ctx = await render({ canCreate })
    await type('sli')
    expect(options()).toEqual([])
    await waitForResults()
    expect(options()).toEqual([])
    await pressEnter()
    expect(ctx.onToggle).not.toHaveBeenCalled()
    expect(input()?.getAttribute('aria-expanded')).toBe('true')
    ctx.finishSearch()
    await waitForResults()
    expect(optionNames()).toEqual(canCreate ? ['slides', 'Create skill'] : ['slides'])
    expect(options()[0]?.hasAttribute('data-highlighted')).toBe(true)
    await pressEnter()
    expect(ctx.onToggle).toHaveBeenCalledWith(skills[3])
    expect(ctx.onCreateSkill).not.toHaveBeenCalled()
    expect(input()?.getAttribute('aria-expanded')).toBe('true')
    expect(input()?.value).toBe('sli')
  },
)

it('keeps Enter from acting on cached results until they refresh', async () => {
  const ctx = await render({ cachedSearch: true })
  await type('sli')
  await waitForResults()
  expect(optionNames()).toEqual(['Create skill'])
  await pressEnter()
  expect(ctx.onCreateSkill).not.toHaveBeenCalled()
  ctx.finishSearch()
  await waitForResults()
  expect(optionNames()).toEqual(['slides', 'Create skill'])
  expect(options()[0]?.hasAttribute('data-highlighted')).toBe(true)
  await pressEnter()
  expect(ctx.onToggle).toHaveBeenCalledWith(skills[3])
  expect(ctx.onCreateSkill).not.toHaveBeenCalled()
})

it('keeps Enter from acting on cached results when their refresh fails', async () => {
  const ctx = await render({ cachedSearch: true })
  await type('sli')
  await waitForResults()
  ctx.finishSearch(500)
  await waitForResults()
  expect(document.body.textContent).toContain('Could not load results.')
  expect(optionNames()).toEqual(['Create skill'])
  await pressEnter()
  expect(ctx.onCreateSkill).not.toHaveBeenCalled()
})

it('attaches and detaches skills on click without closing', async () => {
  const ctx = await render()
  click(options()[3])
  click(options()[1])
  expect(ctx.onToggle.mock.calls).toEqual([[skills[2]], [attachedSkill]])
  expect(input()?.getAttribute('aria-expanded')).toBe('true')
})

it('keeps Create skill first when nothing matches and opens the create flow', async () => {
  const ctx = await render()
  await type('zzz')
  await waitForResults()
  expect(optionNames()).toEqual(['Create skill'])
  click(options()[0])
  expect(ctx.onCreateSkill).toHaveBeenCalledOnce()
  expect(ctx.onToggle).not.toHaveBeenCalled()
})

it('shows Retry instead of Create skill when a search fails', async () => {
  const ctx = await render()
  await type('err')
  await waitForResults()
  expect(document.body.textContent).toContain('Could not load results.')
  expect(options()).toEqual([])
  await pressEnter()
  expect(ctx.onCreateSkill).not.toHaveBeenCalled()
  expect(input()?.getAttribute('aria-expanded')).toBe('true')
})

it('waits for attached skills before offering picks', async () => {
  const refetch = vi.fn()
  await render({
    attachedQuery: {
      isPending: false,
      isError: true,
      isFetching: false,
      hasNextPage: false,
      isFetchingNextPage: false,
      fetchNextPage: vi.fn(),
      refetch,
    },
  })
  expect(options()).toEqual([])
  click(
    [...document.querySelectorAll('button')].find((button) => button.textContent.includes('Retry')),
  )
  expect(refetch).toHaveBeenCalledOnce()
})

it('keeps Enter inside the search box when nothing is highlighted', async () => {
  const ctx = await render({ canCreate: false })
  await type('zzz')
  await waitForResults()
  expect(options()).toEqual([])
  const enter = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
  act(() => {
    input()?.dispatchEvent(enter)
  })
  expect(enter.defaultPrevented).toBe(true)
  expect(ctx.onToggle).not.toHaveBeenCalled()
})

it('omits Create skill without create permission', async () => {
  await render({ canCreate: false })
  expect(optionNames()).toEqual(['attached', 'attached', 'pdf-tools', 'slides'])
})

it('keeps the list closed until the search box has expanded', async () => {
  await render({ expanded: false })
  expect(document.activeElement).toBe(input())
  expect(options()).toEqual([])
})
