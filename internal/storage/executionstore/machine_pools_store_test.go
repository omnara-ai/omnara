package executionstore

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/patch"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateClusterMachinePoolUpdate(t *testing.T) {
	value := 2
	text := "changed"
	flag := true
	maxMachines := int32(2)
	secretID := uuid.UUID{1}
	tests := []struct {
		field     string
		input     UpdateMachinePoolInput
		protected bool
	}{
		{field: "OrgID", input: UpdateMachinePoolInput{OrgID: uuid.UUID{1}}},
		{field: "ID", input: UpdateMachinePoolInput{ID: uuid.UUID{1}}},
		{field: "Name", input: UpdateMachinePoolInput{Name: &text}, protected: true},
		{field: "Description", input: UpdateMachinePoolInput{Description: &text}, protected: true},
		{
			field: "DefaultMachineCPU",
			input: UpdateMachinePoolInput{DefaultMachineCPU: patch.NullableInt{Set: true, Value: &value}},
		},
		{
			field: "DefaultMachineMemoryMB",
			input: UpdateMachinePoolInput{DefaultMachineMemoryMB: patch.NullableInt{Set: true, Value: &value}},
		},
		{field: "DefaultMachineEnv", input: UpdateMachinePoolInput{DefaultMachineEnv: json.RawMessage(`{"PLAIN":"value"}`)}},
		{field: "DefaultMachineSecretEnv", input: UpdateMachinePoolInput{DefaultMachineSecretEnv: json.RawMessage(`{"TOKEN":"sec_example"}`)}},
		{
			field:     "DefaultMachineProviderOptions",
			input:     UpdateMachinePoolInput{DefaultMachineProviderOptions: json.RawMessage(`{"startup_script":"echo new"}`)},
			protected: true,
		},
		{field: "DefaultCwd", input: UpdateMachinePoolInput{DefaultCwd: &text}, protected: true},
		{field: "ProviderConfig", input: UpdateMachinePoolInput{ProviderConfig: json.RawMessage(`{}`)}, protected: true},
		{field: "ProviderAuthSecretID", input: UpdateMachinePoolInput{ProviderAuthSecretID: &secretID}, protected: true},
		{field: "RuntimeProtectionEnabled", input: UpdateMachinePoolInput{RuntimeProtectionEnabled: &flag}, protected: true},
		{field: "MaxTotalMachines", input: UpdateMachinePoolInput{MaxTotalMachines: &maxMachines}, protected: true},
		{field: "MaxTotalCPU", input: UpdateMachinePoolInput{MaxTotalCPU: patch.NullableInt{Set: true}}, protected: true},
		{
			field:     "MaxTotalMemoryMB",
			input:     UpdateMachinePoolInput{MaxTotalMemoryMB: patch.NullableInt{Set: true}},
			protected: true,
		},
		{field: "MinMachineCPU", input: UpdateMachinePoolInput{MinMachineCPU: patch.NullableInt{Set: true, Value: &value}}},
		{
			field: "MinMachineMemoryMB",
			input: UpdateMachinePoolInput{MinMachineMemoryMB: patch.NullableInt{Set: true, Value: &value}},
		},
		{field: "MaxMachineCPU", input: UpdateMachinePoolInput{MaxMachineCPU: patch.NullableInt{Set: true, Value: &value}}},
		{
			field: "MaxMachineMemoryMB",
			input: UpdateMachinePoolInput{MaxMachineMemoryMB: patch.NullableInt{Set: true, Value: &value}},
		},
		{
			field: "DeleteAfterIdleMinutes",
			input: UpdateMachinePoolInput{DeleteAfterIdleMinutes: patch.NullableInt{Set: true, Value: &value}},
		},
		{field: "Metadata", input: UpdateMachinePoolInput{Metadata: resourcemeta.Metadata{}}, protected: true},
	}
	classified := make(map[string]struct{}, len(tests))
	for _, test := range tests {
		_, duplicate := classified[test.field]
		require.False(t, duplicate, "UpdateMachinePoolInput field %s is classified more than once", test.field)
		classified[test.field] = struct{}{}
		t.Run(test.field, func(t *testing.T) {
			err := validateClusterMachinePoolUpdate(test.input)
			if !test.protected && err != nil {
				t.Fatalf("editable cluster field error = %v", err)
			}
			if test.protected && !errors.Is(err, storeerr.ErrStateTransitionConflict) {
				t.Fatalf("protected cluster field error = %v, want state transition conflict", err)
			}
		})
	}
	inputType := reflect.TypeOf(UpdateMachinePoolInput{})
	for fieldIndex := range inputType.NumField() {
		fieldName := inputType.Field(fieldIndex).Name
		_, ok := classified[fieldName]
		assert.True(t, ok, "UpdateMachinePoolInput field %s has no cluster update behavior test", fieldName)
	}
}

