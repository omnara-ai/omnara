import type { MachinePool } from '@omnara/sdk'
import { describe, expect, it } from 'vitest'

import {
  derivedMemoryTotalCapPlaceholder,
  machinePoolConnectionCheckRequest,
  machinePoolCreateRequest,
  machinePoolFormAfterProviderChange,
  machinePoolFormDefaults,
  machinePoolFormFromPool,
  machinePoolProviders,
  machinePoolUpdateRequest,
} from './MachinePoolDialogState'
import { machinePoolFieldErrors, machinePoolFormValid } from './machinePoolValidation'

describe('machine pool memory inputs', () => {
  it('converts GB values to integer MB and derives the total from converted machine memory', () => {
    const values = {
      ...machinePoolFormDefaults,
      name: 'default',
      image: 'alpine:latest',
      providerScope: 'workspace',
      secretId: 'secret_1',
      memoryGb: '1.25',
      maxMachines: '3',
      deleteAfterIdleMinutes: '30',
    }

    expect(machinePoolFormValid(values)).toBe(true)
    expect(machinePoolFormValid({ ...values, providerScope: '' })).toBe(false)
    expect(machinePoolFormValid({ ...values, deleteAfterIdleMinutes: '0' })).toBe(false)
    expect(machinePoolFormValid({ ...values, deleteAfterIdleMinutes: '4' })).toBe(false)
    expect(machinePoolFormValid({ ...values, deleteAfterIdleMinutes: '5' })).toBe(true)
    expect(derivedMemoryTotalCapPlaceholder(values.memoryGb, values.maxMachines)).toBe('3.75')
    expect(machinePoolCreateRequest(values)).toMatchObject({
      provider: 'blaxel',
      provider_config: { workspace: 'workspace' },
      default_machine_provider_options: { region: 'us-pdx-1' },
      default_machine_memory_mb: 1280,
      max_total_memory_mb: 3840,
      max_machine_memory_mb: 1280,
      delete_after_idle_minutes: 30,
    })
  })

  it('allows a pool to be paused with a zero machine quota', () => {
    const values = {
      ...machinePoolFormDefaults,
      name: 'paused',
      image: 'alpine:latest',
      providerScope: 'workspace',
      secretId: 'secret_1',
      maxMachines: '0',
    }

    expect(machinePoolFormValid(values)).toBe(true)
    expect(machinePoolCreateRequest(values)).toMatchObject({
      max_total_machines: 0,
      max_total_memory_mb: 0,
    })
    expect(machinePoolCreateRequest(values)).not.toHaveProperty('max_total_cpu')
  })
})

describe('machine pool names', () => {
  const validValues = {
    ...machinePoolFormDefaults,
    image: 'alpine:latest',
    providerScope: 'workspace',
    secretId: 'secret_1',
  }

  it('preserves an accepted name exactly on create', () => {
    const values = { ...validValues, name: 'R&D Pool 😀' }

    expect(machinePoolFormValid(values)).toBe(true)
    expect(machinePoolCreateRequest(values).name).toBe('R&D Pool 😀')
  })

  it.each([' pool', 'pool ', 'x'.repeat(65), 'pool\u200dname'])(
    'rejects invalid name %j',
    (name) => {
      expect(machinePoolFormValid({ ...validValues, name })).toBe(false)
    },
  )
})

describe('Tenki machine pools', () => {
  it('creates a base-image pool without provider options', () => {
    const values = {
      ...machinePoolFormDefaults,
      provider: 'tenki' as const,
      name: 'tenki-pool',
      image: '',
      secretId: 'sec_tenki',
    }
    expect(machinePoolFormValid(values)).toBe(true)
    const request = machinePoolCreateRequest(values)
    expect(request).toMatchObject({
      provider: 'tenki',
      default_machine_cpu: 1,
      default_machine_memory_mb: 1024,
    })
    expect(request.default_machine_provider_options).toEqual({})
  })

  it('clears a custom image while preserving disk size when editing', () => {
    const pool = machinePool({
      provider: 'tenki',
      default_machine_provider_options: { image: 'workspace/custom', disk_size_gb: 40 },
    })
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('Expected Tenki pool form')
    expect(values.location).toBe('')
    const request = machinePoolUpdateRequest(pool, {
      ...values,
      image: '',
      location: 'stale-region',
    })
    expect(request.default_machine_provider_options).toEqual({ disk_size_gb: 40 })
  })
})

