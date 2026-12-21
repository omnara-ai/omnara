package agent37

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

func TestAgent37ProviderConfigAcceptsEmptyConfig(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, json.RawMessage("null"), json.RawMessage(`{}`)} {
		config, err := parseProviderConfig(raw)
		require.NoError(t, err, "parse provider config %s", raw)
		require.Nil(t, config.AllowedTemplates, "provider config = %+v, want no allowlist", config)
	}
}

func TestAgent37ProviderConfigRejectsUnknownAndInvalidFields(t *testing.T) {
	for name, raw := range map[string]string{
		"api base url":   `{"api_base_url":"https://api.example.test"}`,
		"empty list":     `{"allowed_templates":[]}`,
		"mixed wildcard": `{"allowed_templates":["*","acme-agent-box"]}`,
		"empty entry":    `{"allowed_templates":[" "]}`,
	} {
		_, err := parseProviderConfig(json.RawMessage(raw))
		assert.Error(t, err, "%s: parse provider config accepted %s", name, raw)
	}
}

func TestAgent37ProviderOptionsDefaultTheTemplate(t *testing.T) {
	options, err := parseProviderOptions(map[string]json.RawMessage{
		"template":       testutil.MustRawJSON(t, " acme-agent-box@2 "),
		"startup_script": testutil.MustRawJSON(t, "echo ready"),
	})
	require.NoError(t, err, "parse provider options")
	if options.Template != "acme-agent-box@2" || options.StartupScript != "echo ready" {
		t.Fatalf("provider options = %+v, want the trimmed template and script", options)
	}
	for name, raw := range map[string]map[string]json.RawMessage{
		"nil":         nil,
		"no template": {"startup_script": testutil.MustRawJSON(t, "echo ready")},
	} {
		options, err := parseProviderOptions(raw)
		require.NoError(t, err, "%s: parse provider options", name)
		if options.Template != "" || options.template() != defaultTemplate {
			t.Fatalf("%s: provider options = %+v, want agent37-omnara by default", name, options)
		}
	}
	for name, raw := range map[string]map[string]json.RawMessage{
		"blank template":    {"template": json.RawMessage(`"  "`)},
		"wildcard template": {"template": json.RawMessage(`"*"`)},
		"newline template":  {"template": json.RawMessage(`"a\nb"`)},
		"unknown key":       {"template": testutil.MustRawJSON(t, testTemplate), "image": json.RawMessage(`"ubuntu"`)},
		"long script":       testOptions(t, testTemplate, strings.Repeat("a", 64*1024+1)),
	} {
		_, err := parseProviderOptions(raw)
		assert.Error(t, err, "%s: parse provider options accepted %v", name, raw)
	}
}

func TestAgent37MachinesUseTheSellableShapes(t *testing.T) {
	for _, shape := range [][2]int{{2, 4096}, {4, 8192}, {4, 16384}, {4, 32768}} {
		provisioning := testMachineProvisioning(t, testTemplate, shape[0], shape[1])
		if _, err := providerOptionsFromProvisioning(provisioning); err != nil {
			t.Errorf("%d vCPU / %d MB: %v", shape[0], shape[1], err)
		}
	}
	for _, shape := range [][2]int{{1, 1024}, {2, 8192}, {4, 4096}, {8, 16384}, {4, 8000}} {
		_, err := providerOptionsFromProvisioning(testMachineProvisioning(t, testTemplate, shape[0], shape[1]))
		if err == nil || !strings.Contains(err.Error(), "agent37 machines must be") {
			t.Errorf("%d vCPU / %d MB error = %v, want the shapes listed", shape[0], shape[1], err)
		}
	}
	_, err := providerOptionsFromProvisioning(executionstore.MachineProvisioningConfig{
		ProviderOptions: testOptions(t, testTemplate, ""),
	})
	require.Error(t, err, "provider options accepted a machine without cpu and memory")
}

