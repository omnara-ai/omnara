import { createOmnaraClient } from '@omnara/sdk'
import { expect, it, vi } from 'vitest'

import { jsonResponse, neverResponds } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'

import { findProjectOrg } from './find-project-org'

it('finds the owner past a stalled request and stops the queue at four in flight', async () => {
  const id = fakeId('proj')
  const owner = fakeId('org')
  const access = { can_read: true, can_manage: false, can_manage_access: false, can_operate: false }
  const orgs = ['b', 'c', 'd'].map((letter) => `org_${letter.repeat(26)}`)
  const time = new Date().toISOString()
  const fetch = vi.fn<typeof globalThis.fetch>((input, init) => {
    if (!new Request(input, init).url.includes(owner)) return neverResponds()
    return Promise.resolve(
      jsonResponse({ id, org_id: owner, name: 'Test', created_at: time, updated_at: time, access }),
    )
  })
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test', fetch })
  const candidates = [...orgs, owner, `org_${'e'.repeat(26)}`]
  expect(await findProjectOrg(client, id, candidates, new AbortController().signal)).toBe(owner)
  expect(fetch).toHaveBeenCalledTimes(4)
})

it.each([401, 403, 404, 429, 503])(
  'distinguishes a miss from a failed lookup (%i)',
  async (status) => {
    const client = createOmnaraClient({
      baseUrl: 'https://omnara.test',
      fetch: () => Promise.resolve(jsonResponse({ error: 'unavailable' }, status)),
    })
    const result = findProjectOrg(
      client,
      fakeId('proj'),
      [fakeId('org')],
      new AbortController().signal,
    )
    if (status === 403 || status === 404) await expect(result).resolves.toBeNull()
    else if (status === 401) await expect(result).rejects.toMatchObject({ status })
    else await expect(result).rejects.toThrow()
  },
)