describe('Agent37 machine pools', () => {
  it('creates a pool on the omnara template or a custom one at the smallest shape', () => {
    const values = {
      ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'agent37'),
      name: 'agent37-pool',
      maxMachines: '3',
      secretId: 'sec_agent37',
    }
    expect(values).toMatchObject({ image: '' })
    expect(machinePoolFormValid(values)).toBe(true)
    expect(machinePoolCreateRequest(values)).toMatchObject({
      provider: 'agent37',
      default_machine_cpu: 2,
      default_machine_memory_mb: 4096,
      default_machine_provider_options: {},
      max_total_cpu: 6,
      max_machine_memory_mb: 4096,
    })
    const custom = machinePoolCreateRequest({ ...values, image: ' omnara-machine ' })
    expect(custom.default_machine_provider_options).toEqual({ template: 'omnara-machine' })
  })
})

describe('boxd machine pools', () => {
  it('creates a base-image pool limited to the default boxd size', () => {
    const values = {
      ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'boxd'),
      name: 'boxd-pool',
      secretId: 'sec_boxd',
    }
    expect(machinePoolFormValid(values)).toBe(true)
    const request = machinePoolCreateRequest(values)
    expect(request).toMatchObject({
      provider: 'boxd',
      max_machine_cpu: 2,
      max_machine_memory_mb: 8192,
    })
    expect(request).not.toHaveProperty('default_machine_cpu')
    expect(request).not.toHaveProperty('default_machine_memory_mb')
    expect(request.default_machine_provider_options).toEqual({})
  })

  it('clears a snapshot while preserving the sleep window when editing', () => {
    const pool = machinePool({
      provider: 'boxd',
      default_machine_cpu: null,
      default_machine_memory_mb: null,
      default_machine_provider_options: { snapshot: 'agent-box', sleep_after_ms: 300000 },
      max_machine_cpu: 4,
      max_machine_memory_mb: 16384,
    })
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('Expected boxd pool form')
    expect(values).toMatchObject({ image: 'agent-box', cpu: '4', memoryGb: '16' })
    const request = machinePoolUpdateRequest(pool, { ...values, image: '' })
    expect(request.default_machine_provider_options).toEqual({ sleep_after_ms: 300000 })
    expect(request).toMatchObject({ max_machine_cpu: 4, max_machine_memory_mb: 16384 })
    expect(request).not.toHaveProperty('default_machine_cpu')
  })
})

describe('CreateOS machine pools', () => {
  it('creates a pool with the default root filesystem and default limits', () => {
    const values = {
      ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'createos'),
      name: 'createos-pool',
      image: ' s-2vcpu-4gb ',
      maxMachines: '3',
      secretId: 'sec_createos',
    }
    expect(machinePoolFormValid(values)).toBe(true)
    expect(machinePoolCreateRequest(values)).toMatchObject({
      provider: 'createos',
      default_machine_provider_options: { ['shape']: 's-2vcpu-4gb', rootfs: 'devbox:1' },
      max_total_cpu: 6,
      max_total_memory_mb: 12288,
      max_machine_cpu: 2,
      max_machine_memory_mb: 4096,
    })
  })

  it('edits the shape and root filesystem while preserving API-only options', () => {
    const pool = machinePool({
      provider: 'createos',
      default_machine_cpu: null,
      default_machine_memory_mb: null,
      default_machine_provider_options: {
        ['shape']: 's-2vcpu-4gb',
        rootfs: 'devbox:1',
        startup_script: 'echo ready',
      },
      max_machine_cpu: 2,
      max_machine_memory_mb: 4096,
    })
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('Expected CreateOS pool form')
    expect(values).toMatchObject({
      image: 's-2vcpu-4gb',
      location: 'devbox:1',
      cpu: '2',
      memoryGb: '4',
    })
    const request = machinePoolUpdateRequest(pool, {
      ...values,
      image: 's-4vcpu-8gb',
      location: 'ubuntu:26.04',
      cpu: '4',
      memoryGb: '8',
    })
    expect(request.default_machine_provider_options).toEqual({
      ['shape']: 's-4vcpu-8gb',
      rootfs: 'ubuntu:26.04',
      startup_script: 'echo ready',
    })
    expect(request).toMatchObject({ max_machine_cpu: 4, max_machine_memory_mb: 8192 })
  })
})

