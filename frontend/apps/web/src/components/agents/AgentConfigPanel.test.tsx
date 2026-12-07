/** @vitest-environment happy-dom */

import { type Agent, type AgentConfig, type ToolCatalog } from '@omnara/sdk'
import {
  getToolCatalogQueryKey,
  listModelProviderConfigsInfiniteQueryKey,
} from '@omnara/sdk/tanstack'
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import {
  act,
  type ComponentProps,
  createContext,
  createRef,
  type ReactNode,
  useContext,
} from 'react'
import { createRoot } from 'react-dom/client'
import { beforeAll, expect, it, vi } from 'vitest'

import { AgentCompiledConfig } from '@/components/agents/AgentCompiledConfig'
import { AgentConfigPanel } from '@/components/agents/AgentConfigPanel'
import { capturePage, SnapshotChanged } from '@/components/dashboard-actions/page-view'
import { ActiveOrgContext } from '@/lib/active-org-context'
import {
  savePendingMcpSecretGrants,
  takePendingMcpSecretGrants,
} from '@/lib/pending-mcp-secret-grants'
import { fakeApi, jsonResponse } from '@/test/fake-api'
import {
  agentConfigModel,
  currentUserOrg,
  fakeId,
  integration,
  projectModelGrant,
} from '@/test/fixtures'
import { renderIntegration } from '@/test/integration-render'
import { enableReactActEnvironment, setupTestRoot } from '@/test/react-act'
import { button, enter, waitForUI } from '@/test/secret-editor'

const dom = setupTestRoot()

it('keeps the saved compiled view separate from an unsaved form', async () => {
  const { root, container } = dom
  const onSubmit = vi.fn((event: React.SyntheticEvent) => {
    event.preventDefault()
  })
  const definition: AgentConfig['compiled_definition'] = {
    instruction: 'Saved instruction.',
    model: { configured_model_id: fakeId('mdl') },
    tools: {
      storage_read: { enabled: true, permission: { mode: 'always_allow', parameters: {} } },
    },
  }
  act(() => {
    root.render(
      <form onSubmit={onSubmit}>
        <textarea aria-label="Draft" defaultValue="Unsaved instruction." />
        <AgentCompiledConfig definition={definition} />
      </form>,
    )
  })
  expect(container.querySelector('pre')).toBeNull()
  const draft = container.querySelector('textarea')
  const trigger = container.querySelector<HTMLButtonElement>('[data-slot="collapsible-trigger"]')
  expect(trigger?.textContent).toBe('Compiled config (saved)')
  expect(trigger?.getAttribute('aria-expanded')).toBe('false')
  act(() => {
    trigger?.click()
  })
  await vi.waitFor(() => {
    expect(JSON.parse(container.querySelector('pre')?.textContent ?? '')).toEqual(definition)
  })
  expect(container.querySelector('textarea')).toBe(draft)
  expect(draft?.value).toBe('Unsaved instruction.')
  expect(onSubmit).not.toHaveBeenCalled()
  act(() => {
    trigger?.click()
  })
  expect(trigger?.getAttribute('aria-expanded')).toBe('false')
  expect(draft?.value).toBe('Unsaved instruction.')
  expect(onSubmit).not.toHaveBeenCalled()
})

