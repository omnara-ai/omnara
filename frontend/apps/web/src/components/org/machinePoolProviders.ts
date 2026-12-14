import type { CreateMachinePoolRequest, MachinePool } from '@omnara/sdk'

import { memoryGbDraft, memoryGbToMb } from '@/lib/machine-memory'

interface MachinePoolProviderDefinition {
  label: string
  resource: {
    optional?: boolean
    key: string
    label: string
    placeholder: string
    description?: string
    descriptionHref?: string
  }
  location?: {
    key: string
    label: string
    placeholder: string
    defaultValue: string
    required: boolean
  }
  scope?: {
    key: string
    label: string
    placeholder: string
    required: boolean
    description?: string
  }
  credential?: {
    label: string
    placeholder: string
    emptyDescription: string
    defaultSecretName: string
    secretValuePlaceholder: string
  }
  resources: {
    cpu: MachinePoolResourceMode
    memoryMb: MachinePoolResourceMode
    defaultCpu?: string
    defaultMemoryGb?: string
  }
}

export type MachinePoolProvider = CreateMachinePoolRequest['provider']
export type MachinePoolResourceMode = 'configured' | 'provider-resolved' | 'unsupported'

const beadMachineSizes = new Map([
  ['xs', { cpu: '1', memoryGb: '2' }],
  ['small', { cpu: '2', memoryGb: '4' }],
  ['medium', { cpu: '4', memoryGb: '8' }],
  ['large', { cpu: '8', memoryGb: '16' }],
  ['xlarge', { cpu: '16', memoryGb: '32' }],
])

export function beadMachineSize(value: string) {
  return beadMachineSizes.get(value.trim() || 'small')
}

export function savedMachinePoolCapacityDrafts(
  pool: MachinePool,
  provider: MachinePoolProvider,
  image: string,
  defaults: { cpu: string; memoryGb: string },
) {
  const resources = machinePoolProviderDefinitions[provider].resources
  const cpu =
    resources.cpu === 'provider-resolved' ? pool.max_machine_cpu : pool.default_machine_cpu
  const memoryMb =
    resources.memoryMb === 'provider-resolved'
      ? pool.max_machine_memory_mb
      : pool.default_machine_memory_mb
  const count = pool.max_total_machines
  const size = provider === 'bead' ? beadMachineSize(image) : undefined
  const memoryDraftOptions = { exact: provider === 'bead' }
  // Limits that match the old defaults can follow a size change. Repair undersized limits too.
  return {
    cpu: size && (cpu === null || cpu <= Number(size.cpu)) ? '' : String(cpu ?? defaults.cpu),
    memoryGb:
      size && (memoryMb === null || memoryMb <= memoryGbToMb(size.memoryGb))
        ? ''
        : memoryGbDraft(memoryMb, memoryDraftOptions) || defaults.memoryGb,
    maxTotalCpu:
      size && cpu !== null && pool.max_total_cpu === cpu * count
        ? ''
        : String(pool.max_total_cpu ?? ''),
    maxTotalMemoryGb:
      size && memoryMb !== null && pool.max_total_memory_mb === memoryMb * count
        ? ''
        : memoryGbDraft(pool.max_total_memory_mb, memoryDraftOptions),
    minMachineMemoryGb: memoryGbDraft(pool.min_machine_memory_mb, memoryDraftOptions),
  }
}

export function machinePoolCapacityDrafts({
  provider,
  image,
  cpu,
  memoryGb,
}: {
  provider: MachinePoolProvider
  image: string
  cpu: string
  memoryGb: string
}) {
  const size = provider === 'bead' ? beadMachineSize(image) : undefined
  return {
    cpu: size && cpu.trim() === '' ? size.cpu : cpu,
    memoryGb: size && memoryGb.trim() === '' ? size.memoryGb : memoryGb,
  }
}

export function machinePoolCoreProviderOptions(
  provider: MachinePoolProvider,
  resource: string,
  location: string,
) {
  const definition = machinePoolProviderDefinitions[provider]
  const options: Record<string, string> = {}
  if (!definition.resource.optional || resource.trim() !== '') {
    options[definition.resource.key] = resource.trim()
  }
  if (definition.location && (definition.location.required || location.trim() !== '')) {
    options[definition.location.key] = location.trim()
  }
  return options
}

const unikraft: MachinePoolProviderDefinition = {
  label: 'Unikraft',
  resource: {
    key: 'image',
    label: 'Image',
    placeholder: 'omnara/agent-sandbox',
    description:
      'Subprocess support is required when using custom images; base-compat is the recommended runtime base.',
    descriptionHref: 'https://unikraft.com/docs/platform/images',
  },
  location: {
    key: 'metro',
    label: 'Metro',
    placeholder: 'sfo',
    defaultValue: 'sfo',
    required: true,
  },
  resources: { cpu: 'configured', memoryMb: 'configured' },
}