func TestAgent37ValidatePoolEnforcesShapeTemplateAndAllowlist(t *testing.T) {
	definition := Definition{}
	config := testutil.MustRawJSON(t, map[string]any{"allowed_templates": []string{testTemplate}})
	require.NoError(t, definition.ValidatePool(testPoolPolicy(t, config, testTemplate)), "validate pool")
	require.Error(t, definition.ValidatePool(testPoolPolicy(t, config, "acme-other")),
		"validate pool accepted a default template outside the allowlist")
	require.NoError(t, definition.ValidatePool(testPoolPolicy(t, json.RawMessage(`{}`), "")),
		"validate pool without a template")
	require.Error(t, definition.ValidatePool(testPoolPolicy(t, config, "")),
		"validate pool accepted the default template outside the allowlist")
	policy := testPoolPolicy(t, json.RawMessage(`{}`), testTemplate)
	memoryMB := 6144
	policy.DefaultProvisioning.MemoryMB = &memoryMB
	require.Error(t, definition.ValidatePool(policy), "validate pool accepted a default size Agent37 does not sell")
	policy = testPoolPolicy(t, json.RawMessage(`{}`), testTemplate)
	policy.ResourceLimits.MaxMachineCPU = nil
	require.Error(t, definition.ValidatePool(policy), "validate pool accepted a missing cpu limit")
}

func TestAgent37ValidateMachineProvisioningDefaultsAllowlistToPoolTemplate(t *testing.T) {
	definition := Definition{}
	policy := testPoolPolicy(t, json.RawMessage(`{}`), testTemplate)
	require.NoError(t, definition.ValidateMachineProvisioning(policy,
		testMachineProvisioning(t, testTemplate, 4, 16384)), "validate machine provisioning")
	other := testMachineProvisioning(t, "acme-other", 2, 4096)
	require.Error(t, definition.ValidateMachineProvisioning(policy, other),
		"validate machine provisioning accepted a template other than the pool default")
	require.Error(t, definition.ValidateMachineProvisioning(
		policy,
		testMachineProvisioning(t, testTemplate, 3, 4096),
	), "validate machine provisioning accepted a size Agent37 does not sell")
	wildcard := testPoolPolicy(t,
		testutil.MustRawJSON(t, map[string]any{"allowed_templates": []string{"*"}}), testTemplate)
	require.NoError(t, definition.ValidateMachineProvisioning(wildcard, other),
		"validate machine provisioning with a wildcard allowlist")
	intent, err := definition.BuildMachineProvisioningIntent(policy, testMachineProvisioning(t, testTemplate, 4, 8192))
	if err != nil || intent.CPU == nil || *intent.CPU != 4 || intent.MemoryMB == nil || *intent.MemoryMB != 8192 {
		t.Fatalf("intent = %+v error = %v, want the configured size kept", intent, err)
	}
}

func TestAgent37ResourcePolicyConfiguresCPUAndMemory(t *testing.T) {
	policy := (Definition{}).ResourcePolicy()
	for name, contract := range map[string]providers.MachineResourceContract{
		"cpu":       policy.CPU,
		"memory_mb": policy.MemoryMB,
	} {
		if contract.PoolDefault != providers.MachineResourceRequired ||
			contract.Limits != providers.MachineResourceRequired ||
			contract.Provisioning != providers.MachineResourceConfigured {
			t.Fatalf("%s contract = %+v, want required defaults and limits, configured provisioning", name, contract)
		}
	}
}

func TestAgent37NewProviderRequiresAnAuthToken(t *testing.T) {
	_, err := (Definition{}).NewProvider(json.RawMessage(`{}`), providers.RuntimeConfig{ProviderAuthToken: " "})
	require.Error(t, err, "new provider error")
	require.Contains(t, err.Error(), "auth token", "new provider error")
	_, err = (Definition{}).NewProvider(json.RawMessage(`{"nope":1}`), providers.RuntimeConfig{ProviderAuthToken: "k"})
	require.Error(t, err, "new provider accepted an invalid provider config")
	runtimeConfig := providers.RuntimeConfig{
		OmnaraAPIURL:      "https://api.omnara.test/v1",
		ProviderAuthToken: " sk_live_key ",
	}
	for _, construct := range []func() (any, error){
		func() (any, error) { return (Definition{}).NewProvider(nil, runtimeConfig) },
		func() (any, error) { return (Definition{}).NewRuntimeProvider(nil, runtimeConfig) },
	} {
		built, err := construct()
		require.NoError(t, err, "new provider")
		concrete, ok := built.(*provider)
		require.True(t, ok, "provider has an unexpected implementation")
		client, ok := concrete.api.(*restClient)
		if !ok || client.apiBaseURL != defaultAPIBaseURL || client.execBaseURL != defaultExecBaseURL ||
			client.apiKey != "sk_live_key" {
			t.Fatalf("client = %+v, want the Agent37 API, its exec address and the trimmed key", concrete.api)
		}
	}
}
