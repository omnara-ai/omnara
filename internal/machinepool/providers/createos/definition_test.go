package createos

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateOSProviderConfigAcceptsEmptyConfig(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, json.RawMessage("null"), json.RawMessage(`{}`)} {
		config, err := parseProviderConfig(raw)
		require.NoError(t, err, "parse provider config %s", raw)
		require.Nil(t, config.AllowedShapes, "provider config = %+v, want no allowlists", config)
		require.Nil(t, config.AllowedRootFSes, "provider config = %+v, want no allowlists", config)
	}
}

func TestCreateOSProviderConfigRejectsUnknownAndInvalidFields(t *testing.T) {
	for name, raw := range map[string]string{
		"api base url":       `{"api_base_url":"https://api.example.test"}`,
		"regions":            `{"allowed_regions":["us"]}`,
		"empty shapes":       `{"allowed_shapes":[]}`,
		"mixed wildcard":     `{"allowed_shapes":["*","s-1vcpu-1gb"]}`,
		"empty rootfs entry": `{"allowed_rootfses":[" "]}`,
	} {
		_, err := parseProviderConfig(json.RawMessage(raw))
		assert.Error(t, err, "%s: parse provider config accepted %s", name, raw)
	}
}

func TestCreateOSProviderOptionsRequireShapeAndRootFS(t *testing.T) {
	_, err := parseProviderOptions(nil)
	require.Error(t, err, "parse provider options accepted a machine config with no provider options")
	for name, options := range map[string]map[string]json.RawMessage{
		"no shape":        testOptions(t, "", "devbox:1", ""),
		"wildcard shape":  testOptions(t, "*", "devbox:1", ""),
		"no rootfs":       testOptions(t, "s-1vcpu-1gb", "", ""),
		"wildcard rootfs": testOptions(t, "s-1vcpu-1gb", "*", ""),
	} {
		_, err := parseProviderOptions(options)
		assert.Error(t, err, "%s: parse provider options accepted %v", name, options)
	}
}

func TestCreateOSProviderOptionsRejectUnknownKeys(t *testing.T) {
	options := testOptions(t, "s-1vcpu-1gb", "devbox:1", "")
	options["region"] = testutil.MustRawJSON(t, "us")
	if _, err := parseProviderOptions(options); err == nil || !strings.Contains(err.Error(), "region") {
		t.Fatalf("parse provider options error = %v, want region rejected", err)
	}
}

func TestCreateOSProviderOptionsAcceptFractionalShapesAndTrim(t *testing.T) {
	options, err := parseProviderOptions(testOptions(t, " s-0.25vcpu-512mb ", " devbox:1 ", ""))
	require.NoError(t, err, "parse provider options")
	require.Equal(t, "s-0.25vcpu-512mb", options.Shape, "provider options = %+v, want trimmed values", options)
	require.Equal(t, "devbox:1", options.RootFS, "provider options = %+v, want trimmed values", options)
}

func TestCreateOSProviderOptionsBoundStartupScriptToOneEnvValue(t *testing.T) {
	if _, err := parseProviderOptions(
		testOptions(t, "s-1vcpu-1gb", "devbox:1", strings.Repeat("a", 3072)),
	); err != nil {
		t.Fatalf("parse provider options with the largest startup script: %v", err)
	}
	_, err := parseProviderOptions(testOptions(t, "s-1vcpu-1gb", "devbox:1", strings.Repeat("a", 3073)))
	require.Error(t, err, "parse provider options error")
	require.Contains(t, err.Error(), "at most 3072 bytes", "parse provider options error")
}

func TestCreateOSValidatePoolEnforcesAllowlists(t *testing.T) {
	config := testutil.MustRawJSON(t, map[string]any{
		"allowed_shapes":   []string{"s-1vcpu-1gb"},
		"allowed_rootfses": []string{"devbox:1"},
	})
	definition := Definition{}
	require.NoError(t, definition.ValidatePool(testPoolPolicy(t, config, "s-1vcpu-1gb", "devbox:1")), "validate pool")
	for name, policy := range map[string]executionstore.MachinePoolProviderPolicy{
		"shape":  testPoolPolicy(t, config, "s-4vcpu-8gb", "devbox:1"),
		"rootfs": testPoolPolicy(t, config, "s-1vcpu-1gb", "ubuntu:26.04"),
	} {
		assert.Error(t, definition.ValidatePool(policy), "validate pool accepted a %s outside the allowlist", name)
	}
}

