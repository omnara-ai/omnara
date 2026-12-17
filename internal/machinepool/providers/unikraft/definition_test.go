package unikraft

import (
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestDefinitionCreatesProviderFromConfig(t *testing.T) {
	runtime, err := (Definition{}).NewProvider(
		json.RawMessage(`{"allowed_images":["registry.example/daemon:latest"],"allowed_metros":["sfo"]}`),
		providers.RuntimeConfig{OmnaraAPIURL: "https://api.omnara.test/v1", ProviderAuthToken: "token"},
	)
	require.NoError(t, err, "create provider")
	provider, ok := runtime.(*provider)
	require.True(t, ok, "provider type = %T, want *provider", runtime)
	require.Equal(t, "", provider.apiBaseURL, "api base url")
	require.Equal(t, "https://api.omnara.test/v1", provider.omnaraAPIURL, "omnara API URL")
}

func TestDefinitionCreatesProviderWithCustomBaseURL(t *testing.T) {
	runtime, err := (Definition{}).NewProvider(
		json.RawMessage(
			`{"api_base_url":"https://api.custom.example/","allowed_images":["registry.example/daemon:latest"],"allowed_metros":["sfo"]}`,
		),
		providers.RuntimeConfig{OmnaraAPIURL: "https://api.omnara.test/v1", ProviderAuthToken: "token"},
	)
	require.NoError(t, err, "create provider")
	provider, ok := runtime.(*provider)
	require.True(t, ok, "provider type = %T, want *provider", runtime)
	require.Equal(t, "token", provider.apiToken, "provider config apiToken")
	require.Equal(t, "https://api.custom.example", provider.apiBaseURL, "provider config apiToken")
}

func TestValidateProviderConfigRejectsInvalidUnikraftBaseURL(t *testing.T) {
	require.Error(t, validateProvisioningForTest(validProvisioning(), validProvisioning(),
		json.RawMessage(`{"api_base_url":"not-a-url"}`)), "expected invalid unikraft api base url to fail")
}

func TestValidateProviderConfigRejectsUnikraftUnknownFields(t *testing.T) {
	require.Error(t, validateProvisioningForTest(validProvisioning(), validProvisioning(),
		json.RawMessage(`{"extra":true}`)), "expected unknown unikraft provider config field to fail")
}

func TestValidateProviderConfigRejectsInvalidUnikraftMachineConfig(t *testing.T) {
	machineProvisioning := validProvisioning()
	delete(machineProvisioning.ProviderOptions, "image")
	err := validateProvisioningForTest(machineProvisioning, machineProvisioning, json.RawMessage(`{}`))
	require.Error(t, err, "expected missing unikraft image to fail")
}

func TestValidateProviderConfigRejectsWildcardImage(t *testing.T) {
	machineProvisioning := validProvisioning()
	machineProvisioning.ProviderOptions["image"] = json.RawMessage(`"*"`)
	err := validateProvisioningForTest(machineProvisioning, machineProvisioning, json.RawMessage(`{}`))
	require.Error(t, err, "wildcard image error")
	require.Contains(t, err.Error(), `must not be "*"`, "wildcard image error")
}

func TestValidatePoolRejectsUnikraftUnknownProviderOptions(t *testing.T) {
	machineProvisioning := validProvisioning()
	machineProvisioning.ProviderOptions["extra"] = json.RawMessage(`true`)
	err := validateProvisioningForTest(machineProvisioning, machineProvisioning, json.RawMessage(`{}`))
	require.Error(t, err, "expected unknown unikraft config field to fail")
}

func TestValidateProviderConfigAllowsWildcardAllowlists(t *testing.T) {
	err := validateProvisioningForTest(validProvisioning(), validProvisioning(),
		json.RawMessage(`{"allowed_images":["*"],"allowed_metros":["*"]}`))
	require.NoError(t, err, "validate wildcard provider config")
}

func TestValidateProviderConfigRejectsInvalidAllowlists(t *testing.T) {
	for _, tc := range []struct {
		name           string
		providerConfig json.RawMessage
		wantErr        string
	}{
		{
			name:           "empty images",
			providerConfig: json.RawMessage(`{"allowed_images":[],"allowed_metros":["sfo"]}`),
			wantErr:        "allowed_images must not be empty",
		},
		{
			name:           "empty metros",
			providerConfig: json.RawMessage(`{"allowed_images":["registry.example/daemon:latest"],"allowed_metros":[]}`),
			wantErr:        "allowed_metros must not be empty",
		},
		{
			name:           "mixed image wildcard",
			providerConfig: json.RawMessage(`{"allowed_images":["*","registry.example/daemon:latest"],"allowed_metros":["sfo"]}`),
			wantErr:        "allowed_images cannot mix wildcard",
		},
		{
			name:           "mixed metro wildcard",
			providerConfig: json.RawMessage(`{"allowed_images":["registry.example/daemon:latest"],"allowed_metros":["*","sfo"]}`),
			wantErr:        "allowed_metros cannot mix wildcard",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateProvisioningForTest(validProvisioning(), validProvisioning(), tc.providerConfig)
			require.Error(t, err, "validate provider config error")
			require.Contains(t, err.Error(), tc.wantErr, "validate provider config error")
		})
	}
}