it.each([false, true])(
  'opens the editor from the generated source of a launched agent (subagent: %s)',
  async (subagent) => {
    const restore = enableReactActEnvironment()
    const container = document.createElement('div')
    document.body.append(container)
    const root = createRoot(container)
    const orgId = fakeId('org')
    const projectId = fakeId('proj')
    const configId = fakeId('acfg')
    const dirty = createRef<boolean>()
    const agent: Agent = {
      id: fakeId('agt'),
      org_id: orgId,
      project_id: projectId,
      name: 'Launched',
      state: 'active',
      parent_agent_id: subagent ? fakeId('agt') : undefined,
      current_config_id: configId,
      created_at: '2026-09-16T00:00:00Z',
      updated_at: '2026-09-16T00:00:00Z',
    }
    const config: AgentConfig = {
      id: configId,
      org_id: orgId,
      project_id: projectId,
      created_at: '2026-09-16T00:00:00Z',
      effective_definition_hash: 'hash',
      model: agentConfigModel(),
      compiled_definition: {
        instruction: 'Help with tickets.',
        model: { configured_model_id: fakeId('mdl') },
      },
    }
    const configPath = `/api/v1/orgs/${orgId}/projects/${projectId}/agent-configs/${configId}`
    const api = fakeApi([
      { method: 'GET', path: configPath, respond: () => Response.json(config) },
      {
        method: 'GET',
        path: `${configPath}/generated-source`,
        respond: () =>
          api.requestsTo('GET', `${configPath}/generated-source`).length === 1
            ? jsonResponse({ code: 'unavailable', message: 'Try again.' }, 503)
            : Response.json({
                source:
                  'instruction: Help with tickets.\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n',
              }),
      },
    ])
    try {
      const { cache } = renderIntegration(
        root,
        api,
        <AgentConfigPanel
          orgId={orgId}
          projectId={projectId}
          agent={agent}
          managed={false}
          canManage={false}
          onClose={vi.fn()}
          dirtyRef={dirty}
        />,
      )
      await vi.waitFor(() => {
        expect(container.textContent).toContain('Couldn’t load the agent config.')
      })
      act(() => {
        ;[...container.querySelectorAll('button')]
          .find((button) => button.textContent === 'Retry')
          ?.click()
      })
      await vi.waitFor(() => {
        expect(container.querySelector('form')).not.toBeNull()
      })
      expect(api.requestsTo('GET', `${configPath}/generated-source`)).toHaveLength(2)
      expect(container.querySelector('#agent-config-model')).toBeNull()
      expect(button('Cancel editing')).toBeDefined()
      expect(dirty.current).toBe(false)
      cache.clear()
    } finally {
      act(() => {
        root.unmount()
      })
      container.remove()
      restore()
    }
  },
)

const PanelContext = createContext<ReactNode>(null)
function Panel() {
  return useContext(PanelContext)
}
const router = createRouter({
  routeTree: createRootRoute({ component: Panel }),
  history: createMemoryHistory(),
})
beforeAll(async () => {
  await router.load()
})
const org = currentUserOrg()
const orgId = org.id
const projectId = fakeId('proj')
const projectPath = `/api/v1/orgs/${orgId}/projects/${projectId}`
const editPath = `${projectPath}/agent-configs/edit`
const allow = { mode: 'always_allow', parameters: {} }
const modes = [
  { name: 'always_allow', label: 'Always allow', description: '', parameters_schema: {} },
]
const permissions = { default_permission: allow, permission_modes: modes }
const catalog: ToolCatalog = {
  built_in_tools: [
    { name: 'web_fetch', description: '', ...permissions },
    { name: 'storage_read', description: '', implicit: true, ...permissions },
    { name: 'tool_search', description: '', implicit: true, ...permissions },
  ],
  custom_tool_permissions: permissions,
  mcp_tool_permissions: permissions,
}
const toolModel = projectModelGrant()
const alternate = projectModelGrant({ id: `mdl_${'e'.repeat(26)}`, name: 'alternate-model' })
const plainModel = projectModelGrant({
  id: `mdl_${'b'.repeat(26)}`,
  name: 'plain-model',
  supports_tools: false,
})

