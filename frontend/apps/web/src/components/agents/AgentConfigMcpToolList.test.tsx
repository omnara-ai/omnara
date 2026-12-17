/** @vitest-environment happy-dom */
import type { ToolPermissionProfile } from '@omnara/sdk'
import { act, useState } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterAll, afterEach, beforeAll, beforeEach, expect, it, vi } from 'vitest'

import { AgentConfigMcpToolList } from '@/components/agents/AgentConfigMcpToolList'
import type { BasicMcpTool } from '@/components/agents/useAgentBuilderForm'
import { enableReactActEnvironment } from '@/test/react-act'

const profile: ToolPermissionProfile = {
  default_permission: { mode: 'always_ask', parameters: {} },
  permission_modes: ['always_allow', 'always_ask', 'always_deny'].map((name) => ({
    name,
    label: name,
    description: name,
    parameters_schema: {},
  })),
}

let container: HTMLDivElement
let root: Root
let restoreActEnvironment: () => void
const onTool = vi.fn<(tool: BasicMcpTool) => void>()

beforeAll(() => {
  restoreActEnvironment = enableReactActEnvironment()
})

afterAll(() => {
  restoreActEnvironment()
})

beforeEach(() => {
  container = document.createElement('div')
  document.body.append(container)
  root = createRoot(container)
})

afterEach(() => {
  onTool.mockClear()
  act(() => {
    root.unmount()
  })
  container.remove()
})

function Harness({ initial }: { initial: BasicMcpTool }) {
  const [current, setCurrent] = useState<BasicMcpTool>(initial)
  return (
    <AgentConfigMcpToolList
      rows={[{ name: current.name, discovered: true, tool: current }]}
      empty={null}
      showRemove={false}
      permissionProfile={profile}
      defaultPermissionMode="always_deny"
      serverAvailability="enabled"
      onToolChange={(_, patch) => {
        const next = { ...current, ...patch }
        onTool(next)
        setCurrent(next)
      }}
      onToolRemove={vi.fn()}
    />
  )
}

function permissionOption(label: string) {
  return container.querySelector<HTMLButtonElement>(
    `[aria-label="search permission"] [aria-label="${label}"]`,
  )
}

function choosePermission(label: string) {
  const option = permissionOption(label)
  if (option == null) throw new Error(`No ${label} permission option`)
  act(() => {
    option.click()
  })
}

it('lets a tool return to an inherited deny permission and keeps its visibility', () => {
  act(() => {
    root.render(
      <Harness initial={{ name: 'search', enabled: false, deferred: null, permission: null }} />,
    )
  })
  expect(permissionOption('always_deny')?.getAttribute('aria-checked')).toBe('true')

  choosePermission('always_allow')
  expect(onTool).toHaveBeenLastCalledWith({
    name: 'search',
    enabled: false,
    deferred: null,
    permission: { mode: 'always_allow', parameters: {} },
  })

  choosePermission('always_deny')
  expect(onTool).toHaveBeenLastCalledWith({
    name: 'search',
    enabled: false,
    deferred: null,
    permission: null,
  })
})