describe('E2B machine pools', () => {
  it('creates a template pool limited to the default E2B maximums', () => {
    const values = {
      ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'e2b'),
      name: 'e2b-pool',
      image: ' claude ',
      maxMachines: '3',
      secretId: 'sec_e2b',
    }
    expect(machinePoolFormValid(values)).toBe(true)
    const request = machinePoolCreateRequest(values)
    expect(request).toMatchObject({
      provider: 'e2b',
      default_machine_provider_options: { template: 'claude' },
      max_total_cpu: 24,
      max_total_memory_mb: 24576,
      max_machine_cpu: 8,
      max_machine_memory_mb: 8192,
    })
    expect(request).not.toHaveProperty('default_machine_cpu')
    expect(request.provider_config).toBeUndefined()
  })

  it('edits the template while preserving the domain and API-only options', () => {
    const pool = machinePool({
      provider: 'e2b',
      provider_config: { domain: 'e2b-juliett.dev' },
      default_machine_cpu: null,
      default_machine_memory_mb: null,
      default_machine_provider_options: { template: 'claude', startup_script: 'echo ready' },
      max_machine_cpu: 2,
      max_machine_memory_mb: 2048,
    })
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('Expected E2B pool form')
    expect(values).toMatchObject({ image: 'claude', cpu: '2', memoryGb: '2' })
    const request = machinePoolUpdateRequest(pool, { ...values, image: 'codex' })
    expect(request.default_machine_provider_options).toEqual({
      template: 'codex',
      startup_script: 'echo ready',
    })
    expect(request.provider_config).toBeUndefined()
  })
})

describe('Superserve machine pools', () => {
  it('creates a pool on the omnara template with limits derived from its size', () => {
    const values = {
      ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'superserve'),
      name: 'superserve-pool',
      maxMachines: '4',
      secretId: 'sec_superserve',
    }
    expect(values).toMatchObject({ image: '', cpu: '2', memoryGb: '4' })
    expect(machinePoolFormValid(values)).toBe(true)
    const request = machinePoolCreateRequest(values)
    expect(request).toMatchObject({
      provider: 'superserve',
      default_machine_provider_options: {},
      max_total_cpu: 8,
      max_total_memory_mb: 16384,
      max_machine_cpu: 2,
      max_machine_memory_mb: 4096,
    })
    expect(request).not.toHaveProperty('default_machine_cpu')
    expect(request).not.toHaveProperty('default_machine_memory_mb')
  })

  it('sends a custom template and edits it while preserving API-only options', () => {
    const created = machinePoolCreateRequest({
      ...machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'superserve'),
      name: 'superserve-pool',
      image: ' acme/agent-box ',
      cpu: '2',
      memoryGb: '2',
      maxMachines: '2',
      secretId: 'sec_superserve',
    })
    expect(created.default_machine_provider_options).toEqual({ template: 'acme/agent-box' })
    expect(created).toMatchObject({ max_machine_cpu: 2, max_machine_memory_mb: 2048 })

    const pool = machinePool({
      provider: 'superserve',
      default_machine_cpu: null,
      default_machine_memory_mb: null,
      default_machine_provider_options: {
        template: 'acme/agent-box',
        startup_script: 'echo ready',
      },
      max_machine_cpu: 2,
      max_machine_memory_mb: 2048,
    })
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('Expected Superserve pool form')
    expect(values).toMatchObject({ image: 'acme/agent-box', cpu: '2', memoryGb: '2' })
    const request = machinePoolUpdateRequest(pool, {
      ...values,
      image: '',
      cpu: '1',
      memoryGb: '1',
    })
    expect(request.default_machine_provider_options).toEqual({ startup_script: 'echo ready' })
    expect(request).toMatchObject({ max_machine_cpu: 1, max_machine_memory_mb: 1024 })
    expect(request).not.toHaveProperty('default_machine_cpu')
  })
})

