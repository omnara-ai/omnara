/** @vitest-environment happy-dom */

import { ApiError, createOmnaraClient } from '@omnara/sdk'
import { getCurrentUserQueryKey } from '@omnara/sdk/tanstack'
import { QueryClient, QueryObserver } from '@tanstack/react-query'
import { afterEach, expect, it, vi } from 'vitest'

import { installBrowserContext } from '@/lib/browser-context'
import { currentUser, currentUserOrg, fakeId } from '@/test/fixtures'

const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1' })
const key = getCurrentUserQueryKey({ client })
const queries = new QueryClient({ defaultOptions: { queries: { retry: false } } })
let unsubscribe: () => void

afterEach(() => {
  unsubscribe()
  queries.clear()
  delete window.omnaraBrowserContext
})

it('publishes user and organization changes without starting requests or repeating unchanged data', () => {
  const changed = vi.fn()
  window.addEventListener('omnara:browser-context', changed)
  unsubscribe = installBrowserContext(window, queries, client)
  try {
    expect(window.omnaraBrowserContext).toBeUndefined()
    expect(changed).not.toHaveBeenCalled()
    Object.assign(window, { omnaraBrowserContext: { organizationIds: null } })
    queries.setQueryData(key, currentUser([]))
    expect(window.omnaraBrowserContext).toEqual({ userId: fakeId('usr'), organizationIds: [] })
    queries.setQueryData(key, currentUser([currentUserOrg()]))
    expect(window.omnaraBrowserContext).toEqual({
      userId: fakeId('usr'),
      organizationIds: [fakeId('org')],
    })
    queries.setQueryData(key, currentUser([currentUserOrg()]))
    queries.setQueryData(['unrelated'], { value: true })
    expect(changed).toHaveBeenCalledTimes(2)
    expect(queries.isFetching()).toBe(0)
    queries.removeQueries({ queryKey: key })
    expect(window.omnaraBrowserContext?.userId).toBe(fakeId('usr'))
    expect(changed).toHaveBeenCalledTimes(2)
  } finally {
    window.removeEventListener('omnara:browser-context', changed)
  }
})

it('retains identity on transient errors but requires success to restore a rejected session', async () => {
  queries.setQueryData(key, currentUser([currentUserOrg()]))
  unsubscribe = installBrowserContext(window, queries, client)
  expect(window.omnaraBrowserContext?.userId).toBe(fakeId('usr'))
  const changed = vi.fn()
  window.addEventListener('omnara:browser-context', changed)
  try {
    for (const [status, userId, events] of [
      [503, fakeId('usr'), 0],
      [401, undefined, 1],
      [503, undefined, 1],
    ] as const) {
      await expect(
        queries.query({
          queryKey: key,
          queryFn: () => Promise.reject(new ApiError(status, 'Unavailable')),
        }),
      ).rejects.toThrow()
      expect(window.omnaraBrowserContext?.userId).toBe(userId)
      expect(changed).toHaveBeenCalledTimes(events)
    }
    queries.setQueryData(key, currentUser([currentUserOrg()]))
    expect(window.omnaraBrowserContext?.userId).toBe(fakeId('usr'))
    expect(changed).toHaveBeenCalledTimes(2)
    await queries.resetQueries({ queryKey: key })
    expect(window.omnaraBrowserContext).toBeUndefined()
  } finally {
    window.removeEventListener('omnara:browser-context', changed)
  }
})

it('hides private choices while the next member’s list is loading in the same organization', async () => {
  const me = currentUser([currentUserOrg()])
  const choices = ['assistant-choices']
  queries.setQueryData(key, me)
  unsubscribe = installBrowserContext(window, queries, client)
  queries.setQueryData(choices, ['Private assistant'])
  const list = new QueryObserver(queries, {
    queryKey: choices,
    queryFn: () => new Promise<string[]>(() => undefined),
    staleTime: 30_000,
  })
  const stop = list.subscribe(() => undefined)
  try {
    queries.setQueryData(key, me)
    expect(list.getCurrentResult().data).toEqual(['Private assistant'])
    await expect(
      queries.query({ queryKey: key, queryFn: () => Promise.reject(new ApiError(401, 'Expired')) }),
    ).rejects.toThrow()
    const next = { ...me, user: { ...me.user, id: `usr_${'b'.repeat(26)}` } }
    queries.setQueryData(key, next)
    expect(list.getCurrentResult()).toMatchObject({ data: undefined, isFetching: true })
    expect(queries.getQueryData(key)).toEqual(next)
  } finally {
    stop()
  }
})
