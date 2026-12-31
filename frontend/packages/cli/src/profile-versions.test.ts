import { createOmnaraClient } from '@omnara/sdk'
import { Command } from 'commander'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { registerGroup } from './factory.ts'
import { commandGroups } from './manifest.ts'

const orgID = `org_${'a'.repeat(26)}`
const projectID = `proj_${'a'.repeat(26)}`
const profileID = `aprf_${'a'.repeat(26)}`
const agentID = `agt_${'a'.repeat(26)}`
const configID = `acfg_${'a'.repeat(26)}`
const apiUrl = 'https://omnara.example/api/v1'
const projectUrl = `${apiUrl}/orgs/${orgID}/projects/${projectID}`
const originalExitCode = process.exitCode

beforeEach(() => {
  vi.spyOn(console, 'log').mockImplementation(() => undefined)
  vi.spyOn(console, 'error').mockImplementation(() => undefined)
})

afterEach(() => {
  process.exitCode = originalExitCode
  vi.restoreAllMocks()
})

async function run(groupName: string, ...args: string[]) {
  const requests: Request[] = []
  const fetch: typeof globalThis.fetch = (input, init) => {
    requests.push(new Request(input, init))
    return Promise.resolve(Response.json({ data: [], next_cursor: null }))
  }
  const group = commandGroups.find((candidate) => candidate.name === groupName)
  if (!group) throw new Error(`${groupName} command is missing`)
  const program = new Command().exitOverride()
  registerGroup(
    program,
    {
      client: createOmnaraClient({ baseUrl: apiUrl, fetch }),
      apiUrl,
      issuerUrl: 'https://omnara.example',
      defaultOrgId: orgID,
      defaultProjectId: projectID,
      store: { path: '', read: () => ({}), update: () => ({}) },
      fetch,
      sleep: () => Promise.resolve(),
      ensureLoggedIn: () => Promise.resolve(),
    },
    group,
  )
  await program.parseAsync([groupName, ...args, '--json'], { from: 'user' })
  return requests
}

describe('version history commands', () => {
  it('lists profile versions', async () => {
    const requests = await run('profiles', 'versions', profileID, '--limit', '5')
    expect(requests.map((request) => `${request.method} ${request.url}`)).toEqual([
      `GET ${projectUrl}/agent-profiles/${profileID}/versions?limit=5`,
    ])
  })

  it('fetches one profile version by its generation argument', async () => {
    const requests = await run('profiles', 'version', profileID, '2')
    expect(requests.map((request) => request.url)).toEqual([
      `${projectUrl}/agent-profiles/${profileID}/versions/2`,
    ])
  })

  it('rejects a generation that is not a positive integer without calling the API', async () => {
    const requests = await run('profiles', 'version', profileID, 'latest')
    expect(requests).toEqual([])
    expect(process.exitCode).not.toBe(originalExitCode)
  })

  it('restores a version against the expected current config', async () => {
    const requests = await run(
      'profiles',
      'restore',
      profileID,
      '1',
      '--expected-current-config-id',
      configID,
    )
    expect(requests.map((request) => `${request.method} ${request.url}`)).toEqual([
      `POST ${projectUrl}/agent-profiles/${profileID}/versions/1/restore`,
    ])
    expect(await requests[0]?.json()).toEqual({ expected_current_config_id: configID })
  })

  it('lists an agent’s config versions', async () => {
    const requests = await run('agents', 'config-versions', agentID)
    expect(requests.map((request) => request.url)).toEqual([
      `${projectUrl}/agents/${agentID}/config-versions?limit=50`,
    ])
  })
})
