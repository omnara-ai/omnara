package modal

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func TestDefinitionCreatesProvider(t *testing.T) {
	runtime, err := (Definition{}).NewProvider(
		json.RawMessage(`{"app":"agents","environment":"dev"}`),
		providers.RuntimeConfig{
			OmnaraAPIURL: "https://api.omnara.test/v1",
			ProviderAuthToken: `{
				"token_id":"ak-test",
				"token_secret":"as-test"
			}`,
		},
	)
	require.NoError(t, err, "create provider")
	target, ok := runtime.(*provider)
	require.True(t, ok, "provider type = %T, want *provider", runtime)
	if target.app != "agents" || target.environment != "dev" ||
		target.credential.TokenID != "ak-test" || target.credential.TokenSecret != "as-test" {
		t.Fatalf("provider = %+v", target)
	}
}

func TestDefinitionDefaultsApp(t *testing.T) {
	for _, raw := range []string{"", "null", `{}`, `{"app":""}`, `{"app":"  "}`} {
		t.Run(raw, func(t *testing.T) {
			config, err := parseProviderConfig(json.RawMessage(raw))
			require.NoError(t, err, "parse provider config")
			require.Equal(t, "omnara", config.App, "unexpected defaults: %+v", config)
			require.Equal(t, "main", config.Environment, "unexpected defaults: %+v", config)
		})
	}
}

func TestDefinitionRejectsInvalidConfigAndCredentials(t *testing.T) {
	for _, test := range []struct {
		name       string
		config     json.RawMessage
		credential string
		want       string
	}{
		{name: "unknown config", config: json.RawMessage(`{"app":"agents","unknown":true}`), credential: `{"token_id":"ak","token_secret":"as"}`, want: "unknown field"},
		{name: "invalid environment", config: json.RawMessage(`{"app":"agents","environment":"bad/env"}`), credential: `{"token_id":"ak","token_secret":"as"}`, want: "modal environment"},
		{name: "environment id", config: json.RawMessage(`{"app":"agents","environment":"en-production"}`), credential: `{"token_id":"ak","token_secret":"as"}`, want: "modal environment"},
		{name: "plain token", config: json.RawMessage(`{"app":"agents"}`), credential: "token", want: "modal credentials must be JSON"},
		{name: "missing token secret", config: json.RawMessage(`{"app":"agents"}`), credential: `{"token_id":"ak"}`, want: "modal credentials must be JSON"},
		{name: "unknown credential", config: json.RawMessage(`{"app":"agents"}`), credential: `{"token_id":"ak","token_secret":"as","extra":true}`, want: "modal credentials must be JSON"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := (Definition{}).NewProvider(test.config,
				providers.RuntimeConfig{ProviderAuthToken: test.credential})
			require.Error(t, err, "new provider error")
			require.Contains(t, err.Error(), test.want, "new provider error")
		})
	}
}

func TestDefinitionValidatesOptionalRegionAndAllowlists(t *testing.T) {
	defaultProvisioning := testProvisioning(t, "us-east")
	policy := testPolicy(t, defaultProvisioning)
	policy.ProviderConfig = json.RawMessage(
		`{"app":"agents","allowed_images":["registry.example/daemon:latest","registry.example/other:latest"],"allowed_regions":["us-east"]}`,
	)
	require.NoError(t, (Definition{}).ValidateMachineProvisioning(policy,
		testProvisioning(t, "us-east")), "validate allowed region")
	disallowedRegion := testProvisioning(t, "eu-west")
	err := (Definition{}).ValidateMachineProvisioning(policy, disallowedRegion)
	require.Error(t, err, "disallowed region error")
	require.Contains(t, err.Error(), "provider_config.allowed_regions", "disallowed region error")
	disallowedImage := testProvisioning(t, "us-east")
	disallowedImage.ProviderOptions["image"] = json.RawMessage(`"registry.example/private:latest"`)
	err = (Definition{}).ValidateMachineProvisioning(policy, disallowedImage)
	require.Error(t, err, "disallowed image error")
	require.Contains(t, err.Error(), "provider_config.allowed_images", "disallowed image error")
}

func TestDefinitionDefaultsAllowlistsToPoolOptions(t *testing.T) {
	defaultProvisioning := testProvisioning(t, "")
	policy := testPolicy(t, defaultProvisioning)
	require.NoError(t, (Definition{}).ValidateMachineProvisioning(policy, defaultProvisioning), "validate pool defaults")
	machineProvisioning := testProvisioning(t, "us-east")
	err := (Definition{}).ValidateMachineProvisioning(policy, machineProvisioning)
	require.Error(t, err, "region override error")
	require.Contains(t, err.Error(), "provider_config.allowed_regions", "region override error")

	defaultProvisioning = testProvisioning(t, "us-east")
	policy = testPolicy(t, defaultProvisioning)
	machineProvisioning = testProvisioning(t, "")
	err = (Definition{}).ValidateMachineProvisioning(policy, machineProvisioning)
	require.Error(t, err, "automatic placement override error")
	require.Contains(t, err.Error(), "provider_config.allowed_regions", "automatic placement override error")
}

func TestDefinitionAutomaticRegionRespectsAllowlist(t *testing.T) {
	for _, test := range []struct {
		name      string
		config    string
		wantError string
	}{
		{"implicit", `{"app":"agents"}`, ""},
		{"wildcard", `{"app":"agents","allowed_regions":["*"]}`, ""},
		{"restricted", `{"app":"agents","allowed_regions":["us-east"]}`, "automatic region placement is not allowed"},
		{"empty", `{"app":"agents","allowed_regions":[]}`, "allowed_regions must not be empty"},
	} {
		t.Run(test.name, func(t *testing.T) {
			policy := testPolicy(t, testProvisioning(t, ""))
			policy.ProviderConfig = json.RawMessage(test.config)
			err := (Definition{}).ValidatePool(policy)
			require.Equal(t, test.wantError != "", err != nil, "validate pool: %v, want error %v", err, test.wantError)
			if err != nil && !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("unexpected validation error: %v", err)
			}
		})
	}
}