func TestValidateProviderConfigDefaultsOmittedAllowlistsToPoolDefault(t *testing.T) {
	poolDefault := validProvisioning()
	require.NoError(t, validateProvisioningForTest(poolDefault, poolDefault,
		json.RawMessage(`{}`)), "validate default-only provider config")

	machineProvisioning := validProvisioning()
	machineProvisioning.ProviderOptions["image"] = json.RawMessage(`"registry.example/other:latest"`)
	err := validateProvisioningForTest(poolDefault, machineProvisioning, json.RawMessage(`{}`))
	require.Error(t, err, "default-only disallowed image error")
	require.Contains(t, err.Error(), "provider_config.allowed_images", "default-only disallowed image error")

	machineProvisioning = validProvisioning()
	machineProvisioning.ProviderOptions["metro"] = json.RawMessage(`"iad"`)
	err = validateProvisioningForTest(poolDefault, machineProvisioning, json.RawMessage(`{}`))
	require.Error(t, err, "default-only disallowed metro error")
	require.Contains(t, err.Error(), "provider_config.allowed_metros", "default-only disallowed metro error")
}

func TestValidatePoolRejectsUnikraftDisallowedImageAndMetro(t *testing.T) {
	machineProvisioning := validProvisioning()
	machineProvisioning.ProviderOptions["image"] = json.RawMessage(`"registry.example/other:latest"`)
	err := validateProvisioningForTest(validProvisioning(), machineProvisioning,
		json.RawMessage(`{"allowed_images":["registry.example/daemon:latest"],"allowed_metros":["sfo"]}`))
	require.Error(t, err, "disallowed image error")
	require.Contains(t, err.Error(), "provider_config.allowed_images", "disallowed image error")

	machineProvisioning = validProvisioning()
	machineProvisioning.ProviderOptions["metro"] = json.RawMessage(`"iad"`)
	err = validateProvisioningForTest(validProvisioning(), machineProvisioning,
		json.RawMessage(`{"allowed_images":["registry.example/daemon:latest"],"allowed_metros":["sfo"]}`))
	require.Error(t, err, "disallowed metro error")
	require.Contains(t, err.Error(), "provider_config.allowed_metros", "disallowed metro error")
}

func validProvisioning() executionstore.MachineProvisioningConfig {
	cpu := 1
	memoryMB := 1024
	return executionstore.MachineProvisioningConfig{
		CPU:      &cpu,
		MemoryMB: &memoryMB,
		ProviderOptions: map[string]json.RawMessage{
			"image": json.RawMessage(`"registry.example/daemon:latest"`),
			"metro": json.RawMessage(`"sfo"`),
		},
	}
}

func validateProvisioningForTest(
	poolDefault executionstore.MachineProvisioningConfig,
	machine executionstore.MachineProvisioningConfig,
	providerConfig json.RawMessage,
) error {
	maxCPU := 8
	maxMemoryMB := 8192
	return (Definition{}).ValidateMachineProvisioning(
		executionstore.MachinePoolProviderPolicy{
			DefaultProvisioning: poolDefault,
			ResourceLimits: executionstore.MachineResourceLimits{
				MaxTotalCPU:        &maxCPU,
				MaxTotalMemoryMB:   &maxMemoryMB,
				MaxMachineCPU:      &maxCPU,
				MaxMachineMemoryMB: &maxMemoryMB,
			},
			ProviderConfig: providerConfig,
		},
		machine,
	)
}
