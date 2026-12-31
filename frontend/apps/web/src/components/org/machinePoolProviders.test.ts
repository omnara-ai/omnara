import type { WebConfig } from '@omnara/sdk/browser'
import { describe, expect, it } from 'vitest'

import { machinePool } from '@/test/fixtures'

import {
  machinePoolConnectionCheckRequest,
  machinePoolCreatableProviders,
  machinePoolCreateRequest,
  machinePoolFormAfterProviderChange,
  machinePoolFormDefaults,
  machinePoolFormFromPool,
  machinePoolProviderLabel,
  machinePoolUpdateRequest,
} from './MachinePoolDialogState'
import { machinePoolFormValid } from './machinePoolValidation'

describe.each([
  {
    provider: 'docker' as const,
    turnedOn: { dockerPoolsEnabled: true },
    apiOnly: { runtime: 'runsc', allowed_images: ['buildpack-deps:24.04-curl'] },
  },
  {
    provider: 'kubernetes' as const,
    turnedOn: { kubernetesPoolsEnabled: true },
    apiOnly: { namespace: 'team-a', runtime_class_name: 'gvisor' },
  },
])('$provider machine pools', ({ provider, turnedOn, apiOnly }) => {
  const providerConfig = { api_base_url: 'https://10.0.5.21:2376', ...apiOnly }
  const pool = machinePool({
    provider,
    provider_auth_secret_id: 'sec_machines',
    provider_config: providerConfig,
    default_machine_cpu: 2,
    default_machine_memory_mb: 4096,
    default_machine_provider_options: { image: 'buildpack-deps:24.04-curl' },
    max_total_cpu: 8,
    max_total_memory_mb: 16384,
    max_machine_cpu: 2,
    max_machine_memory_mb: 4096,
  })

  it('can be created only when the deployment turns them on', () => {
    const values = (config: WebConfig) => machinePoolCreatableProviders(config).map((o) => o.value)
    expect(values({})).not.toContain(provider)
    expect(values(turnedOn)).toContain(provider)
  })

  it('sends the API URL and keeps the other saved settings', () => {
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('Expected pool form')
    expect(values).toMatchObject({ providerScope: 'https://10.0.5.21:2376', cpu: '2' })
    const created = machinePoolCreateRequest(values)
    expect(created).toMatchObject({
      provider,
      default_machine_provider_options: { image: 'buildpack-deps:24.04-curl' },
    })
    expect(created.provider_config).toEqual({ api_base_url: 'https://10.0.5.21:2376' })
    expect(machinePoolConnectionCheckRequest(values, pool.provider_config)).toMatchObject({
      provider,
      provider_auth_secret_id: 'sec_machines',
      provider_config: providerConfig,
    })
    const moved = { ...values, providerScope: 'https://10.0.5.22:2376', cpu: '1' }
    expect(machinePoolUpdateRequest(pool, moved)).toMatchObject({
      provider_config: { ...providerConfig, api_base_url: 'https://10.0.5.22:2376' },
      default_machine_cpu: 1,
      default_machine_provider_options: { image: 'buildpack-deps:24.04-curl' },
    })
  })
})

describe('Daytona machine pools', () => {
  it('are created on Daytona v2, whose defaults need no options', () => {
    const values = {
      ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'daytona-v2'),
      name: 'daytona-pool',
      secretId: 'sec_daytona',
    }
    expect(machinePoolFormValid(values)).toBe(true)
    expect(machinePoolCreateRequest(values)).toMatchObject({
      provider: 'daytona-v2',
      default_machine_provider_options: {},
      default_machine_cpu: 2,
      default_machine_memory_mb: 4096,
      max_machine_cpu: 2,
      max_total_memory_mb: 12288,
    })
    const custom = { ...values, image: 'team-image', location: 'eu' }
    expect(machinePoolCreateRequest(custom).default_machine_provider_options).toEqual({
      image: 'team-image',
      region: 'eu',
    })
  })

  it('stay editable on Daytona v0 but are no longer offered', () => {
    const offered = machinePoolCreatableProviders().map((option) => option.value)
    expect(offered).toContain('daytona-v2')
    expect(offered).not.toContain('daytona')

    const pool = machinePool({
      provider: 'daytona',
      default_machine_provider_options: { snapshot: 'daytona-medium', target: 'us' },
    })
    expect(machinePoolProviderLabel(pool.provider)).toBe('Daytona v0')
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('Expected Daytona v0 pool form')
    expect(
      machinePoolUpdateRequest(pool, { ...values, image: 'team-snapshot' })
        .default_machine_provider_options,
    ).toEqual({ snapshot: 'team-snapshot', target: 'us' })
  })
})