func TestPrepareMachinePoolConfigInputAllowsIndependentResourceDefaultsAndCaps(t *testing.T) {
	value := 1
	for _, test := range []struct {
		name  string
		apply func(*CreateMachinePoolInput)
	}{
		{name: "no resource policy", apply: func(*CreateMachinePoolInput) {}},
		{name: "cpu default only", apply: func(input *CreateMachinePoolInput) { input.DefaultMachineCPU = &value }},
		{name: "memory default only", apply: func(input *CreateMachinePoolInput) { input.DefaultMachineMemoryMB = &value }},
		{name: "cpu total cap only", apply: func(input *CreateMachinePoolInput) { input.MaxTotalCPU = &value }},
		{name: "memory total cap only", apply: func(input *CreateMachinePoolInput) { input.MaxTotalMemoryMB = &value }},
		{name: "cpu machine cap only", apply: func(input *CreateMachinePoolInput) { input.MaxMachineCPU = &value }},
		{name: "memory machine cap only", apply: func(input *CreateMachinePoolInput) { input.MaxMachineMemoryMB = &value }},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := CreateMachinePoolInput{
				ManagementKind:                management.Cluster,
				ProviderAuthEnvVar:            "TEST_PROVIDER_TOKEN",
				DefaultMachineProviderOptions: json.RawMessage(`{}`),
				MaxTotalMachines:              1,
			}
			test.apply(&input)
			_, err := prepareMachinePoolConfigInput(&input)
			require.NoError(t, err, "prepare independent machine pool resources")
		})
	}
}

func TestPrepareMachinePoolConfigInputValidatesIdleDeletionMinutes(t *testing.T) {
	for _, test := range []struct {
		minutes *int
		valid   bool
	}{{valid: true}, {minutes: new(0), valid: false}, {minutes: new(4), valid: false}, {minutes: new(5), valid: true}} {
		input := CreateMachinePoolInput{
			ManagementKind:                management.Cluster,
			ProviderAuthEnvVar:            "TEST_PROVIDER_TOKEN",
			DefaultMachineProviderOptions: json.RawMessage(`{}`),
			MaxTotalMachines:              1,
			DeleteAfterIdleMinutes:        test.minutes,
		}
		_, err := prepareMachinePoolConfigInput(&input)
		require.Equal(t, test.valid, err == nil, "delete_after_idle_minutes %v error = %v", test.minutes, err)
	}
}

func TestDefaultMachinePoolTemplateRejectsProxyPasswordSecrets(t *testing.T) {
	secretID, err := publicid.Encode(publicid.KindSecret, uuid.New())
	require.NoError(t, err)
	template := DefaultMachinePoolTemplate{
		Name:                          "default-pool",
		Provider:                      "test.provider",
		ProviderAuthEnvVar:            "TEST_PROVIDER_TOKEN",
		DefaultMachineCPU:             new(1),
		DefaultMachineMemoryMB:        new(1024),
		DefaultMachineProviderOptions: json.RawMessage(`{}`),
		ProviderConfig:                json.RawMessage(`{"outbound_proxy":{"url":"https://proxy.example.com"}}`),
		MaxTotalMachines:              1,
	}
	require.NoError(t, ValidateDefaultMachinePoolTemplate(template, mergingMachinePoolProviders{}))
	for _, key := range []string{"password_secret_id", "PASSWORD_SECRET_ID"} {
		template.ProviderConfig = json.RawMessage(`{"outbound_proxy":{"url":"https://proxy.example.com",` +
			`"username":"omnara","` + key + `":"` + secretID + `"}}`)
		require.Error(t, ValidateDefaultMachinePoolTemplate(template, mergingMachinePoolProviders{}), key)
	}
}

