package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/provideroptions"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestResolveMachineProvisioningAppliesOverlays(t *testing.T) {
	resolved, err := resolveTestMachineProvisioning(
		testMachineProvisioning(t, 1, 1024, map[string]any{
			"image": "base", "metro": "sfo", "pool_only": true,
		}),
		testMachineProvisioningOverlay(t, nil, new(2048), map[string]any{"metro": "dfw", "grant_only": true}),
		testMachineProvisioningOverlay(t, new(2), nil, map[string]any{"metro": "ord", "source_only": true}),
	)
	require.NoError(t, err, "resolve machine provisioning")
	requireMachineProvisioningForTest(t, resolved, testMachineProvisioning(t, 2, 2048, map[string]any{
		"image": "base", "metro": "ord", "pool_only": true, "grant_only": true, "source_only": true,
	}))
}

func TestResolveMachineProvisioningDelegatesProviderOptions(t *testing.T) {
	providers := &captureMachinePoolProviders{
		options: map[string]json.RawMessage{"image": json.RawMessage(`"resolved"`), "metro": json.RawMessage(`"iad"`)},
	}
	store := &Store{machinePoolProviders: providers}
	poolDefault := testMachineProvisioning(t, 1, 1024, map[string]any{"image": "base", "metro": "sfo"})
	resolved, err := store.ResolveMachineProvisioning("test",
		MachinePoolProviderPolicy{DefaultProvisioning: poolDefault},
		testMachineProvisioningOverlay(t, nil, nil, map[string]any{"image": "project"}),
		testMachineProvisioningOverlay(t, nil, nil, map[string]any{"image": "agent", "metro": "iad"}))
	require.NoError(t, err, "resolve machine provisioning")
	if providers.provider != "test" ||
		string(providers.defaultOptions["image"]) != `"base"` ||
		string(providers.defaultOptions["metro"]) != `"sfo"` ||
		string(providers.projectOptions["image"]) != `"project"` ||
		string(providers.agentOptions["image"]) != `"agent"` ||
		string(providers.agentOptions["metro"]) != `"iad"` {
		t.Fatalf("unexpected provider input: provider=%q default=%+v project=%+v agent=%+v", providers.provider,
			providers.defaultOptions, providers.projectOptions, providers.agentOptions)
	}
	if string(resolved.ProviderOptions["image"]) != `"resolved"` ||
		string(resolved.ProviderOptions["metro"]) != `"iad"` {
		t.Fatalf("resolved provider options = %+v", resolved.ProviderOptions)
	}
}

func TestResolveMachineProvisioningKeepsPoolDefaultSeparate(t *testing.T) {
	providers := &captureMachinePoolProviders{
		options: map[string]json.RawMessage{"image": json.RawMessage(`"resolved"`)},
	}
	store := &Store{machinePoolProviders: providers}
	poolDefault := testMachineProvisioning(t, 1, 1024, map[string]any{"image": "base"})
	_, err := store.ResolveMachineProvisioning("test", MachinePoolProviderPolicy{DefaultProvisioning: poolDefault},
		testMachineProvisioningOverlay(t, nil, new(2048), nil), testMachineProvisioningOverlay(t, new(2), nil, nil))
	require.NoError(t, err, "resolve machine provisioning")
	requireMachineProvisioningForTest(t, providers.poolDefault, poolDefault)
	if providers.machineProvisioning.CPU == nil || *providers.machineProvisioning.CPU != 2 ||
		providers.machineProvisioning.MemoryMB == nil || *providers.machineProvisioning.MemoryMB != 2048 {
		t.Fatalf("provider machine provisioning = %+v", providers.machineProvisioning)
	}
}

func TestResolveMachineEnvironmentAppliesOverlaysInOrder(t *testing.T) {
	base := MachineEnvironment{Env: map[string]string{"A": "pool", "B": "pool"}}
	resolved, err := resolveMachineEnvironment(base,
		MachineEnvironmentOverlay{Env: map[string]*string{"A": new("grant"), "C": new("grant")}},
		MachineEnvironmentOverlay{Env: map[string]*string{"A": nil, "D": new("source")}})
	require.NoError(t, err, "resolve machine environment")
	requireMachineEnvironmentForTest(t, resolved,
		MachineEnvironment{Env: map[string]string{"B": "pool", "C": "grant", "D": "source"}})
	requireMachineEnvironmentForTest(t, base, MachineEnvironment{Env: map[string]string{"A": "pool", "B": "pool"}})
}

