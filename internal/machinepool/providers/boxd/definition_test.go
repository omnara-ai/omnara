package boxd

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestBoxdDefinitionCreatesProviderFromConfig(t *testing.T) {
	runtime, err := (Definition{}).NewProvider(json.RawMessage(`{"allowed_snapshots":["team-workspace"]}`),
		providers.RuntimeConfig{OmnaraAPIURL: "https://api.omnara.test/v1", ProviderAuthToken: "bxd_token"})
	require.NoError(t, err, "create provider")
	concrete, ok := runtime.(*provider)
	require.True(t, ok, "provider type = %T, want *provider", runtime)
	client, ok := concrete.api.(*grpcClient)
	if !ok {
		t.Fatalf("api client type = %T, want *grpcClient", concrete.api)
	}
	require.Equal(t, authURL, client.authURL, "client config = auth")
	require.Equal(t, "bxd_token", client.apiKey, "client config = auth")
	require.Equal(t, "https://api.omnara.test/v1", concrete.omnaraAPIURL, "omnara API URL")
}

func TestBoxdDefinitionRequiresAuthToken(t *testing.T) {
	_, err := (Definition{}).NewProvider(nil, providers.RuntimeConfig{OmnaraAPIURL: "https://api.omnara.test/v1"})
	require.Error(t, err, "missing token error")
	require.Contains(t, err.Error(), "auth token is required", "missing token error")
}

func TestParseBoxdProviderConfigDefaults(t *testing.T) {
	config, err := parseProviderConfig(nil)
	require.NoError(t, err, "parse empty boxd provider config")
	require.Nil(t, config.AllowedSnapshots, "default boxd provider config = %+v", config)
}

func TestParseBoxdProviderConfigRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "unknown field", raw: `{"api_url":"boxd.example:9443"}`, want: "unknown field"},
		{name: "empty allowlist", raw: `{"allowed_snapshots":[]}`, want: "must not be empty"},
		{name: "wildcard mixed", raw: `{"allowed_snapshots":["*","base"]}`, want: "cannot mix wildcard"},
		{name: "blank snapshot", raw: `{"allowed_snapshots":[" "]}`, want: "non-empty"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseProviderConfig(json.RawMessage(test.raw))
			require.Error(t, err, "error")
			require.Contains(t, err.Error(), test.want, "error")
		})
	}
}

func TestBoxdValidatePoolRequiresResourceLimits(t *testing.T) {
	policy := boxdPolicyForTest(t, "", nil)
	policy.ResourceLimits.MaxMachineMemoryMB = nil
	err := (Definition{}).ValidatePool(policy)
	require.Error(t, err, "missing limit error")
	require.Contains(t, err.Error(), "max_machine_memory_mb", "missing limit error")
}

func TestBoxdValidateMachineProvisioningEnforcesSnapshotAllowlist(t *testing.T) {
	policy := boxdPolicyForTest(t, "team-workspace", json.RawMessage(`{"allowed_snapshots":["team-workspace"]}`))
	definition := Definition{}
	require.NoError(t, definition.ValidateMachineProvisioning(
		policy,
		executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "team-workspace", "")},
	), "validate allowed snapshot")
	err := definition.ValidateMachineProvisioning(policy,
		executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "other", "")})
	require.Error(t, err, "disallowed snapshot error")
	require.Contains(t, err.Error(), "allowed_snapshots", "disallowed snapshot error")
	require.NoError(t, definition.ValidateMachineProvisioning(policy,
		executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "", "")}), "validate base image")
	policy = boxdPolicyForTest(t, "team-workspace", nil)
	err = definition.ValidateMachineProvisioning(policy,
		executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "other", "")})
	require.Error(t, err, "non-default snapshot error")
	require.Contains(t, err.Error(), "allowed_snapshots", "non-default snapshot error")
}

func TestBoxdValidateMachineProvisioningRejectsInvalidOptions(t *testing.T) {
	policy := boxdPolicyForTest(t, "", nil)
	tests := []struct {
		name    string
		options map[string]json.RawMessage
		want    string
	}{
		{
			name:    "unknown option",
			options: map[string]json.RawMessage{"image": json.RawMessage(`"ubuntu"`)},
			want:    `unknown field "image"`,
		},
		{
			name:    "wildcard snapshot",
			options: map[string]json.RawMessage{"snapshot": json.RawMessage(`"*"`)},
			want:    `must not be "*"`,
		},
		{
			name:    "empty snapshot",
			options: map[string]json.RawMessage{"snapshot": json.RawMessage(`""`)},
			want:    "omit it to use the base image",
		},
		{
			name:    "snapshot with spaces",
			options: map[string]json.RawMessage{"snapshot": json.RawMessage(`"my snapshot"`)},
			want:    "snapshot: value is invalid",
		},
		{
			name:    "sleep window not a number",
			options: map[string]json.RawMessage{"sleep_after_ms": json.RawMessage(`"30000"`)},
			want:    "decode boxd provider_options",
		},
		{
			name:    "startup script not a string",
			options: map[string]json.RawMessage{"startup_script": json.RawMessage(`["echo"]`)},
			want:    "startup_script",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := (Definition{}).ValidateMachineProvisioning(policy,
				executionstore.MachineProvisioningConfig{ProviderOptions: test.options})
			require.Error(t, err, "error")
			require.Contains(t, err.Error(), test.want, "error")
		})
	}
	if err := (Definition{}).ValidateMachineProvisioning(
		policy,
		executionstore.MachineProvisioningConfig{},
	); err == nil || !strings.Contains(err.Error(), "requires provider_options") {
		t.Fatalf("missing options error = %v", err)
	}
}