describe('Modal machine pools', () => {
  it.each(['agents', '', '  '])(
    'creates a pool with app %j and automatic region placement',
    (app) => {
      const values = {
        ...machinePoolFormDefaults,
        provider: 'modal' as const,
        name: 'modal-pool',
        providerScope: app,
        image: 'registry.example/daemon:latest',
        location: '',
        secretId: 'sec_modal',
      }

      expect(machinePoolFormValid(values)).toBe(true)
      const protectedValues = { ...values, runtimeProtectionEnabled: true }
      expect(machinePoolFormValid(protectedValues)).toBe(true)
      expect(machinePoolCreateRequest(protectedValues)).toMatchObject({
        provider: 'modal',
        provider_config: { app: app.trim() },
        default_machine_provider_options: { image: 'registry.example/daemon:latest' },
        default_machine_cpu: 1,
        default_machine_memory_mb: 1024,
        runtime_protection_enabled: true,
      })
      expect(machinePoolCreateRequest(values).default_machine_provider_options).not.toHaveProperty(
        'region',
      )
    },
  )

  it.each(['new-app', ''])(
    'preserves hidden config when updating app to %j and clearing region',
    (app) => {
      const pool = machinePool({
        provider: 'modal',
        provider_config: {
          app: 'old-app',
          environment: 'staging',
          allowed_images: ['registry.example/daemon:latest'],
          allowed_regions: ['us-east'],
        },
        default_machine_provider_options: {
          image: 'registry.example/daemon:latest',
          region: 'us-east',
        },
      })
      const values = machinePoolFormFromPool(pool)
      if (values === null) throw new Error('expected Modal form values')

      const request = machinePoolUpdateRequest(pool, {
        ...values,
        providerScope: app,
        location: '',
      })
      expect(request.provider_config).toEqual({
        app,
        environment: 'staging',
        allowed_images: ['registry.example/daemon:latest'],
        allowed_regions: ['us-east'],
      })
      expect(request.default_machine_provider_options).toEqual({
        image: 'registry.example/daemon:latest',
      })
    },
  )
})

describe('Freestyle machine pools', () => {
  it('creates a configured-size pool from a snapshot without a location option', () => {
    const values = {
      ...machinePoolFormDefaults,
      provider: 'freestyle' as const,
      name: 'freestyle-pool',
      image: ' freestyle/ubuntu-sm ',
      location: 'not-applicable',
      cpu: '2',
      memoryGb: '4',
      secretId: 'sec_freestyle',
      runtimeProtectionEnabled: true,
    }

    expect(machinePoolFormValid(values)).toBe(true)
    expect(machinePoolCreateRequest(values)).toMatchObject({
      provider: 'freestyle',
      default_machine_provider_options: { snapshot: 'freestyle/ubuntu-sm' },
      default_machine_cpu: 2,
      default_machine_memory_mb: 4096,
      max_total_cpu: 6,
      max_total_memory_mb: 12288,
      max_machine_cpu: 2,
      max_machine_memory_mb: 4096,
      runtime_protection_enabled: true,
    })
    expect(machinePoolCreateRequest(values).default_machine_provider_options).not.toHaveProperty(
      'location',
    )
  })

  it('defaults to the base snapshot size when switching to Freestyle', () => {
    const values = machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'freestyle')

    expect(values).toMatchObject({
      provider: 'freestyle',
      location: '',
      cpu: '2',
      memoryGb: '4',
    })
  })

  it('resets the Freestyle size default when switching to another provider', () => {
    const freestyle = machinePoolFormAfterProviderChange(machinePoolFormDefaults, 'freestyle')

    expect(machinePoolFormAfterProviderChange(freestyle, 'unikraft')).toMatchObject({
      provider: 'unikraft',
      cpu: machinePoolFormDefaults.cpu,
      memoryGb: machinePoolFormDefaults.memoryGb,
    })
  })

  it('preserves API-only provider options when editing a pool', () => {
    const pool = machinePool({
      provider: 'freestyle',
      default_machine_cpu: 2,
      default_machine_memory_mb: 4096,
      default_machine_provider_options: {
        snapshot: 'freestyle/ubuntu-sm',
        sleep_after_ms: 60_000,
      },
      max_total_cpu: 6,
      max_total_memory_mb: 12288,
      max_machine_cpu: 2,
      max_machine_memory_mb: 4096,
    })
    const values = machinePoolFormFromPool(pool)
    if (values === null) throw new Error('expected Freestyle form values')

    expect(values).toMatchObject({
      provider: 'freestyle',
      image: 'freestyle/ubuntu-sm',
      location: '',
      cpu: '2',
      memoryGb: '4',
    })
    expect(
      machinePoolUpdateRequest(pool, { ...values, image: 'team/configured-worker' })
        .default_machine_provider_options,
    ).toEqual({ snapshot: 'team/configured-worker', sleep_after_ms: 60_000 })
  })
})

