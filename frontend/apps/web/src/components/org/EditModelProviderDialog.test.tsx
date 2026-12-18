/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, type ModelProviderConfig } from '@omnara/sdk'
import { getModelCatalogQueryKey } from '@omnara/sdk/tanstack'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { type FakeApi, fakeApi, type FakeRoute, jsonResponse, neverResponds } from '@/test/fake-api'
import { configuredModel, modelProviderConfig } from '@/test/fixtures'
import { clickButton, interact } from '@/test/model-picker'
import { setupTestRoot } from '@/test/react-act'
import { button, enter, waitForUI } from '@/test/secret-editor'

import { EditModelProviderDialog } from './EditModelProviderDialog'

const timestamp = '2026-01-01T00:00:00Z'
const gatewaySecretId = `sec_${'b'.repeat(26)}`
const provider = modelProviderConfig({
  name: 'gateway',
  base_url: 'https://gateway.example.com/v1',
  headers: { 'X-Team': 'platform' },
  secret_headers: { 'X-Gateway-Key': gatewaySecretId },
})
const providerPath = `/api/v1/orgs/${provider.org_id}/model-provider-configs/${provider.id}`

const dom = setupTestRoot()

async function renderEditor(api: FakeApi, config: ModelProviderConfig) {
  const client = createOmnaraClient({
    baseUrl: 'https://omnara.test/api/v1',
    fetch: api.fetch,
    maxRetries: 0,
  })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const onOpenChange = vi.fn()
  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <EditModelProviderDialog
            open
            onOpenChange={onOpenChange}
            orgId={config.org_id}
            provider={config}
          />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await Promise.resolve()
  })
  return { client, queryClient, onOpenChange }
}

it('replaces provider headers with the edited rows', async () => {
  const api = fakeApi([
    { method: 'PUT', path: providerPath, respond: () => jsonResponse(provider) },
  ])
  const { onOpenChange } = await renderEditor(api, provider)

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
      request_timeout_ms: provider.request_timeout_ms,
      idle_timeout_ms: provider.idle_timeout_ms,
      headers: { 'X-Org': 'acme' },
      secret_headers: { 'X-Gateway-Key': gatewaySecretId },
    },
  ])
})

async function saveWithFallbacks(
  edit: () => Promise<void>,
  config: ModelProviderConfig = provider,
  getModels: FakeRoute['respond'] = () => jsonResponse({ data: [], next_cursor: null }),
) {
  const withFallbacks = {
    ...config,
    fallback_credential_secret_ids: [`sec_${'c'.repeat(26)}`, `sec_${'d'.repeat(26)}`],
  } satisfies ModelProviderConfig
  const api = fakeApi([
    { method: 'PUT', path: providerPath, respond: () => jsonResponse(withFallbacks) },
    { method: 'GET', path: `${providerPath}/models`, respond: getModels },
  ])
  const { onOpenChange } = await renderEditor(api, withFallbacks)
  await edit()
  await clickButton('Save changes')
  await waitForUI(() => {
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })
  return api.requestsTo('PUT', providerPath).map((request) => request.body)
}

it('sends edited API-key endpoints without signing options', async () => {
  const base = 'https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1'
  const bodies = await saveWithFallbacks(() => enter('Base URL', base))
  expect(bodies).toMatchObject([{ base_url: base, endpoint_path: provider.endpoint_path }])
  expect(bodies[0]).not.toHaveProperty('auth_options')
})

const runtimeURL = 'https://bedrock-runtime.us-west-2.amazonaws.com/openai/v1'
const mantleURL = 'https://bedrock-mantle.us-west-2.api.aws/v1'
const gatewayURL = 'https://bedrock-runtime.us-west-2.amazonaws.com/gateway/gw_test/openai/v1'

it('clears cached model limits when switching to a Bedrock Gateway', async () => {
  const config = modelProviderConfig({ api_variant: 'default' })
  const api = fakeApi([
    {
      method: 'PUT',
      path: providerPath,
      respond: () => jsonResponse({ ...config, base_url: gatewayURL }),
    },
  ])
  const { client, queryClient, onOpenChange } = await renderEditor(api, config)
  const key = getModelCatalogQueryKey({
    path: { orgID: config.org_id, modelProviderConfigID: config.id },
    client,
  })
  queryClient.setQueryData(key, {
    status: 'ok',
    models: [{ slug: 'glm-5.4', context_window_tokens: 1048576, max_output_tokens: 943718 }],
  })
  await enter('Base URL', gatewayURL)
  await clickButton('Save changes')
  await waitForUI(() => {
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })
  expect(queryClient.getQueryData(key)).toBeUndefined()
})

