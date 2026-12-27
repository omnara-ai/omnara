package blaxel

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/require"
)

const testStartupScriptEnvVar = "OMNARA_STARTUP_SCRIPT_PAYLOAD"

func testInstallationID() uuid.UUID {
	return uuid.MustParse("00000000-0000-0000-0000-000000000002")
}

func mustSandboxOwnershipLabels(
	t testing.TB,
	installationID, machineID uuid.UUID,
) map[string]string {
	t.Helper()
	installationOwner, machineOwner, err := sandboxOwnershipLabelValues(installationID, machineID)
	require.NoError(t, err, "build sandbox ownership labels")
	return map[string]string{installationLabel: installationOwner, machineLabel: machineOwner}
}

func testMachineProvisioning(
	t *testing.T,
	providerOptionOverrides map[string]any,
) executionstore.MachineProvisioningConfig {
	t.Helper()
	options := map[string]json.RawMessage{
		"image":  testutil.MustRawJSON(t, "blaxel/base-image:latest"),
		"region": testutil.MustRawJSON(t, "us-pdx-1"),
	}
	for key, value := range providerOptionOverrides {
		options[key] = testutil.MustRawJSON(t, value)
	}
	memoryMB := 1024
	return executionstore.MachineProvisioningConfig{
		MemoryMB: &memoryMB, ProviderOptions: options,
	}
}

func sandboxEnvMap(envs []sandboxEnv) map[string]string {
	env := make(map[string]string, len(envs))
	for _, entry := range envs {
		env[entry.Name] = entry.Value
	}
	return env
}
