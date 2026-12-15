import { describe, expect, it } from 'vitest'

import { machinePool } from '@/test/fixtures'

import {
  machinePoolCreateRequest,
  machinePoolFormAfterProviderChange,
  machinePoolFormDefaults,
  machinePoolFormFromPool,
  machinePoolUpdateRequest,
} from './MachinePoolDialogState'
import { changeMachinePoolProvider } from './machinePoolProviderChange'
import { machinePoolFieldErrors } from './machinePoolValidation'
import { connectionFieldsValid } from './useMachinePoolConnectionState'

describe('Kubernetes machine pools', () => {
  const base = {
    ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'kubernetes'),
    name: 'k8s-pool',
    image: 'buildpack-deps:24.04-curl',
    providerScope: 'https://192.168.1.76:6443',
    providerNamespace: 'omnara-machines',
    providerRuntimeClass: 'gvisor',
    secretId: 'sec_k8s',
  }

  it('creates a pool with namespace and runtime class', () => {
    const request = machinePoolCreateRequest(base)
    expect(request.provider).toBe('kubernetes')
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

  it('removes namespace and runtime class from saved config when cleared on edit', () => {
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
    expect(
      machinePoolUpdateRequest(pool, {
        ...values,
        providerNamespace: '',
        providerRuntimeClass: '',
      }).provider_config,
    ).toEqual({
      api_base_url: 'https://k8s.example:6443',
      allowed_images: ['buildpack-deps:24.04-curl'],
    })
  })

  it('resets namespace and runtime class through the provider-switch wiring', () => {
    let namespace = 'unchanged'
    let runtimeClass = 'unchanged'
    changeMachinePoolProvider(
      base,
      (key, value) => {
        if (key === 'providerNamespace' && typeof value === 'string') namespace = value
        if (key === 'providerRuntimeClass' && typeof value === 'string') runtimeClass = value
      },
      'modal',
    )
    expect(namespace).toBe('')
    expect(runtimeClass).toBe('')
  })

  it('validates the namespace boundary and the runtime class boundary', () => {
    expect(
      machinePoolFieldErrors({ ...base, providerNamespace: 'My Namespace' }).providerNamespace,
    ).toBeDefined()
    expect(
      machinePoolFieldErrors({ ...base, providerNamespace: 'a'.repeat(64) }).providerNamespace,
    ).toBeDefined()
    expect(
      machinePoolFieldErrors({ ...base, providerNamespace: 'a'.repeat(63) }).providerNamespace,
    ).toBeUndefined()
    expect(
      machinePoolFieldErrors({ ...base, providerRuntimeClass: 'Bad/Class' }).providerRuntimeClass,
    ).toBeDefined()
    expect(
      machinePoolFieldErrors({ ...base, providerRuntimeClass: 'a'.repeat(253) })
        .providerRuntimeClass,
    ).toBeUndefined()
    expect(
      machinePoolFieldErrors({ ...base, providerRuntimeClass: 'a'.repeat(254) })
        .providerRuntimeClass,
    ).toBeDefined()
    expect(machinePoolFieldErrors(base).providerNamespace).toBeUndefined()
    expect(machinePoolFieldErrors(base).providerRuntimeClass).toBeUndefined()
  })

  it('gates the debounced connection check on namespace and runtime-class errors', () => {
    expect(connectionFieldsValid({})).toBe(true)
    expect(connectionFieldsValid({ secretId: 'missing' })).toBe(false)
    expect(connectionFieldsValid({ providerNamespace: 'bad' })).toBe(false)
    expect(connectionFieldsValid({ providerRuntimeClass: 'bad' })).toBe(false)
  })
})