function assistantConfig(key: string, name: string, instruction: string): AgentConfig {
  const id = `acfg_${key.repeat(26)}`
  const modelId = `mdl_${key.repeat(26)}`
  return {
    id,
    org_id: orgId,
    project_id: projectId,
    created_at: '2026-09-16T00:00:00Z',
    effective_definition_hash: id,
    source: `instruction: ${instruction}
model:
  provider_config: openrouter
  name: ${name}
tools:
  dashboard_click:
    type: custom
    description: Click a visible dashboard control.
    code_mode: false
    timeout_seconds: 5
    input_schema:
      type: object
      properties:
        target: {type: string}
      required: [target]
      additionalProperties: false
  web_fetch:
    code_mode: false
    permission: {mode: always_allow}
  tool_search:
    enabled: false
`,
    source_format: 'yaml',
    model: agentConfigModel({
      configured_model_id: modelId,
      provider_config: 'openrouter',
      name,
    }),
    compiled_definition: {
      instruction,
      model: { configured_model_id: modelId },
      tools: {
        dashboard_click: {
          enabled: true,
          type: 'custom',
          permission: allow,
          description: 'Click a visible dashboard control.',
        },
        storage_read: { enabled: true, type: 'built_in', permission: allow },
        tool_search: { enabled: false, type: 'built_in', permission: allow },
        web_fetch: { enabled: true, type: 'built_in', code_mode: false, permission: allow },
      },
    },
  }
}
const saved = assistantConfig('c', 'saved-model', 'Help with Omnara.')
const upgraded = assistantConfig('d', 'upgraded-model', 'Help with Omnara 2.')
const withSelectedModel = assistantConfig('a', toolModel.model.name, 'Help with Omnara 3.')

function panelFor(
  config: AgentConfig,
  props: Pick<
    ComponentProps<typeof AgentConfigPanel>,
    'managed' | 'canManage' | 'onClose' | 'dirtyRef'
  >,
  state: Agent['state'] = 'active',
) {
  return (
    <ActiveOrgContext.Provider
      value={{ orgs: [org], activeOrg: org, setActiveOrgId: () => undefined }}
    >
      <PanelContext
        value={
          <AgentConfigPanel
            orgId={orgId}
            projectId={projectId}
            agent={{
              id: fakeId('agt'),
              org_id: orgId,
              project_id: projectId,
              name: 'Omnara assistant',
              state,
              current_config_id: config.id,
              created_at: config.created_at,
              updated_at: config.created_at,
            }}
            {...props}
          />
        }
      >
        <RouterProvider router={router} />
      </PanelContext>
    </ActiveOrgContext.Provider>
  )
}

