/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, type ModelProviderConfig } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { fakeApi, jsonResponse } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { button, enter, waitForUI } from '@/test/secret-editor'

import { EditModelProviderDialog } from './EditModelProviderDialog'

const timestamp = '2026-01-01T00:00:00Z'
const gatewaySecretId = `sec_${'b'.repeat(26)}`
const provider = {
  id: fakeId('mpc'),
  org_id: fakeId('org'),
  management_kind: 'tenant',
  name: 'gateway',
  api_format: 'openai-responses',
  api_variant: 'openai',
  base_url: 'https://gateway.example.com/v1',
  endpoint_path: '/responses',
  request_timeout_ms: 120000,
  idle_timeout_ms: 300000,
  auth_kind: 'bearer_token',
  auth_options: {},
  credential_secret_id: fakeId('sec'),
  fallback_credential_secret_ids: [],
  headers: { 'X-Team': 'platform' },
  secret_headers: { 'X-Gateway-Key': gatewaySecretId },
  created_at: timestamp,
  updated_at: timestamp,
} satisfies ModelProviderConfig
const providerPath = `/api/v1/orgs/${provider.org_id}/model-provider-configs/${provider.id}`

const dom = setupTestRoot()

it('replaces provider headers with the edited rows', async () => {
  const api = fakeApi([
    { method: 'PUT', path: providerPath, respond: () => jsonResponse(provider) },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const onOpenChange = vi.fn()
  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <EditModelProviderDialog
            open
            onOpenChange={onOpenChange}
            orgId={provider.org_id}
            provider={provider}
          />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await Promise.resolve()
  })

  await act(async () => {
    button('Remove header').click()
    await Promise.resolve()
  })
  await act(async () => {
    button('Add header').click()
    await Promise.resolve()
  })
  await enter('Header name', 'X-Org')
  await enter('Header value', 'acme')
  await act(async () => {
    button('Save changes').click()
    await Promise.resolve()
  })

  await waitForUI(() => {
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })
  expect(api.requestsTo('PUT', providerPath).map((request) => request.body)).toEqual([
    {
      base_url: provider.base_url,
      endpoint_path: provider.endpoint_path,
      request_timeout_ms: provider.request_timeout_ms,
      idle_timeout_ms: provider.idle_timeout_ms,
      fallback_credential_secret_ids: [],
      headers: { 'X-Org': 'acme' },
      secret_headers: { 'X-Gateway-Key': gatewaySecretId },
    },
  ])
})

it('saves the fallback keys in their listed order', async () => {
  const firstFallbackId = `sec_${'c'.repeat(26)}`
  const secondFallbackId = `sec_${'d'.repeat(26)}`
  const withFallbacks = {
    ...provider,
    fallback_credential_secret_ids: [firstFallbackId, secondFallbackId],
  } satisfies ModelProviderConfig
  const api = fakeApi([
    { method: 'PUT', path: providerPath, respond: () => jsonResponse(withFallbacks) },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const onOpenChange = vi.fn()
  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <EditModelProviderDialog
            open
            onOpenChange={onOpenChange}
            orgId={provider.org_id}
            provider={withFallbacks}
          />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await Promise.resolve()
  })

  await act(async () => {
    button('Add fallback').click()
    await Promise.resolve()
  })
  expect(button('Save changes').disabled).toBe(true)
  await act(async () => {
    button('Remove fallback 3').click()
    await Promise.resolve()
  })
  await act(async () => {
    button('Remove fallback 1').click()
    await Promise.resolve()
  })
  await act(async () => {
    button('Save changes').click()
    await Promise.resolve()
  })

  await waitForUI(() => {
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })
  expect(api.requestsTo('PUT', providerPath).map((request) => request.body)).toMatchObject([
    { fallback_credential_secret_ids: [secondFallbackId] },
  ])
})

it('stops adding fallback keys at the API limit', async () => {
  const atLimit = {
    ...provider,
    fallback_credential_secret_ids: Array.from(
      { length: 10 },
      (_, index) => `sec_${String.fromCharCode(99 + index).repeat(26)}`,
    ),
  } satisfies ModelProviderConfig
  const api = fakeApi([])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <EditModelProviderDialog
            open
            onOpenChange={vi.fn()}
            orgId={provider.org_id}
            provider={atLimit}
          />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await Promise.resolve()
  })

  expect(button('Add fallback').disabled).toBe(true)
  await act(async () => {
    button('Remove fallback 10').click()
    await Promise.resolve()
  })
  expect(button('Add fallback').disabled).toBe(false)
})
