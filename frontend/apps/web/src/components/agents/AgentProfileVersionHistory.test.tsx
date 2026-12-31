/** @vitest-environment happy-dom */

import type { AgentConfigSummary, AgentProfile, AgentProfileVersionSummary } from '@omnara/sdk'
import { act, useState } from 'react'
import { afterEach, expect, it, vi } from 'vitest'

import type { VersionSource } from '@/components/agents/agentConfigVersionDiff'
import {
  AgentProfileVersionHistory,
  VersionHistoryButton,
} from '@/components/agents/AgentProfileVersionHistory'
import { fakeApi } from '@/test/fake-api'
import { agentConfigModel, fakeId } from '@/test/fixtures'
import { renderIntegration } from '@/test/integration-render'
import { setupTestRoot } from '@/test/react-act'
import { button, waitForUI } from '@/test/secret-editor'

const dom = setupTestRoot()

afterEach(() => {
  vi.unstubAllGlobals()
})

const orgId = fakeId('org')
const projectId = fakeId('proj')
const profileId = fakeId('aprf')
const versionsPath = `/api/v1/orgs/${orgId}/projects/${projectId}/agent-profiles/${profileId}/versions`

const briefSource = 'instruction: Be brief.\nmodel:\n  provider_config: openai\n  name: gpt\n'
const thoroughSource =
  'instruction: Be thorough.\nmodel:\n  provider_config: openai\n  name: gpt\nskills:\n  - triage\n'

function configId(letter: string) {
  return `acfg_${letter.repeat(26)}`
}

function config(id: string, source: string): AgentConfigSummary {
  return {
    id,
    org_id: orgId,
    project_id: projectId,
    source,
    source_format: 'yaml',
    effective_definition_hash: `hash-${id}`,
    model: agentConfigModel(),
    created_at: '2026-01-01T00:00:00Z',
  }
}

function version(
  generation: number,
  reason: string,
  id: string,
  source: string,
  current = false,
): AgentProfileVersionSummary {
  return {
    agent_profile_id: profileId,
    generation,
    config_id: id,
    reason,
    current,
    created_at: `2026-01-0${String(generation)}T00:00:00Z`,
    config: config(id, source),
  }
}

const versions = [
  version(3, 'restore', configId('b'), briefSource, true),
  version(2, 'retarget', configId('c'), thoroughSource),
  version(1, 'create', configId('b'), briefSource),
]

const profile: AgentProfile = {
  id: profileId,
  org_id: orgId,
  project_id: projectId,
  name: 'Support',
  current_config_id: configId('b'),
  current_generation: 3,
  created_at: '2026-01-01T00:00:00Z',
  updated_at: '2026-01-03T00:00:00Z',
  current_config: {
    ...config(configId('b'), briefSource),
    compiled_definition: {
      instruction: 'Be brief.',
      model: { configured_model_id: fakeId('mdl') },
    },
  },
}

function History({
  onRestored,
  canManage = true,
}: {
  onRestored: (restored: AgentProfile) => void
  canManage?: boolean
}) {
  const [open, setOpen] = useState(false)
  const [draft, setDraft] = useState<VersionSource>({ source: briefSource, format: 'yaml' })
  return (
    <>
      <VersionHistoryButton
        version={3}
        onClick={() => {
          setOpen(true)
        }}
      />
      <pre data-testid="draft">{draft.source}</pre>
      <AgentProfileVersionHistory
        open={open}
        onOpenChange={setOpen}
        orgId={orgId}
        projectId={projectId}
        profile={profile}
        canManage={canManage}
        draft={{
          source: draft,
          dirty: draft.source !== briefSource,
          onChange: (source) => {
            setDraft({ source, format: 'yaml' })
          },
          onReview: () => {
            setOpen(false)
          },
        }}
        onRestored={onRestored}
      />
    </>
  )
}

function renderHistory(props: Parameters<typeof History>[0]) {
  const api = fakeApi([
    {
      method: 'GET',
      path: versionsPath,
      respond: () => Response.json({ data: versions, next_cursor: null }),
    },
    {
      method: 'POST',
      path: `${versionsPath}/2/restore`,
      respond: () =>
        Response.json({ ...profile, current_config_id: configId('c'), current_generation: 4 }),
    },
  ])
  renderIntegration(dom.root, api, <History {...props} />)
  return api
}

function click(element: HTMLElement) {
  act(() => {
    element.click()
  })
}