async function renderAssistant(
  canManage: boolean,
  state: Agent['state'] = 'active',
  toolCatalog: ToolCatalog | null = catalog,
  initialConfig = saved,
) {
  const server = {
    edit: { status: 'failed', error: 'Model grant changed' },
    grantPages: [[plainModel, toolModel, alternate]],
    failing: '',
    held: Promise.resolve(),
  }
  const api = fakeApi([
    ...[initialConfig, upgraded, withSelectedModel].map((config) => ({
      method: 'GET',
      path: `${projectPath}/agent-configs/${config.id}`,
      respond: () =>
        server.failing === config.id
          ? jsonResponse({ code: 'unavailable', message: 'Try again.' }, 503)
          : Response.json(config),
    })),
    {
      method: 'GET',
      path: '/api/v1/tool-catalog',
      respond: () =>
        toolCatalog
          ? Response.json(toolCatalog)
          : jsonResponse({ code: 'unavailable', message: 'Try again.' }, 503),
    },
    {
      method: 'GET',
      path: `${projectPath}/integrations`,
      respond: () =>
        Response.json({
          data: [integration({ integration_kind: 'github_pr' })],
          next_cursor: null,
        }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `${projectPath}/model-grants`,
      respond: ({ url }) => {
        const page = Number(url.searchParams.get('cursor') ?? 0)
        return jsonResponse({
          data: server.grantPages[page] ?? [],
          next_cursor: page + 1 < server.grantPages.length ? String(page + 1) : null,
        })
      },
    },
    {
      method: 'POST',
      path: editPath,
      respond: async () => {
        await server.held
        const target = { type: 'agent', agent_id: fakeId('agt') }
        return jsonResponse({ data: [{ target, ...server.edit }] })
      },
    },
  ])
  const onClose = vi.fn()
  const dirty = createRef<boolean>()
  const panel = (config: AgentConfig, canManage: boolean) =>
    panelFor(config, { managed: true, canManage, onClose, dirtyRef: dirty }, state)
  const { cache, client, rerender } = renderIntegration(
    dom.root,
    api,
    panel(initialConfig, canManage),
  )
  await waitForUI(() => {
    expect(instructions()).toMatchObject({ readOnly: true, value: 'Help with Omnara.' })
    expect(cache.getQueryState(getToolCatalogQueryKey({ client }))?.status).toBe(
      toolCatalog ? 'success' : 'error',
    )
    if (toolCatalog) expect(button('Built-in tools').getAttribute('aria-expanded')).toBe('false')
  })
  expect(dom.container.querySelectorAll('h2, #agent-config-model')).toHaveLength(2)
  return {
    api,
    cache,
    client,
    server,
    onClose,
    dirty,
    rerender: (config: AgentConfig | null, canManage = true) => {
      rerender(config && panel(config, canManage))
    },
  }
}

function click(name: string) {
  act(() => {
    button(name).click()
  })
}

const buttons = () => [...dom.container.querySelectorAll('button')].map((item) => item.textContent)
const model = () => dom.container.querySelector<HTMLButtonElement>('#agent-config-model')
const instructions = () =>
  dom.container.querySelector<HTMLTextAreaElement>('#agent-config-basic-instruction')
const toolRows = () =>
  [...dom.container.querySelectorAll('[role="radiogroup"]')].map(
    (row) =>
      `${row.getAttribute('aria-label')?.replace(' permission', '') ?? ''}: ${row.querySelector('[aria-checked="true"]')?.getAttribute('aria-label') ?? ''}`,
  )
const unlocked = () =>
  [
    ...dom.container.querySelectorAll<HTMLButtonElement | HTMLTextAreaElement>(
      'button, textarea, input:not([aria-hidden])',
    ),
  ]
    .filter(
      (control) =>
        !control.disabled &&
        !('readOnly' in control && control.readOnly) &&
        control.closest('fieldset[disabled]') === null,
    )
    .map((control) => control.getAttribute('aria-label') ?? control.textContent)

async function selectToolModel(name = toolModel.model.name) {
  act(() => {
    model()?.click()
  })
  const options = () => [...document.querySelectorAll<HTMLElement>('[role="option"]')]
  await waitForUI(() => {
    const labels = options().map((option) => option.textContent)
    expect(labels.sort()).toEqual([
      'alternate-modelopenrouter— per 1M tokens',
      'tool-modelopenrouter— per 1M tokens',
    ])
  })
  const choice = options().find((option) => option.textContent.startsWith(name))
  act(() => {
    choice?.click()
  })
  await waitForUI(() => {
    expect(button('Save model').disabled).toBe(false)
  })
}

it('saves only the model of a managed assistant, from the Builder', async ({ onTestFinished }) => {
  const { api, server, onClose } = await renderAssistant(true)
  expect(unlocked()).toEqual([
    'Builder',
    'YAML',
    'saved-model · openrouter',
    'About web_fetch',
    'About dashboard_click',
    'Built-in tools',
    'Advanced',
    'Close',
  ])
  await selectToolModel()

  const layout = vi
    .spyOn(Element.prototype, 'getBoundingClientRect')
    .mockReturnValue(new DOMRect(0, 0, 10, 10))
  onTestFinished(() => {
    layout.mockRestore()
  })
  const page = capturePage(() => '/')
  const save = /^button "Save model".+$/m.exec(page.outline)?.[0] ?? ''
  expect(page.resolve(save, 'point')).toBe(button('Save model'))
  await selectToolModel(alternate.model.name)
  expect(() => page.resolve(save, 'point')).toThrow(SnapshotChanged)

  click('YAML')
  expect(dom.container.textContent).toContain('Config (YAML)')
  expect(button('Compiled config (saved)')).toBeDefined()
  expect(buttons()).not.toContain('Save model')
  click('Builder')
  expect(model()?.textContent).toContain(alternate.model.name)

  vi.stubGlobal('confirm', () => false)
  click('Close')
  vi.unstubAllGlobals()
  expect(onClose).not.toHaveBeenCalled()

  click('Save model')
  await waitForUI(() => {
    expect(dom.container.querySelector('[role="alert"]')?.textContent).toBe('Model grant changed')
  })
  expect(onClose).not.toHaveBeenCalled()
  server.edit.status = 'updated'
  click('Save model')
  await waitForUI(() => {
    expect(onClose).toHaveBeenCalledOnce()
  })
  const writes = api.requests.filter((request) => request.method !== 'GET')
  expect(writes.map(({ url }) => url.pathname)).toEqual([editPath, editPath])
  expect(writes[1]?.body).toEqual({
    targets: [{ type: 'agent', agent_id: fakeId('agt') }],
    edits: [
      { type: 'set', path: '/model/provider_config', value: 'openrouter' },
      { type: 'set', path: '/model/name', value: alternate.model.name },
    ],
  })
})

it('shows pricing for the saved model on a later grant page before any edit', async () => {
  const { dirty, rerender, server } = await renderAssistant(false)
  server.grantPages = [
    [toolModel],
    [projectModelGrant({ id: saved.model.configured_model_id, name: saved.model.name })],
  ]
  rerender(saved, true)
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('per 1M tokens')
  })
  expect(button('Save model').disabled).toBe(true)
  expect(dirty.current).toBe(false)
})

