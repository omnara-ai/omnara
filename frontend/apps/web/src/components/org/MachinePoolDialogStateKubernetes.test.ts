import type { MachinePool } from '@omnara/sdk'
import { describe, expect, it } from 'vitest'

import {
  machinePoolCreateRequest,
  machinePoolFormAfterProviderChange,
  machinePoolFormDefaults,
  machinePoolFormFromPool,
  machinePoolUpdateRequest,
} from './MachinePoolDialogState'
import { machinePoolFieldErrors } from './machinePoolValidation'

describe('Kubernetes machine pools', () => {
  const base = {
    ...machinePoolFormDefaults,
    provider: 'kubernetes' as const,
    name: 'k8s-pool',
    image: 'buildpack-deps:24.04-curl',
    providerScope: 'https://192.168.1.76:6443',
    providerNamespace: 'omnara-machines',
    providerRuntimeClass: 'gvisor',
    secretId: 'sec_k8s',
  }

  it('creates a pool with namespace and runtime class', () => {
    const request = machinePoolCreateRequest(base)
    expect(request.provider_config).toEqual({
      api_base_url: 'https://192.168.1.76:6443',
      namespace: 'omnara-machines',
      runtime_class_name: 'gvisor',
    })
    expect(request.default_machine_provider_options).toEqual({
      image: 'buildpack-deps:24.04-curl',
    })
  })

  it('omits an empty namespace and runtime class so the server applies defaults', () => {
    const request = machinePoolCreateRequest({
      ...base,
      providerNamespace: '  ',
      providerRuntimeClass: '',
    })
    expect(request.provider_config).toEqual({ api_base_url: 'https://192.168.1.76:6443' })
  })

  it('round-trips namespace, runtime class, and saved provider config when editing', () => {
    const pool = machinePool({
      provider: 'kubernetes',
      provider_config: {
        api_base_url: 'https://k8s.example:6443',
        namespace: 'omnara-machines',
        runtime_class_name: 'gvisor',
        allowed_images: ['buildpack-deps:24.04-curl'],
      },
      default_machine_provider_options: { image: 'buildpack-deps:24.04-curl' },
    })
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('Expected Kubernetes pool form')
    expect(values.providerNamespace).toBe('omnara-machines')
    expect(values.providerRuntimeClass).toBe('gvisor')
    expect(machinePoolUpdateRequest(pool, values).provider_config).toEqual({
      api_base_url: 'https://k8s.example:6443',
      namespace: 'omnara-machines',
      runtime_class_name: 'gvisor',
      allowed_images: ['buildpack-deps:24.04-curl'],
    })
  })

  it('resets namespace and runtime class when the provider changes', () => {
    const next = machinePoolFormAfterProviderChange(base, 'modal')
    expect(next.providerNamespace).toBe('')
    expect(next.providerRuntimeClass).toBe('')
  })

  it('rejects an invalid or over-long namespace and an invalid runtime class', () => {
    expect(
      machinePoolFieldErrors({ ...base, providerNamespace: 'My Namespace' }).providerNamespace,
    ).toBeDefined()
    expect(
      machinePoolFieldErrors({ ...base, providerNamespace: 'a'.repeat(64) }).providerNamespace,
    ).toBeDefined()
    expect(
      machinePoolFieldErrors({ ...base, providerRuntimeClass: 'Bad/Class' }).providerRuntimeClass,
    ).toBeDefined()
    expect(machinePoolFieldErrors(base).providerNamespace).toBeUndefined()
    expect(machinePoolFieldErrors(base).providerRuntimeClass).toBeUndefined()
  })
})

function machinePool(overrides: Partial<MachinePool> = {}): MachinePool {
  return {
    id: 'mpool_1',
    org_id: 'org_1',
    name: 'pool',
    management_kind: 'tenant',
    description: '',
    provider: 'unikraft',
    default_machine_cpu: 1,
    default_machine_memory_mb: 1024,
    default_machine_env: {},
    default_machine_secret_env: {},
    default_machine_provider_options: { image: 'image', metro: 'sfo' },
    default_cwd: '',
    provider_auth_secret_id: 'sec_provider',
    provider_config: {},
    runtime_protection_enabled: false,
    max_total_machines: 3,
    max_total_cpu: 3,
    max_total_memory_mb: 3072,
    min_machine_cpu: null,
    min_machine_memory_mb: null,
    max_machine_cpu: 1,
    max_machine_memory_mb: 1024,
    delete_after_idle_minutes: null,
    metadata: {},
    created_at: '2026-08-18T00:00:00Z',
    updated_at: '2026-08-18T00:00:00Z',
    ...overrides,
  }
}
