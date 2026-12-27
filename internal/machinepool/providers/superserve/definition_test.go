package superserve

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

func TestSuperserveProviderConfigAcceptsEmptyConfig(t *testing.T) {
	for _, raw := range []json.RawMessage{nil, json.RawMessage("null"), json.RawMessage(`{}`)} {
		config, err := parseProviderConfig(raw)
		require.NoError(t, err, "parse provider config %s", raw)
		require.Nil(t, config.AllowedTemplates, "provider config = %+v, want no allowlist", config)
	}
}

func TestSuperserveProviderConfigRejectsUnknownAndInvalidFields(t *testing.T) {
	for name, raw := range map[string]string{
		"api base url":   `{"api_base_url":"https://api.example.test"}`,
		"regions":        `{"allowed_regions":["use"]}`,
		"empty list":     `{"allowed_templates":[]}`,
		"mixed wildcard": `{"allowed_templates":["*","superserve/base"]}`,
		"empty entry":    `{"allowed_templates":[" "]}`,
	} {
		_, err := parseProviderConfig(json.RawMessage(raw))
		assert.Error(t, err, "%s: parse provider config accepted %s", name, raw)
	}
}

func TestSuperserveProviderOptionsDefaultToTheOmnaraTemplate(t *testing.T) {
	for name, raw := range map[string]map[string]json.RawMessage{"nil": nil, "empty": {}} {
		options, err := parseProviderOptions(raw)
		require.NoError(t, err, "%s: parse provider options", name)
		if options.Template != "" || options.template() != defaultTemplate {
			t.Fatalf("%s: provider options = %+v, want superserve/omnara by default", name, options)
		}
	}
	options, err := parseProviderOptions(testOptions(t, " acme/agent-box ", "echo ready"))
	require.NoError(t, err, "parse provider options")
	require.Equal(t, "acme/agent-box", options.template(), "provider options = %+v, want the trimmed template", options)
	require.Equal(t, "echo ready", options.StartupScript, "provider options = %+v, want the trimmed template", options)
}

func TestSuperserveProviderOptionsRejectInvalidValues(t *testing.T) {
	for name, raw := range map[string]map[string]json.RawMessage{
		"empty template":    {"template": json.RawMessage(`""`)},
		"blank template":    {"template": json.RawMessage(`"  "`)},
		"null template":     {"template": json.RawMessage(`null`)},
		"wildcard template": {"template": json.RawMessage(`"*"`)},
		"unknown key":       {"image": json.RawMessage(`"ubuntu"`)},
		"numeric template":  {"template": json.RawMessage(`1`)},
		"newline template":  {"template": json.RawMessage(`"a\nb"`)},
		"long script":       testOptions(t, "", strings.Repeat("a", 64*1024+1)),
	} {
		_, err := parseProviderOptions(raw)
		assert.Error(t, err, "%s: parse provider options accepted %v", name, raw)
	}
}

func TestSuperserveValidatePoolEnforcesTheTemplateAllowlist(t *testing.T) {
	definition := Definition{}
	config := testutil.MustRawJSON(t, map[string]any{"allowed_templates": []string{"acme/agent-box"}})
	require.NoError(t, definition.ValidatePool(testPoolPolicy(t, config, "acme/agent-box")), "validate pool")
	require.Error(t, definition.ValidatePool(testPoolPolicy(t, config, "")),
		"validate pool accepted the default template outside the allowlist")
	require.NoError(t, definition.ValidatePool(testPoolPolicy(t, json.RawMessage(`{}`), "")),
		"validate pool without an allowlist")
	policy := testPoolPolicy(t, json.RawMessage(`{}`), "")
	policy.ResourceLimits.MaxMachineCPU = nil
	require.Error(t, definition.ValidatePool(policy), "validate pool accepted a missing cpu limit")
}