func TestCheckProvisioningResourceAdmissionEnforcesMinimums(t *testing.T) {
	err := checkProvisioningResourceAdmission(0, 0, MachinePoolResources{},
		MachinePoolResources{CPU: 1, MemoryMB: 1024},
		MachineResourceLimits{MinMachineCPU: new(2), MinMachineMemoryMB: new(2048)})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict,
		"provisioning minimum error = %v, want state transition conflict", err)
}

func TestValidateMachineResourcesWithinPerMachineLimitsIgnoresAggregateLimits(t *testing.T) {
	maxTotalCPU := 0
	maxTotalMemoryMB := 64
	maxMachineMemoryMB := 128
	err := validateMachineResourcesWithinPerMachineLimits(
		MachinePoolResources{CPU: 1, MemoryMB: 128},
		MachineResourceLimits{
			MaxTotalCPU:        &maxTotalCPU,
			MaxTotalMemoryMB:   &maxTotalMemoryMB,
			MaxMachineMemoryMB: &maxMachineMemoryMB,
		},
	)
	require.NoError(t, err, "total caps influenced machine shape validation")
}

func TestValidateMachineResourcesWithinPerMachineLimitsEnforcesMinimums(t *testing.T) {
	for _, test := range []struct {
		name      string
		resources MachinePoolResources
		limits    MachineResourceLimits
		want      string
	}{
		{
			name:      "cpu",
			resources: MachinePoolResources{CPU: 1, MemoryMB: 2048},
			limits:    MachineResourceLimits{MinMachineCPU: new(2)},
			want:      "cpu is below min_machine_cpu",
		},
		{
			name:      "memory",
			resources: MachinePoolResources{CPU: 2, MemoryMB: 1024},
			limits:    MachineResourceLimits{MinMachineMemoryMB: new(2048)},
			want:      "memory_mb is below min_machine_memory_mb",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateMachineResourcesWithinPerMachineLimits(test.resources, test.limits)
			require.Error(t, err, "minimum validation error")
			require.Equal(t, test.want, err.Error(), "minimum validation error")
		})
	}

	require.NoError(t, validateMachineResourcesWithinPerMachineLimits(
		MachinePoolResources{},
		MachineResourceLimits{MinMachineCPU: new(2), MinMachineMemoryMB: new(2048)},
	), "unresolved resources rejected before provider resolution")
}

func TestValidateProjectMachinePoolGrantStaticPolicyMinimums(t *testing.T) {
	maxMachineCPU := 8
	for _, test := range []struct {
		name   string
		pool   MachinePoolRecord
		config projectMachinePoolGrantConfig
		want   string
	}{
		{
			name:   "below pool minimum",
			pool:   MachinePoolRecord{MinMachineCPU: new(4), MaxMachineCPU: &maxMachineCPU},
			config: projectMachinePoolGrantConfig{MinMachineCPU: new(2)},
			want:   "pool grant min_machine_cpu cannot be lower than machine pool min_machine_cpu",
		},
		{
			name:   "without pool maximum",
			config: projectMachinePoolGrantConfig{MinMachineCPU: new(2)},
			want:   "pool grant min_machine_cpu is not supported by the machine pool",
		},
		{
			name:   "above pool maximum",
			pool:   MachinePoolRecord{MaxMachineCPU: &maxMachineCPU},
			config: projectMachinePoolGrantConfig{MinMachineCPU: new(9)},
			want:   "pool grant min_machine_cpu cannot exceed max_machine_cpu",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateProjectMachinePoolGrantStaticPolicy(test.config, test.pool)
			require.Error(t, err, "static minimum policy error")
			require.Equal(t, test.want, err.Error(), "static minimum policy error")
		})
	}
}
