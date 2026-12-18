/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, type ModelProviderConfig } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { type ReactNode, Suspense, useState } from 'react'
import { afterEach, beforeEach, expect, it, onTestFinished, vi } from 'vitest'

import { ActionRefused, capturePage } from '@/components/dashboard-actions/page-view'
import { ModelDialogs } from '@/components/overview/ModelManagement'
import {
  type FakeApi,
  fakeApi,
  type FakeRoute,
  jsonResponse,
  type JsonValue,
  neverResponds,
} from '@/test/fake-api'
import { configuredModel, fakeId, modelProviderConfig } from '@/test/fixtures'
import {
  clickButton,
  credentialSecret,
  element,
  fallbackSecret,
  focusedLabel,
  focusedRow,
  interact,
  labeledControl,
  modelRows,
  press,
  providerRoutes,
  selectOption,
  toggleModel,
  type,
} from '@/test/model-picker'
import {
  addProject,
  closeProjectMenu,
  openProjectMenu,
  projectOptions,
} from '@/test/project-share-chips'
import { setupTestRoot } from '@/test/react-act'
import { button, waitForUI } from '@/test/secret-editor'

import { CreateConfiguredModelDialog } from './CreateConfiguredModelDialog'
import { CreateModelProviderDialog, ModelProviderWizard } from './CreateModelProviderDialog'
import { EditConfiguredModelDialog } from './EditConfiguredModelDialog'
import { EditModelProviderDialog } from './EditModelProviderDialog'
import { GrantConfiguredModelDialog } from './GrantConfiguredModelDialog'

const timestamp = '2026-01-01T00:00:00Z'
const orgId = fakeId('org')
const provider = modelProviderConfig()
const model = configuredModel()
const discoveredModels: JsonValue[] = [
  { slug: 'model-one', context_window_tokens: 100000, max_output_tokens: 32000 },
  { slug: 'model-two', context_window_tokens: 200000 },
  { slug: 'model-three' },
  {
    slug: 'model-zero',
    context_window_tokens: 100000,
    supports_reasoning: true,
    supported_reasoning_efforts: ['low', 'high'],
  },
]
const existingModel = { ...model, name: 'zero', provider_model_slug: 'model-zero' }
const projects = ['Alpha', 'Beta', 'Gamma'].map((name) => ({
  id: `proj_${name.charAt(0).toLowerCase().repeat(26)}`,
  org_id: orgId,
  name,
  access: { can_read: true, can_manage: true, can_manage_access: true, can_operate: true },
  created_at: timestamp,
  updated_at: timestamp,
}))
const modelsPath = `/api/v1/orgs/${orgId}/model-provider-configs/${provider.id}/models`
const catalogPath = `/api/v1/orgs/${orgId}/model-provider-configs/${provider.id}/model-catalog`
const grantPath = (projectId: string) => `/api/v1/orgs/${orgId}/projects/${projectId}/model-grants`

let queryClient: QueryClient
beforeEach(() => {
  queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
})
afterEach(() => {
  queryClient.clear()
})
const dom = setupTestRoot()