func TestResolveMachineEnvironmentMatchesOverlaysByExactName(t *testing.T) {
	resolved, err := resolveMachineEnvironment(
		MachineEnvironment{Env: map[string]string{"HTTP_PROXY": "pool", "Delete_Me": "pool"}},
		MachineEnvironmentOverlay{Env: map[string]*string{"http_proxy": new("grant")}},
		MachineEnvironmentOverlay{Env: map[string]*string{"DELETE_ME": nil}},
	)
	require.NoError(t, err, "resolve machine environment")
	requireMachineEnvironmentForTest(t, resolved,
		MachineEnvironment{Env: map[string]string{"HTTP_PROXY": "pool", "http_proxy": "grant", "Delete_Me": "pool"}})
}

func TestResolveMachineEnvironmentRejectsNULValue(t *testing.T) {
	if _, err := resolveMachineEnvironment(
		MachineEnvironment{},
		MachineEnvironmentOverlay{Env: map[string]*string{"VALUE": new("invalid\x00value")}},
	); err == nil || err.Error() != "env.VALUE cannot contain NUL" {
		t.Fatalf("resolve machine environment error = %v", err)
	}
}

func TestResolveMachineEnvironmentBoundsEntrySize(t *testing.T) {
	largest := strings.Repeat("x", MaxEnvironmentEntryBytes-len("VALUE="))
	_, err := resolveMachineEnvironment(MachineEnvironment{},
		MachineEnvironmentOverlay{Env: map[string]*string{"VALUE": &largest}})
	require.NoError(t, err, "resolve largest environment entry")
	oversized := largest + "x"
	want := fmt.Sprintf("env.VALUE must be at most %d bytes including its key", MaxEnvironmentEntryBytes)
	if _, err := resolveMachineEnvironment(MachineEnvironment{},
		MachineEnvironmentOverlay{Env: map[string]*string{"VALUE": &oversized}}); err == nil || err.Error() != want {
		t.Fatalf("resolve oversized environment entry error = %v", err)
	}
}

func TestResolveEnvironmentSecretsRejectsOversizedEnvironment(t *testing.T) {
	store := &Store{}
	values := map[string]string{}
	for index := range MaxResolvedEnvironmentBytes/MaxEnvironmentEntryBytes + 1 {
		values[fmt.Sprintf("VALUE_%d", index)] = strings.Repeat("x", MaxEnvironmentEntryBytes-len("VALUE_0="))
	}
	env, err := json.Marshal(values)
	require.NoError(t, err, "marshal oversized environment")
	if _, err := store.ResolveEnvironmentSecrets(context.Background(), uuid.Nil, uuid.Nil, env,
		json.RawMessage(`{}`)); err == nil || !errors.Is(err, storeerr.ErrPermanentEnvironment) ||
		!strings.Contains(err.Error(), "resolved environment exceeds size limit") {
		t.Fatalf("resolve oversized environment error = %v", err)
	}
}

func TestResolveMachineEnvironmentBoundsEntryCount(t *testing.T) {
	env := make(map[string]string, MaxResolvedEnvironmentEntries+1)
	for index := range MaxResolvedEnvironmentEntries + 1 {
		env[fmt.Sprintf("ENTRY_%d", index)] = ""
	}
	want := fmt.Sprintf("env and secret_env may contain at most %d entries combined", MaxResolvedEnvironmentEntries)
	_, err := resolveMachineEnvironment(MachineEnvironment{Env: env})
	require.Error(t, err, "entry-count validation error")
	require.Equal(t, want, err.Error(), "entry-count validation error")
}

func TestResolveMachineEnvironmentBoundsMergedEntryCount(t *testing.T) {
	env := make(map[string]string, MaxResolvedEnvironmentEntries)
	for index := range MaxResolvedEnvironmentEntries {
		env[fmt.Sprintf("ENTRY_%d", index)] = ""
	}
	want := fmt.Sprintf("env and secret_env may contain at most %d entries combined", MaxResolvedEnvironmentEntries)
	if _, err := resolveMachineEnvironment(MachineEnvironment{Env: env},
		MachineEnvironmentOverlay{Env: map[string]*string{"OVERFLOW": new("")}}); err == nil || err.Error() != want {
		t.Fatalf("merged entry-count validation error = %v", err)
	}
}

func TestResolveMachineEnvironmentRejectsEnvSecretEnvConflict(t *testing.T) {
	secretID := secretIDForUnitTest(t, "conflict")
	if _, err := resolveMachineEnvironment(
		MachineEnvironment{Env: map[string]string{"API_TOKEN": "plain"}},
		MachineEnvironmentOverlay{SecretEnv: map[string]*uuid.UUID{"API_TOKEN": &secretID}},
	); err == nil || err.Error() != "env and secret_env cannot both set key API_TOKEN" {
		t.Fatalf("env/secret_env conflict error = %v", err)
	}
}

