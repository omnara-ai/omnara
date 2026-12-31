import { describe, expect, it } from 'vitest'

import { machinePool } from '@/test/fixtures'

import {
  machinePoolConnectionCheckRequest,
  machinePoolCreatableProviders,
  machinePoolCreateRequest,
  machinePoolFormFromPool,
  machinePoolProviderLabel,
  machinePoolUpdateRequest,
} from './MachinePoolDialogState'

describe('Docker machine pools', () => {
  const providerConfig = {
    api_base_url: 'https://10.0.5.21:2376',
    runtime: 'runsc',
    allowed_images: ['buildpack-deps:24.04-curl'],
  }
  const pool = machinePool({
    provider: 'docker',
    provider_auth_secret_id: 'sec_docker',
    provider_config: providerConfig,
    default_machine_cpu: 2,
    default_machine_memory_mb: 4096,
    default_machine_provider_options: { image: 'buildpack-deps:24.04-curl' },
    max_total_cpu: 8,
    max_total_memory_mb: 16384,
    max_machine_cpu: 2,
    max_machine_memory_mb: 4096,
  })

  it('can be created only when the deployment turns Docker pools on', () => {
    const values = (enabled: boolean) => machinePoolCreatableProviders(enabled).map((o) => o.value)
    expect(values(false)).not.toContain('docker')
    expect(values(true)).toContain('docker')
  })

  it('sends the Docker API URL and keeps the other saved settings', () => {
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('Expected Docker pool form')
    expect(values).toMatchObject({ providerScope: 'https://10.0.5.21:2376', cpu: '2' })
    expect(machinePoolCreateRequest(values).provider_config).toEqual({
      api_base_url: 'https://10.0.5.21:2376',
    })
    expect(machinePoolConnectionCheckRequest(values, pool.provider_config)).toMatchObject({
      provider: 'docker',
      provider_auth_secret_id: 'sec_docker',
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

describe('Luxor machine pools created as Tenki, its former name', () => {
  const pool = machinePool({ provider: 'tenki' })

  it('are shown as Luxor and can still be edited', () => {
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('Expected Luxor pool form')
    expect(machinePoolProviderLabel(pool.provider)).toBe('Luxor')
    expect(machinePoolUpdateRequest(pool, { ...values, cpu: '4' }).default_machine_cpu).toBe(4)
  })

  it('cannot be created under the former name', () => {
    const values = machinePoolCreatableProviders(true).map((option) => option.value)
    expect(values).toContain('luxor')
    expect(values).not.toContain('tenki')
  })
})