const blaxel: MachinePoolProviderDefinition = {
  label: 'Blaxel',
  resource: {
    key: 'image',
    label: 'Image',
    placeholder: 'omnara/agent-sandbox',
    description: "Custom images must include Blaxel's sandbox-api binary.",
    descriptionHref: 'https://docs.blaxel.ai/Sandboxes/Templates',
  },
  location: {
    key: 'region',
    label: 'Region',
    placeholder: 'us-pdx-1',
    defaultValue: 'us-pdx-1',
    required: true,
  },
  scope: {
    key: 'workspace',
    label: 'Workspace',
    placeholder: 'Workspace name',
    required: true,
    description: 'The workspace name in your Blaxel console URL: app.blaxel.ai/{workspace}.',
  },
  resources: { cpu: 'unsupported', memoryMb: 'configured' },
}

const daytona: MachinePoolProviderDefinition = {
  label: 'Daytona',
  resource: {
    key: 'snapshot',
    label: 'Snapshot',
    placeholder: 'Snapshot name',
  },
  location: {
    key: 'target',
    label: 'Target',
    placeholder: 'us',
    defaultValue: 'us',
    required: true,
  },
  resources: { cpu: 'provider-resolved', memoryMb: 'provider-resolved' },
}

const modal: MachinePoolProviderDefinition = {
  label: 'Modal',
  resource: {
    key: 'image',
    label: 'Image',
    placeholder: 'omnara/agent-sandbox',
    description: 'Omnara currently supports public linux/amd64 images for Modal pools.',
    descriptionHref: 'https://modal.com/docs/guide/existing-images',
  },
  location: {
    key: 'region',
    label: 'Region',
    placeholder: 'us-east',
    defaultValue: '',
    required: false,
  },
  scope: {
    key: 'app',
    label: 'App',
    placeholder: 'omnara',
    required: false,
    description: 'Defaults to omnara; created automatically on first provisioning.',
  },
  credential: {
    label: 'Modal credentials',
    placeholder: 'Search secrets for your Modal credentials…',
    emptyDescription: 'No secrets yet — use New secret to store your Modal credentials.',
    defaultSecretName: 'modal-api-credentials',
    secretValuePlaceholder: '{"token_id":"ak-...","token_secret":"as-..."}',
  },
  resources: { cpu: 'configured', memoryMb: 'configured' },
}

const freestyle: MachinePoolProviderDefinition = {
  label: 'Freestyle',
  resource: {
    key: 'snapshot',
    label: 'Snapshot',
    placeholder: 'freestyle/ubuntu-sm',
    description: 'The configured vCPU and memory must be at least the snapshot size.',
    descriptionHref: 'https://www.freestyle.sh/docs/vms/base-snapshots',
  },
  resources: {
    cpu: 'configured',
    memoryMb: 'configured',
    defaultCpu: '2',
    defaultMemoryGb: '4',
  },
}

const tenki: MachinePoolProviderDefinition = {
  label: 'Tenki',
  resource: {
    key: 'image',
    label: 'Image',
    placeholder: 'Tenki base image',
    optional: true,
    description:
      'Leave empty to use the Tenki base image, or enter a Tenki registry image reference.',
    descriptionHref: 'https://tenki.cloud/docs/sandbox/templates',
  },
  resources: { cpu: 'configured', memoryMb: 'configured' },
}

const arker: MachinePoolProviderDefinition = {
  label: 'Arker',
  resource: {
    key: 'source',
    label: 'Source VM',
    placeholder: 'ubuntu-base',
    description: 'Each machine is a fork of this VM, including its disk and running processes.',
    descriptionHref: 'https://arker.ai/docs/vms',
  },
  location: {
    key: 'region',
    label: 'Region',
    placeholder: 'aws-us-west-2',
    defaultValue: 'aws-us-west-2',
    required: true,
  },
  resources: { cpu: 'configured', memoryMb: 'configured' },
}

const boxd: MachinePoolProviderDefinition = {
  label: 'boxd',
  resource: {
    key: 'snapshot',
    label: 'Snapshot',
    placeholder: 'boxd base image',
    optional: true,
    description:
      "Leave empty to use the boxd base image, or enter a saved snapshot's name. Machines take the snapshot's size, or your boxd org's default size without one.",
    descriptionHref: 'https://docs.boxd.sh/guides/snapshots',
  },
  resources: {
    cpu: 'provider-resolved',
    memoryMb: 'provider-resolved',
    defaultCpu: '2',
    defaultMemoryGb: '8',
  },
}

const createos: MachinePoolProviderDefinition = {
  label: 'CreateOS',
  resource: {
    key: 'shape',
    label: 'Shape',
    placeholder: 's-2vcpu-4gb',
    description: 'The max vCPU and memory must be at least the shape size.',
    descriptionHref: 'https://docs.createos.sh/Sandbox/Limits',
  },
  location: {
    key: 'rootfs',
    label: 'Root filesystem',
    placeholder: 'devbox:1',
    defaultValue: 'devbox:1',
    required: true,
  },
  resources: {
    cpu: 'provider-resolved',
    memoryMb: 'provider-resolved',
    defaultCpu: '2',
    defaultMemoryGb: '4',
  },
}