it('finds the selected model across grant pages and saves its current name', async () => {
  const { api, cache, dirty, onClose, server } = await renderAssistant(true)
  await selectToolModel()
  server.edit.status = 'updated'
  server.grantPages = [
    [projectModelGrant({ id: `mdl_${'e'.repeat(26)}`, name: toolModel.model.name })],
    [plainModel],
    [projectModelGrant({ name: 'renamed-model' })],
  ]
  await cache.invalidateQueries()
  await waitForUI(() => {
    expect(model()?.textContent).toContain('renamed-model')
    expect(button('Save model').disabled).toBe(false)
  })
  click('Save model')
  await waitForUI(() => {
    expect(onClose).toHaveBeenCalledOnce()
  })
  expect(api.requestsTo('POST', editPath)[0]?.body).toMatchObject({
    edits: [{}, { value: 'renamed-model' }],
  })

  server.grantPages = [[plainModel]]
  await cache.invalidateQueries()
  await waitForUI(() => {
    expect(model()?.textContent).toContain('saved-model')
  })
  expect(button('Save model').disabled).toBe(true)
  expect(dirty.current).toBe(false)
  server.grantPages = [[toolModel]]
  await cache.invalidateQueries()
  act(() => {
    model()?.click()
  })
  await waitForUI(() => {
    expect(document.querySelector('[role="option"]')?.textContent).toContain('tool-model')
  })
  expect(model()?.textContent).toContain('saved-model')
  expect(button('Save model').disabled).toBe(true)
})

it('leaves a reopened panel open when an earlier save lands', async () => {
  const { cache, onClose, rerender, server } = await renderAssistant(true)
  await selectToolModel()
  server.edit.status = 'updated'
  let release!: () => void
  server.held = new Promise((resolve) => {
    release = resolve
  })
  click('Save model')
  rerender(null)
  rerender(saved)
  expect(cache.isMutating()).toBe(1)
  release()
  await waitForUI(() => {
    expect(cache.isMutating()).toBe(0)
  })
  expect(onClose).not.toHaveBeenCalled()
})