describe('Arker machine pools', () => {
  it('creates a pool with a source VM and region', () => {
    const values = {
      ...machinePoolFormDefaults,
      provider: 'arker' as const,
      name: 'arker-pool',
      image: 'ubuntu-base',
      location: 'aws-us-west-2',
      secretId: 'sec_arker',
    }

    expect(machinePoolFormValid(values)).toBe(true)
    expect(machinePoolFormValid({ ...values, location: '' })).toBe(false)
    const request = machinePoolCreateRequest(values)
    expect(request).toMatchObject({
      provider: 'arker',
      default_machine_provider_options: { source: 'ubuntu-base', region: 'aws-us-west-2' },
      default_machine_cpu: 1,
      default_machine_memory_mb: 1024,
    })
    expect(request.provider_config).toBeUndefined()
  })

  it('updates the source VM and leaves provider config untouched', () => {
    const pool = machinePool({
      provider: 'arker',
      provider_config: { allowed_regions: ['aws-us-west-2'] },
      default_machine_provider_options: { source: 'ubuntu-base', region: 'aws-us-west-2' },
    })
    const values = machinePoolFormFromPool(pool)
    if (values === null) throw new Error('expected Arker form values')

    const request = machinePoolUpdateRequest(pool, { ...values, image: 'tools-template' })
    expect(request.provider_config).toBeUndefined()
    expect(request.default_machine_provider_options).toEqual({
      source: 'tools-template',
      region: 'aws-us-west-2',
    })
  })
})