function versionButton(number: number) {
  const element = [...document.querySelectorAll('nav[aria-label="Versions"] button')].find((item) =>
    item.textContent.startsWith(`Version ${String(number)}`),
  )
  if (!(element instanceof HTMLButtonElement)) throw new Error(`Missing version ${String(number)}`)
  return element
}

it('opens the history from the version number without fetching it first', async () => {
  const api = renderHistory({ onRestored: vi.fn() })
  expect(api.requestsTo('GET', versionsPath)).toHaveLength(0)
  const trigger = button('Version 3')
  expect(trigger.getAttribute('aria-haspopup')).toBe('dialog')
  click(trigger)
  await waitForUI(() => {
    expect(versionButton(3).textContent).toContain('Current')
  })
  expect(api.requestsTo('GET', versionsPath)).toHaveLength(1)
  expect(versionButton(3).textContent).toContain('Restored')
  expect(versionButton(3).textContent).toContain('Same config as version 1')
  expect(versionButton(2).textContent).toContain('Updated')
  expect(versionButton(1).textContent).toContain('Created')
  expect(versionButton(3).getAttribute('aria-current')).toBe('true')
})

it('compares an earlier version with the current one and copies a section into the draft', async () => {
  renderHistory({ onRestored: vi.fn() })
  click(button('Version 3'))
  await waitForUI(() => {
    expect(versionButton(2)).toBeDefined()
  })
  click(versionButton(2))
  expect(versionButton(2).getAttribute('aria-current')).toBe('true')
  const sections = () => document.querySelector('ul[aria-label="Changed sections"]')
  await waitForUI(() => {
    expect(document.body.textContent).toContain('Changes from version 3 (current) to version 2')
    expect(sections()?.textContent).toContain('InstructionsChanged')
    expect(sections()?.textContent).toContain('SkillsAdded')
  })
  expect(document.querySelector('[aria-label="Line changes"]')?.textContent).toContain(
    'instruction: Be thorough.',
  )

  click(button('Use Skills from version 2 in your draft'))
  await waitForUI(() => {
    expect(document.querySelector('[data-testid="draft"]')?.textContent).toBe(
      `${briefSource}skills:\n  - triage\n`,
    )
    expect(button('Use Skills from version 2 in your draft').textContent).toBe('In draft')
  })
  expect(document.querySelector('[role="status"]')?.textContent).toContain(
    'Copied Skills from version 2 into your draft.',
  )
  expect(button('Use Instructions from version 2 in your draft').disabled).toBe(false)
})

it('restores a version against the profile’s current config', async () => {
  vi.stubGlobal(
    'confirm',
    vi.fn(() => true),
  )
  const onRestored = vi.fn()
  const api = renderHistory({ onRestored })
  click(button('Version 3'))
  await waitForUI(() => {
    expect(versionButton(2)).toBeDefined()
  })
  click(versionButton(2))
  click(button('Restore version 2'))
  await waitForUI(() => {
    expect(onRestored).toHaveBeenCalledOnce()
  })
  expect(api.requestsTo('POST', `${versionsPath}/2/restore`)[0]?.body).toEqual({
    expected_current_config_id: configId('b'),
  })
  expect(onRestored.mock.calls[0]?.[0]).toMatchObject({ current_generation: 4 })
})

it('offers no restore or draft actions without manage access', async () => {
  renderHistory({ onRestored: vi.fn(), canManage: false })
  click(button('Version 3'))
  await waitForUI(() => {
    expect(versionButton(2)).toBeDefined()
  })
  click(versionButton(2))
  await waitForUI(() => {
    expect(document.body.textContent).toContain('Changes from version 3 (current) to version 2')
  })
  expect(() => button('Restore version 2')).toThrow()
  expect(() => button('Load into editor')).toThrow()
  expect(document.querySelector('ul[aria-label="Changed sections"] button')).toBeNull()
})

it('does not offer to restore a version whose config is already current', async () => {
  renderHistory({ onRestored: vi.fn() })
  click(button('Version 3'))
  await waitForUI(() => {
    expect(versionButton(1)).toBeDefined()
  })
  click(versionButton(1))
  await waitForUI(() => {
    expect(document.body.textContent).toContain('Same config as the current version')
  })
  expect(() => button('Restore version 1')).toThrow()
  expect(document.body.textContent).toContain('No settings differ.')
})