const e2b: MachinePoolProviderDefinition = {
  label: 'E2B',
  resource: {
    key: 'template',
    label: 'Template',
    placeholder: 'code-interpreter-v1',
    description:
      "An E2B public template such as code-interpreter-v1, or one your team built. Machines take the template's CPU and memory, so the max vCPU and memory must be at least that size.",
    descriptionHref: 'https://docs.e2b.dev/template/quickstart',
  },
  resources: {
    cpu: 'provider-resolved',
    memoryMb: 'provider-resolved',
    defaultCpu: '8',
    defaultMemoryGb: '8',
  },
}

const novita: MachinePoolProviderDefinition = {
  label: 'Novita',
  resource: {
    key: 'template',
    label: 'Template',
    placeholder: 'base',
    description:
      "A Novita template name or ID such as base, or one your team built. Machines take the template's CPU and memory, so the max vCPU and memory must be at least that size.",
    descriptionHref: 'https://docs.novita.ai/guides/sandbox-template-build-operations',
  },
  resources: {
    cpu: 'provider-resolved',
    memoryMb: 'provider-resolved',
    defaultCpu: '8',
    defaultMemoryGb: '8',
  },
}

const superserve: MachinePoolProviderDefinition = {
  label: 'Superserve',
  resource: {
    key: 'template',
    label: 'Template',
    placeholder: 'superserve/omnara',
    optional: true,
    description:
      "Leave empty to use superserve/omnara, Superserve's template with Omnara's default development tools, or enter a template name. Machines take the template's vCPU and memory, so the maximums must be at least that size.",
    descriptionHref: 'https://docs.superserve.ai/templates/overview',
  },
  resources: {
    cpu: 'provider-resolved',
    memoryMb: 'provider-resolved',
    defaultCpu: '2',
    defaultMemoryGb: '4',
  },
}

const bead: MachinePoolProviderDefinition = {
  label: 'bead',
  resource: {
    key: 'size',
    label: 'Size',
    placeholder: 'small',
    optional: true,
    description:
      'Choose xs, small, medium, large, or xlarge. The default is small (2 vCPU, 4 GiB). Empty per-machine limits follow the selected size.',
    descriptionHref: 'https://docs.bead.run/sandbox/sizes',
  },
  scope: {
    key: 'api_url',
    label: 'API URL',
    placeholder: 'https://api.bead.run',
    required: false,
  },
  resources: {
    cpu: 'provider-resolved',
    memoryMb: 'provider-resolved',
    defaultCpu: '',
    defaultMemoryGb: '',
  },
}

const agent37: MachinePoolProviderDefinition = {
  label: 'Agent37',
  resource: {
    key: 'template',
    label: 'Template',
    placeholder: 'agent37-omnara',
    optional: true,
    description:
      "Leave empty to use agent37-omnara, Agent37's template with Omnara's default development tools, or enter a template name. Machines are 2 vCPU with 4 GB, or 4 vCPU with 8, 16, or 32 GB.",
    descriptionHref: 'https://www.agent37.com/docs/agents-api/templates',
  },
  resources: {
    cpu: 'configured',
    memoryMb: 'configured',
    defaultCpu: '2',
    defaultMemoryGb: '4',
  },
}

const docker: MachinePoolProviderDefinition = {
  label: 'Docker',
  resource: {
    key: 'image',
    label: 'Image',
    placeholder: 'omnara/agent-sandbox',
    description: 'A public registry image, or any image already on the Docker host.',
    descriptionHref: 'https://docs.omnara.com/self-hosting/docker-machines',
  },
  scope: {
    key: 'api_base_url',
    label: 'Docker API URL',
    placeholder: 'https://docker-host:2376',
    required: true,
    description: "The Docker host's HTTPS address. Docker pools are for demos and testing only.",
  },
  credential: {
    label: 'Docker TLS certificates',
    placeholder: 'Search secrets for your Docker TLS certificates…',
    emptyDescription: 'No secrets yet — use New secret to store your Docker TLS certificates.',
    defaultSecretName: 'docker-tls-certificates',
    secretValuePlaceholder: '{"ca":"-----BEGIN CERTIFICATE-----...","cert":"...","key":"..."}',
  },
  resources: { cpu: 'configured', memoryMb: 'configured' },
}

export const machinePoolProviderDefinitions = {
  unikraft,
  blaxel,
  daytona,
  docker,
  modal,
  freestyle,
  tenki,
  arker,
  boxd,
  createos,
  e2b,
  novita,
  superserve,
  agent37,
  bead,
} satisfies Record<MachinePoolProvider, MachinePoolProviderDefinition>

export function isMachinePoolProvider(value: string): value is MachinePoolProvider {
  return Object.hasOwn(machinePoolProviderDefinitions, value)
}
