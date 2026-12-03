package executionstore

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/require"
)

func testMachineProvisioning(
	t *testing.T,
	cpu int,
	memoryMB int,
	providerOptions map[string]any,
) MachineProvisioningConfig {
	t.Helper()
	rawProviderOptions := make(map[string]json.RawMessage, len(providerOptions))
	for key, value := range providerOptions {
		rawProviderOptions[key] = mustTestRawJSON(t, value)
	}
	return MachineProvisioningConfig{
		CPU:             &cpu,
		MemoryMB:        &memoryMB,
		ProviderOptions: rawProviderOptions,
	}
}

func testMachineProvisioningOverlay(
	t *testing.T,
	cpu *int,
	memoryMB *int,
	providerOptions map[string]any,
) MachineProvisioningOverlay {
	t.Helper()
	var rawProviderOptions map[string]json.RawMessage
	if providerOptions != nil {
		rawProviderOptions = make(map[string]json.RawMessage, len(providerOptions))
		for key, value := range providerOptions {
			rawProviderOptions[key] = mustTestRawJSON(t, value)
		}
	}
	return MachineProvisioningOverlay{
		CPU:             cpu,
		MemoryMB:        memoryMB,
		ProviderOptions: rawProviderOptions,
	}
}

func requireMachineProvisioningForTest(
	t *testing.T,
	got MachineProvisioningConfig,
	want MachineProvisioningConfig,
) {
	t.Helper()
	require.Equal(t, "", cmp.Diff(want.CPU, got.CPU), "machine provisioning cpu (-want +got)")
	require.Equal(t, "", cmp.Diff(want.MemoryMB, got.MemoryMB), "machine provisioning memory_mb (-want +got)")
	if len(got.ProviderOptions) != len(want.ProviderOptions) {
		t.Fatalf("machine provisioning provider_options keys = %v, want %v",
			slices.Sorted(maps.Keys(got.ProviderOptions)), slices.Sorted(maps.Keys(want.ProviderOptions)))
	}
	for key, wantValue := range want.ProviderOptions {
		if !sameJSON(got.ProviderOptions[key], wantValue) {
			t.Fatalf("machine provisioning provider_options[%s] = %s, want %s", key, got.ProviderOptions[key],
				wantValue)
		}
	}
}

func requireMachineEnvironmentForTest(t *testing.T, got, want MachineEnvironment) {
	t.Helper()
	require.Equal(t, "", cmp.Diff(want, got, cmpopts.EquateEmpty()), "machine environment (-want +got)")
}

func TestMachineProvisioningFromRecordAllowsUnresolvedProviderResources(t *testing.T) {
	provisioning, err := MachineProvisioningFromRecord(MachineRecord{
		ProviderOptions: json.RawMessage(`{"snapshot":"team"}`),
	})
	require.NoError(t, err, "read unresolved machine provisioning")
	require.Nil(t, provisioning.CPU, "unresolved resources = cpu")
	require.Nil(t, provisioning.MemoryMB, "unresolved resources = cpu")
}

func mustTestRawJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err, "marshal json")
	return raw
}