func TestBoxdValidateMachineProvisioningChecksSleepWindow(t *testing.T) {
	policy := boxdPolicyForTest(t, "", nil)
	definition := Definition{}
	require.NoError(t, definition.ValidateMachineProvisioning(
		policy,
		executionstore.MachineProvisioningConfig{ProviderOptions: testSleepOptions(t, 30_000)},
	), "validate minimum sleep window")
	require.NoError(t, definition.ValidateMachineProvisioning(
		policy,
		executionstore.MachineProvisioningConfig{ProviderOptions: testSleepOptions(t, 0)},
	), "validate disabled sleep window")
	err := definition.ValidateMachineProvisioning(policy,
		executionstore.MachineProvisioningConfig{ProviderOptions: testSleepOptions(t, 29_000)})
	require.Error(t, err, "sub-minimum sleep window error")
	require.Contains(t, err.Error(), "sleep_after_ms", "sub-minimum sleep window error")
}

func TestBoxdBuildIntentLeavesResourcesUnresolved(t *testing.T) {
	intent, err := (Definition{}).BuildMachineProvisioningIntent(
		boxdPolicyForTest(t, "", nil),
		executionstore.MachineProvisioningConfig{
			CPU:             new(4),
			MemoryMB:        new(16384),
			ProviderOptions: testOptions(t, "", ""),
		},
	)
	require.NoError(t, err, "build intent")
	require.Nil(t, intent.CPU, "intent resources = cpu")
	require.Nil(t, intent.MemoryMB, "intent resources = cpu")
}

func TestBoxdPrepareProvisioningResolvesSize(t *testing.T) {
	t.Run("stored facts", func(t *testing.T) {
		api := newFakeAPI()
		facts, err := newTestProvider(api).PrepareProvisioning(context.Background(),
			testMachineProvisioning(t, "team-workspace", ""))
		if err != nil || *facts.CPU != 2 || *facts.MemoryMB != 8192 || api.snapshotName != "" {
			t.Fatalf("facts = %+v, error %v, snapshot lookup %q", facts, err, api.snapshotName)
		}
	})

	t.Run("snapshot size", func(t *testing.T) {
		api := newFakeAPI()
		api.snapshotFound = true
		api.snapshot = snapshotInfo{Status: "ready", VCPU: 4, MemoryBytes: 16384 * mebibyte}
		facts, err := newTestProvider(api).PrepareProvisioning(context.Background(),
			executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "team-workspace", "")})
		if err != nil || *facts.CPU != 4 || *facts.MemoryMB != 16384 || api.snapshotName != "team-workspace" {
			t.Fatalf("facts = %+v, error %v, lookup %q", facts, err, api.snapshotName)
		}
	})

	t.Run("snapshot not ready", func(t *testing.T) {
		api := newFakeAPI()
		api.snapshotFound = true
		api.snapshot = snapshotInfo{Status: "pending", VCPU: 1, MemoryBytes: 4096 * mebibyte}
		_, err := newTestProvider(api).PrepareProvisioning(context.Background(),
			executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "team-workspace", "")})
		require.Error(t, err, "error")
		require.Contains(t, err.Error(), "is not ready", "error")
	})
	t.Run("snapshot missing", func(t *testing.T) {
		_, err := newTestProvider(newFakeAPI()).PrepareProvisioning(context.Background(),
			executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "team-workspace", "")})
		require.Error(t, err, "error")
		require.Contains(t, err.Error(), "was not found", "error")
		require.NotErrorIs(t, err, storeerr.ErrMachineProviderUnavailable, "error")
	})
	t.Run("snapshot lookup unavailable", func(t *testing.T) {
		api := newFakeAPI()
		api.snapshotErr = apiError{Code: codes.Unavailable}
		_, err := newTestProvider(api).PrepareProvisioning(context.Background(),
			executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "team-workspace", "")})
		require.ErrorIs(t, err, storeerr.ErrMachineProviderUnavailable, "error = %v, want provider unavailable", err)
	})
	t.Run("snapshot lookup denied", func(t *testing.T) {
		api := newFakeAPI()
		api.snapshotErr = apiError{Code: codes.PermissionDenied}
		_, err := newTestProvider(api).PrepareProvisioning(context.Background(),
			executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "team-workspace", "")})
		require.Error(t, err, "error")
		require.NotErrorIs(t, err, storeerr.ErrMachineProviderUnavailable, "error")
	})
	t.Run("org default", func(t *testing.T) {
		api := newFakeAPI()
		api.orgDefaults = machineSize{VCPU: 2, MemoryBytes: 8192 * mebibyte}
		facts, err := newTestProvider(api).PrepareProvisioning(context.Background(),
			executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "", "")})
		if err != nil || *facts.CPU != 2 || *facts.MemoryMB != 8192 {
			t.Fatalf("facts = %+v, error %v", facts, err)
		}
	})
	t.Run("org default unavailable", func(t *testing.T) {
		api := newFakeAPI()
		api.orgDefaultsErr = apiError{Code: codes.ResourceExhausted}
		_, err := newTestProvider(api).PrepareProvisioning(context.Background(),
			executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "", "")})
		require.ErrorIs(t, err, storeerr.ErrMachineProviderUnavailable, "error = %v, want provider unavailable", err)
	})
	t.Run("org default unusable", func(t *testing.T) {
		api := newFakeAPI()
		api.orgDefaults = machineSize{VCPU: 2, MemoryBytes: 1000}
		_, err := newTestProvider(api).PrepareProvisioning(context.Background(),
			executionstore.MachineProvisioningConfig{ProviderOptions: testOptions(t, "", "")})
		require.Error(t, err, "error")
		require.Contains(t, err.Error(), "unusable memory size", "error")
	})
}