func TestResolveMachineEnvironmentRejectsSecretEnvEnvConflict(t *testing.T) {
	secretID := secretIDForUnitTest(t, "reverse-conflict")
	if _, err := resolveMachineEnvironment(
		MachineEnvironment{SecretEnv: map[string]uuid.UUID{"API_TOKEN": secretID}},
		MachineEnvironmentOverlay{Env: map[string]*string{"API_TOKEN": new("plain")}},
	); err == nil || err.Error() != "env and secret_env cannot both set key API_TOKEN" {
		t.Fatalf("secret_env/env conflict error = %v", err)
	}
}

func TestResolveMachineEnvironmentAllowsNamesThatDifferOnlyInCase(t *testing.T) {
	secretID := secretIDForUnitTest(t, "case-variants")
	resolved, err := resolveMachineEnvironment(
		MachineEnvironment{
			Env:       map[string]string{"HTTP_PROXY": "upper", "Api_Token": "plain"},
			SecretEnv: map[string]uuid.UUID{"API_TOKEN": secretID},
		},
		MachineEnvironmentOverlay{Env: map[string]*string{"http_proxy": new("lower")}},
	)
	if err != nil {
		t.Fatalf("resolve machine environment: %v", err)
	}
	requireMachineEnvironmentForTest(t, resolved, MachineEnvironment{
		Env:       map[string]string{"HTTP_PROXY": "upper", "http_proxy": "lower", "Api_Token": "plain"},
		SecretEnv: map[string]uuid.UUID{"API_TOKEN": secretID},
	})
}

func TestResolveMachineEnvironmentValidatesEnvNames(t *testing.T) {
	secretID := secretIDForUnitTest(t, "env-name")
	tests := map[string]struct {
		base     MachineEnvironment
		overlays []MachineEnvironmentOverlay
	}{
		"env_empty":      {base: MachineEnvironment{Env: map[string]string{"": "value"}}},
		"env_equals":     {base: MachineEnvironment{Env: map[string]string{"BAD=KEY": "value"}}},
		"env_nul":        {base: MachineEnvironment{Env: map[string]string{"BAD\x00KEY": "value"}}},
		"secret_equals":  {base: MachineEnvironment{SecretEnv: map[string]uuid.UUID{"BAD=KEY": secretID}}},
		"overlay_equals": {overlays: []MachineEnvironmentOverlay{{Env: map[string]*string{"BAD=KEY": new("value")}}}},
		"overlay_secret": {
			overlays: []MachineEnvironmentOverlay{{SecretEnv: map[string]*uuid.UUID{"BAD=KEY": &secretID}}},
		},
		"reserved_case": {base: MachineEnvironment{Env: map[string]string{"omnara_machine_token": "value"}}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := resolveMachineEnvironment(tc.base, tc.overlays...)
			require.Error(t, err, "expected invalid env name to fail")
		})
	}

	_, err := resolveMachineEnvironment(MachineEnvironment{
		Env:       map[string]string{"1.lower-name has space": "value"},
		SecretEnv: map[string]uuid.UUID{"lower.name": secretID},
	})
	require.NoError(t, err, "resolve machine environment with raw process env names")
}

func TestResolveMachineEnvironmentNullDeleteCanMoveKeyBetweenMaps(t *testing.T) {
	secretID := secretIDForUnitTest(t, "null-delete")
	resolved, err := resolveMachineEnvironment(
		MachineEnvironment{
			Env:       map[string]string{"API_TOKEN": "plain"},
			SecretEnv: map[string]uuid.UUID{"PASSWORD": secretID},
		},
		MachineEnvironmentOverlay{
			Env:       map[string]*string{"API_TOKEN": nil},
			SecretEnv: map[string]*uuid.UUID{"PASSWORD": nil},
		},
		MachineEnvironmentOverlay{
			Env:       map[string]*string{"PASSWORD": new("plain-password")},
			SecretEnv: map[string]*uuid.UUID{"API_TOKEN": &secretID},
		},
	)
	require.NoError(t, err, "resolve machine environment")
	require.Equal(t, "plain-password", resolved.Env["PASSWORD"], "resolved env = %+v, want PASSWORD plain-password",
		resolved.Env)
	_, ok := resolved.Env["API_TOKEN"]
	require.False(t, ok, "resolved env should not include API_TOKEN: %+v", resolved.Env)
	require.Equal(t, secretID, resolved.SecretEnv["API_TOKEN"], "resolved secret_env = %+v, want API_TOKEN secret",
		resolved.SecretEnv)
	_, ok = resolved.SecretEnv["PASSWORD"]
	require.False(t, ok, "resolved secret_env should not include PASSWORD: %+v", resolved.SecretEnv)
}

