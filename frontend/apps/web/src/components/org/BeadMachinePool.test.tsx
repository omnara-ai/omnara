import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it } from 'vitest'

import { machinePool } from '@/test/fixtures'

import {
  machinePoolCreateRequest,
  machinePoolFormAfterProviderChange,
  machinePoolFormDefaults,
  machinePoolFormFromPool,
  machinePoolUpdateRequest,
} from './MachinePoolDialogState'
import { MachinePoolProviderLogo } from './MachinePoolProviderLogo'
import { machinePoolFieldErrors, machinePoolFormValid } from './machinePoolValidation'

describe('bead machine pools', () => {
  it('defaults to small and sends an explicit size and API URL when configured', () => {
    const values = {
      ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'bead'),
      name: 'bead-pool',
      secretId: 'sec_bead',
    }
    expect(machinePoolFormValid(values)).toBe(true)
    const request = machinePoolCreateRequest(values)
    expect(request).toMatchObject({
      provider: 'bead',
      default_machine_provider_options: {},
      max_machine_cpu: 2,
      max_machine_memory_mb: 4096,
    })
    expect(request).not.toHaveProperty('default_machine_cpu')
    expect(request).not.toHaveProperty('default_machine_memory_mb')
    expect(
      machinePoolCreateRequest({
        ...values,
        image: 'medium',
        providerScope: 'https://api.bead.alt',
      }),
    ).toMatchObject({
      default_machine_provider_options: { size: 'medium' },
      provider_config: { api_url: 'https://api.bead.alt' },
      max_machine_cpu: 4,
      max_machine_memory_mb: 8192,
      max_total_cpu: 12,
      max_total_memory_mb: 24576,
    })
  })

  it('requires positive aggregate caps to fit one selected machine', () => {
    const pool = machinePool({
      provider: 'bead',
      provider_auth_secret_id: 'sec_bead',
      default_machine_provider_options: { size: 'small' },
      max_total_machines: 3,
      max_machine_cpu: 2,
      max_machine_memory_mb: 4096,
      max_total_cpu: 3,
      max_total_memory_mb: 8191,
    })
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('expected bead form values')
    expect(machinePoolFormValid(values, 'tenant-edit')).toBe(true)
    const larger = { ...values, image: 'medium' }
    expect(Object.keys(machinePoolFieldErrors(larger, 'tenant-edit')).sort()).toEqual([
      'maxTotalCpu',
      'maxTotalMemoryGb',
    ])
    const corrected = { ...larger, maxTotalCpu: '4', maxTotalMemoryGb: '8' }
    expect(machinePoolFormValid(corrected, 'tenant-edit')).toBe(true)
    expect(machinePoolUpdateRequest(pool, corrected).max_total_memory_mb).toBe(8192)
    expect(
      machinePoolFormValid({ ...larger, maxTotalCpu: '0', maxTotalMemoryGb: '0' }, 'tenant-edit'),
    ).toBe(true)
  })

  it('validates the size and explicit per-machine limits', () => {
    const values = {
      ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'bead'),
      name: 'bead-pool',
      secretId: 'sec_bead',
      image: 'large',
    }
    expect(machinePoolFormValid(values)).toBe(true)
    expect(machinePoolFormValid({ ...values, image: 'unknown' })).toBe(false)
    expect(machinePoolFormValid({ ...values, cpu: '4' })).toBe(false)
    expect(machinePoolFormValid({ ...values, memoryGb: '8' })).toBe(false)
    expect(machinePoolFormValid({ ...values, cpu: '16', memoryGb: '32' })).toBe(true)
  })

  it('updates size-derived caps and preserves custom aggregate limits on edit', () => {
    const pool = machinePool({
      provider: 'bead',
      default_machine_provider_options: { size: 'medium' },
      max_total_machines: 3,
      max_machine_cpu: 2,
      max_machine_memory_mb: 8191,
      max_total_cpu: 6,
      max_total_memory_mb: 51200,
    })
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('expected bead form values')
    expect(machinePoolUpdateRequest(pool, values)).toMatchObject({
      max_machine_cpu: 4,
      max_machine_memory_mb: 8192,
      max_total_cpu: 12,
      max_total_memory_mb: 51200,
    })
    expect(machinePoolUpdateRequest(pool, { ...values, image: 'xs' })).toMatchObject({
      default_machine_provider_options: { size: 'xs' },
      max_machine_cpu: 1,
      max_machine_memory_mb: 2048,
      max_total_cpu: 3,
      max_total_memory_mb: 51200,
    })
  })
})

it('renders the bead brand mark', () => {
  const markup = renderToStaticMarkup(<MachinePoolProviderLogo provider="bead" />)
  expect(markup).toContain('viewBox="0 0 64 64"')
  expect(markup).toContain('M18 12v40h15')
})