func TestCreateOSValidateMachineProvisioningDefaultsAllowlistsToPoolOptions(t *testing.T) {
	policy := testPoolPolicy(t, json.RawMessage(`{}`), "s-1vcpu-1gb", "devbox:1")
	definition := Definition{}
	require.NoError(t, definition.ValidateMachineProvisioning(policy,
		testMachineProvisioning(t, "s-1vcpu-1gb", "devbox:1", "echo ready")), "validate machine provisioning")
	for name, provisioning := range map[string]executionstore.MachineProvisioningConfig{
		"shape":  testMachineProvisioning(t, "s-4vcpu-8gb", "devbox:1", ""),
		"rootfs": testMachineProvisioning(t, "s-1vcpu-1gb", "ubuntu:26.04", ""),
	} {
		assert.Error(t, definition.ValidateMachineProvisioning(policy, provisioning),
			"validate machine provisioning accepted a %s other than the pool default", name)
	}
	wildcard := testPoolPolicy(t,
		testutil.MustRawJSON(t, map[string]any{"allowed_shapes": []string{"*"}, "allowed_rootfses": []string{"*"}}),
		"s-1vcpu-1gb", "devbox:1")
	require.NoError(t, definition.ValidateMachineProvisioning(
		wildcard,
		testMachineProvisioning(t, "s-4vcpu-8gb", "ubuntu:26.04", ""),
	), "validate machine provisioning with wildcard allowlists")
}

func TestCreateOSBuildMachineProvisioningIntentLeavesResourcesToTheShape(t *testing.T) {
	policy := testPoolPolicy(t, json.RawMessage(`{}`), "s-1vcpu-1gb", "devbox:1")
	provisioning := testMachineProvisioning(t, "s-1vcpu-1gb", "devbox:1", "")
	cpu := 4
	memoryMB := 8192
	provisioning.CPU = &cpu
	provisioning.MemoryMB = &memoryMB
	intent, err := (Definition{}).BuildMachineProvisioningIntent(policy, provisioning)
	require.NoError(t, err, "build machine provisioning intent")
	require.Nil(t, intent.CPU, "intent = %+v, want the shape to decide cpu and memory", intent)
	require.Nil(t, intent.MemoryMB, "intent = %+v, want the shape to decide cpu and memory", intent)
	_, err = (Definition{}).BuildMachineProvisioningIntent(policy, testMachineProvisioning(t, "", "devbox:1", ""))
	require.Error(t, err, "build machine provisioning intent accepted an empty shape")
}

func TestCreateOSResourcePolicyLetsTheShapeDecide(t *testing.T) {
	policy := (Definition{}).ResourcePolicy()
	for name, contract := range map[string]providers.MachineResourceContract{
		"cpu":       policy.CPU,
		"memory_mb": policy.MemoryMB,
	} {
		if contract.PoolDefault != providers.MachineResourceOptional ||
			contract.Limits != providers.MachineResourceRequired ||
			contract.Provisioning != providers.MachineResourceProviderResolved {
			t.Fatalf("%s contract = %+v, want optional default, required limits, provider resolved", name, contract)
		}
	}
}

func TestCreateOSNewProviderRequiresAnAuthToken(t *testing.T) {
	_, err := (Definition{}).NewProvider(json.RawMessage(`{}`), providers.RuntimeConfig{ProviderAuthToken: " "})
	require.Error(t, err, "new provider error")
	require.Contains(t, err.Error(), "auth token", "new provider error")
}

func TestCreateOSNewProviderUsesThePublicAPI(t *testing.T) {
	machineProvider, err := (Definition{}).NewProvider(json.RawMessage(`{}`),
		providers.RuntimeConfig{OmnaraAPIURL: "https://api.omnara.test/v1", ProviderAuthToken: " token "})
	require.NoError(t, err, "new provider")
	concrete, ok := machineProvider.(*provider)
	require.True(t, ok, "provider has an unexpected implementation")
	client, ok := concrete.api.(*restClient)
	require.True(t, ok, "provider does not use the REST client")
	require.Equal(t, apiBaseURL, client.baseURL, "client")
	require.Equal(t, "token", client.token, "client")
}