it.each([
  [mantleURL, runtimeURL, true],
  [runtimeURL, mantleURL, true],
  [mantleURL, 'https://bedrock-mantle.us-east-1.api.aws/openai/v1', false],
  [mantleURL, gatewayURL, false],
  [gatewayURL, mantleURL, false],
  [mantleURL, provider.base_url, false],
] as const)('checks the model ID reminder when switching from %s to %s', async (from, to, warn) => {
  const bodies = await saveWithFallbacks(
    async () => {
      expect(document.body.textContent).not.toContain('Model IDs can differ')
      await enter('Base URL', to)
      expect(document.body.textContent.includes('Model IDs can differ')).toBe(warn)
    },
    { ...provider, base_url: from, api_variant: 'bedrock' },
  )
  expect(bodies).toMatchObject([{ base_url: to, endpoint_path: provider.endpoint_path }])
})

const bedrockChat = modelProviderConfig({
  api_variant: 'bedrock',
  api_format: 'openai-chat-completions',
  endpoint_path: '/chat/completions',
  base_url: runtimeURL,
})

it.each([
  [runtimeURL, mantleURL, 'openai.gpt-oss-20b-1:0', 'openai.gpt-oss-20b'],
  [mantleURL, runtimeURL, 'openai.gpt-oss-120b', 'openai.gpt-oss-120b-1:0'],
] as const)(
  'suggests the exact GPT OSS ID when moving from %s to %s',
  async (from, to, slug, target) => {
    const model = configuredModel()
    const getModels = vi.fn<FakeRoute['respond']>(({ url }) =>
      url.searchParams.has('cursor')
        ? jsonResponse({ data: [{ ...model, provider_model_slug: slug }], next_cursor: null })
        : jsonResponse({
            data: [
              {
                ...model,
                id: `mdl_${'b'.repeat(26)}`,
                provider_model_slug: 'openai.gpt-oss-safeguard-20b',
              },
            ],
            next_cursor: 'next',
          }),
    )
    const bodies = await saveWithFallbacks(
      async () => {
        expect(getModels).not.toHaveBeenCalled()
        await enter('Base URL', to)
        await waitForUI(() => {
          expect(document.body.textContent).toContain(
            `Edit ${model.name} separately to change ${slug} to ${target}.`,
          )
        })
        expect(document.body.textContent).not.toContain('safeguard')
      },
      { ...bedrockChat, base_url: from },
      getModels,
    )
    expect(bodies).toMatchObject([{ base_url: to }])
  },
)

it.each([
  ['pending', neverResponds],
  ['failed', () => jsonResponse({ code: 'internal', error: 'Unavailable' }, 503)],
] as const)('keeps the reminder and allows saving with a %s model lookup', async (_, getModels) => {
  await saveWithFallbacks(
    async () => {
      await enter('Base URL', mantleURL)
      expect(document.body.textContent).toContain('Model IDs can differ')
    },
    bedrockChat,
    getModels,
  )
})

it('updates the signing service when moving a Bedrock URL to Runtime', async () => {
  const base = 'https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1'
  const bodies = await saveWithFallbacks(() => enter('Base URL', base), {
    ...provider,
    base_url: 'https://bedrock-mantle.us-east-1.api.aws/openai/v1',
    api_variant: 'bedrock',
    auth_kind: 'sigv4',
    auth_options: { region: 'us-east-1', service: 'bedrock-mantle' },
  })
  expect(bodies).toMatchObject([
    { base_url: base, auth_options: { service: 'bedrock', region: 'us-east-1' } },
  ])
})

it('omits the entire SigV4 route when only the timeout changes on a legacy provider', async () => {
  const bodies = await saveWithFallbacks(() => enter('Total request timeout (ms)', '90000'), {
    ...provider,
    base_url: 'https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1',
    endpoint_path: '/openai/v1',
    api_variant: 'bedrock',
    auth_kind: 'sigv4',
    auth_options: { region: 'us-east-1', service: 'bedrock-mantle' },
  })
  expect(bodies).toMatchObject([{ request_timeout_ms: 90000 }])
  expect(bodies[0]).not.toHaveProperty('base_url')
  expect(bodies[0]).not.toHaveProperty('endpoint_path')
  expect(bodies[0]).not.toHaveProperty('auth_options')
})

it('repairs a stale signing service only when requested on an unchanged route', async () => {
  const bodies = await saveWithFallbacks(
    async () => {
      const repair = document.querySelector<HTMLInputElement>('[name="repairService"]')
      expect(repair?.checked).toBe(false)
      await interact(() => {
        repair?.click()
      })
    },
    {
      ...provider,
      base_url: 'https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1',
      api_variant: 'bedrock',
      auth_kind: 'sigv4',
      auth_options: { region: 'us-east-1', service: 'bedrock-mantle' },
    },
  )
  expect(bodies).toMatchObject([{ auth_options: { service: 'bedrock', region: 'us-east-1' } }])
  expect(bodies[0]).not.toHaveProperty('base_url')
  expect(bodies[0]).not.toHaveProperty('endpoint_path')
})

