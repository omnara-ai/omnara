import type { MachinePool } from '@omnara/sdk'

import type { MachinePoolFormValues } from './MachinePoolDialogState'
import { machinePoolProviderDefinitions } from './machinePoolProviders'

export const machinePoolProviders = Object.entries(machinePoolProviderDefinitions)
  .map(([value, definition]) => ({ value, label: definition.label }))
  .sort((a, b) => a.label.localeCompare(b.label))

export function machinePoolCreatableProviders(
  dockerPoolsEnabled: boolean,
  kubernetesPoolsEnabled = false,
) {
  return machinePoolProviders.filter(
    (option) =>
      (dockerPoolsEnabled || option.value !== 'docker') &&
      (kubernetesPoolsEnabled || option.value !== 'kubernetes'),
  )
}

export function machinePoolProviderLabel(provider: string) {
  return machinePoolProviders.find((option) => option.value === provider)?.label ?? provider
}

function withoutKey(config: MachinePool['provider_config'], key: string) {
  return Object.fromEntries(Object.entries(config).filter(([name]) => name !== key))
}

export function scopedProviderConfig(
  values: MachinePoolFormValues,
  saved?: MachinePool['provider_config'],
) {
  const definition = machinePoolProviderDefinitions[values.provider]
  let config = { ...saved }
  if (definition.scope) config[definition.scope.key] = values.providerScope.trim()
  if (definition.namespace) {
    const value = values.providerNamespace.trim()
    if (value === '') config = withoutKey(config, definition.namespace.key)
    else config[definition.namespace.key] = value
  }
  if (definition.runtimeClassName) {
    const value = values.providerRuntimeClass.trim()
    if (value === '') config = withoutKey(config, definition.runtimeClassName.key)
    else config[definition.runtimeClassName.key] = value
  }
  return definition.scope || definition.namespace || definition.runtimeClassName
    ? config
    : undefined
}