describe('machine pool edit state', () => {
  it('hydrates every shared Blaxel field and preserves hidden provider settings', () => {
    const pool = machinePool({
      provider: 'blaxel',
      description: 'Original description',
      default_machine_memory_mb: 1537,
      default_machine_env: { BETA: 'two', ALPHA: 'one' },
      default_machine_secret_env: { TOKEN: 'sec_token' },
      default_machine_provider_options: {
        image: 'old-image',
        region: 'old-region',
        startup_script: 'echo old',
        sleep_after_ms: 60_000,
      },
      default_cwd: '/old/workspace',
      provider_config: {
        workspace: 'old-workspace',
        allowed_images: ['old-image'],
        allowed_regions: ['old-region'],
      },
      runtime_protection_enabled: true,
      max_total_machines: 5,
      max_total_memory_mb: 7685,
      min_machine_memory_mb: 513,
      max_machine_memory_mb: 2049,
    })

    const values = machinePoolFormFromPool(pool)

    expect(values).not.toBeNull()
    if (values === null) throw new Error('expected supported provider form values')
    expect(values).toMatchObject({
      name: 'pool',
      description: 'Original description',
      provider: 'blaxel',
      providerScope: 'old-workspace',
      image: 'old-image',
      location: 'old-region',
      startupScript: 'echo old',
      cwd: '/old/workspace',
      memoryGb: '1.5',
      maxMachines: '5',
      maxTotalMemoryGb: '7.5',
      minMachineMemoryGb: '0.5',
      maxMachineMemoryGb: '2',
      deleteAfterIdleMinutes: '',
      secretId: 'sec_provider',
      runtimeProtectionEnabled: true,
    })
    expect(values.envRows.map(({ key, value }) => ({ key, value }))).toEqual([
      { key: 'ALPHA', value: 'one' },
      { key: 'BETA', value: 'two' },
    ])
    expect(values.secretEnvRows.map(({ key, secretId }) => ({ key, secretId }))).toEqual([
      { key: 'TOKEN', secretId: 'sec_token' },
    ])

    const request = machinePoolUpdateRequest(pool, {
      ...values,
      name: 'R&D updated 😀',
      description: ' updated description ',
      providerScope: 'new-workspace',
      image: 'new-image',
      location: 'new-region',
      startupScript: '',
      cwd: ' /new/workspace ',
      envRows: [],
      secretEnvRows: [],
    })

    expect(request).toMatchObject({
      name: 'R&D updated 😀',
      description: 'updated description',
      default_machine_memory_mb: 1537,
      default_machine_env: {},
      default_machine_secret_env: {},
      default_machine_provider_options: {
        image: 'new-image',
        region: 'new-region',
        sleep_after_ms: 60_000,
      },
      default_cwd: '/new/workspace',
      provider_config: {
        workspace: 'new-workspace',
        allowed_images: ['old-image'],
        allowed_regions: ['old-region'],
      },
      max_total_memory_mb: 7685,
      min_machine_memory_mb: 513,
      max_machine_memory_mb: 2049,
    })
    expect(request.default_machine_provider_options).not.toHaveProperty('startup_script')
  })

  it('uses Daytona max-machine resources as its primary editable size', () => {
    const pool = machinePool({
      provider: 'daytona',
      default_machine_cpu: null,
      default_machine_memory_mb: null,
      default_machine_provider_options: {
        snapshot: 'snapshot-1',
        target: 'us',
      },
      max_total_cpu: 12,
      max_total_memory_mb: 9219,
      max_machine_cpu: 4,
      max_machine_memory_mb: 3073,
    })

    const values = machinePoolFormFromPool(pool)

    if (values === null) throw new Error('expected supported provider form values')
    expect(values).toMatchObject({
      provider: 'daytona',
      image: 'snapshot-1',
      location: 'us',
      cpu: '4',
      memoryGb: '3',
      maxMachineCpu: '',
      maxMachineMemoryGb: '',
    })
    const request = machinePoolUpdateRequest(pool, values)
    expect(request).toMatchObject({
      max_machine_cpu: 4,
      max_machine_memory_mb: 3073,
      max_total_memory_mb: 9219,
    })
    expect(request).not.toHaveProperty('default_machine_cpu')
    expect(request).not.toHaveProperty('default_machine_memory_mb')
  })

  it('serializes only organization-editable fields for a cluster pool', () => {
    const pool = machinePool({
      management_kind: 'cluster',
      provider_auth_secret_id: undefined,
      default_machine_provider_options: {
        image: 'cluster-image',
        metro: 'sfo',
        sleep_after_ms: 60_000,
        startup_script: 'echo old',
      },
      min_machine_cpu: 1,
      min_machine_memory_mb: 512,
      max_machine_cpu: 2,
      max_machine_memory_mb: 2048,
    })
    const values = machinePoolFormFromPool(pool)
    if (values === null) throw new Error('expected supported provider form values')

    const edited = {
      ...values,
      name: '',
      description: 'not editable',
      image: '',
      location: '',
      secretId: '',
      maxMachines: '',
      maxTotalCpu: 'not editable',
      maxTotalMemoryGb: 'not editable',
      startupScript: 'echo new',
      cpu: '2',
      memoryGb: '2',
      minMachineCpu: '1',
      minMachineMemoryGb: '1',
      maxMachineCpu: '4',
      maxMachineMemoryGb: '4',
      deleteAfterIdleMinutes: '15',
    }

    expect(machinePoolFormValid(edited, 'cluster-edit')).toBe(true)
    const request = machinePoolUpdateRequest(pool, edited)
    expect(request).toEqual({
      default_machine_cpu: 2,
      default_machine_memory_mb: 2048,
      default_machine_env: {},
      default_machine_secret_env: {},
      min_machine_cpu: 1,
      min_machine_memory_mb: 1024,
      max_machine_cpu: 4,
      max_machine_memory_mb: 4096,
      delete_after_idle_minutes: 15,
    })
  })

  it('uses only applicable resource fields for cluster providers', () => {
    const blaxel = machinePool({
      management_kind: 'cluster',
      provider: 'blaxel',
      provider_auth_secret_id: undefined,
      default_machine_cpu: null,
      default_machine_memory_mb: 1024,
      default_machine_provider_options: { image: 'image', region: 'us' },
      provider_config: { workspace: 'workspace' },
      max_total_cpu: null,
      min_machine_cpu: null,
      max_machine_cpu: null,
    })
    const blaxelValues = machinePoolFormFromPool(blaxel)
    if (blaxelValues === null) throw new Error('expected Blaxel form values')
    const blaxelRequest = machinePoolUpdateRequest(blaxel, blaxelValues)
    expect(blaxelRequest).toHaveProperty('default_machine_memory_mb', 1024)
    expect(blaxelRequest).toHaveProperty('max_machine_memory_mb', 1024)
    expect(blaxelRequest).not.toHaveProperty('default_machine_cpu')
    expect(blaxelRequest).not.toHaveProperty('min_machine_cpu')
    expect(blaxelRequest).not.toHaveProperty('max_machine_cpu')

    const daytona = machinePool({
      management_kind: 'cluster',
      provider: 'daytona',
      provider_auth_secret_id: undefined,
      default_machine_cpu: null,
      default_machine_memory_mb: null,
      default_machine_provider_options: { snapshot: 'snapshot', target: 'us' },
      max_machine_cpu: 4,
      max_machine_memory_mb: 3072,
    })
    const daytonaValues = machinePoolFormFromPool(daytona)
    if (daytonaValues === null) throw new Error('expected Daytona form values')
    const daytonaRequest = machinePoolUpdateRequest(daytona, daytonaValues)
    expect(daytonaRequest).toHaveProperty('max_machine_cpu', 4)
    expect(daytonaRequest).toHaveProperty('max_machine_memory_mb', 3072)
    expect(daytonaRequest).not.toHaveProperty('default_machine_cpu')
    expect(daytonaRequest).not.toHaveProperty('default_machine_memory_mb')
  })

  it('rejects unsupported and changed providers', () => {
    const unsupported = machinePool({ provider: 'future-provider' })
    expect(machinePoolFormFromPool(unsupported)).toBeNull()

    const pool = machinePool()
    expect(() =>
      machinePoolUpdateRequest(pool, { ...machinePoolFormDefaults, provider: 'daytona' }),
    ).toThrow('machine pool provider cannot be changed')
  })
})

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

