package daytonav2

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

func TestDefinitionCreatesProvider(t *testing.T) {
	created, err := (Definition{}).NewProvider(
		json.RawMessage(`{"outbound_proxy_url":" https://proxy.example.com:3128 "}`),
		providers.RuntimeConfig{OmnaraAPIURL: "https://api.omnara.test/v1", ProviderAuthToken: " test-key\n"},
	)
	require.NoError(t, err)
	p, ok := created.(*provider)
	require.True(t, ok, "provider type = %T", created)
	require.Equal(t, "test-key", p.apiKey)
	require.Equal(t, "https://proxy.example.com:3128", p.outboundProxyURL)
	require.Equal(t, "https://api.omnara.test/v1", p.omnaraAPIURL)

	_, err = (Definition{}).NewProvider(nil, providers.RuntimeConfig{ProviderAuthToken: " "})
	require.ErrorContains(t, err, "auth token is required")
}

func TestDefinitionRejectsInvalidProviderConfig(t *testing.T) {
	for config, want := range map[string]string{
		`{"api_base_url":"https://daytona.example.com/api"}`:  "unknown field",
		`{"allowed_snapshots":["team"]}`:                      "unknown field",
		`{"allowed_images":[]}`:                               "allowed_images must not be empty",
		`{"allowed_images":["*","team-image"]}`:               "cannot mix wildcard",
		`{"allowed_images":["registry.example.com/team:v1"]}`: "not a registry reference",
		`{"allowed_regions":["us east"]}`:                     "Daytona region ID",
		`{"outbound_proxy_url":"http://10.0.0.1:3128"}`:       "outbound_proxy_url must use a public proxy address",
	} {
		_, err := parseProviderConfig(json.RawMessage(config))
		require.ErrorContains(t, err, want, config)
	}
}

func TestDefinitionValidatesProviderOptions(t *testing.T) {
	policy := testPolicy(t, nil, "")
	policy.DefaultProvisioning.ProviderOptions = nil
	require.NoError(t, (Definition{}).ValidatePool(policy), "a pool without options")
	for _, options := range []map[string]string{
		{},
		{"image": "", "region": "", "startup_script": ""},
		{"image": "team-image", "region": "us-east", "startup_script": "echo ready"},
		{"image": "img_8YtAYmrpp4DoXMJMdDqyt2", "region": "org-region_1"},
	} {
		require.NoError(t, (Definition{}).ValidatePool(testPolicy(t, options, `{}`)), "%v", options)
	}
	for _, test := range []struct {
		options map[string]string
		want    string
	}{
		{map[string]string{"snapshot": "daytona-small"}, "unknown field"},
		{map[string]string{"target": "us"}, "unknown field"},
		{map[string]string{"image": "python:3.12"}, "not a registry reference"},
		{map[string]string{"image": "*"}, "not a registry reference"},
		{map[string]string{"region": "*"}, "Daytona region ID"},
	} {
		err := (Definition{}).ValidatePool(testPolicy(t, test.options, `{}`))
		require.ErrorContains(t, err, test.want, "%v", test.options)
	}
	policy.DefaultProvisioning.MemoryMB = nil
	require.Error(t, (Definition{}).ValidatePool(policy), "a pool without a default memory size")
}

func TestDefinitionLimitsMachinesToTheAllowlists(t *testing.T) {
	defaults := map[string]string{"image": "team-image", "region": "us"}
	for _, test := range []struct {
		name, config string
		defaults     map[string]string
		options      map[string]string
		want         string
	}{
		{name: "pool defaults", defaults: defaults, options: defaults},
		{name: "other image", defaults: defaults, options: map[string]string{"image": "other", "region": "us"},
			want: "provider_config.allowed_images"},
		{name: "other region", defaults: defaults, options: map[string]string{"image": "team-image", "region": "eu"},
			want: "provider_config.allowed_regions"},
		{name: "default region instead of the pool's", defaults: defaults, options: map[string]string{"image": "team-image"},
			want: "default region placement is not allowed"},
		{name: "listed", config: `{"allowed_images":["team-image","other"],"allowed_regions":["us","eu"]}`,
			defaults: defaults, options: map[string]string{"image": "other", "region": "eu"}},
		{name: "wildcards", config: `{"allowed_images":["*"],"allowed_regions":["*"]}`,
			options: map[string]string{"image": "other", "region": "eu"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := test.config
			if config == "" {
				config = `{}`
			}
			provisioning := testProvisioning(t, test.options)
			intent, err := (Definition{}).BuildMachineProvisioningIntent(testPolicy(t, test.defaults, config), provisioning)
			if test.want != "" {
				require.ErrorContains(t, err, test.want)
				return
			}
			require.NoError(t, err)
			require.Equal(t, provisioning, intent)
		})
	}
}

func testPolicy(t *testing.T, defaults map[string]string, config string) executionstore.MachinePoolProviderPolicy {
	t.Helper()
	return executionstore.MachinePoolProviderPolicy{
		DefaultProvisioning: testProvisioning(t, defaults),
		ResourceLimits: executionstore.MachineResourceLimits{
			MaxTotalCPU: new(8), MaxTotalMemoryMB: new(16384), MaxMachineCPU: new(8), MaxMachineMemoryMB: new(16384),
		},
		ProviderConfig: json.RawMessage(config),
	}
}
