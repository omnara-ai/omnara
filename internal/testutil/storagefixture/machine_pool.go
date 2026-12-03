package storagefixture

import (
	"encoding/json"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

type DefaultMachineFields struct {
	DefaultMachineCPU             int
	DefaultMachineMemoryMB        int
	DefaultMachineEnv             json.RawMessage
	DefaultMachineSecretEnv       json.RawMessage
	DefaultMachineProviderOptions json.RawMessage
}

func MachinePoolInputWithDefaultMachine(
	input executionstore.CreateMachinePoolInput,
	fields DefaultMachineFields,
) executionstore.CreateMachinePoolInput {
	if fields.DefaultMachineCPU != 0 {
		input.DefaultMachineCPU = new(fields.DefaultMachineCPU)
	}
	if fields.DefaultMachineMemoryMB != 0 {
		input.DefaultMachineMemoryMB = new(fields.DefaultMachineMemoryMB)
	}
	input.DefaultMachineEnv = fields.DefaultMachineEnv
	input.DefaultMachineSecretEnv = fields.DefaultMachineSecretEnv
	input.DefaultMachineProviderOptions = fields.DefaultMachineProviderOptions
	return input
}

func CompleteMachinePoolInput(
	input executionstore.CreateMachinePoolInput,
) executionstore.CreateMachinePoolInput {
	if input.DefaultMachineCPU == nil {
		input.DefaultMachineCPU = new(1)
	}
	if input.DefaultMachineMemoryMB == nil {
		input.DefaultMachineMemoryMB = new(1024)
	}
	input.DefaultMachineEnv = NormalizedJSON(input.DefaultMachineEnv)
	input.DefaultMachineSecretEnv = NormalizedJSON(input.DefaultMachineSecretEnv)
	input.DefaultMachineProviderOptions = NormalizedJSON(input.DefaultMachineProviderOptions)
	if input.MaxTotalCPU == nil {
		input.MaxTotalCPU = new(32)
	}
	if input.MaxTotalMemoryMB == nil {
		input.MaxTotalMemoryMB = new(65536)
	}
	if input.MaxMachineCPU == nil {
		input.MaxMachineCPU = input.MaxTotalCPU
	}
	if input.MaxMachineMemoryMB == nil {
		input.MaxMachineMemoryMB = input.MaxTotalMemoryMB
	}
	return input
}

func NormalizedJSON(value json.RawMessage) json.RawMessage {
	if len(value) == 0 {
		return json.RawMessage(`{}`)
	}
	return value
}