it('repairs stale Mantle signing when only the Runtime path changes', async () => {
  const base = 'https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1'
  const bodies = await saveWithFallbacks(() => enter('Endpoint path', '/responses'), {
    ...provider,
    base_url: base,
    endpoint_path: '/openai/v1',
    api_variant: 'bedrock',
    auth_kind: 'sigv4',
    auth_options: { region: 'us-east-1', service: 'bedrock-mantle' },
  })
  expect(bodies).toMatchObject([
    {
      base_url: base,
      endpoint_path: '/responses',
      auth_options: { service: 'bedrock', region: 'us-east-1' },
    },
  ])
})

it('keeps a custom proxy signing service when changing the signing region', async () => {
  const bodies = await saveWithFallbacks(() => enter('AWS signing region', 'us-west-2'), {
    ...provider,
    api_variant: 'bedrock',
    auth_kind: 'sigv4',
    auth_options: { region: 'us-east-1', service: 'custom' },
  })
  expect(bodies).toMatchObject([{ auth_options: { service: 'custom', region: 'us-west-2' } }])
})

it('leaves unchanged fallback keys out so a concurrent change is kept', async () => {
  const bodies = await saveWithFallbacks(() => enter('Total request timeout (ms)', '90000'))
  expect(bodies).toHaveLength(1)
  expect(bodies[0]).toMatchObject({ request_timeout_ms: 90000 })
  expect(bodies[0]).not.toHaveProperty('fallback_credential_secret_ids')
})

it('sends an empty list when every fallback key is removed', async () => {
  const bodies = await saveWithFallbacks(async () => {
    for (const label of ['Remove fallback 2', 'Remove fallback 1']) {
      await act(async () => {
        button(label).click()
        await Promise.resolve()
      })
    }
  })
  expect(bodies).toMatchObject([{ fallback_credential_secret_ids: [] }])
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

it('picks only AWS credentials as fallbacks for an AWS-signed provider', async () => {
  const secret = (id: string, name: string, kind: 'generic' | 'aws_credentials') => ({
    id,
    org_id: provider.org_id,
    management_kind: 'tenant',
    owner: { kind: 'org' },
    name,
    kind,
    metadata: {},
    current_version_number: 1,
    payload_keys: kind === 'generic' ? ['value'] : ['access_key_id', 'secret_access_key'],
    created_at: timestamp,
    updated_at: timestamp,
  })
  const apiKey = secret(`sec_${'c'.repeat(26)}`, 'openai-api-key', 'generic')
  const awsCredentials = secret(
    `sec_${'e'.repeat(26)}`,
    'backup-aws-credentials',
    'aws_credentials',
  )
  const signed = {
    ...provider,
    auth_kind: 'sigv4',
    auth_options: { region: 'us-east-1' },
  } satisfies ModelProviderConfig
  const secretsPath = `/api/v1/orgs/${provider.org_id}/secrets`
  const api = fakeApi([
    {
      method: 'GET',
      path: secretsPath,
      respond: () => jsonResponse({ data: [apiKey, awsCredentials], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `${secretsPath}/${awsCredentials.id}`,
      respond: () => jsonResponse(awsCredentials),
    },
    { method: 'PUT', path: providerPath, respond: () => jsonResponse(signed) },
  ])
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
            provider={signed}
          />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await Promise.resolve()
  })

  expect(document.body.textContent).toContain('Fallback AWS credentials')
  await act(async () => {
    button('Add fallback').click()
    await Promise.resolve()
  })
  const label = [...document.querySelectorAll('label')].find(
    (item) => item.textContent === 'Fallback 1',
  )
  const control = label && document.getElementById(label.htmlFor)
  if (!control) throw new Error('Missing fallback picker')
  await act(async () => {
    control.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }))
    await Promise.resolve()
  })
  let options: HTMLElement[] = []
  await waitForUI(() => {
    options = [...document.querySelectorAll<HTMLElement>('[role="option"]')]
    expect(options.map((option) => option.textContent)).toEqual([awsCredentials.name])
  })
  await act(async () => {
    options[0]?.click()
    await Promise.resolve()
  })
  await act(async () => {
    button('Save changes').click()
    await Promise.resolve()
  })

  await waitForUI(() => {
    expect(api.requestsTo('PUT', providerPath).map((request) => request.body)).toMatchObject([
      { fallback_credential_secret_ids: [awsCredentials.id] },
    ])
  })
})