func TestResolveMachineEnvironmentAllowsEmptyOverlays(t *testing.T) {
	base := MachineEnvironment{}
	resolved, err := resolveMachineEnvironment(base, MachineEnvironmentOverlay{}, MachineEnvironmentOverlay{})
	require.NoError(t, err, "resolve machine environment")
	requireMachineEnvironmentForTest(t, resolved, base)
}

func TestMachineEnvironmentOverlayFromColumnsRejectsMalformedEnv(t *testing.T) {
	_, err := machineEnvironmentOverlayFromColumns(json.RawMessage(`["bad"]`), nil)
	require.Error(t, err, "expected malformed env to fail")
}

func TestMachineProvisioningOverlayFromColumnsRejectsMalformedProviderOptions(t *testing.T) {
	_, err := machineProvisioningOverlayFromColumns(nil, nil, json.RawMessage(`["bad"]`))
	require.Error(t, err, "expected malformed provider_options to fail")
}

func TestMachineProvisioningToColumnsRejectsInt32Overflow(t *testing.T) {
	tooLarge := math.MaxInt32 + 1
	for _, machineProvisioning := range []MachineProvisioningConfig{
		testMachineProvisioning(t, tooLarge, 1024, map[string]any{"image": "test"}),
		testMachineProvisioning(t, 1, tooLarge, map[string]any{"image": "test"}),
	} {
		_, err := machineProvisioningToColumns(machineProvisioning)
		require.Error(t, err, "expected int32 overflow to fail")
	}
}

func resolveTestMachineProvisioning(
	poolDefault MachineProvisioningConfig,
	projectOverlay, agentOverlay MachineProvisioningOverlay,
) (MachineProvisioningConfig, error) {
	store := &Store{machinePoolProviders: mergingMachinePoolProviders{}}
	return store.ResolveMachineProvisioning("", MachinePoolProviderPolicy{DefaultProvisioning: poolDefault},
		projectOverlay, agentOverlay)
}

type mergingMachinePoolProviders struct{}

func (mergingMachinePoolProviders) ResolveMachineProviderOptions(
	_ string,
	defaultOptions map[string]json.RawMessage,
	projectOptions map[string]json.RawMessage,
	agentOptions map[string]json.RawMessage,
) (map[string]json.RawMessage, error) {
	return provideroptions.Merge(defaultOptions, projectOptions, agentOptions), nil
}

func (mergingMachinePoolProviders) ValidatePool(
	_ string,
	_ MachinePoolProviderPolicy,
) error {
	return nil
}

func (providers mergingMachinePoolProviders) BuildMachineProvisioningIntent(
	provider string,
	policy MachinePoolProviderPolicy,
	machineProvisioning MachineProvisioningConfig,
) (MachineProvisioningConfig, error) {
	if err := providers.ValidatePool(provider, policy); err != nil {
		return MachineProvisioningConfig{}, err
	}
	return machineProvisioning, nil
}

type captureMachinePoolProviders struct {
	provider            string
	defaultOptions      map[string]json.RawMessage
	projectOptions      map[string]json.RawMessage
	agentOptions        map[string]json.RawMessage
	options             map[string]json.RawMessage
	poolDefault         MachineProvisioningConfig
	machineProvisioning MachineProvisioningConfig
}

func (c *captureMachinePoolProviders) ResolveMachineProviderOptions(
	provider string,
	defaultOptions map[string]json.RawMessage,
	projectOptions map[string]json.RawMessage,
	agentOptions map[string]json.RawMessage,
) (map[string]json.RawMessage, error) {
	c.provider = provider
	c.defaultOptions = defaultOptions
	c.projectOptions = projectOptions
	c.agentOptions = agentOptions
	return c.options, nil
}

func (c *captureMachinePoolProviders) ValidatePool(
	_ string,
	policy MachinePoolProviderPolicy,
) error {
	c.poolDefault = policy.DefaultProvisioning
	return nil
}