describe('machine pool connection checks', () => {
  it('checks the saved provider config with the form fields on top', () => {
    const modal = machinePoolFormAfterProviderChange(
      { ...machinePoolFormDefaults, secretId: 'secret_1' },
      'modal',
    )
    expect(
      machinePoolConnectionCheckRequest(
        { ...modal, providerScope: 'agents' },
        { app: 'omnara', environment: 'staging' },
      ).provider_config,
    ).toEqual({ app: 'agents', environment: 'staging' })
    const arker = machinePoolFormAfterProviderChange(modal, 'arker')
    expect(
      machinePoolConnectionCheckRequest(arker, { api_base_url: 'https://arker.example/api' })
        .provider_config,
    ).toEqual({ api_base_url: 'https://arker.example/api' })
    expect(
      machinePoolConnectionCheckRequest({
        ...arker,
        image: 'ubuntu-base',
        startupScript: 'apt-get update',
      }).default_machine_provider_options,
    ).toEqual({ region: 'aws-us-west-2' })
  })
})

it('lists providers alphabetically', () => {
  expect(machinePoolProviders.map((provider) => provider.label)).toEqual([
    'Agent37',
    'Arker',
    'Blaxel',
    'boxd',
    'CreateOS',
    'Daytona',
    'Docker',
    'E2B',
    'Freestyle',
    'Kubernetes',
    'Modal',
    'Novita',
    'Superserve',
    'Tenki',
    'Unikraft',
  ])
})
