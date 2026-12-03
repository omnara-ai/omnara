/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { type AgentConfigDefinitionAgents, createOmnaraClient } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, type ReactNode, useState } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterAll, afterEach, beforeAll, beforeEach, expect, it, vi } from 'vitest'

import { AgentConfigAgentsField } from '@/components/agents/AgentConfigAgentsField'
import { createBasicConfigSession } from '@/components/agents/useAgentBuilderForm'
import { agentBuilderToolsDefinition } from '@/components/agents/useAgentBuilderTools'
import { fakeApi, type FakeRoute, jsonResponse } from '@/test/fake-api'
import { agentConfigModel, fakeId } from '@/test/fixtures'
import { enableReactActEnvironment } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

let container: HTMLDivElement
let root: Root
let Providers: ReturnType<typeof testProviders>
let restoreActEnvironment: () => void
beforeAll(() => {
  restoreActEnvironment = enableReactActEnvironment()
})
afterAll(() => {
  restoreActEnvironment()
})
beforeEach(() => {
  Providers = testProviders([])
  container = document.createElement('div')
  document.body.append(container)
  root = createRoot(container)
})
afterEach(() => {
  act(() => {
    root.unmount()
  })
  container.remove()
})
function testProviders(routes: FakeRoute[]) {
  const api = fakeApi(routes)
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', maxRetries: 0 })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return function Providers({ children }: { children: ReactNode }) {
    return (
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      </OmnaraClientProvider>
    )
  }
}
async function renderAndFlush(node: ReactNode) {
  await act(async () => {
    root.render(<Providers>{node}</Providers>)
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

function openAddMenu() {
  const add = container.querySelector<HTMLButtonElement>('[aria-label="Add agent connection"]')
  if (!add) throw new Error('Missing add button')
  act(() => {
    add.focus()
    add.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
  })
}

function chooseAddItem(label: string) {
  openAddMenu()
  const item = [...document.querySelectorAll<HTMLElement>('[role=menuitem]')].find(
    (element) => element.textContent === label,
  )
  if (!item) throw new Error('Missing menu item: ' + label)
  act(() => {
    item.click()
  })
}

it('keeps the guide link available when the pointer leaves the info button', async () => {
  await renderAndFlush(
    <AgentConfigAgentsField orgId="org" projectId="project" onChange={vi.fn()} />,
  )
  openAddMenu()
  const info = document.querySelector<HTMLButtonElement>('[aria-label="About agent messaging"]')
  if (!info) throw new Error('Missing messaging info button')
  act(() => {
    info.click()
  })
  const link = document.querySelector<HTMLAnchorElement>('[role="dialog"] a')
  if (!link) throw new Error('Missing agent tools guide')
  act(() => {
    link.focus()
    info.dispatchEvent(new PointerEvent('pointerout', { bubbles: true, pointerType: 'mouse' }))
  })
  expect(document.querySelector('[role="menu"]')?.contains(document.activeElement)).toBe(true)
  expect(link.isConnected).toBe(true)
})

it('edits messaging recipients while preserving missing targets and YAML subagent settings', async () => {
  const id = 'agt_aaaaaaaaaaaaaaaaaaaaaaaaae'
  const missing = 'agt_aaaaaaaaaaaaaaaaaaaaaaaaai'
  const profile = 'aprf_aaaaaaaaaaaaaaaaaaaaaaaaae'
  const project = '/api/v1/orgs/org-test/projects/project-test'
  const common = {
    org_id: fakeId('org'),
    project_id: fakeId('proj'),
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
  }
  const candidate = {
    ...common,
    id: 'agt_aaaaaaaaaaaaaaaaaaaaaaaaam',
    name: 'Writer',
    state: 'active',
  }
  const self = { ...candidate, id: 'agt_aaaaaaaaaaaaaaaaaaaaaaaaaq', name: 'Myself' }
  const archived = {
    ...candidate,
    id: 'agt_aaaaaaaaaaaaaaaaaaaaaaaaau',
    name: 'Old writer',
    state: 'archived',
  }
  Providers = testProviders([
    {
      method: 'GET',
      path: project + '/agents',
      respond: ({ url }) =>
        jsonResponse({
          data:
            url.searchParams.get('include_archived') === 'true'
              ? [candidate, self, archived]
              : [candidate, self],
          next_cursor: null,
        }),
    },
    {
      method: 'GET',
      path: project + '/agents/' + id,
      respond: () =>
        jsonResponse({
          agent: { ...common, id, name: 'Reviewer', state: 'archived' },
          machine_ids: [],
          mcp_connections: [],
        }),
    },
    {
      method: 'GET',
      path: project + '/agent-profiles/' + profile,
      respond: () =>
        jsonResponse({
          ...common,
          id: profile,
          name: 'Research',
          current_config_id: fakeId('acfg'),
          current_generation: 1,
          current_config: {
            ...common,
            id: fakeId('acfg'),
            effective_definition_hash: 'hash',
            model: agentConfigModel(),
            compiled_definition: {
              instruction: 'Help',
              model: { configured_model_id: fakeId('mdl') },
            },
          },
        }),
    },
  ])
  const initial = {
    include_own_subagents: false,
    agent_ids: [id, missing],
    agent_profile_ids: [profile],
  }
  const onChange = vi.fn()
  function Form() {
    const [value, setValue] = useState<AgentConfigDefinitionAgents | undefined>(initial)
    return (
      <AgentConfigAgentsField
        orgId="org-test"
        projectId="project-test"
        currentAgentId={self.id}
        value={value}
        onChange={(next) => {
          setValue(next)
          onChange(next)
        }}
      />
    )
  }
  await renderAndFlush(<Form />)
  await waitForUI(() => {
    expect(container.textContent).toContain('Reviewer · archived')
    expect(container.textContent).toContain('Research')
    expect(container.textContent).toContain(missing)
  })
  expect(container.querySelector('h4')?.textContent).toBe('Agent messaging')
  expect(container.querySelector('ul[aria-label="Message recipients"] li')?.textContent).toBe(
    'Agents from the Research profile',
  )
  expect(container.querySelector('input[type=checkbox]')).toBeNull()
  chooseAddItem('All other agents in this project')
  expect(onChange).toHaveBeenLastCalledWith({ ...initial, all_project_agents: true })
  act(() =>
    container
      .querySelector<HTMLButtonElement>(
        '[aria-label="Remove access to All other agents in this project"]',
      )
      ?.click(),
  )
  expect(onChange).toHaveBeenLastCalledWith(initial)
  chooseAddItem('Specific agent…')
  await waitForUI(() => {
    expect(document.querySelector('[role=option]')?.textContent).toContain('Writer')
  })
  expect(document.querySelectorAll('[role=option]')).toHaveLength(1)
  act(() => document.querySelector<HTMLElement>('[role=option]')?.click())
  expect(onChange).toHaveBeenLastCalledWith({ ...initial, agent_ids: [id, missing, candidate.id] })
  act(() =>
    container.querySelector<HTMLButtonElement>('[aria-label="Remove profile Research"]')?.click(),
  )
  expect(onChange).toHaveBeenLastCalledWith({
    include_own_subagents: false,
    agent_ids: [id, missing, candidate.id],
  })
})

it.each(['yaml', 'json'] as const)(
  'roundtrips agent access and previews its tools from %s',
  (format) => {
    const definition = {
      instruction: 'Coordinate',
      tools: { send_agent_message: { enabled: false } },
      model: { provider_config: 'openai', name: 'primary' },
      agents: { include_own_subagents: false, agent_ids: ['agt_aaaaaaaaaaaaaaaaaaaaaaaaae'] },
    }
    const source =
      format === 'json'
        ? JSON.stringify(definition)
        : '# preserved\ninstruction: Coordinate\ntools: {send_agent_message: {enabled: false}}\nmodel: {provider_config: openai, name: primary}\nagents: {include_own_subagents: false, agent_ids: [agt_aaaaaaaaaaaaaaaaaaaaaaaaae]}\n'
    const session = createBasicConfigSession(source, format)
    const draft = session.initialDraft
    if (!draft) throw new Error('expected an editable source')
    expect(draft.agents).toEqual(definition.agents)
    const agents = { ...draft.agents, all_project_agents: true }
    const updated = session.apply({ ...draft, agents })
    const parsed = createBasicConfigSession(updated, format).initialDraft
    expect(parsed?.agents).toEqual(agents)
    if (!parsed) throw new Error('expected the edited source to be usable')
    const preview = agentBuilderToolsDefinition(parsed)
    expect(preview.agents).toEqual(agents)
    expect(preview.tools?.send_agent_message?.enabled).toBe(false)
    if (format === 'yaml') expect(updated).toContain('# preserved')
  },
)
