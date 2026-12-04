package unikraft

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

const testStartupScriptEnvVar = "OMNARA_STARTUP_SCRIPT_PAYLOAD"

func testInstallationID() uuid.UUID {
	return uuid.MustParse("00000000-0000-0000-0000-000000000002")
}

func newTestRESTClient(baseURL, token string, httpClient *http.Client) (*restClient, error) {
	normalizedBaseURL, err := normalizeAPIBaseURL(baseURL)
	if err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: providers.HTTPClientTimeout}
	}
	return &restClient{baseURL: normalizedBaseURL, apiToken: token, httpClient: httpClient}, nil
}

func decodeManagedBootstrapScript(t *testing.T, encoded string) string {
	t.Helper()
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err, "decode bootstrap script")
	return string(decoded)
}

func testMachineProvisioning(t *testing.T, overrides map[string]any) executionstore.MachineProvisioningConfig {
	t.Helper()
	cpu := 1
	memoryMB := 1024
	machineProvisioning := executionstore.MachineProvisioningConfig{
		CPU:      &cpu,
		MemoryMB: &memoryMB,
		ProviderOptions: map[string]json.RawMessage{
			"image": testutil.MustRawJSON(t, "registry.example/daemon:latest"),
			"metro": testutil.MustRawJSON(t, "sfo"),
		},
	}
	for key, value := range overrides {
		switch key {
		case "provider_options":
			optionOverrides, ok := value.(map[string]any)
			require.True(t, ok, "provider_options override has unexpected type: %+v", value)
			for optionKey, optionValue := range optionOverrides {
				machineProvisioning.ProviderOptions[optionKey] = testutil.MustRawJSON(t, optionValue)
			}
		default:
			t.Fatalf("unsupported machine provisioning override %q", key)
		}
	}
	return machineProvisioning
}

func mustInstanceName(t *testing.T, machineID uuid.UUID) string {
	t.Helper()
	name, err := providers.MachineAllocationName(testInstallationID(), machineID)
	require.NoError(t, err, "derive instance name")
	return name
}
