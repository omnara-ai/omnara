/** @vitest-environment happy-dom */

import { OmnaraClientProvider, useAgentConfigTools } from '@omnara/react'
import { createOmnaraClient, schemas, type ToolCatalog } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import {
  act,
  createContext,
  createRef,
  type ReactNode,
  type Ref,
  StrictMode,
  useContext,
  useImperativeHandle,
} from 'react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { Document, parse } from 'yaml'
import { z } from 'zod'

import { AgentConfigEditorFields } from '@/components/agents/AgentConfigEditor'
import { AgentConfigToolsSection } from '@/components/agents/AgentConfigToolsSection'
import { agentTemplates } from '@/components/agents/agentTemplates'
import customFixture from '@/components/agents/fixtures/inline-custom-tools.yaml?raw'
import { savePendingMcpBuilderOAuth } from '@/components/agents/pendingMcpBuilderOAuth'
import {
  createBasicConfigSession,
  useAgentBuilderForm,
} from '@/components/agents/useAgentBuilderForm'
import {
  type AgentConfigEditorState,
  useAgentConfigEditor,
} from '@/components/agents/useAgentConfigEditor'
import { useAgentDraft } from '@/components/agents/useAgentDraft'
import { ActiveOrgContext } from '@/lib/active-org-context'
import { fakeApi, type FakeRoute, jsonResponse } from '@/test/fake-api'
import { currentUserOrg } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { button, enter, field } from '@/test/secret-editor'

const scope = { orgId: 'org-test', projectId: 'project-test' }
const activeOrg = currentUserOrg({ id: scope.orgId, name: 'Example' })
const includedSource = 'instruction: Help.\nmodel: {provider_config: openai, name: primary}\n'
const dom = setupTestRoot()
let container: HTMLDivElement
let previousUrl: string
let Providers: ReturnType<typeof testProviders>
let history: ReturnType<typeof createMemoryHistory>

beforeEach(() => {
  previousUrl = window.location.href
  container = dom.container
})
afterEach(() => {
  vi.unstubAllGlobals()
  window.history.replaceState(null, '', previousUrl)
  window.sessionStorage.clear()
})

const TestContentContext = createContext<ReactNode>(null)
function TestContent() {
  return useContext(TestContentContext)
}