it('preserves a reopened ordinary editor when the previous save finishes', async () => {
  const agentID = fakeId('agt')
  const updatePath = `${projectPath}/agents/${agentID}/config`
  let resolve!: (response: Response) => void
  const pending = new Promise<Response>((finish) => {
    resolve = finish
  })
  const api = fakeApi([
    {
      method: 'GET',
      path: `${projectPath}/agent-configs/${withSelectedModel.id}`,
      respond: () => Response.json(withSelectedModel),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `${projectPath}/model-grants`,
      respond: () => Response.json({ data: [toolModel], next_cursor: null }),
    },
    {
      method: 'POST',
      path: updatePath,
      respond: () =>
        api.requestsTo('POST', updatePath).length === 1
          ? pending
          : jsonResponse({ code: 'conflict', message: 'Config changed.' }, 409),
    },
  ])
  const onClose = vi.fn()
  const panel = panelFor(withSelectedModel, {
    managed: false,
    canManage: true,
    dirtyRef: createRef(),
    onClose,
  })
  const { cache, rerender } = renderIntegration(dom.root, api, panel)
  await waitForUI(() => {
    expect(instructions()?.readOnly).toBe(false)
  })
  await enter('Instructions *', 'First draft.')
  click('Save config')
  await waitForUI(() => {
    expect(api.requestsTo('POST', updatePath)).toHaveLength(1)
  })
  rerender(null)
  rerender(panel)
  await enter('Instructions *', 'New draft.')
  resolve(
    Response.json({
      agent_config: upgraded,
      agent_input: {
        id: fakeId('ain'),
        agent_id: agentID,
        input_kind: 'config_change',
        state: 'received',
        delivery_mode: 'immediate',
        queued_at: upgraded.created_at,
      },
      event_id: fakeId('evt'),
    }),
  )
  await waitForUI(() => {
    expect(cache.getMutationCache().getAll()[0]?.state.status).toBe('success')
  })
  expect(onClose).not.toHaveBeenCalled()
  click('Save config')
  await waitForUI(() => {
    expect(dom.container.textContent).toContain(
      'The agent’s configuration changed while you were editing.',
    )
  })
  expect(onClose).not.toHaveBeenCalled()
  expect(instructions()?.value).toBe('New draft.')
})

it('keeps a model selection while the current config is read again', async () => {
  const { dirty, onClose, rerender, server } = await renderAssistant(true)
  await selectToolModel()

  server.failing = upgraded.id
  rerender(upgraded)
  await waitForUI(() => {
    expect(dom.container.textContent).toBe(
      'Agent configurationCouldn’t load the agent config.RetryCancel editing',
    )
  })
  expect(dirty.current).toBe(true)
  vi.stubGlobal('confirm', () => false)
  click('Cancel editing')
  vi.unstubAllGlobals()
  expect(onClose).not.toHaveBeenCalled()
  server.failing = ''
  click('Retry')
  await waitForUI(() => {
    expect(instructions()?.value).toBe('Help with Omnara 2.')
  })
  expect(model()?.textContent).toContain('tool-model')
  expect(button('Save model').disabled).toBe(false)
  expect(dirty.current).toBe(true)

  rerender(withSelectedModel)
  await waitForUI(() => {
    expect(button('Save model').disabled).toBe(true)
  })
  expect(dirty.current).toBe(false)
  rerender(upgraded)
  await waitForUI(() => {
    expect(model()?.textContent).toContain('upgraded-model')
  })
  expect(button('Save model').disabled).toBe(true)

  await selectToolModel()
  rerender(upgraded, false)
  expect(model()).toMatchObject({ disabled: true, textContent: 'upgraded-model · openrouter' })
  expect(buttons()).not.toContain('Save model')
  expect(dirty.current).toBe(false)
  rerender(upgraded)
  expect(button('Save model').disabled).toBe(true)
})