function creationApi({
  createModel = () => jsonResponse(model, 201),
  configured = [existingModel],
  catalog = { status: 'ok', models: discoveredModels },
  failingProjects = new Map([
    ['Beta', 1],
    ['Gamma', 2],
  ]),
  extraRoutes = [],
}: {
  createModel?: FakeRoute['respond']
  configured?: JsonValue[]
  catalog?: JsonValue
  failingProjects?: Map<string, number>
  extraRoutes?: FakeRoute[]
} = {}) {
  return fakeApi([
    ...extraRoutes,
    { method: 'POST', path: modelsPath, respond: createModel },
    {
      method: 'GET',
      path: modelsPath,
      respond: () => jsonResponse({ data: configured, next_cursor: null }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects`,
      respond: () => jsonResponse({ data: projects, next_cursor: null }),
    },
    { method: 'GET', path: catalogPath, respond: () => jsonResponse(catalog) },
    ...projects.map((project) => ({
      method: 'POST',
      path: grantPath(project.id),
      respond: () => {
        const failuresRemaining = failingProjects.get(project.name) ?? 0
        if (failuresRemaining > 0) {
          failingProjects.set(project.name, failuresRemaining - 1)
          return jsonResponse({ code: 'internal', error: 'Grant temporarily unavailable' }, 503)
        }
        return jsonResponse(
          {
            grant: {
              id: fakeId('pmog'),
              org_id: orgId,
              project_id: project.id,
              configured_model_id: model.id,
              supported_reasoning_efforts: [],
              input_modalities: [],
              output_modalities: [],
              created_at: timestamp,
              updated_at: timestamp,
            },
          },
          201,
        )
      },
    })),
  ])
}

async function render(api: FakeApi, content: ReactNode) {
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', fetch: api.fetch })
  await interact(() => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <Suspense fallback={null}>{content}</Suspense>
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
  })
}

function AddModelsDialog({ config = provider }: { config?: ModelProviderConfig }) {
  const [open, setOpen] = useState(true)
  return (
    <CreateConfiguredModelDialog
      open={open}
      onOpenChange={setOpen}
      orgId={orgId}
      providers={[config]}
    />
  )
}

const openRouter = {
  ...provider,
  api_format: 'openai-chat-completions',
  api_variant: 'openrouter',
} satisfies ModelProviderConfig

it.each(['ok', 'failed'])(
  'filters shared OpenRouter choices when discovery is %s',
  async (status) => {
    const slug = 'vendor/model:free'
    const models: JsonValue[] = [
      { slug },
      { slug: 'vendor/model:online' },
      { slug: 'vendor/model:freedom', context_window_tokens: 8000 },
    ]
    const api = creationApi({
      configured: [{ ...model, management_kind: 'cluster', provider_model_slug: slug }],
      catalog: status === 'ok' ? { status, models } : { status, error: 'unavailable' },
    })
    await render(api, <AddModelsDialog config={{ ...openRouter, management_kind: 'cluster' }} />)
    await waitForUI(() => {
      expect(modelRows()).toEqual(
        status === 'ok' ? ['vendor/model:freedom8K'] : ['Enter a model slug above to add one.'],
      )
    })
    for (const search of [slug, '@preset/other']) {
      await type('[aria-label="Search models"]', search)
      expect(modelRows().join(' ')).toContain('your own API key')
      await press('Enter')
      expect(element('[aria-label="Search models"]')).toHaveProperty('value', search)
    }
    await type('[aria-label="Search models"]', 'vendor/custom')
    expect(modelRows()).toContain('Add vendor/custom as a custom model')
  },
)

it('allows restricted variants with a tenant OpenRouter key', async () => {
  const api = creationApi({ catalog: { status: 'ok', models: [{ slug: 'vendor/model:free' }] } })
  await render(api, <AddModelsDialog config={openRouter} />)
  await waitForUI(() => {
    expect(modelRows()).toContain('vendor/model:freeNo limits')
  })
})

it('lists catalog models, marks configured ones added, and creates the edited selection', async () => {
  const api = creationApi({ failingProjects: new Map() })
  await render(api, <AddModelsDialog />)

  await waitForUI(() => {
    expect(modelRows()).toEqual([
      'model-one100K',
      'model-two200K',
      'model-threeNo limits',
      'model-zeroAdded',
    ])
  })
  await type('[aria-label="Search models"]', 'TWO')
  expect(modelRows()).toEqual(['model-two200K', 'Add TWO as a custom model'])
  await type('[aria-label="Search models"]', '')

  await toggleModel('model-one')
  await toggleModel('model-three')
  expect(labeledControl('Name').id).toBe('cm-draft-1-name')
  expect(labeledControl('Context').id).toBe('cm-draft-1-context')
  expect(labeledControl('Max output').id).toBe('cm-draft-1-max-output')
  expect(button('Add 2 models').disabled).toBe(true)
  await type('#cm-draft-1-context', '50000')
  await clickButton('Done editing model-three')
  await clickButton('Edit model-one')
  await type('#cm-draft-0-name', 'one')
  await addProject('Alpha')
  await clickButton('Add 2 models')

  expect(api.requestsTo('POST', modelsPath).map((request) => request.body)).toEqual([
    {
      name: 'one',
      provider_model_slug: 'model-one',
      context_window_tokens: 100000,
      max_output_tokens: 32000,
      supports_tools: true,
      supports_reasoning: false,
    },
    {
      name: 'model-three',
      provider_model_slug: 'model-three',
      context_window_tokens: 50000,
      supports_tools: true,
      supports_reasoning: false,
    },
  ])
  expect(api.requestsTo('POST', grantPath(projects[0]?.id ?? ''))).toHaveLength(2)
  expect(document.querySelector('[role="dialog"]')).toBeNull()
})

it('configures an already-added slug again under another name', async () => {
  const api = creationApi({ failingProjects: new Map() })
  await render(api, <AddModelsDialog />)
  await waitForUI(() => {
    expect(modelRows()).toContain('model-zeroAdded')
  })

  await toggleModel('model-zero')
  expect(element('#cm-draft-0-context')).toHaveProperty('value', '100000')
  await type('#cm-draft-0-name', 'zero')
  expect(document.body.textContent).toContain('already uses this name')
  expect(button('Add 1 model').disabled).toBe(true)
  await type('#cm-draft-0-name', 'zero-short')
  await type('#cm-draft-0-max-output', '4096')
  await clickButton('Add 1 model')

  expect(api.requestsTo('POST', modelsPath).map((request) => request.body)).toEqual([
    {
      name: 'zero-short',
      provider_model_slug: 'model-zero',
      context_window_tokens: 100000,
      max_output_tokens: 4096,
      supports_tools: true,
      supports_reasoning: true,
      supported_reasoning_efforts: ['low', 'high'],
    },
  ])
})

it('picks, edits, and adds models from the keyboard alone', async () => {
  const api = creationApi({ failingProjects: new Map() })
  await render(api, <AddModelsDialog />)
  await waitForUI(() => {
    expect(modelRows()).toContain('model-one100K')
  })
  expect(focusedLabel()).toBe('Search models')

  await press('ArrowDown')
  expect(focusedRow()).toBe('model-one')
  await press('Enter')
  expect(focusedRow()).toBe('model-one')
  await press('ArrowDown')
  expect(focusedRow()).toBe('model-two')
  await press('Enter')
  expect(modelRows().slice(0, 2)).toEqual(['model-oneEdit', 'model-twoEdit'])
  expect(focusedRow()).toBe('model-two')

  await press('ArrowRight')
  expect(document.activeElement?.id).toBe('cm-draft-1-name')
  await type('#cm-draft-1-name', 'two')
  await press('Enter')
  expect(document.querySelector('#cm-draft-1-name')).toBeNull()
  expect(focusedRow()).toBe('model-two')

  await press('ArrowUp')
  await press('ArrowUp')
  expect(focusedLabel()).toBe('Search models')
  await press('End')
  await press('ArrowDown')
  await press('m')
  expect(focusedLabel()).toBe('Search models')
  expect(element('[aria-label="Search models"]')).toHaveProperty('value', 'm')

  await press('Enter', { ctrlKey: true })
  expect(api.requestsTo('POST', modelsPath).map((request) => request.body)).toMatchObject([
    { name: 'model-one', provider_model_slug: 'model-one' },
    { name: 'two', provider_model_slug: 'model-two' },
  ])
  expect(document.querySelector('[role="dialog"]')).toBeNull()
})

it('shows one loading state until the models arrive', async () => {
  await render(
    creationApi({
      extraRoutes: [{ method: 'GET', path: catalogPath, respond: () => neverResponds() }],
    }),
    <AddModelsDialog />,
  )
  expect(modelRows()).toEqual(['Loading models from Provider…'])
})

const runtime = 'https://bedrock-runtime.us-west-2.amazonaws.com/openai/v1'
const gateway = 'https://bedrock-runtime.us-west-2.amazonaws.com/gateway/gw_test/openai/v1'
const mantleURL = 'https://bedrock-mantle.us-east-1.api.aws/openai/v1'

it.each([provider.base_url, mantleURL, gateway])('empty catalog for %s', async (base_url) => {
  const api = creationApi({ catalog: { status: 'ok', models: [] }, configured: [] })
  const config = modelProviderConfig({ api_variant: 'default', base_url })
  await render(api, <AddModelsDialog config={config} />)
  await waitForUI(() => {
    expect(modelRows()).toEqual(['No models to show. Enter a model slug above to add one.'])
  })
})

it.each([
  ['default', mantleURL],
  ['default', gateway],
  ['bedrock', gateway],
])('flags API compatibility for %s on %s', async (api_variant, base_url) => {
  const config = modelProviderConfig({ api_variant, base_url })
  await render(creationApi(), <AddModelsDialog config={config} />)
  await waitForUI(() => {
    expect(modelRows()).toContain('model-one100K')
    expect(document.body.textContent).toContain('different Bedrock API or URL path')
  })
})

it.each([
  ['default', runtime, 'for us-west-2'],
  ['bedrock', gateway, 'a model alias or inference profile allowed by your gateway'],
])('explains manual entry for %s on %s', async (api_variant, base_url, hint) => {
  const api = creationApi({ catalog: { status: 'ok', models: [] }, configured: [] })
  const auth_kind = api_variant === 'bedrock' ? 'sigv4' : 'bearer_token'
  const config = modelProviderConfig({ api_variant, base_url, auth_kind })
  await render(api, <AddModelsDialog config={config} />)
  await waitForUI(() => {
    expect(modelRows()).toEqual([])
  })
  expect(document.body.textContent).toContain(hint)
  expect(document.body.textContent).toContain('Credentials and model access haven’t been tested')
})

it('distinguishes a fully restricted catalog and still allows custom models', async () => {
  const api = creationApi({
    catalog: { status: 'ok', models: [{ slug: 'vendor/model:free' }] },
    configured: [],
  })
  await render(api, <AddModelsDialog config={{ ...openRouter, management_kind: 'cluster' }} />)
  await waitForUI(() => {
    expect(modelRows()).toEqual([
      'All models in this catalog require your own OpenRouter API key. Enter a different model slug above.',
    ])
  })
  await type('[aria-label="Search models"]', 'vendor/custom')
  expect(modelRows()).toEqual(['Add vendor/custom as a custom model'])
})

it('keeps the selected provider, restrictions and drafts across page refreshes', async () => {
  const shared = {
    ...openRouter,
    management_kind: 'cluster',
    name: 'Shared',
  } satisfies ModelProviderConfig
  const other = { ...provider, id: `mpc_${'b'.repeat(26)}`, name: 'Other' }
  const api = creationApi()
  const search = '[aria-label="Search models"]'
  const show = (providers: ModelProviderConfig[]) =>
    render(
      api,
      <ModelDialogs
        orgId={orgId}
        providers={providers}
        dialog={{ kind: 'create-model', providerId: shared.id }}
        onClose={vi.fn()}
      />,
    )
  await show([other])
  await type(search, 'vendor/model:free')
  await press('Enter')
  await show([other, shared])
  await waitForUI(() => {
    expect(modelRows().join(' ')).toContain('your own API key')
  })
  await type(search, '')
  await toggleModel('model-one')
  await show([other])
  expect(element('[aria-label="Provider"]').textContent).toBe('Shared')
  await show([])
  await type(search, 'vendor/model:free')
  await press('Enter')
  expect(element(search)).toHaveProperty('value', 'vendor/model:free')
  expect(modelRows().join(' ')).toContain('your own API key')
  await clickButton('Add 1 model')
  expect(api.requestsTo('POST', modelsPath)).toHaveLength(1)
  expect(api.requestsTo('GET', catalogPath)).toHaveLength(1)
})

it('keeps only failed models selected and retries only failed shares', async () => {
  let attempt = 0
  const api = creationApi({
    createModel: () => {
      attempt += 1
      return attempt === 2
        ? jsonResponse({ code: 'internal', error: 'Model temporarily unavailable' }, 503)
        : jsonResponse(model, 201)
    },
  })
  await render(api, <AddModelsDialog />)
  await waitForUI(() => {
    expect(modelRows()).toContain('model-one100K')
  })
  await toggleModel('model-one')
  await toggleModel('model-two')
  await addProject('Beta')
  await clickButton('Add 2 models')

  expect(document.body.textContent).toContain('Added 1 of 2 models.')
  expect(document.body.textContent).toContain('Sharing with 1 project failed')
  await clickButton('Retry sharing')
  expect(api.requestsTo('POST', grantPath(projects[1]?.id ?? ''))).toHaveLength(2)
  await clickButton('Add 1 model')

  expect(api.requestsTo('POST', modelsPath).map((request) => request.body)).toMatchObject([
    { name: 'model-one' },
    { name: 'model-two' },
    { name: 'model-two' },
  ])
  expect(document.querySelector('[role="dialog"]')).toBeNull()
})

function failedChips() {
  return [...document.querySelectorAll('[data-failed]')].map(
    (chip) => chip.querySelector('.truncate')?.textContent,
  )
}

/** Each created model gets its own ID, as the API assigns. */
function distinctModels() {
  let created = 0
  return () => {
    created += 1
    return jsonResponse({ ...model, id: `mdl_${'bcd'.charAt(created - 1).repeat(26)}` }, 201)
  }
}

async function addThreeModels(api: FakeApi) {
  await render(api, <AddModelsDialog />)
  await waitForUI(() => {
    expect(modelRows()).toContain('model-one100K')
  })
  await toggleModel('model-one')
  await toggleModel('model-two')
  await toggleModel('model-three')
  await type('#cm-draft-2-context', '50000')
  await addProject('Alpha')
  await addProject('Beta')
  await clickButton('Add 3 models')
}

it('counts a project once when it fails for several models and retries only its failures', async () => {
  const api = creationApi({
    createModel: distinctModels(),
    failingProjects: new Map([['Beta', 2]]),
  })
  await addThreeModels(api)

  expect(element('[role="alert"]').textContent).toBe(
    'Sharing with 1 project failed: Grant temporarily unavailable. The failed projects are still selected — retry or remove them.',
  )
  expect(failedChips()).toEqual(['Beta'])
  expect(button('Add project').getAttribute('data-disabled')).toBeNull()
  await clickButton('Retry sharing')

  expect(api.requestsTo('POST', modelsPath)).toHaveLength(3)
  expect(api.requestsTo('POST', grantPath(projects[0]?.id ?? ''))).toHaveLength(3)
  expect(api.requestsTo('POST', grantPath(projects[1]?.id ?? ''))).toHaveLength(5)
  expect(document.querySelector('[role="dialog"]')).toBeNull()
})

it('shares the added models with a project picked while retrying', async () => {
  const api = creationApi({
    createModel: distinctModels(),
    failingProjects: new Map([['Beta', 3]]),
  })
  await addThreeModels(api)

  await clickButton('Remove Beta')
  await addProject('Gamma')
  await clickButton('Retry sharing')

  expect(api.requestsTo('POST', grantPath(projects[0]?.id ?? ''))).toHaveLength(3)
  expect(api.requestsTo('POST', grantPath(projects[1]?.id ?? ''))).toHaveLength(3)
  expect(api.requestsTo('POST', grantPath(projects[2]?.id ?? ''))).toHaveLength(3)
  expect(document.querySelector('[role="dialog"]')).toBeNull()
})

const mantle = modelProviderConfig({ api_variant: 'bedrock', base_url: mantleURL })

it.each([
  ['anthropic.claude-sonnet-5-5', 'Claude model does not support'],
  ['eu.anthropic.claude-sonnet-5-5', 'Runtime for this Claude profile'],
  ['global.amazon.ergo-1.0', 'require Bedrock Runtime'],
  ['in.openai.gpt-5.6-terra', 'require Bedrock Runtime'],
])('prevents adding %s to Mantle Responses', async (slug, problem) => {
  const api = creationApi({ catalog: { status: 'ok', models: [] }, configured: [] })
  await render(api, <AddModelsDialog config={mantle} />)
  await type('[aria-label="Search models"]', slug)
  await waitForUI(() => {
    expect(modelRows().join(' ')).toContain(slug)
  })
  await press('Enter')
  await type('#cm-draft-0-context', '128000')
  expect(document.body.textContent).toContain(problem)
  expect(document.body.textContent).not.toContain('Discard provider')
  expect(button('Add 1 model').disabled).toBe(true)
  await press('Enter', { ctrlKey: true })
  expect(api.requestsTo('POST', modelsPath)).toHaveLength(0)
})

it('blocks incompatible Bedrock ID edits without preventing unrelated legacy edits', async () => {
  const path = `${modelsPath}/${model.id}`
  const api = creationApi({
    extraRoutes: [{ method: 'PUT', path, respond: () => jsonResponse(model) }],
  })
  await render(
    api,
    <EditConfiguredModelDialog
      open
      onOpenChange={() => undefined}
      orgId={orgId}
      provider={mantle}
      model={{ ...model, provider_model_slug: 'global.amazon.ergo-1.0' }}
    />,
  )
  expect(button('Save changes').disabled).toBe(false)
  await type('[id$="-slug"]', 'us.openai.gpt-6.3-astra')
  expect(button('Save changes').disabled).toBe(true)
  expect(element('[role="alert"]').textContent).toContain('require Bedrock Runtime')
  const slug = 'openai.gpt-6.3-astra'
  await type('[id$="-slug"]', slug)
  expect(button('Save changes').disabled).toBe(false)
  await clickButton('Save changes')
  expect(api.requestsTo('PUT', path)[0]?.body).toMatchObject({ provider_model_slug: slug })
})

it('warns when the catalog fails and adds a model by slug', async () => {
  const api = creationApi({ catalog: { status: 'failed', error: 'unauthorized' } })
  await render(api, <AddModelsDialog />)
  await waitForUI(() => {
    expect(element('[role="alert"]').textContent).toContain('unable to fetch available models')
  })
  await type('[aria-label="Search models"]', 'vendor/custom-model')
  await press('Enter')
  await type('#cm-draft-0-context', '64000')
  await clickButton('Add 1 model')

  expect(api.requestsTo('POST', modelsPath).map((request) => request.body)).toEqual([
    {
      name: 'vendor/custom-model',
      provider_model_slug: 'vendor/custom-model',
      context_window_tokens: 64000,
      supports_tools: true,
      supports_reasoning: false,
    },
  ])
  expect(document.querySelector('[role="dialog"]')).toBeNull()
})

it('Share model retains successful grants across partial failures', async () => {
  const api = creationApi()
  function GrantDialog() {
    const [open, setOpen] = useState(true)
    return (
      open && <GrantConfiguredModelDialog open onOpenChange={setOpen} orgId={orgId} model={model} />
    )
  }
  await render(api, <GrantDialog />)
  await waitForUI(() => {
    expect(button('Add project').getAttribute('data-disabled')).toBeNull()
  })
  for (const project of projects) {
    await addProject(project.name)
  }
  await clickButton('Share model')

  expect(document.body.textContent).toContain('Sharing with 2 projects failed')
  for (const remaining of [['Beta', 'Gamma'], ['Gamma']]) {
    await openProjectMenu()
    expect(projectOptions()).toEqual(remaining)
    await closeProjectMenu()
    await clickButton('Share model')
  }

  expect(projects.map((project) => api.requestsTo('POST', grantPath(project.id)).length)).toEqual([
    1, 2, 3,
  ])
  expect(document.querySelector('[role="dialog"]')).toBeNull()
})

it('withdraws guidance for Share model when the user selects a different project', async () => {
  const layout = vi
    .spyOn(Element.prototype, 'getBoundingClientRect')
    .mockReturnValue(new DOMRect(0, 0, 20, 20))
  onTestFinished(() => {
    layout.mockRestore()
  })
  await render(
    creationApi(),
    <GrantConfiguredModelDialog open onOpenChange={vi.fn()} orgId={orgId} model={model} />,
  )
  await addProject('Alpha')
  const page = capturePage(() => '/models')
  const share = page.outline.split('\n').find((line) => line.startsWith('button "Share model"'))
  if (!share) throw new Error('Missing Share model in the outline')
  expect(page.resolve(share, 'point')).toBe(button('Share model'))
  await clickButton('Remove Alpha')
  await addProject('Beta')
  expect(() => page.resolve(share, 'point')).toThrow(ActionRefused)
})

const providersPath = `/api/v1/orgs/${orgId}/model-provider-configs`

function providerApi(
  catalog: JsonValue = { status: 'ok', models: discoveredModels },
  config = provider,
) {
  return creationApi({ configured: [], catalog, extraRoutes: providerRoutes(config, catalog) })
}

it('creates a preset provider and continues straight into the model picker', async () => {
  const api = providerApi()
  await render(api, <CreateModelProviderDialog open onOpenChange={vi.fn()} orgId={orgId} />)

  expect(element('#mp-provider').textContent).toContain('OpenAI')
  await type('#mp-name', 'production-openai')
  await selectOption(labeledControl('API key'), 'openai-api-key')
  await clickButton('Add provider')

  expect(api.requestsTo('POST', providersPath).map((request) => request.body)).toEqual([
    { name: 'production-openai', credential_secret_id: credentialSecret.id, preset: 'openai' },
  ])
  await waitForUI(() => {
    expect(modelRows()).toContain('model-one100K')
  })
  expect(api.requestsTo('GET', catalogPath)).toEqual([])
  expect(button('Skip for now')).toBeDefined()
})

it('submits the OpenLake preset without opening Advanced', async () => {
  const api = providerApi()
  await render(api, <CreateModelProviderDialog open onOpenChange={vi.fn()} orgId={orgId} />)
  await selectOption(element('#mp-provider'), 'OpenLake')
  await type('#mp-name', 'production-openlake')
  await selectOption(labeledControl('API key'), credentialSecret.name)
  await clickButton('Add provider')

  expect(api.requestsTo('POST', providersPath).map((request) => request.body)).toEqual([
    {
      name: 'production-openlake',
      credential_secret_id: credentialSecret.id,
      preset: 'openlake',
    },
  ])
})

it('deletes the provider and returns to its settings when the catalog fails', async () => {
  const api = providerApi({ status: 'failed', error: 'unauthorized' })
  await render(api, <CreateModelProviderDialog open onOpenChange={vi.fn()} orgId={orgId} />)
  await type('#mp-name', 'production-openai')
  await selectOption(labeledControl('API key'), 'openai-api-key')
  await clickButton('Add provider')
  await waitForUI(() => {
    expect(document.body.textContent).toContain('unable to fetch available models')
    expect(button('Discard provider and edit settings').disabled).toBe(false)
  })
  expect(api.requestsTo('GET', catalogPath)).toEqual([])

  await clickButton('Discard provider and edit settings')
  await waitForUI(() => {
    expect(element('#mp-name')).toHaveProperty('value', 'production-openai')
  })
  expect(api.requestsTo('DELETE', `${providersPath}/${provider.id}`)).toHaveLength(1)
})

it('lets the user discard a new incompatible Bedrock provider and correct its API', async () => {
  const config = modelProviderConfig({ api_variant: 'bedrock', base_url: runtime })
  const api = providerApi({ status: 'ok', models: [] }, config)
  await render(api, <ModelProviderWizard inline onDone={vi.fn()} orgId={orgId} />)
  await selectOption(element('#mp-provider'), 'Amazon Bedrock')
  await selectOption(element('#mp-bedrock-api'), 'OpenAI Responses')
  await type('#mp-name', 'production-bedrock')
  await selectOption(labeledControl('API key'), credentialSecret.name)
  await clickButton('Add provider')
  await waitForUI(() => {
    expect(document.body.textContent).toContain('AWS model card')
    expect(modelRows()).toEqual([])
  })
  expect(document.body.textContent).not.toContain('Discard provider')
  await type('[aria-label="Search models"]', 'eu.anthropic.claude-sonnet-5-5')
  await press('Enter')
  expect(button('Add 1 model').disabled).toBe(true)
  const path = `${providersPath}/${config.id}`
  expect(api.requestsTo('DELETE', path)).toHaveLength(0)
  await clickButton('Discard provider and edit settings')
  await waitForUI(() => {
    expect(element('#mp-name')).toHaveProperty('value', 'production-bedrock')
  })
  expect(api.requestsTo('DELETE', path)).toHaveLength(1)
  await selectOption(element('#mp-bedrock-api'), 'Anthropic Messages')
  await clickButton('Add provider')
  expect(api.requestsTo('POST', providersPath)[1]?.body).toMatchObject({
    api_format: 'anthropic-messages',
    credential_secret_id: credentialSecret.id,
  })
})

it('edits a preset endpoint under Advanced without switching provider', async () => {
  const api = providerApi()
  await render(api, <CreateModelProviderDialog open onOpenChange={vi.fn()} orgId={orgId} />)
  await clickButton('Advanced')

  expect(element('#mp-base-url')).toHaveProperty('value', 'https://api.openai.com/v1')
  expect(element('#mp-api-format').textContent).toContain('OpenAI Responses')
  await type('#mp-base-url', 'https://llm-proxy.example.com/v1')
  expect(element('#mp-provider').textContent).toContain('OpenAI')
  expect(button('Advanced').getAttribute('aria-expanded')).toBe('true')

  await type('#mp-name', 'proxied-openai')
  await selectOption(labeledControl('API key'), 'openai-api-key')
  await clickButton('Add provider')
  expect(api.requestsTo('POST', providersPath).map((request) => request.body)).toEqual([
    {
      name: 'proxied-openai',
      credential_secret_id: credentialSecret.id,
      api_format: 'openai-responses',
      base_url: 'https://llm-proxy.example.com/v1',
    },
  ])
})

it('sends fallback keys picked under Advanced', async () => {
  const api = providerApi()
  await render(api, <CreateModelProviderDialog open onOpenChange={vi.fn()} orgId={orgId} />)
  await type('#mp-name', 'production-openai')
  await selectOption(labeledControl('API key'), 'openai-api-key')
  await clickButton('Advanced')
  await clickButton('Add fallback')
  expect(button('Add provider').disabled).toBe(true)
  await selectOption(labeledControl('Fallback 1'), 'openai-backup-key')
  await clickButton('Add provider')

  expect(api.requestsTo('POST', providersPath).map((request) => request.body)).toEqual([
    {
      name: 'production-openai',
      credential_secret_id: credentialSecret.id,
      fallback_credential_secret_ids: [fallbackSecret.id],
      preset: 'openai',
    },
  ])
})

it('labels the configured model edit controls', async () => {
  await render(
    creationApi(),
    <EditConfiguredModelDialog open onOpenChange={() => undefined} orgId={orgId} model={model} />,
  )
  for (const [label, value] of Object.entries({
    Name: model.name,
    'Provider model slug': model.provider_model_slug,
    'Context window': String(model.context_window_tokens),
    'Maximum output': '',
    'Default output': '',
  })) {
    const control = labeledControl(label)
    if (!(control instanceof HTMLInputElement)) throw new Error(`Expected input: ${label}`)
    expect(control.value).toBe(value)
  }
})

it('sets custom prices under Advanced and requires input and output prices', async () => {
  const modelPath = `${modelsPath}/${model.id}`
  const api = creationApi({
    extraRoutes: [{ method: 'PUT', path: modelPath, respond: () => jsonResponse(model) }],
  })
  await render(
    api,
    <EditConfiguredModelDialog open onOpenChange={() => undefined} orgId={orgId} model={model} />,
  )
  await clickButton('Advanced')
  await type('[id$="-inputPrice"]', '0.15')
  expect(button('Save changes').disabled).toBe(true)
  await type('[id$="-outputPrice"]', '0.6')
  await clickButton('Save changes')
  expect(api.requestsTo('PUT', modelPath).map((request) => request.body)).toEqual([
    {
      context_window_tokens: model.context_window_tokens,
      max_output_tokens: null,
      default_max_output_tokens: null,
      pricing: { input_mtok: '0.15', output_mtok: '0.6' },
    },
  ])
})

it('labels the provider edit controls including AWS signing region', async () => {
  await render(
    creationApi(),
    <EditModelProviderDialog
      open
      onOpenChange={() => undefined}
      orgId={orgId}
      provider={{ ...provider, auth_kind: 'sigv4', auth_options: { region: 'us-east-1' } }}
    />,
  )
  for (const [label, value] of Object.entries({
    'Base URL': provider.base_url,
    'Endpoint path': provider.endpoint_path,
    'Total request timeout (ms)': String(provider.request_timeout_ms),
    'Idle timeout (ms)': String(provider.idle_timeout_ms),
    'AWS signing region': 'us-east-1',
  })) {
    const control = labeledControl(label)
    if (!(control instanceof HTMLInputElement)) throw new Error(`Expected input: ${label}`)
    expect(control.value).toBe(value)
  }
})