func (c *captureMachinePoolProviders) BuildMachineProvisioningIntent(
	provider string,
	policy MachinePoolProviderPolicy,
	machineProvisioning MachineProvisioningConfig,
) (MachineProvisioningConfig, error) {
	if err := c.ValidatePool(provider, policy); err != nil {
		return MachineProvisioningConfig{}, err
	}
	c.machineProvisioning = machineProvisioning
	return machineProvisioning, nil
}

func TestResolveMachineCwd(t *testing.T) {
	require.Equal(t, "/project", resolveMachineCwd("/pool", "/project"), "resolved machine cwd")
	require.Equal(t, "/pool", resolveMachineCwd("/pool", ""), "resolved machine cwd")
}

func TestResolveProcessCwd(t *testing.T) {
	require.Equal(t, "/machine", resolveProcessCwd("/machine", "", ""), "resolved machine cwd")
	require.Equal(t, "/machine/src", resolveProcessCwd("/machine", "", "src"), "resolved relative machine cwd")
	require.Equal(t, "/binding", resolveProcessCwd("/machine", "/binding", ""), "resolved binding cwd")
	require.Equal(t, "/binding/src", resolveProcessCwd("/machine", "/binding", "src"), "resolved relative process cwd")
	require.Equal(t, "/requested", resolveProcessCwd("/machine", "/binding", "/requested"),
		"resolved absolute process cwd")
	require.Equal(t, "~", resolveProcessCwd("/machine", "/binding", "~"), "resolved home process cwd")
	require.Equal(t, "~/requested", resolveProcessCwd("/machine", "/binding", "~/requested"),
		"resolved home-relative process cwd")
	require.Equal(t, "~/machine/src", resolveProcessCwd("~/machine", "", "src"), "resolved relative home machine cwd")
	require.Equal(t, "~/binding/../src", resolveProcessCwd("/machine", "~/binding", "../src"),
		"resolved relative home binding cwd")
}

func TestCheckLaunchAggregateCap(t *testing.T) {
	require.NoError(t, checkLaunchAggregateCap(2, 1, 3, nil), "uncapped resource failed")
	limit := 5
	require.NoError(t, checkLaunchAggregateCap(2, 1, 3, &limit), "within cap failed")
	require.Error(t, checkLaunchAggregateCap(2, 0, 1, &limit), "expected missing capped resource to fail")
	require.Error(t, checkLaunchAggregateCap(2, 2, 3, &limit), "expected over-cap resource to fail")
	zero := 0
	require.ErrorIs(t, checkLaunchAggregateCap(0, 128, 1, &zero), storeerr.ErrStateTransitionConflict,
		"zero total cap admission error")
}

func secretIDForUnitTest(t *testing.T, seed string) uuid.UUID {
	t.Helper()
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(seed))
}

func TestMachineCwdLengthLimits(t *testing.T) {
	t.Run("byo", func(t *testing.T) {
		for _, length := range []int{4096, 4097} {
			_, _, _, err := prepareDaemonMachineCreate(CreateDaemonMachineInput{
				OrgID: uuid.New(), DisplayName: "Machine", Cwd: strings.Repeat("é", length),
			})
			assertMachineCwdLengthLimit(t, length, err)
		}
	})
	t.Run("pool", func(t *testing.T) {
		for _, length := range []int{4096, 4097} {
			_, err := prepareMachinePoolConfigInput(&CreateMachinePoolInput{
				DefaultCwd: strings.Repeat("é", length), DefaultMachineProviderOptions: json.RawMessage(`{}`),
			})
			assertMachineCwdLengthLimit(t, length, err)
		}
	})
	t.Run("grant", func(t *testing.T) {
		for _, length := range []int{4096, 4097} {
			_, _, _, err := normalizeProjectMachinePoolGrantConfig(projectMachinePoolGrantConfig{
				DefaultCwd: strings.Repeat("é", length),
			})
			assertMachineCwdLengthLimit(t, length, err)
		}
	})
}

func assertMachineCwdLengthLimit(t *testing.T, length int, err error) {
	t.Helper()
	if length == 4096 && err != nil {
		t.Fatalf("valid cwd: %v", err)
	}
	if length == 4097 && (err == nil || !strings.Contains(err.Error(), "cwd cannot exceed")) {
		t.Fatalf("oversized cwd: %v", err)
	}
}

func (mergingMachinePoolProviders) ConfigurableMachineResources(string) (ConfigurableMachineResources, error) {
	return ConfigurableMachineResources{CPU: true, MemoryMB: true}, nil
}

func (*captureMachinePoolProviders) ConfigurableMachineResources(string) (ConfigurableMachineResources, error) {
	return ConfigurableMachineResources{CPU: true, MemoryMB: true}, nil
}