it.each([
  { canManage: false, state: 'active' },
  { canManage: true, state: 'archived' },
] as const)(
  'shows a managed assistant without editing (manager: $canManage, $state)',
  async ({ canManage, state }) => {
    const { api, cache, client, onClose, rerender } = await renderAssistant(canManage, state)
    rerender(null)
    cache.setQueryData(
      listModelProviderConfigsInfiniteQueryKey({
        client,
        path: { orgID: orgId },
        query: { limit: 100 },
      }),
      {
        pages: [{ data: [{ id: fakeId('mpc'), management_kind: 'cluster' }], next_cursor: 'more' }],
        pageParams: [{ path: { orgID: orgId } }],
      },
    )
    rerender(saved, canManage)
    click('Advanced')
    await waitForUI(() => {
      expect(button('Advanced').getAttribute('aria-expanded')).toBe('true')
      expect(
        dom.container.querySelector('#agent-config-git-credentials')?.closest('fieldset')?.disabled,
      ).toBe(true)
    })
    expect(model()).toMatchObject({ disabled: true, textContent: 'saved-model · openrouter' })
    expect(unlocked()).toEqual([
      'Builder',
      'YAML',
      'About web_fetch',
      'About dashboard_click',
      'Built-in tools',
      'Advanced',
      'Close',
    ])
    click('Advanced')
    expect(button('Advanced').getAttribute('aria-expanded')).toBe('false')
    expect(button('Remove dashboard_click').disabled).toBe(true)
    click('Built-in tools')
    await waitForUI(() => {
      expect(toolRows()).toEqual([
        'web_fetch: Always allow',
        'dashboard_click: Always allow',
        'storage_read: Always allow',
        'tool_search: Disabled',
      ])
    })
    click('Built-in tools')
    await waitForUI(() => {
      expect(toolRows()).toHaveLength(2)
    })
    click('Close')
    expect(onClose).toHaveBeenCalledOnce()
    expect(api.requests.map(({ method, url }) => `${method} ${url.pathname}`).sort()).toEqual([
      `GET /api/v1/orgs/${orgId}/projects`,
      `GET ${projectPath}/agent-configs/${saved.id}`,
      `GET ${projectPath}/integrations`,
      'GET /api/v1/tool-catalog',
    ])
  },
)

it.each([
  { condition: 'unavailable', toolCatalog: null },
  {
    condition: 'missing the saved custom permission mode',
    toolCatalog: {
      ...catalog,
      custom_tool_permissions: {
        ...permissions,
        permission_modes: [
          { name: 'always_ask', label: 'Always ask', description: '', parameters_schema: {} },
        ],
      },
    },
  },
])('shows the compiled tools when the catalog is $condition', async ({ toolCatalog }) => {
  const { api } = await renderAssistant(false, 'active', toolCatalog, {
    ...saved,
    source: saved.source?.replace('  dashboard_click:', '  source_only_custom:'),
  })
  if (toolCatalog) {
    expect(button('Always ask')).toBeDefined()
    click('Built-in tools')
  }
  await waitForUI(() => {
    expect(toolRows().sort()).toEqual([
      'dashboard_click: Always allow',
      'storage_read: Always allow',
      'tool_search: Disabled',
      'web_fetch: Always allow',
    ])
  })
  expect(unlocked().filter((name) => !name.startsWith('About '))).toEqual([
    'Builder',
    'YAML',
    ...(toolCatalog ? ['Built-in tools'] : []),
    'Advanced',
    'Close',
  ])
  expect(api.requestsTo('GET', '/api/v1/tool-catalog')).toHaveLength(1)
})

it('leaves a pending MCP sign-in for an editable Builder', async () => {
  const previous = window.location.href
  savePendingMcpSecretGrants(orgId, [projectId])
  window.history.replaceState(null, '', '?mcp_oauth=success&secret_id=sec_a')
  try {
    const { api } = await renderAssistant(true)
    expect(document.body.textContent).not.toContain('MCP secret connected')
    expect(api.requests.filter((request) => request.method !== 'GET')).toEqual([])
    expect(takePendingMcpSecretGrants(orgId)).toEqual([projectId])
  } finally {
    window.history.replaceState(null, '', previous)
    window.sessionStorage.clear()
  }
})