func TestSuperserveValidateMachineProvisioningDefaultsAllowlistToPoolTemplate(t *testing.T) {
	definition := Definition{}
	policy := testPoolPolicy(t, json.RawMessage(`{}`), "")
	for name, provisioning := range map[string]executionstore.MachineProvisioningConfig{
		"implicit default": testMachineProvisioning(t, "", "echo ready"),
		"explicit default": testMachineProvisioning(t, defaultTemplate, ""),
	} {
		require.NoError(t, definition.ValidateMachineProvisioning(policy, provisioning), "%s: validate machine provisioning",
			name)
	}
	require.Error(t, definition.ValidateMachineProvisioning(policy, testMachineProvisioning(t, "acme/other", "")),
		"validate machine provisioning accepted a template other than the pool default")
	wildcard := testPoolPolicy(t, testutil.MustRawJSON(t, map[string]any{"allowed_templates": []string{"*"}}), "")
	require.NoError(t, definition.ValidateMachineProvisioning(wildcard, testMachineProvisioning(t, "acme/other", "")),
		"validate machine provisioning with a wildcard allowlist")
	cpu := 1
	sized := testMachineProvisioning(t, "", "")
	sized.CPU = &cpu
	require.NoError(t, definition.ValidateMachineProvisioning(policy, sized),
		"validate machine provisioning with resolved cpu")
	zero := 0
	sized.CPU = &zero
	require.Error(t, definition.ValidateMachineProvisioning(policy, sized),
		"validate machine provisioning accepted a zero cpu")
}

func TestSuperserveBuildMachineProvisioningIntentLeavesResourcesToTheTemplate(t *testing.T) {
	policy := testPoolPolicy(t, json.RawMessage(`{}`), "")
	provisioning := testMachineProvisioning(t, "", "")
	cpu := 4
	memoryMB := 8192
	provisioning.CPU = &cpu
	provisioning.MemoryMB = &memoryMB
	intent, err := (Definition{}).BuildMachineProvisioningIntent(policy, provisioning)
	require.NoError(t, err, "build machine provisioning intent")
	require.Nil(t, intent.CPU, "intent = %+v, want the template to decide cpu and memory", intent)
	require.Nil(t, intent.MemoryMB, "intent = %+v, want the template to decide cpu and memory", intent)
	if _, err := (Definition{}).BuildMachineProvisioningIntent(
		policy,
		executionstore.MachineProvisioningConfig{ProviderOptions: map[string]json.RawMessage{"template": json.RawMessage(`""`)}},
	); err == nil {
		t.Fatal("build machine provisioning intent accepted an empty template")
	}
}

func TestSuperserveResourcePolicyLetsTheTemplateDecide(t *testing.T) {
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

func TestSuperserveNewProviderRequiresAnAuthToken(t *testing.T) {
	_, err := (Definition{}).NewProvider(json.RawMessage(`{}`), providers.RuntimeConfig{ProviderAuthToken: " "})
	require.Error(t, err, "new provider error")
	require.Contains(t, err.Error(), "auth token", "new provider error")
	_, err = (Definition{}).NewProvider(json.RawMessage(`{"nope":1}`), providers.RuntimeConfig{ProviderAuthToken: "k"})
	require.Error(t, err, "new provider accepted an invalid provider config")
}

func TestSuperserveNewProviderPicksTheRegionFromTheKey(t *testing.T) {
	key := " ss_live_usw_" + strings.Repeat("b", 32) + " "
	runtimeConfig := providers.RuntimeConfig{OmnaraAPIURL: "https://api.omnara.test/v1", ProviderAuthToken: key}
	for _, construct := range []func() (any, error){
		func() (any, error) { return (Definition{}).NewProvider(nil, runtimeConfig) },
		func() (any, error) { return (Definition{}).NewRuntimeProvider(nil, runtimeConfig) },
	} {
		built, err := construct()
		require.NoError(t, err, "new provider")
		concrete, ok := built.(*provider)
		require.True(t, ok, "provider has an unexpected implementation")
		client, ok := concrete.api.(*restClient)
		require.True(t, ok, "provider does not use the REST client")
		if client.apiBaseURL != knownRegions["usw"].apiBaseURL || client.sandboxHost != knownRegions["usw"].sandboxHost ||
			client.apiKey != strings.TrimSpace(key) {
			t.Fatalf("client = %+v, want the usw endpoints and the trimmed key", client)
		}
		require.Equal(t, "https://api.omnara.test/v1", concrete.omnaraAPIURL, "provider = %+v", concrete)
		require.Equal(t, pollDelay, concrete.pollDelay, "provider = %+v", concrete)
	}
}
