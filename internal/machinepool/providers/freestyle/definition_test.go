package freestyle

import (
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestDefinitionCreatesProvider(t *testing.T) {
	runtime, err := (Definition{}).NewProvider(nil,
		providers.RuntimeConfig{OmnaraAPIURL: "https://api.omnara.test/v1", ProviderAuthToken: "token"})
	require.NoError(t, err, "create freestyle provider")
	provider, ok := runtime.(*provider)
	require.True(t, ok, "provider type = %T, want *provider", runtime)
	client, ok := provider.api.(*restClient)
	if !ok || client.apiBaseURL != apiBaseURL || client.apiToken != "token" {
		t.Fatalf("REST client = %#v", provider.api)
	}
	require.Equal(t, "https://api.omnara.test/v1", provider.omnaraAPIURL, "Omnara API URL")
}

func TestDefinitionRequiresToken(t *testing.T) {
	_, err := (Definition{}).NewProvider(nil, providers.RuntimeConfig{})
	require.Error(t, err, "missing token error")
	require.Contains(t, err.Error(), "auth token is required", "missing token error")
}

func TestDefinitionValidatesSnapshotAllowlistAndSleepAfter(t *testing.T) {
	policy := validPolicy(t)
	policy.ProviderConfig = json.RawMessage(`{"allowed_snapshots":["ubuntu-24.04"]}`)
	require.NoError(t, (Definition{}).ValidateMachineProvisioning(policy, testProvisioning(t)),
		"validate freestyle provisioning")

	provisioning := testProvisioning(t)
	provisioning.ProviderOptions["snapshot"] = rawJSON(t, "other-snapshot")
	err := (Definition{}).ValidateMachineProvisioning(policy, provisioning)
	require.Error(t, err, "disallowed snapshot error")
	require.Contains(t, err.Error(), "allowed_snapshots", "disallowed snapshot error")

	provisioning = testProvisioning(t)
	provisioning.ProviderOptions["sleep_after_ms"] = rawJSON(t, 29999)
	err = (Definition{}).ValidateMachineProvisioning(policy, provisioning)
	require.Error(t, err, "short sleep_after_ms error")
	require.Contains(t, err.Error(), "sleep_after_ms must be at least 30000", "short sleep_after_ms error")
	provisioning.ProviderOptions["sleep_after_ms"] = rawJSON(t, 30000)
	require.NoError(t, (Definition{}).ValidateMachineProvisioning(policy, provisioning), "validate sleep_after_ms")
}

func TestDefinitionRejectsUnknownProviderOptions(t *testing.T) {
	provisioning := testProvisioning(t)
	provisioning.ProviderOptions["region"] = rawJSON(t, "us-west")
	err := (Definition{}).ValidateMachineProvisioning(validPolicy(t), provisioning)
	require.Error(t, err, "unknown provider option error")
	require.Contains(t, err.Error(), `unknown field "region"`, "unknown provider option error")
}

func validPolicy(t *testing.T) executionstore.MachinePoolProviderPolicy {
	t.Helper()
	maxCPU := 8
	maxMemoryMB := 16384
	return executionstore.MachinePoolProviderPolicy{
		DefaultProvisioning: testProvisioning(t),
		ResourceLimits: executionstore.MachineResourceLimits{
			MaxTotalCPU:        &maxCPU,
			MaxTotalMemoryMB:   &maxMemoryMB,
			MaxMachineCPU:      &maxCPU,
			MaxMachineMemoryMB: &maxMemoryMB,
		},
	}
}