function testProviders(routes: FakeRoute[]) {
  const api = fakeApi([
    ...routes,
    {
      method: 'GET',
      path: '/api/v1/orgs/org-test/projects',
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1' })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  history = createMemoryHistory()
  const router = createRouter({ routeTree: createRootRoute({ component: TestContent }), history })
  return function Providers({ children }: { children: ReactNode }) {
    return (
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <ActiveOrgContext value={{ activeOrg, orgs: [], setActiveOrgId: () => undefined }}>
            <TestContentContext value={children}>
              <RouterProvider router={router} />
            </TestContentContext>
          </ActiveOrgContext>
        </QueryClientProvider>
      </OmnaraClientProvider>
    )
  }
}

async function renderAndFlush(node: ReactNode) {
  await act(async () => {
    dom.root.render(
      <Providers>
        <StrictMode>{node}</StrictMode>
      </Providers>,
    )
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

function clickLabel(label: string) {
  act(() => {
    button(label).click()
  })
}

function PreviewModeHarness() {
  const editor = useAgentConfigEditor({
    ...scope,
    source: includedSource,
    sourceFormat: 'yaml',
    canManage: true,
    preferredMode: 'builder',
    onModeChange: () => undefined,
    onDirtyChange: () => undefined,
  })
  const draft = useAgentDraft(undefined, undefined, undefined, undefined, scope)
  return (
    <>
      <button
        type="button"
        onClick={() => {
          editor.form.setInstruction('Changed instruction.')
        }}
      >
        Edit instruction
      </button>
      <button
        type="button"
        onClick={() => {
          editor.switchMode('yaml')
        }}
      >
        Editor YAML
      </button>
      <button
        type="button"
        onClick={() => {
          draft.switchMode('yaml')
        }}
      >
        Draft YAML
      </button>
      <output
        data-blocked={editor.form.problems.length > 0}
        data-pending={editor.form.toolsPending}
        data-error={editor.form.toolsError}
        data-editor-mode={editor.mode.mode}
        data-draft-mode={draft.mode.mode}
      >
        {editor.yaml}
      </output>
    </>
  )
}

it.each(['pending', 'error'])(
  'does not block saving or YAML switches on a %s preview',
  async (state) => {
    let release: (response: Response) => void = () => undefined
    const pending = new Promise<Response>((resolve) => {
      release = resolve
    })
    Providers = testProviders([
      {
        method: 'POST',
        path: '/api/v1/orgs/org-test/projects/project-test/agent-configs/tools',
        respond: () =>
          state === 'error'
            ? jsonResponse({ code: 'internal_error', message: 'Unavailable' }, 500)
            : pending.then((response) => response.clone()),
      },
    ])
    await renderAndFlush(<PreviewModeHarness />)
    await vi.waitFor(() => {
      expect(container.querySelector('output')?.getAttribute(`data-${state}`)).toBe('true')
    })
    clickLabel('Edit instruction')
    expect(container.querySelector('output')?.getAttribute('data-blocked')).toBe('false')
    clickLabel('Editor YAML')
    clickLabel('Draft YAML')
    expect(container.querySelector('output')?.getAttribute('data-editor-mode')).toBe('yaml')
    expect(container.querySelector('output')?.getAttribute('data-draft-mode')).toBe('yaml')
    expect(container.querySelector('output')?.getAttribute('data-blocked')).toBe('false')
    expect(parse(container.querySelector('output')?.textContent ?? '')).toHaveProperty(
      'instruction',
      'Changed instruction.',
    )
    await act(async () => {
      release(jsonResponse({ tools: [] }))
      await pending
    })
  },
)

function SubagentPreviewHarness({ source }: { source: string }) {
  const form = useAgentBuilderForm(createBasicConfigSession(source, 'yaml'), undefined, scope)
  return (
    <>
      {' '}
      <button
        type="button"
        onClick={() => {
          form.setSubagents(
            form.subagents.map((row) => ({
              ...row,
              instructionAppend: `${row.instructionAppend} More detail.`,
              description: 'Updated description',
              modelOverride: { provider_config: 'anthropic', name: 'another-model' },
            })),
          )
        }}
      >
        Edit subagent details
      </button>
      <button
        type="button"
        onClick={() => {
          form.setSubagents([])
        }}
      >
        Remove subagents
      </button>
      <output data-pending={form.toolsPending} data-blocked={form.problems.length > 0}>
        {form.yaml}
      </output>
    </>
  )
}

it('does not refetch tool previews for subagent instruction, description, or model edits', async () => {
  const requests: unknown[] = []
  Providers = testProviders([
    {
      method: 'POST',
      path: '/api/v1/orgs/org-test/projects/project-test/agent-configs/tools',
      respond: ({ body }) => {
        requests.push(body)
        return jsonResponse({ tools: [] })
      },
    },
  ])
  await renderAndFlush(
    <SubagentPreviewHarness
      source={`${includedSource}subagents: {worker: {type: profile, profile: helper}}\n`}
    />,
  )
  await vi.waitFor(() => {
    expect(container.querySelector('output')?.getAttribute('data-pending')).toBe('false')
  })
  const request = schemas.zResolveAgentConfigToolsRequest.parse(requests[0])
  expect(parse(z.string().parse(request.source))).toHaveProperty('subagents.worker', {
    type: 'profile',
    profile: 'helper',
  })
  clickLabel('Edit subagent details')
  clickLabel('Edit subagent details')
  expect(requests).toHaveLength(1)
  expect(parse(container.querySelector('output')?.textContent ?? '')).toHaveProperty(
    'subagents.worker.instruction.append',
    ' More detail. More detail.',
  )
})

it.each([
  ['2', true],
  ['9', false],
])('keeps max_depth %s only if valid when the last subagent is removed', async (maxDepth, kept) => {
  advancedProviders()
  await renderAndFlush(
    <SubagentPreviewHarness
      source={`${includedSource}subagents: {worker: {type: self}}\nmax_depth: ${maxDepth}\n`}
    />,
  )
  clickLabel('Remove subagents')
  const yaml = container.querySelector('output')?.textContent ?? ''
  expect(yaml.includes(`max_depth: ${maxDepth}`)).toBe(kept)
  expect(container.querySelector('output')?.getAttribute('data-blocked')).toBe('false')
})

function ToolPreviewHarness({ source }: { source: string }) {
  const query = useAgentConfigTools('org-test', 'project-test', {
    source,
    source_format: 'yaml',
  })
  return (
    <output data-status={query.status} data-fetching={query.isFetching}>
      {query.data?.tools.map((tool) => tool.name).join(',')}
    </output>
  )
}

function previewResponse(names: string[]) {
  return jsonResponse({
    tools: names.map((name) => ({
      name,
      enabled: true,
      permission: { mode: 'always_allow', parameters: {} },
    })),
  })
}

it('does not seed a new editor from another editor in the same project', async () => {
  const original = 'machine_sources: [{machine_pool_name: pool}]'
  Providers = testProviders([
    {
      method: 'POST',
      path: '/api/v1/orgs/org-test/projects/project-test/agent-configs/tools',
      respond: ({ body }) =>
        schemas.zResolveAgentConfigToolsRequest.parse(body).source === original
          ? previewResponse(['run_command'])
          : jsonResponse({ code: 'internal_error', message: 'Unavailable' }, 500),
    },
  ])
  await renderAndFlush(<ToolPreviewHarness key="first" source={original} />)
  await vi.waitFor(() => {
    expect(container.textContent).toBe('run_command')
  })
  await renderAndFlush(<ToolPreviewHarness key="second" source="tools: {}" />)
  await vi.waitFor(() => {
    expect(container.querySelector('output')?.getAttribute('data-status')).toBe('error')
  })
  expect(container.textContent).toBe('')
})

it('replaces obsolete fallback entries while retaining fetched previews and the displayed order', async () => {
  const original = 'tools: {}'
  const failed = 'machine_sources: [{machine_pool_name: pool}]'
  const updated = `${failed}\ntools: {run_command: {permission: {mode: always_ask}}}`
  const next = 'tools: {web_search: {}}'
  const requests: string[] = []
  let release: (response: Response) => void = () => undefined
  const pending = new Promise<Response>((resolve) => {
    release = resolve
  })
  let fail = true
  Providers = testProviders([
    {
      method: 'POST',
      path: '/api/v1/orgs/org-test/projects/project-test/agent-configs/tools',
      respond: ({ body }) => {
        const source = z.string().parse(schemas.zResolveAgentConfigToolsRequest.parse(body).source)
        requests.push(source)
        if (source === original) return previewResponse(['storage_read'])
        if (source === updated) return previewResponse(['storage_read', 'run_command'])
        if (source === failed && fail) {
          return jsonResponse({ code: 'internal_error', message: 'Unavailable' }, 500)
        }
        return pending.then((response) => response.clone())
      },
    },
  ])
  await renderAndFlush(<ToolPreviewHarness source={original} />)
  await vi.waitFor(() => {
    expect(container.textContent).toBe('storage_read')
  })
  await renderAndFlush(<ToolPreviewHarness source={failed} />)
  await vi.waitFor(() => {
    expect(container.querySelector('output')?.getAttribute('data-status')).toBe('error')
  })
  expect(container.textContent).toBe('storage_read')
  await renderAndFlush(<ToolPreviewHarness source={updated} />)
  await vi.waitFor(() => {
    expect(container.textContent).toBe('storage_read,run_command')
  })
  fail = false
  await renderAndFlush(<ToolPreviewHarness source={failed} />)
  expect(container.querySelector('output')?.getAttribute('data-fetching')).toBe('true')
  expect(container.textContent).toBe('storage_read,run_command')
  await renderAndFlush(<ToolPreviewHarness source={original} />)
  expect(container.textContent).toBe('storage_read')
  expect(requests.filter((source) => source === original)).toHaveLength(1)
  await renderAndFlush(<ToolPreviewHarness source={next} />)
  expect(container.querySelector('output')?.getAttribute('data-fetching')).toBe('true')
  expect(container.textContent).toBe('storage_read')
  await act(async () => {
    release(previewResponse([]))
    await pending
  })
  await vi.waitFor(() => {
    expect(container.querySelector('output')?.getAttribute('data-fetching')).toBe('false')
    expect(container.textContent).toBe('')
  })
})

function AdvancedEditorHarness({
  source,
  state,
  fullEditor,
  sourceFormat,
}: {
  source: string
  state: Ref<AgentConfigEditorState>
  fullEditor: boolean
  sourceFormat: 'yaml' | 'json'
}) {
  const editor = useAgentConfigEditor({
    ...scope,
    source,
    sourceFormat,
    canManage: true,
    preferredMode: 'builder',
    onModeChange: () => undefined,
    onDirtyChange: () => undefined,
  })
  useImperativeHandle(state, () => editor)
  return fullEditor ? (
    <AgentConfigEditorFields
      editor={editor}
      {...scope}
      yamlFieldId="test-yaml"
      yamlFieldClassName=""
    />
  ) : (
    <AgentConfigToolsSection
      catalog={customCatalog}
      form={editor.form}
      configurationDirty={editor.dirty}
    />
  )
}

const customPermissions = {
  default_permission: { mode: 'always_allow', parameters: {} },
  permission_modes: ['always_allow', 'always_ask'].map((name) => ({
    name,
    label: name,
    description: '',
    parameters_schema: {},
  })),
}
const customCatalog: ToolCatalog = {
  built_in_tools: ['web_search', 'ask_question', 'run_command'].map((name) => ({
    name,
    description: name,
    implicit: name === 'run_command',
    ...customPermissions,
  })),
  custom_tool_permissions: customPermissions,
  mcp_tool_permissions: customPermissions,
}

function advancedProviders() {
  Providers = testProviders([
    {
      method: 'POST',
      path: '/api/v1/orgs/org-test/projects/project-test/agent-configs/tools',
      respond: () => jsonResponse({ tools: [] }),
    },
  ])
}

async function renderAdvancedEditor(
  source = customFixture,
  fullEditor = false,
  sourceFormat: 'yaml' | 'json' = 'yaml',
) {
  advancedProviders()
  const state = createRef<AgentConfigEditorState>()
  const props = { source, state, fullEditor, sourceFormat }
  await renderAndFlush(<AdvancedEditorHarness {...props} />)
  return () => {
    if (!state.current) throw new Error('Missing editor')
    return state.current
  }
}

function editYaml(
  editor: () => Pick<AgentConfigEditorState, 'switchMode' | 'dispatchMode' | 'builderYaml'>,
  yaml: string,
) {
  act(() => {
    editor().switchMode('yaml')
    editor().dispatchMode({ type: 'editor-yaml-changed', yaml, builderYaml: editor().builderYaml })
  })
}

it('asks once before leaving an edited YAML configuration with a custom tool draft', async () => {
  const editor = await renderAdvancedEditor(customFixture, true)
  editYaml(editor, customFixture.replace('public example project', 'second project'))
  clickLabel('Builder')
  expect(editor().dirty).toBe(true)
  expect(editor().form.dirty).toBe(false)
  clickLabel('Edit search_records')
  await enter('Tool name', 'unsaved_name')
  const confirm = vi.fn(() => true)
  vi.stubGlobal('confirm', confirm)
  await act(async () => {
    history.push('/agents')
    await Promise.resolve()
  })
  expect(history.location.pathname).toBe('/agents')
  expect(confirm).toHaveBeenCalledTimes(1)
})

it('shows normal Builder controls and every custom tool without a whole-document warning', async () => {
  const editor = await renderAdvancedEditor(customFixture, true)
  expect(editor().showBuilder).toBe(true)
  expect(editor().compatibility).toEqual([])
  expect(container.querySelector('#agent-config-basic-instruction')).not.toBeNull()
  const customNames = Object.entries(
    schemas.zAgentConfigDefinition.parse(parse(customFixture)).tools ?? {},
  )
    .filter(([, tool]) => tool.type === 'custom')
    .map(([name]) => name)
  for (const name of customNames) {
    const rowButton = button(`Edit ${name}`)
    expect(rowButton.closest('section')?.querySelector('h3')?.textContent).toBe('Tools')
    expect(rowButton.textContent).toBe(name)
    expect(rowButton.parentElement?.textContent).toBe(`${name}Custom`)
    expect(
      container.querySelector(`[role="radiogroup"][aria-label="${name} permission"]`),
    ).not.toBeNull()
  }
})

it.each(['yaml', 'json'])(
  'stages full definitions in %s, validates, and cancels without losing configuration edits',
  async (format) => {
    const source = format === 'json' ? JSON.stringify(parse(customFixture), null, 2) : customFixture
    const editor = await renderAdvancedEditor(source)
    act(() => {
      editor().form.setInstruction('Pending instruction.')
      editor().form.setMachineSources(
        editor().form.machineSources.map((row) => ({ ...row, initialNumMachines: '-' })),
      )
      button('Edit search_records').click()
    })
    const before = editor().yaml
    const definition =
      '{"type":"custom","description":"Updated example.","input_schema":{"type":"object","properties":{"nested":{"anyOf":[{"type":"string"},{"type":"object"}],"const":9007199254740993}}}}'
    await enter(
      'Definition',
      '{"type":"custom","description":"Example.","input_schema":{"type":"array"}}',
    )
    expect(document.querySelector('[role="dialog"] [role="alert"]')).toBeNull()
    clickLabel('Save tool')
    expect(document.querySelector('[role="dialog"] [role="alert"]')?.textContent).toContain(
      'Input schema → type:',
    )
    expect(document.activeElement).toBe(field('Definition'))
    act(() => {
      field('Definition').dispatchEvent(
        new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }),
      )
    })
    expect(document.querySelector('[role="dialog"]')).not.toBeNull()
    clickLabel('Cancel')
    expect(editor().yaml).toBe(before)
    clickLabel('Edit search_records')
    await enter('Definition', definition)
    clickLabel('Save tool')
    expect(document.querySelector('[role="dialog"]')).toBeNull()
    expect(editor().form.validationIssues).toMatchObject([
      { path: ['machine_sources', '0', 'initial_num_machines'], message: 'Enter a valid number.' },
    ])
    act(() => {
      expect(editor().saveCheck.check()).toBe(false)
    })
    expect(editor().saveCheck.problems).toContain('Enter a valid number.')
    expect(parse(editor().yaml)).toHaveProperty('instruction', 'Pending instruction.')
    expect(parse(editor().yaml)).toHaveProperty(['tools', 'search_records'], parse(definition))
    act(() => {
      editor().form.setMachineSources(
        editor().form.machineSources.map((row) => ({ ...row, initialNumMachines: '1' })),
      )
    })
    expect(editor().problems).toEqual([])
    expect(parse(editor().yaml)).toHaveProperty(['tools', 'search_records'], parse(definition))
    expect(editor().yaml).toContain('9007199254740993')
  },
)

it.each(['yaml', 'json'])(
  'edits custom permissions and deletes only the chosen tool in %s',
  async (format) => {
    const fixture = customFixture.replace('Find', format === 'json' ? 'Find\u2028' : 'Find')
    const source = format === 'json' ? JSON.stringify(parse(fixture), null, 2) : fixture
    const editor = await renderAdvancedEditor(source, false, format === 'json' ? 'json' : 'yaml')
    clickLabel('Edit search_records')
    clickLabel('Save tool')
    expect(editor().yaml).toBe(source)
    const expected = z.record(z.string(), z.json()).parse(parse(source))
    const expectedTools = z.record(z.string(), z.record(z.string(), z.json())).parse(expected.tools)
    expected.tools = expectedTools
    const tool = expectedTools.search_records
    if (!tool) throw new Error('Missing custom tool')
    for (const mode of ['always_ask', 'always_allow']) {
      const permission = container.querySelector<HTMLButtonElement>(
        `[aria-label="search_records permission"] [aria-label="${mode}"]`,
      )
      expect(permission?.disabled).toBe(false)
      act(() => permission?.click())
      expect(document.querySelector('[role="dialog"]')).toBeNull()
      expect(editor().problems.length > 0).toBe(false)
      expect(parse(editor().yaml)).toHaveProperty(
        ['tools', 'search_records', 'permission', 'mode'],
        mode,
      )
      const changed = editor().form.advancedEntries.find(
        (entry) => entry.path[1] === 'search_records',
      )
      expect(parse(changed?.source ?? '')).toEqual({ ...tool, permission: { mode } })
      tool.permission = { mode }
    }
    clickLabel('Remove search_records')
    expect(document.querySelector('[role="dialog"]')).toBeNull()
    expect(editor().problems.length > 0).toBe(false)
    expect(editor().form.reservedToolNames).not.toContain('search_records')
    delete expectedTools.search_records
    expect(parse(editor().yaml)).toEqual(expected)
  },
)

it.each([includedSource, 'instruction: [', JSON.stringify(parse(includedSource))])(
  'adopts custom definitions without changing the Source editor language while typing (%#)',
  async (source) => {
    const editor = await renderAdvancedEditor(source.startsWith('{') ? includedSource : source)
    const updated = source.startsWith('{') ? JSON.stringify(parse(customFixture)) : customFixture
    editYaml(editor, updated)
    act(() => {
      editor().switchMode('builder')
    })
    expect(editor().showBuilder).toBe(true)
    expect(editor().sourceFormat).toBe('yaml')
    expect(editor().yaml).toBe(updated)
    expect(container.querySelectorAll('button[aria-label^="Edit " ]')).toHaveLength(8)
  },
)

it('keeps valid anchors editable in source and explains why Builder is unavailable', async () => {
  const source = includedSource + 'tools: {web_search: &shared {}, web_fetch: *shared}\n'
  const editor = await renderAdvancedEditor(source)
  expect(editor().mode.mode).toBe('yaml')
  expect(editor().problems.length > 0).toBe(false)
  const anchor = editor().compatibility.find((issue) => issue.path.join('.') === 'tools.web_search')
  expect(anchor?.message).toContain('YAML anchors')
  act(() => {
    editor().switchMode('builder')
  })
  expect(editor().mode.mode).toBe('yaml')
  expect(editor().yaml).toBe(source)
})

it('retains subagent limits and tools when an opaque subagent remains', async () => {
  advancedProviders()
  const source = `${includedSource}subagents: {visible: {type: self}, preserved: {type: self, extra: true}}\nmax_subagents: 4\ntools: {spawn_agent: {permission: {mode: always_ask}}}\n`
  await renderAndFlush(<SubagentPreviewHarness source={source} />)
  clickLabel('Remove subagents')
  const yaml = container.querySelector('output')?.textContent ?? ''
  expect(parse(yaml)).toHaveProperty('max_subagents', 4)
  expect(parse(yaml)).toHaveProperty(['tools', 'spawn_agent', 'permission', 'mode'], 'always_ask')
  expect(parse(yaml)).toHaveProperty(['subagents', 'preserved', 'extra'], true)
  expect(container.querySelector('output')?.getAttribute('data-blocked')).toBe('false')
})

it.each([false, true])(
  'restores the editor OAuth baseline and guards conflicts (%s)',
  async (conflict) => {
    const pendingSource =
      customFixture +
      'extension: pending-source\nmcp: {docs: {url: "https://example.test/mcp", auth: {type: oauth, secret_id: old-secret}}}\n'
    const baseline = createBasicConfigSession(pendingSource, 'yaml').initialDraft
    const server = baseline?.mcpServers[0]
    if (!baseline || !server) throw new Error('Missing fixture draft')
    savePendingMcpBuilderOAuth({
      returnPath: window.location.pathname,
      serverId: server.id,
      agentName: null,
      draft: { ...baseline, savedSource: customFixture, instruction: 'Pending edit.' },
    })
    window.history.replaceState(
      null,
      '',
      `?mcp_oauth=success&secret_id=example-secret&conflict=${String(conflict)}`,
    )
    const source = customFixture + (conflict ? 'extension: newer-value\n' : '')
    const editor = await renderAdvancedEditor(source)
    act(() => {
      expect(editor().saveCheck.check()).toBe(!conflict)
    })
    expect(
      editor().compatibility.some((issue) =>
        issue.message.includes('changed during OAuth authorization'),
      ),
    ).toBe(conflict)
    expect(parse(editor().yaml)).toHaveProperty(
      'tools',
      schemas.zAgentConfigDefinition.parse(parse(customFixture)).tools,
    )
    expect(parse(editor().yaml)).toMatchObject({
      instruction: 'Pending edit.',
      extension: 'pending-source',
      mcp: { docs: { auth: { secret_id: 'example-secret' } } },
    })
    const discarded = await renderAdvancedEditor(source)
    expect(discarded()).toMatchObject({ yaml: source, dirty: false, problems: [] })
  },
)

function TemplateDraftHarness({ state }: { state: Ref<ReturnType<typeof useAgentDraft>> }) {
  const draft = useAgentDraft(undefined, undefined, undefined, undefined, scope)
  useImperativeHandle(state, () => draft)
  return null
}

it.each(['yaml', 'oauth'])(
  'replaces the source document when a template is applied after %s restoration',
  async (mode) => {
    advancedProviders()
    const source = customFixture + 'extension: retained-until-template\n'
    if (mode === 'oauth') {
      const draft = createBasicConfigSession(source, 'yaml').initialDraft
      if (!draft) throw new Error('Missing fixture draft')
      savePendingMcpBuilderOAuth({
        returnPath: window.location.pathname,
        serverId: 'example-server',
        agentName: null,
        draft,
      })
      window.history.replaceState(
        null,
        '',
        '?mcp_oauth=success&secret_id=example-secret&case=template',
      )
    }
    const state = createRef<ReturnType<typeof useAgentDraft>>()
    await renderAndFlush(<TemplateDraftHarness state={state} />)
    const draft = () => {
      if (!state.current) throw new Error('Missing draft')
      return state.current
    }
    if (mode === 'yaml') {
      editYaml(draft, source)
      act(() => {
        draft().switchMode('builder')
      })
    }
    expect(draft().yaml).toContain('search_records')
    const template = agentTemplates[0]
    if (!template) throw new Error('Missing template')
    act(() => {
      draft().applyTemplate(template)
    })
    expect(draft().mode.mode).toBe('builder')
    expect(draft().form.advancedEntries).toEqual([])
    expect(draft().yaml).not.toContain('search_records')
    expect(draft().yaml).not.toContain('retained-until-template')
    expect(parse(draft().yaml)).toHaveProperty('instruction', template.instruction)
  },
)

async function openCustomToolDialog() {
  await act(async () => {
    button('Add tools').dispatchEvent(
      new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }),
    )
    await Promise.resolve()
  })
  const option = [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].at(-1)
  expect(option?.textContent).toBe('Custom tool')
  act(() => {
    option?.click()
  })
}

it.each(['yaml', 'json', 'inline-yaml'])(
  'adds a custom tool in %s from Tools plus and leaves cancelled drafts untouched',
  async (format) => {
    const source =
      format === 'json'
        ? JSON.stringify(parse(customFixture), null, 2)
        : format === 'inline-yaml'
          ? new Document(parse(customFixture)).toString({ collectionStyle: 'flow' })
          : customFixture
    const editor = await renderAdvancedEditor(source, false, format === 'json' ? 'json' : 'yaml')
    await openCustomToolDialog()
    const template = field('Definition').value
    expect(parse(template)).toHaveProperty('type', 'custom')
    expect(template.startsWith('{')).toBe(format === 'json')
    await enter('Tool name', 'cancelled_tool')
    clickLabel('Cancel')
    expect(editor().yaml).toBe(source)
    expect(editor().dirty).toBe(false)
    await openCustomToolDialog()
    const definition = 'type: custom\ndescription: New example.\ninput_schema: {type: object}\n'
    await enter('Tool name', 'new_tool')
    await enter('Definition', definition)
    expect(document.querySelector('[role="dialog"] [role="alert"]')).toBeNull()
    if (format === 'json') {
      clickLabel('Add custom tool')
      expect(document.querySelector('[role="dialog"] [role="alert"]')?.textContent).toContain(
        'Enter valid JSON',
      )
      expect(editor().yaml).toBe(source)
      await enter('Definition', JSON.stringify(parse(definition)))
    }
    await enter('Tool name', 'search_records')
    clickLabel('Add custom tool')
    expect(document.activeElement).toBe(field('Tool name'))
    await enter('Tool name', 'new_tool')
    clickLabel('Add custom tool')
    expect(parse(editor().yaml)).toHaveProperty(['tools', 'new_tool'], parse(definition))
    const customRows = container.querySelectorAll('button[aria-label^="Edit "]')
    expect(customRows[customRows.length - 1]?.textContent).toBe('new_tool')
    clickLabel('Remove new_tool')
    expect(editor().yaml).toBe(source)
    expect(editor().dirty).toBe(false)
  },
)

it('renames the only custom tool, rejects occupied names, and can restore its name', async () => {
  const source = `${includedSource}tools: {search_records: {type: custom, description: Search., input_schema: {type: object}}}\n`
  const editor = await renderAdvancedEditor(source)
  const original = schemas.zAgentConfigDefinition.parse(parse(editor().yaml)).tools?.search_records
  clickLabel('Edit search_records')
  await enter('Tool name', 'tool_search')
  clickLabel('Save tool')
  expect(document.activeElement).toBe(field('Tool name'))
  await enter('Tool name', 'run_command')
  clickLabel('Save tool')
  expect(parse(editor().yaml)).toHaveProperty('tools', { run_command: original })
  clickLabel('Edit run_command')
  await enter('Tool name', 'search_records')
  clickLabel('Save tool')
  expect(editor().yaml).toBe(source)
})
