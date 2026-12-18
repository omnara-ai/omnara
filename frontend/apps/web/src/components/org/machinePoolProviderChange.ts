import {
  machinePoolFormAfterProviderChange,
  type MachinePoolFormSetValue,
  type MachinePoolFormValues,
} from './MachinePoolDialogState'
import { isMachinePoolProvider } from './machinePoolProviders'

/** Switches provider and resets every field whose meaning depends on it. */
export function changeMachinePoolProvider(
  values: MachinePoolFormValues,
  setValue: MachinePoolFormSetValue,
  providerValue: string,
) {
  if (!isMachinePoolProvider(providerValue)) return
  const nextValues = machinePoolFormAfterProviderChange(values, providerValue)
  setValue('provider', nextValues.provider)
  setValue('providerScope', nextValues.providerScope)
  setValue('providerNamespace', nextValues.providerNamespace)
  setValue('providerRuntimeClass', nextValues.providerRuntimeClass)
  setValue('image', nextValues.image)
  setValue('location', nextValues.location)
  setValue('cpu', nextValues.cpu)
  setValue('memoryGb', nextValues.memoryGb)
  setValue('maxTotalCpu', nextValues.maxTotalCpu)
  setValue('maxTotalMemoryGb', nextValues.maxTotalMemoryGb)
  setValue('minMachineCpu', nextValues.minMachineCpu)
  setValue('minMachineMemoryGb', nextValues.minMachineMemoryGb)
  setValue('maxMachineCpu', nextValues.maxMachineCpu)
  setValue('maxMachineMemoryGb', nextValues.maxMachineMemoryGb)
  setValue('secretId', nextValues.secretId)
}
