//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/resourceguard"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/patch"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

type defaultMachineUpdateFieldsForTest struct {
	DefaultMachineCPU             *int
	DefaultMachineMemoryMB        *int
	DefaultMachineEnv             json.RawMessage
	DefaultMachineSecretEnv       json.RawMessage
	DefaultMachineProviderOptions json.RawMessage
}

func machinePoolUpdateInputWithDefaultMachineForTest(
	input executionstore.UpdateMachinePoolInput,
	fields defaultMachineUpdateFieldsForTest,
) executionstore.UpdateMachinePoolInput {
	input.DefaultMachineCPU = patch.NullableInt{Set: fields.DefaultMachineCPU != nil, Value: fields.DefaultMachineCPU}
	input.DefaultMachineMemoryMB = patch.NullableInt{
		Set:   fields.DefaultMachineMemoryMB != nil,
		Value: fields.DefaultMachineMemoryMB,
	}
	input.DefaultMachineEnv = fields.DefaultMachineEnv
	input.DefaultMachineSecretEnv = fields.DefaultMachineSecretEnv
	input.DefaultMachineProviderOptions = fields.DefaultMachineProviderOptions
	return input
}

type defaultMachineOverlayFieldsForTest struct {
	DefaultMachineCPU                    *int
	DefaultMachineMemoryMB               *int
	DefaultMachineEnvOverlay             json.RawMessage
	DefaultMachineSecretEnvOverlay       json.RawMessage
	DefaultMachineProviderOptionsOverlay json.RawMessage
}

func projectGrantInputWithDefaultMachineOverlayForTest(
	input executionstore.CreateProjectMachinePoolGrantInput,
	fields defaultMachineOverlayFieldsForTest,
) executionstore.CreateProjectMachinePoolGrantInput {
	input.DefaultMachineCPU = fields.DefaultMachineCPU
	input.DefaultMachineMemoryMB = fields.DefaultMachineMemoryMB
	input.DefaultMachineEnvOverlay = fields.DefaultMachineEnvOverlay
	input.DefaultMachineSecretEnvOverlay = fields.DefaultMachineSecretEnvOverlay
	input.DefaultMachineProviderOptionsOverlay = fields.DefaultMachineProviderOptionsOverlay
	return input
}

func TestMachinePoolRuntimeProtectionDefaultsOffAndToggleClearsMarkers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))

	unprotected, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Name:             "Unprotected By Default",
			Provider:         "test.provider",
			MaxTotalMachines: 1,
		},
	))
	require.NoError(t, err, "create default-unprotected machine pool")
	require.False(t, unprotected.RuntimeProtectionEnabled, "omitted runtime protection did not default off")

	protected, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		executionstore.CreateMachinePoolInput{
			OrgID:                    testOrgID,
			Name:                     "Explicitly Protected",
			Provider:                 "test.provider",
			RuntimeProtectionEnabled: true,
			MaxTotalMachines:         1,
		},
	))
	require.NoError(t, err, "create explicitly protected machine pool")
	require.True(t, protected.RuntimeProtectionEnabled, "explicitly enabled runtime protection was disabled")

	machineID := testID("runtime-protection-marker-machine")
	now := time.Now().UTC()
	_, err = pool.Exec(ctx, `
INSERT INTO machines(
    id, org_id, machine_pool_id, source_kind, display_name, provider,
    lifecycle_state, lifecycle_changed_at, active_started_at, provider_resource_id,
    provider_provision_attempted_at, cpu, memory_mb, cwd, env, secret_env,
    provider_options, provider_runtime_mismatch_since, metadata, created_at, updated_at
) VALUES (
    $1, $2, $3, 'pool', 'runtime protection marker', $4,
    'active', $5, $5, 'provider-resource', $5, 1, 1024, '', '{}'::jsonb, '{}'::jsonb,
    '{}'::jsonb, $5, '{}'::jsonb, $5, $5
)
`, machineID, testOrgID, protected.ID, protected.Provider, now)
	require.NoError(t, err, "seed runtime mismatch marker")
	updated, err := store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
		OrgID:                    testOrgID,
		ID:                       protected.ID,
		RuntimeProtectionEnabled: new(false),
	})
	require.NoError(t, err, "disable runtime protection")
	require.False(t, updated.RuntimeProtectionEnabled, "runtime protection remained enabled")
	var mismatchSince *time.Time
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT provider_runtime_mismatch_since FROM machines WHERE org_id = $1 AND id = $2`, testOrgID,
		machineID).Scan(&mismatchSince), "load runtime mismatch marker")
	require.Nil(t, mismatchSince, "runtime mismatch marker survived protection disable")
	_, err = pool.Exec(ctx,
		`UPDATE machines SET provider_runtime_mismatch_since = statement_timestamp() WHERE org_id = $1 AND id = $2`,
		testOrgID, machineID)
	require.NoError(t, err, "seed stale disabled marker")
	_, err = store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
		OrgID:                    testOrgID,
		ID:                       protected.ID,
		RuntimeProtectionEnabled: new(true),
	})
	require.NoError(t, err, "re-enable runtime protection")
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT provider_runtime_mismatch_since FROM machines WHERE org_id = $1 AND id = $2`, testOrgID,
		machineID).Scan(&mismatchSince), "reload runtime mismatch marker")
	require.Nil(t, mismatchSince, "stale mismatch marker survived protection re-enable")
}

func completeMachinePoolCreateInputForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	input executionstore.CreateMachinePoolInput,
) executionstore.CreateMachinePoolInput {
	t.Helper()
	input = storagefixture.CompleteMachinePoolInput(input)
	if input.ManagementKind != management.Cluster && input.ProviderAuthSecretID == uuid.Nil {
		input.ProviderAuthSecretID = createMachinePoolProviderAuthSecretForTest(t, ctx, store, "test-token")
	}
	return input
}

func createMachinePoolProviderAuthSecretForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	value string,
) uuid.UUID {
	t.Helper()
	suffix, err := uuid.NewV7()
	require.NoError(t, err, "generate machine pool provider auth secret suffix")
	name := "machine-pool-auth-" + suffix.String()
	admin := createSecretTestUser(t, ctx, store, name+" admin", "admin")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      name,
		Material:  secrets.GenericMaterial{Value: value},
		Actor:     userPrincipal(admin.ID),
	})
	require.NoError(t, err, "create machine pool provider auth secret")
	return secret.ID
}

func secretPublicIDForTest(t *testing.T, id uuid.UUID) string {
	t.Helper()
	out, err := publicid.Encode(publicid.KindSecret, id)
	require.NoError(t, err, "encode secret public id")
	return out
}

func TestUpdateMachinePoolRejectsUnknownDefaultMachineSecret(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	created, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:            testOrgID,
				Name:             "Secret Ref Pool",
				Provider:         "test.provider",
				MaxTotalMachines: 1,
			},
			storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        1024,
				DefaultMachineEnv:             json.RawMessage(`{}`),
				DefaultMachineProviderOptions: json.RawMessage(`{"image":"initial"}`),
			},
		),
	))
	require.NoError(t, err, "create machine pool")
	missingSecretID := testID("missing-default-machine-config-secret").String()
	_, err = store.Execution().UpdateMachinePool(ctx, machinePoolUpdateInputWithDefaultMachineForTest(
		executionstore.UpdateMachinePoolInput{OrgID: testOrgID, ID: created.ID},
		defaultMachineUpdateFieldsForTest{
			DefaultMachineCPU:             new(1),
			DefaultMachineMemoryMB:        new(1024),
			DefaultMachineSecretEnv:       json.RawMessage(`{"API_TOKEN":"` + missingSecretID + `"}`),
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"initial"}`),
		},
	))
	require.Error(t, err, "update with unknown secret_env")
	require.Contains(t, err.Error(), "secret is not found or not org-owned", "update with unknown secret_env")
}

type capturingMachinePoolProviders struct {
	mergingMachinePoolProviders
	validatedProvider     string
	validatedPolicy       executionstore.MachinePoolProviderPolicy
	validatedProvisioning executionstore.MachineProvisioningConfig
}

func (p *capturingMachinePoolProviders) ValidatePool(
	provider string,
	policy executionstore.MachinePoolProviderPolicy,
) error {
	p.validatedProvider = provider
	p.validatedPolicy = policy
	return nil
}

func (p *capturingMachinePoolProviders) BuildMachineProvisioningIntent(
	provider string,
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineProvisioningConfig, error) {
	if err := p.ValidatePool(provider, policy); err != nil {
		return executionstore.MachineProvisioningConfig{}, err
	}
	p.validatedProvisioning = machineProvisioning
	return machineProvisioning, nil
}

func TestCreateMachinePoolRequiresDefaultMachineProviderOptions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	providerAuthSecretID := createMachinePoolProviderAuthSecretForTest(t, ctx, store, "test-token")
	maxCPU, maxMemoryMB := 100, 1024*1024
	input := storagefixture.MachinePoolInputWithDefaultMachine(executionstore.CreateMachinePoolInput{
		OrgID:                testOrgID,
		Name:                 "Missing Provider Options",
		Provider:             "test",
		ProviderAuthSecretID: providerAuthSecretID,
		MaxTotalMachines:     1,
		MaxTotalCPU:          new(maxCPU),
		MaxTotalMemoryMB:     new(maxMemoryMB),
		MaxMachineCPU:        new(maxCPU),
		MaxMachineMemoryMB:   new(maxMemoryMB),
	}, storagefixture.DefaultMachineFields{
		DefaultMachineCPU:      1,
		DefaultMachineMemoryMB: 1024,
		DefaultMachineEnv:      json.RawMessage(`{}`),
	})
	_, err := store.Execution().CreateMachinePool(ctx, input)
	if err == nil || !strings.Contains(err.Error(), "machine pool default_machine fields requires provider_options") {
		t.Fatalf("missing provider options error = %v", err)
	}
}

func TestCreateMachinePoolAllowsOmittedDefaultMachineEnv(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	providerAuthSecretID := createMachinePoolProviderAuthSecretForTest(t, ctx, store, "test-token")
	maxCPU, maxMemoryMB := 100, 1024*1024

	_, err := store.Execution().CreateMachinePool(ctx, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:                testOrgID,
			Name:                 "Pool Without Env",
			Provider:             "test",
			ProviderAuthSecretID: providerAuthSecretID,
			MaxTotalMachines:     1,
			MaxTotalCPU:          new(maxCPU),
			MaxTotalMemoryMB:     new(maxMemoryMB),
			MaxMachineCPU:        new(maxCPU),
			MaxMachineMemoryMB:   new(maxMemoryMB),
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{}`),
		},
	))
	require.NoError(t, err, "create machine pool without env")
}

func TestUpdateMachinePoolMutatesConfigAndKeepsProvider(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	machinePoolProviders := &capturingMachinePoolProviders{}
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(machinePoolProviders))
	created, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:            testOrgID,
				Name:             "Mutable Pool",
				Provider:         "test.provider",
				ProviderConfig:   json.RawMessage(`{"token":"initial"}`),
				MaxTotalMachines: 2,
			},
			storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        1024,
				DefaultMachineEnv:             json.RawMessage(`{}`),
				DefaultMachineProviderOptions: json.RawMessage(`{"image":"initial"}`),
			},
		),
	))
	require.NoError(t, err, "create machine pool")
	invalidName := " invalid pool "
	_, err = store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
		OrgID: testOrgID,
		ID:    created.ID,
		Name:  &invalidName,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "update machine pool with invalid name error")
	for _, test := range []struct {
		column string
		value  any
	}{
		{column: "id", value: testID("changed-machine-pool-id")},
		{column: "org_id", value: testID("changed-machine-pool-org")},
		{column: "management_kind", value: "cluster"},
		{column: "provider", value: "changed.provider"},
		{column: "provider_auth_env_var", value: "CHANGED_PROVIDER_TOKEN"},
	} {
		_, err := pool.Exec(ctx,
			fmt.Sprintf("UPDATE machine_pools SET %s = $1 WHERE org_id = $2 AND id = $3", test.column), test.value,
			created.OrgID, created.ID)
		require.True(t, isPgCode(err, "25006"), "update machine pool %s error = %v, want SQLSTATE 25006", test.column, err)
	}
	_, err = store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Name:             "Taken Pool",
			Provider:         "test.provider",
			MaxTotalMachines: 1,
		},
	))
	require.NoError(t, err, "create duplicate-name target pool")
	rotatedProviderAuthSecretID := createMachinePoolProviderAuthSecretForTest(t, ctx, store, "rotated-token")
	machinePoolProviders.validatedProvider = ""
	machinePoolProviders.validatedPolicy = executionstore.MachinePoolProviderPolicy{}
	machinePoolProviders.validatedProvisioning = executionstore.MachineProvisioningConfig{}
	renamedName := "Renamed Pool"
	updatedDescription := "updated description"
	updatedDefaultCwd := "/updated"
	updatedMaxTotalMachines := int32(3)
	updatedMaxTotalCPU := 8
	updatedMaxTotalMemoryMB := 16384
	updatedMinMachineCPU := 1
	updatedMinMachineMemoryMB := 1024
	updatedMaxMachineCPU := 4
	updatedMaxMachineMemoryMB := 8192
	updatedDeleteAfterIdleMinutes := 30
	updated, err := store.Execution().UpdateMachinePool(ctx, machinePoolUpdateInputWithDefaultMachineForTest(
		executionstore.UpdateMachinePoolInput{
			OrgID:                testOrgID,
			ID:                   created.ID,
			Name:                 &renamedName,
			Description:          &updatedDescription,
			DefaultCwd:           &updatedDefaultCwd,
			ProviderConfig:       json.RawMessage(`{"token":"rotated"}`),
			ProviderAuthSecretID: &rotatedProviderAuthSecretID,
			MaxTotalMachines:     &updatedMaxTotalMachines,
			MaxTotalCPU:          patch.NullableInt{Set: true, Value: &updatedMaxTotalCPU},
			MaxTotalMemoryMB:     patch.NullableInt{Set: true, Value: &updatedMaxTotalMemoryMB},
			MinMachineCPU:        patch.NullableInt{Set: true, Value: &updatedMinMachineCPU},
			MinMachineMemoryMB:   patch.NullableInt{Set: true, Value: &updatedMinMachineMemoryMB},
			MaxMachineCPU:        patch.NullableInt{Set: true, Value: &updatedMaxMachineCPU},
			MaxMachineMemoryMB:   patch.NullableInt{Set: true, Value: &updatedMaxMachineMemoryMB},
			DeleteAfterIdleMinutes: patch.NullableInt{
				Set: true, Value: &updatedDeleteAfterIdleMinutes,
			},
			Metadata: resourcemeta.Metadata{"team": "infra"},
		},
		defaultMachineUpdateFieldsForTest{
			DefaultMachineCPU:             new(2),
			DefaultMachineMemoryMB:        new(2048),
			DefaultMachineEnv:             json.RawMessage(`{"SECRET":"value"}`),
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"updated"}`),
		},
	))
	require.NoError(t, err, "update machine pool")
	if updated.ID != created.ID || updated.OrgID != created.OrgID || updated.Provider != created.Provider ||
		!updated.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("update changed immutable fields: created=%+v updated=%+v", created, updated)
	}
	if updated.Name != "Renamed Pool" || updated.Description != "updated description" ||
		updated.DefaultCwd != "/updated" || updated.ProviderAuthSecretID != rotatedProviderAuthSecretID ||
		updated.MaxTotalMachines != 3 || updated.MaxTotalCPU == nil || *updated.MaxTotalCPU != 8 ||
		updated.MaxTotalMemoryMB == nil || *updated.MaxTotalMemoryMB != 16384 ||
		updated.MinMachineCPU == nil || *updated.MinMachineCPU != 1 ||
		updated.MinMachineMemoryMB == nil || *updated.MinMachineMemoryMB != 1024 ||
		updated.MaxMachineCPU == nil || *updated.MaxMachineCPU != 4 ||
		updated.MaxMachineMemoryMB == nil || *updated.MaxMachineMemoryMB != 8192 ||
		updated.DeleteAfterIdleMinutes == nil || *updated.DeleteAfterIdleMinutes != 30 {
		t.Fatalf("update did not apply mutable fields: %+v", updated)
	}
	require.Equal(t, "test.provider", machinePoolProviders.validatedProvider, "provider validator got provider")
	if machinePoolProviders.validatedPolicy.DefaultProvisioning.CPU == nil ||
		*machinePoolProviders.validatedPolicy.DefaultProvisioning.CPU != 2 {
		t.Fatalf("provider validator policy = %+v, want default cpu 2", machinePoolProviders.validatedPolicy)
	}
	if machinePoolProviders.validatedPolicy.ResourceLimits.MaxTotalCPU == nil ||
		*machinePoolProviders.validatedPolicy.ResourceLimits.MaxTotalCPU != 8 ||
		machinePoolProviders.validatedPolicy.ResourceLimits.MinMachineCPU == nil ||
		*machinePoolProviders.validatedPolicy.ResourceLimits.MinMachineCPU != 1 ||
		machinePoolProviders.validatedPolicy.ResourceLimits.MinMachineMemoryMB == nil ||
		*machinePoolProviders.validatedPolicy.ResourceLimits.MinMachineMemoryMB != 1024 ||
		machinePoolProviders.validatedPolicy.ResourceLimits.MaxMachineMemoryMB == nil ||
		*machinePoolProviders.validatedPolicy.ResourceLimits.MaxMachineMemoryMB != 8192 {
		t.Fatalf("provider validator limits = %+v, want updated limits", machinePoolProviders.validatedPolicy.ResourceLimits)
	}
	require.True(t, sameJSON(machinePoolProviders.validatedPolicy.ProviderConfig, json.RawMessage(`{"token":"rotated"}`)),
		"provider config not updated/validated: validated=%s updated=%s", machinePoolProviders.validatedPolicy.ProviderConfig,
		updated.ProviderConfig)
	require.True(t, sameJSON(updated.ProviderConfig, json.RawMessage(`{"token":"rotated"}`)),
		"provider config not updated/validated: validated=%s updated=%s", machinePoolProviders.validatedPolicy.ProviderConfig,
		updated.ProviderConfig)
	require.True(t, sameJSON(updated.Metadata, json.RawMessage(`{"team":"infra"}`)), "metadata not updated: %s",
		updated.Metadata)
	patchDescription := "patched description only"
	patched, err := store.Execution().UpdateMachinePool(ctx,
		executionstore.UpdateMachinePoolInput{OrgID: testOrgID, ID: created.ID, Description: &patchDescription})
	require.NoError(t, err, "patch machine pool")
	if patched.Name != updated.Name || patched.Description != patchDescription ||
		patched.DefaultCwd != updated.DefaultCwd || patched.ProviderAuthSecretID != updated.ProviderAuthSecretID ||
		!storeutil.SameIntPtr(patched.MaxTotalCPU, updated.MaxTotalCPU) ||
		!storeutil.SameIntPtr(patched.DeleteAfterIdleMinutes, updated.DeleteAfterIdleMinutes) ||
		!storeutil.SameIntPtr(patched.DefaultMachineCPU, updated.DefaultMachineCPU) ||
		!storeutil.SameIntPtr(patched.DefaultMachineMemoryMB, updated.DefaultMachineMemoryMB) ||
		!sameJSON(patched.DefaultMachineEnv, updated.DefaultMachineEnv) ||
		!sameJSON(patched.DefaultMachineSecretEnv, updated.DefaultMachineSecretEnv) ||
		!sameJSON(patched.DefaultMachineProviderOptions, updated.DefaultMachineProviderOptions) ||
		!sameJSON(patched.ProviderConfig, updated.ProviderConfig) || !sameJSON(patched.Metadata, updated.Metadata) {
		t.Fatalf("patch did not preserve omitted fields: before=%+v after=%+v", updated, patched)
	}
	cleared, err := store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
		OrgID: testOrgID, ID: created.ID,
		DeleteAfterIdleMinutes: patch.NullableInt{Set: true},
	})
	require.NoError(t, err, "clear machine pool idle deletion policy")
	require.Nil(t, cleared.DeleteAfterIdleMinutes, "cleared machine pool idle deletion policy")
	badMaxMachineCPU := 1
	if _, err := store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
		OrgID: testOrgID, ID: created.ID,
		MaxMachineCPU: patch.NullableInt{Set: true, Value: &badMaxMachineCPU},
	}); err == nil || !strings.Contains(err.Error(), "cpu exceeds max_machine_cpu") {
		t.Fatalf("bad cap update error = %v, want cpu cap error", err)
	}
	takenName := "Taken Pool"
	_, err = store.Execution().UpdateMachinePool(ctx,
		executionstore.UpdateMachinePoolInput{OrgID: testOrgID, ID: created.ID, Name: &takenName})
	require.ErrorIs(t, err, storeerr.ErrConflict, "duplicate name update error")
	_, err = store.Execution().DeleteMachinePool(ctx, testOrgID, created.ID)
	require.NoError(t, err, "archive machine pool")
	archivedName := "Archived Pool"
	_, err = store.Execution().UpdateMachinePool(ctx,
		executionstore.UpdateMachinePoolInput{OrgID: testOrgID, ID: created.ID, Name: &archivedName})
	require.True(t, storeerr.IsNotFound(err), "archived pool update error = %v, want not found", err)
	defaultPool := createDefaultMachinePoolForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Name:             "Hosted Default Pool",
			Provider:         "test.provider",
			MaxTotalMachines: 1,
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"cluster","sleep_after_ms":30000}`),
		},
	))
	clusterDefaultCPU := 2
	clusterDefaultMemoryMB := 2048
	clusterMinCPU := 1
	clusterMinMemoryMB := 1024
	clusterMaxCPU := 4
	clusterMaxMemoryMB := 4096
	clusterDeleteAfterIdleMinutes := 30
	clusterSecretEnv := json.RawMessage(fmt.Sprintf(`{"TOKEN":%q}`, rotatedProviderAuthSecretID.String()))
	updatedDefaultPool, err := store.Execution().UpdateMachinePool(ctx, machinePoolUpdateInputWithDefaultMachineForTest(
		executionstore.UpdateMachinePoolInput{
			OrgID:                  testOrgID,
			ID:                     defaultPool.ID,
			MinMachineCPU:          patch.NullableInt{Set: true, Value: &clusterMinCPU},
			MinMachineMemoryMB:     patch.NullableInt{Set: true, Value: &clusterMinMemoryMB},
			MaxMachineCPU:          patch.NullableInt{Set: true, Value: &clusterMaxCPU},
			MaxMachineMemoryMB:     patch.NullableInt{Set: true, Value: &clusterMaxMemoryMB},
			DeleteAfterIdleMinutes: patch.NullableInt{Set: true, Value: &clusterDeleteAfterIdleMinutes},
		},
		defaultMachineUpdateFieldsForTest{
			DefaultMachineCPU:       &clusterDefaultCPU,
			DefaultMachineMemoryMB:  &clusterDefaultMemoryMB,
			DefaultMachineEnv:       json.RawMessage(`{"ALLOWED":"yes"}`),
			DefaultMachineSecretEnv: clusterSecretEnv,
		},
	))
	require.NoError(t, err, "update cluster-managed machine pool editable fields")
	if updatedDefaultPool.DefaultMachineCPU == nil || *updatedDefaultPool.DefaultMachineCPU != clusterDefaultCPU ||
		updatedDefaultPool.DefaultMachineMemoryMB == nil ||
		*updatedDefaultPool.DefaultMachineMemoryMB != clusterDefaultMemoryMB ||
		updatedDefaultPool.MinMachineCPU == nil || *updatedDefaultPool.MinMachineCPU != clusterMinCPU ||
		updatedDefaultPool.MinMachineMemoryMB == nil || *updatedDefaultPool.MinMachineMemoryMB != clusterMinMemoryMB ||
		updatedDefaultPool.MaxMachineCPU == nil || *updatedDefaultPool.MaxMachineCPU != clusterMaxCPU ||
		updatedDefaultPool.MaxMachineMemoryMB == nil || *updatedDefaultPool.MaxMachineMemoryMB != clusterMaxMemoryMB ||
		updatedDefaultPool.DeleteAfterIdleMinutes == nil ||
		*updatedDefaultPool.DeleteAfterIdleMinutes != clusterDeleteAfterIdleMinutes ||
		!sameJSON(updatedDefaultPool.DefaultMachineEnv, json.RawMessage(`{"ALLOWED":"yes"}`)) ||
		!sameJSON(updatedDefaultPool.DefaultMachineSecretEnv, clusterSecretEnv) ||
		!sameJSON(updatedDefaultPool.DefaultMachineProviderOptions, json.RawMessage(`{"image":"cluster","sleep_after_ms":30000}`)) {
		t.Fatalf("cluster-managed editable fields not updated: %+v", updatedDefaultPool)
	}
	defaultDescription := "not allowed"
	_, err = store.Execution().UpdateMachinePool(ctx,
		executionstore.UpdateMachinePoolInput{OrgID: testOrgID, ID: defaultPool.ID, Description: &defaultDescription})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "cluster-managed description update error")
	if _, err := store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
		OrgID: testOrgID, ID: defaultPool.ID,
		DefaultMachineProviderOptions: json.RawMessage(`{"image":"cluster","sleep_after_ms":30000,"startup_script":"echo ready"}`),
	}); !errors.Is(err, storeerr.ErrStateTransitionConflict) {
		t.Fatalf("cluster-managed provider options update error = %v, want ErrStateTransitionConflict", err)
	}
	clusterMaxTotalMachines := int32(2)
	_, err = store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
		OrgID:            testOrgID,
		ID:               defaultPool.ID,
		MaxTotalMachines: &clusterMaxTotalMachines,
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "cluster-managed quota update error")
	_, err = store.Execution().DeleteMachinePool(ctx, testOrgID, defaultPool.ID)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "cluster-managed archive error")
	preservedDefaultPool, err := store.Execution().GetMachinePool(ctx, testOrgID, defaultPool.ID)
	require.NoError(t, err, "get cluster-managed pool after rejected update/archive")
	if preservedDefaultPool.Description == defaultDescription ||
		preservedDefaultPool.MaxTotalMachines != defaultPool.MaxTotalMachines ||
		preservedDefaultPool.DeletedAt != nil {
		t.Fatalf("cluster-managed pool changed after rejected update/archive: %+v", preservedDefaultPool)
	}
}

func TestMachineConfigEnvRejectsReservedOmnaraNamespace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	providerAuthSecretID := createMachinePoolProviderAuthSecretForTest(t, ctx, store, "test-token")

	for _, tc := range []struct {
		name    string
		fields  storagefixture.DefaultMachineFields
		wantErr string
	}{
		{
			name: "Reserved Pool Env",
			fields: storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        1024,
				DefaultMachineEnv:             json.RawMessage(`{"OMNARA_MACHINE_TOKEN":"bad"}`),
				DefaultMachineProviderOptions: json.RawMessage(`{}`),
			},
			wantErr: "machine pool default_machine fields env cannot set reserved OMNARA_ key OMNARA_MACHINE_TOKEN",
		},
		{
			name: "Reserved Pool Env Null",
			fields: storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        1024,
				DefaultMachineEnv:             json.RawMessage(`{"OMNARA_FUTURE_SETTING":null}`),
				DefaultMachineProviderOptions: json.RawMessage(`{}`),
			},
			wantErr: "machine pool default_machine fields env cannot set reserved OMNARA_ key OMNARA_FUTURE_SETTING",
		},
		{
			name: "Pool Env Object Value",
			fields: storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        1024,
				DefaultMachineEnv:             json.RawMessage(`{"APP_ENV":{"value":"test"}}`),
				DefaultMachineProviderOptions: json.RawMessage(`{}`),
			},
		},
	} {
		_, err := store.Execution().CreateMachinePool(ctx, storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:                testOrgID,
				Name:                 tc.name,
				Provider:             "test",
				ProviderAuthSecretID: providerAuthSecretID,
				MaxTotalMachines:     1,
				MaxTotalCPU:          new(4),
				MaxTotalMemoryMB:     new(4096),
				MaxMachineCPU:        new(4),
				MaxMachineMemoryMB:   new(4096),
			},
			tc.fields,
		))

		require.Error(t, err, "%s error = nil, want error", tc.name)
		if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("%s error = %v, want %q", tc.name, err, tc.wantErr)
		}
	}

	machinePool, err := store.Execution().CreateMachinePool(ctx, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:                testOrgID,
			Name:                 "Reserved Overlay Env Pool",
			Provider:             "test",
			ProviderAuthSecretID: providerAuthSecretID,
			MaxTotalMachines:     2,
			MaxTotalCPU:          new(4),
			MaxTotalMemoryMB:     new(4096),
			MaxMachineCPU:        new(4),
			MaxMachineMemoryMB:   new(4096),
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineEnv:             json.RawMessage(`{"APP_ENV":"test"}`),
			DefaultMachineProviderOptions: json.RawMessage(`{}`),
		},
	))

	require.NoError(t, err, "create machine pool")

	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, projectGrantInputWithDefaultMachineOverlayForTest(
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-reserved-project-pool-env",
		},
		defaultMachineOverlayFieldsForTest{
			DefaultMachineEnvOverlay: json.RawMessage(`{"OMNARA_FUTURE_SETTING":"bad"}`),
		},
	))

	if err == nil || !strings.Contains(err.Error(), "env cannot set reserved OMNARA_ key OMNARA_FUTURE_SETTING") {
		t.Fatalf("project grant reserved env error = %v", err)
	}
	clearGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		projectGrantInputWithDefaultMachineOverlayForTest(
			executionstore.CreateProjectMachinePoolGrantInput{
				OrgID:          testOrgID,
				ProjectID:      testProjectID,
				MachinePoolID:  machinePool.ID,
				IdempotencyKey: "idem-project-pool-env-clear",
			},
			defaultMachineOverlayFieldsForTest{DefaultMachineEnvOverlay: json.RawMessage(`{"APP_ENV":null}`)},
		),
	)

	require.NoError(t, err, "project grant env clear should be valid")
	_, err = store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, clearGrant.ID)
	require.NoError(t, err, "revoke env clear grant")

	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-reserved-agent-source-env-grant")
	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-duplicate-pool-grant",
	})
	require.ErrorIs(t, err, storeerr.ErrConflict, "duplicate pool grant error")
	compiled := mustCompileAgentYAMLWithMachineSourceResolvers(t, ctx, store, `
instruction: Use the pool.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
    env_overlay:
      OMNARA_FUTURE_SETTING: bad
tools:
  run_command: {}
`)
	err = store.Execution().ValidateAgentConfigMachineSources(ctx, testProjectID,
		json.RawMessage(compiled.CanonicalJSON), compiled.Hash)

	if err == nil || !strings.Contains(err.Error(), "env cannot set reserved OMNARA_ key OMNARA_FUTURE_SETTING") {
		t.Fatalf("agent source reserved env error = %v", err)
	}
}

func TestResolveEnvironmentSecretsRejectsOversizedSecretEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := createSecretTestUser(t, ctx, store, "oversized-secret-env-admin", "admin")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "oversized-env",
		Material:  secrets.GenericMaterial{Value: strings.Repeat("x", secrets.MaxPayloadValueBytes)},
		Actor:     userPrincipal(user.ID),
	})
	require.NoError(t, err, "create secret")
	name := strings.Repeat("N", executionstore.MaxEnvironmentEntryBytes-secrets.MaxPayloadValueBytes)
	secretEnv, err := json.Marshal(map[string]uuid.UUID{name: secret.ID})
	require.NoError(t, err, "marshal secret env")
	if _, err := store.Execution().ResolveEnvironmentSecrets(ctx, testOrgID, uuid.Nil, json.RawMessage(`{}`),
		secretEnv); !errors.Is(err, storeerr.ErrPermanentEnvironment) ||
		!strings.Contains(err.Error(), "must be at most 131071 bytes including its key") {
		t.Fatalf("resolve oversized secret entry error = %v", err)
	}
}

func TestMachinePoolSecretEnvValidatesAndMaterializes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 18, 13, 20, 0, 0, time.UTC)
	user := createSecretTestUser(t, ctx, store, "pool-secret-env-admin", "admin")
	providerAuthSecretID := createMachinePoolProviderAuthSecretForTest(t, ctx, store, "test-token")

	orgSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "pool-org-env",
		Material:  secrets.GenericMaterial{Value: "org-secret-value"},
		Actor:     userPrincipal(user.ID),
	})
	require.NoError(t, err, "create org secret")
	ungrantedOrgSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "pool-ungranted-org-env",
		Material:  secrets.GenericMaterial{Value: "ungranted-org-secret-value"},
		Actor:     userPrincipal(user.ID),
	})
	require.NoError(t, err, "create ungranted org secret")
	projectSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "pool-project-env",
		Material:       secrets.GenericMaterial{Value: "project-secret-value"},
		Actor:          userPrincipal(user.ID),
	})
	require.NoError(t, err, "create project secret")
	orgSecretID := orgSecret.ID.String()
	ungrantedOrgSecretID := ungrantedOrgSecret.ID.String()
	projectSecretID := projectSecret.ID.String()

	machinePool, err := store.Execution().CreateMachinePool(ctx, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:                testOrgID,
			Name:                 "Secret Env Pool",
			Provider:             "test",
			ProviderAuthSecretID: providerAuthSecretID,
			MaxTotalMachines:     2,
			MaxTotalCPU:          new(4),
			MaxTotalMemoryMB:     new(4096),
			MaxMachineCPU:        new(4),
			MaxMachineMemoryMB:   new(4096),
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineEnv:             json.RawMessage(`{"PLAIN":"plain"}`),
			DefaultMachineSecretEnv:       json.RawMessage(`{"ORG_SECRET":"` + orgSecretID + `"}`),
			DefaultMachineProviderOptions: json.RawMessage(`{}`),
		},
	))

	require.NoError(t, err, "create machine pool")

	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-pool-secret-env-default-unavailable",
	})

	if err == nil || !strings.Contains(err.Error(), "secret_env.ORG_SECRET secret is not available to the project") {
		t.Fatalf("project grant unavailable default secret error = %v", err)
	}

	_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        orgSecret.ID,
		TargetProjectID: testProjectID,
		Actor:           userPrincipal(user.ID),
	})
	require.NoError(t, err, "grant pool org secret to project")

	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, projectGrantInputWithDefaultMachineOverlayForTest(
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-pool-secret-env-invalid",
		},
		defaultMachineOverlayFieldsForTest{
			DefaultMachineSecretEnvOverlay: json.RawMessage(`{"PROJECT_SECRET":"` + ungrantedOrgSecretID + `"}`),
		},
	))

	if err == nil || !strings.Contains(err.Error(), "secret_env.PROJECT_SECRET secret is not available to the project") {
		t.Fatalf("project grant unavailable secret error = %v", err)
	}

	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, projectGrantInputWithDefaultMachineOverlayForTest(
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-pool-secret-env-valid",
		},
		defaultMachineOverlayFieldsForTest{
			DefaultMachineSecretEnvOverlay: json.RawMessage(`{"PROJECT_SECRET":"` + projectSecretID + `"}`),
		},
	))

	require.NoError(t, err, "create project grant with secret_env")

	agentID := mustCreateAgent(t, ctx, store)
	poolGrant, err := store.q.GetActiveProjectMachinePoolGrantForLaunch(
		ctx,
		dbsqlc.GetActiveProjectMachinePoolGrantForLaunchParams{
			OrgID:         testOrgID,
			ProjectID:     testProjectID,
			MachinePoolID: machinePool.ID,
		},
	)
	require.NoError(t, err, "get launch pool grant")
	agentPlainValue := "agent-plain"
	agentSecretRef := orgSecret.ID
	resolvedMachine, err := store.Execution().ResolvePoolMachine(poolGrant, agentconfig.RuntimeMachine{
		EnvOverlay:       map[string]*string{"AGENT_PLAIN": &agentPlainValue},
		SecretEnvOverlay: map[string]*uuid.UUID{"AGENT_SECRET": &agentSecretRef},
	})
	require.NoError(t, err, "resolve pool machine")
	var creations []resourceguard.Creation
	binding, err := executionstore.IntegrationCreatePoolMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationPoolMachineBindingInput{
			OrgID:            testOrgID,
			ProjectID:        testProjectID,
			AgentID:          agentID,
			Description:      "secret env machine",
			PoolGrant:        poolGrant,
			ResolvedMachine:  resolvedMachine,
			CreateToolCallID: uuid.Nil,
		},
		func(c resourceguard.Creation) { creations = append(creations, c) },
	)
	require.NoError(t, err, "create pool machine binding")
	if len(creations) != 1 || creations[0] != (resourceguard.Creation{Kind: resourceguard.Machines, OrgID: testOrgID}) {
		t.Fatalf("machine creation tracking: %+v", creations)
	}
	record, err := executionstore.IntegrationPoolMachineByIDTx(ctx, store.q, testProjectID, agentID, binding.MachineID)
	require.NoError(t, err, "load pool machine")
	var storedSecretEnv map[string]string
	require.NoError(t, json.Unmarshal(record.Machine.SecretEnv, &storedSecretEnv), "decode stored machine secret_env")
	for key, value := range storedSecretEnv {
		require.NotEqual(t, "org-secret-value", value, "stored binding secret_env[%s] contains secret payload", key)
		require.NotEqual(t, "project-secret-value", value, "stored binding secret_env[%s] contains secret payload", key)
	}
	storedProvisioning := machineProvisioningFromRecordForTest(t, record.Machine)
	for key, value := range storedProvisioning.ProviderOptions {
		if strings.Contains(string(value), "org-secret-value") || strings.Contains(string(value), "project-secret-value") {
			t.Fatalf("stored machine config provider_options[%s] contains secret payload", key)
		}
	}
	resolvedEnv, err := store.Execution().ResolveEnvironmentSecrets(ctx, record.Binding.OrgID, record.Binding.ProjectID,
		record.Machine.Env, record.Machine.SecretEnv)
	require.NoError(t, err, "resolve binding environment")
	wantEnv := map[string]string{
		"PLAIN":          "plain",
		"ORG_SECRET":     "org-secret-value",
		"PROJECT_SECRET": "project-secret-value",
	}
	for key, want := range wantEnv {
		require.Equal(t, want, resolvedEnv[key], "resolved env[%s] env=%+v", key, resolvedEnv)
	}
	claim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID, record.Machine.ID)
	require.NoError(t, err, "claim pool machine for provisioning ok")
	require.True(t, ok, "claim pool machine for provisioning ok")
	require.Equal(t, testProjectID, claim.GrantProjectID, "claim grant project")
	if got := claim.BindingEnvironmentOverlay.Env["AGENT_PLAIN"]; got == nil || *got != agentPlainValue {
		t.Fatalf("claim binding env overlay = %+v, want AGENT_PLAIN", claim.BindingEnvironmentOverlay)
	}
	if got := claim.BindingEnvironmentOverlay.SecretEnv["AGENT_SECRET"]; got == nil || *got != agentSecretRef {
		t.Fatalf("claim binding secret env overlay = %+v, want AGENT_SECRET", claim.BindingEnvironmentOverlay)
	}
	provisioningEnv, err := store.Execution().ResolvePoolMachineProvisioningEnv(ctx, claim)
	require.NoError(t, err, "resolve provisioning env")
	wantProvisioningEnv := map[string]string{
		"PLAIN":          "plain",
		"ORG_SECRET":     "org-secret-value",
		"PROJECT_SECRET": "project-secret-value",
		"AGENT_PLAIN":    "agent-plain",
		"AGENT_SECRET":   "org-secret-value",
	}
	require.Len(t, provisioningEnv, len(wantProvisioningEnv), "provisioning env want %+v", wantProvisioningEnv)
	for key, want := range wantProvisioningEnv {
		require.Equal(t, want, provisioningEnv[key], "provisioning env[%s] env=%+v", key, provisioningEnv)
	}

	secondProjectID := testID("pool_secret_env_second_project")
	_, err = pool.Exec(
		ctx,
		`
INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at)
VALUES ($1, $2, 'Second Secret Env Project', 'idem-pool-secret-env-second-project', $3, $3)
`,
		secondProjectID,
		testOrgID,
		now.Add(8*time.Second),
	)
	require.NoError(t, err, "seed second project")
	_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        orgSecret.ID,
		TargetProjectID: secondProjectID,
		Actor:           userPrincipal(user.ID),
	})
	require.NoError(t, err, "grant pool org secret to second project")
	secondPoolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      secondProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-pool-secret-env-second-project-grant",
		})

	require.NoError(t, err, "create second project pool grant")
	_, err = store.q.UpsertProjectMachineGrant(ctx, dbsqlc.UpsertProjectMachineGrantParams{
		OrgID:                     testOrgID,
		ProjectID:                 secondProjectID,
		MachineID:                 record.Machine.ID,
		SourceKind:                "pool",
		ProjectMachinePoolGrantID: &secondPoolGrant.ID,
		Description:               secondPoolGrant.Description,
		Metadata:                  json.RawMessage(`{}`),
	})
	require.Error(t, err, "second active generated pool machine grant error")
	require.True(t, storeutil.IsUniqueViolation(err), "second active generated pool machine grant error")

	_, err = pool.Exec(ctx, `DELETE FROM project_machine_grants WHERE org_id = $1 AND machine_id = $2`, testOrgID,
		record.Machine.ID)
	require.NoError(t, err, "delete project machine grant")
	if _, err := pool.Exec(
		ctx,
		`UPDATE machines SET next_reconcile_after = statement_timestamp() - interval '1 second' WHERE org_id = $1 AND id = $2`,
		testOrgID,
		record.Machine.ID,
	); err != nil {
		t.Fatalf("make ungranted provisioning claim due: %v", err)
	}
	ungrantedClaim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID, record.Machine.ID)
	require.NoError(t, err, "claim ungranted pool machine for provisioning ok")
	require.True(t, ok, "claim ungranted pool machine for provisioning ok")
	require.Equal(t, uuid.Nil, ungrantedClaim.GrantProjectID, "ungranted claim grant project")
	ungrantedEnv, err := store.Execution().ResolvePoolMachineProvisioningEnv(ctx, ungrantedClaim)
	require.NoError(t, err, "resolve ungranted provisioning env")
	_, exists := ungrantedEnv["PROJECT_SECRET"]
	require.False(t, exists, "ungranted provisioning env includes project secret: %+v", ungrantedEnv)
	if ungrantedEnv["ORG_SECRET"] != "org-secret-value" || ungrantedEnv["PLAIN"] != "plain" {
		t.Fatalf("ungranted provisioning env lost org or literal values: %+v", ungrantedEnv)
	}
	orgEnv, err := store.Execution().ResolveEnvironmentSecrets(ctx, testOrgID, uuid.Nil,
		json.RawMessage(`{"PLAIN":"plain"}`), json.RawMessage(`{"ORG_SECRET":"`+orgSecretID+`"}`))
	require.NoError(t, err, "resolve org-scoped environment")
	if len(orgEnv) != 2 || orgEnv["PLAIN"] != "plain" || orgEnv["ORG_SECRET"] != "org-secret-value" {
		t.Fatalf("org-scoped env = %+v", orgEnv)
	}
}

func TestCreateProjectMachinePoolGrantAppliesOnlyPerMachineLimitsToResolvedResources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	providerAuthSecretID := createMachinePoolProviderAuthSecretForTest(t, ctx, store, "test-token")
	maxCPU, maxMemoryMB := 16, 32768
	machinePool, err := store.Execution().CreateMachinePool(ctx, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:                testOrgID,
			Name:                 "Cap Fit Pool",
			Provider:             "test.provider",
			ProviderAuthSecretID: providerAuthSecretID,
			MaxTotalMachines:     5,
			MaxTotalCPU:          new(maxCPU),
			MaxTotalMemoryMB:     new(maxMemoryMB),
			MaxMachineCPU:        new(maxCPU),
			MaxMachineMemoryMB:   new(maxMemoryMB),
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             4,
			DefaultMachineMemoryMB:        8192,
			DefaultMachineEnv:             json.RawMessage(`{}`),
			DefaultMachineProviderOptions: json.RawMessage(`{}`),
		},
	))

	require.NoError(t, err, "create machine pool")
	machines0 := 0
	machines9 := 9
	cpu2 := 2
	cpu8 := 8
	memory4096 := 4096
	cases := []struct {
		name        string
		input       executionstore.CreateProjectMachinePoolGrantInput
		wantErr     string
		wantCreated bool
	}{
		{
			name:        "Total CPU Below Inherited Default",
			input:       executionstore.CreateProjectMachinePoolGrantInput{MaxTotalCPU: &cpu2},
			wantCreated: true,
		},
		{
			name:        "Zero Total Machines Cap",
			input:       executionstore.CreateProjectMachinePoolGrantInput{MaxTotalMachines: &machines0},
			wantCreated: true,
		},
		{
			name:        "Total Machines Cap Above Pool Budget",
			input:       executionstore.CreateProjectMachinePoolGrantInput{MaxTotalMachines: &machines9},
			wantCreated: true,
		},
		{
			name:        "Total Memory Below Inherited Default",
			input:       executionstore.CreateProjectMachinePoolGrantInput{MaxTotalMemoryMB: &memory4096},
			wantCreated: true,
		},
		{
			name:    "Per Machine CPU Cap Below Inherited Default",
			input:   executionstore.CreateProjectMachinePoolGrantInput{MaxMachineCPU: &cpu2},
			wantErr: "resolved project machine pool grant config: cpu exceeds max_machine_cpu",
		},
		{
			name: "Per Machine CPU Cap With Lower Project Default",
			input: projectGrantInputWithDefaultMachineOverlayForTest(
				executionstore.CreateProjectMachinePoolGrantInput{MaxMachineCPU: &cpu2},
				defaultMachineOverlayFieldsForTest{DefaultMachineCPU: &cpu2},
			),
			wantCreated: true,
		},
		{
			name:    "Per Machine CPU Minimum Above Inherited Default",
			input:   executionstore.CreateProjectMachinePoolGrantInput{MinMachineCPU: &cpu8},
			wantErr: "resolved project machine pool grant config: cpu is below min_machine_cpu",
		},
		{
			name: "Per Machine CPU Minimum With Higher Project Default",
			input: projectGrantInputWithDefaultMachineOverlayForTest(
				executionstore.CreateProjectMachinePoolGrantInput{MinMachineCPU: &cpu8},
				defaultMachineOverlayFieldsForTest{DefaultMachineCPU: &cpu8},
			),
			wantCreated: true,
		},
		{
			name:        "No Default Machine Overlay",
			input:       executionstore.CreateProjectMachinePoolGrantInput{},
			wantCreated: true,
		},
	}
	for index, tc := range cases {
		input := tc.input
		input.OrgID = testOrgID
		input.ProjectID = testProjectID
		input.MachinePoolID = machinePool.ID
		input.IdempotencyKey = fmt.Sprintf("idem-project-pool-grant-cap-fit-%d", index)
		grant, err := store.Execution().CreateProjectMachinePoolGrant(ctx, input)
		if tc.wantCreated {
			require.NoError(t, err, "%s create grant", tc.name)
			require.True(t, grant.Created, "%s grant replayed unexpectedly: %+v", tc.name, grant)
			_, err := store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, grant.ID)
			require.NoError(t, err, "%s", tc.name)
			continue
		}
		require.Error(t, err, "%s", tc.name)
		require.Contains(t, err.Error(), tc.wantErr, "%s", tc.name)
	}

	agentGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		projectGrantInputWithDefaultMachineOverlayForTest(
			executionstore.CreateProjectMachinePoolGrantInput{
				OrgID:          testOrgID,
				ProjectID:      testProjectID,
				MachinePoolID:  machinePool.ID,
				MinMachineCPU:  &cpu8,
				IdempotencyKey: "idem-agent-config-machine-minimum",
			},
			defaultMachineOverlayFieldsForTest{DefaultMachineCPU: &cpu8},
		),
	)
	require.NoError(t, err, "create agent config minimum grant")
	compiled := mustCompileAgentYAMLWithMachineSourceResolvers(t, ctx, store, `
instruction: Use the pool.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
    machine_cpu: 4
tools:
  run_command: {}
`)
	err = store.Execution().ValidateAgentConfigMachineSources(ctx, testProjectID,
		json.RawMessage(compiled.CanonicalJSON), compiled.Hash)
	require.Error(t, err, "agent config minimum error")
	require.Contains(t, err.Error(), "cpu is below min_machine_cpu", "agent config minimum error")
	_, err = store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, agentGrant.ID)
	require.NoError(t, err, "revoke agent config minimum grant")
}

//nolint:tparallel // cases create and delete the same project and pool grant
func TestCreateProjectMachinePoolGrantAllowsDefaultPool(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	machinePool := createDefaultMachinePoolForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Provider:         "test",
			MaxTotalMachines: 1,
		},
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)},
	))
	grant, err := store.Execution().CreateProjectMachinePoolGrant(ctx, projectGrantInputWithDefaultMachineOverlayForTest(
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-default-pool-grant",
		},
		defaultMachineOverlayFieldsForTest{
			DefaultMachineProviderOptionsOverlay: json.RawMessage(`{"startup_script":"echo ready"}`),
		},
	))

	require.NoError(t, err, "create default project machine pool grant")
	require.True(t, grant.Created, "unexpected default project machine pool grant: %+v", grant)
	require.Equal(t, machinePool.ID, grant.MachinePoolID, "unexpected default project machine pool grant: %+v", grant)
	_, err = store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, grant.ID)
	require.NoError(t, err, "revoke default project machine pool grant")
	for _, tt := range []struct {
		name                   string
		providerOptionsOverlay json.RawMessage
	}{
		{name: "image", providerOptionsOverlay: json.RawMessage(`{"image":"attacker/img"}`)},
		{name: "metro", providerOptionsOverlay: json.RawMessage(`{"metro":"iad"}`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			grant, err := store.Execution().CreateProjectMachinePoolGrant(ctx, projectGrantInputWithDefaultMachineOverlayForTest(
				executionstore.CreateProjectMachinePoolGrantInput{
					OrgID:          testOrgID,
					ProjectID:      testProjectID,
					MachinePoolID:  machinePool.ID,
					IdempotencyKey: "idem-default-pool-grant-" + tt.name,
				},
				defaultMachineOverlayFieldsForTest{DefaultMachineProviderOptionsOverlay: tt.providerOptionsOverlay},
			))

			require.NoError(t, err, "create default project machine pool grant with %s override", tt.name)
			_, err = store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, grant.ID)
			require.NoError(t, err, "revoke default project machine pool grant with %s", tt.name)
		})
	}
}

func TestProjectMachinePoolGrantDoesNotMaterializeMachineGrants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(t, ctx, store,
		executionstore.CreateMachinePoolInput{OrgID: testOrgID, Name: "Pool", Provider: "test", MaxTotalMachines: 2}))

	require.NoError(t, err, "create machine pool")
	poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-pmpg-pool-grants",
		})

	require.NoError(t, err, "create pool grant")
	require.NotEqual(t, uuid.Nil, poolGrant.ID, "pool grant should be created with server id: %+v", poolGrant)
	require.True(t, poolGrant.Created, "pool grant should be created with server id: %+v", poolGrant)
	grantPage, err := store.Execution().ListProjectMachineGrants(ctx,
		executionstore.ListProjectMachineGrantsInput{OrgID: testOrgID, ProjectID: testProjectID, Limit: 10})
	require.NoError(t, err, "list project machine grants")
	grants := grantPage.Grants
	require.Len(t, grants, 0, "pool grant should not broadly materialize machine grants")
	replayed, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-pmpg-pool-grants",
		})

	require.NoError(t, err, "replay pool grant")
	require.Equal(t, poolGrant.ID, replayed.ID, "pool grant replay = %+v, want existing record", replayed)
	require.False(t, replayed.Created, "pool grant replay = %+v, want existing record", replayed)
	_, err = store.Execution().DeleteMachinePool(ctx, testOrgID, machinePool.ID)
	require.NoError(t, err, "archive machine pool")
	// The pool grant was hard-deleted with the pool, freeing its idempotency
	// key; recreating against the deleted pool fails on the pool itself.
	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-pmpg-pool-grants",
	})
	require.True(t, storeerr.IsNotFound(err), "recreate pool grant after pool delete error = %v, want not found", err)
}

func TestProjectMachinePoolGrantKeyFreedAfterDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Name:             "Replay Revoked Pool",
			Provider:         "test",
			MaxTotalMachines: 2,
		},
	))

	require.NoError(t, err, "create machine pool")
	createInput := executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-pmpg-replay-revoked",
	}
	poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(ctx, createInput)
	require.NoError(t, err, "create pool grant")
	require.True(t, poolGrant.Created, "pool grant created = false")
	_, err = store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, poolGrant.ID)
	require.NoError(t, err, "revoke pool grant")
	recreated, err := store.Execution().CreateProjectMachinePoolGrant(ctx, createInput)
	require.NoError(t, err, "recreate pool grant after delete")
	if !recreated.Created || recreated.ID == poolGrant.ID {
		t.Fatalf("hard-deleted grant should free its idempotency key, got %+v (original %s)", recreated, poolGrant.ID)
	}
}

func TestDeleteMachinePoolRevokesGrantsAndMarksMachinesDeleting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 18, 15, 15, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "pool-archive-tester@example.com",
		DisplayName: "Pool Archive Tester",
	})
	require.NoError(t, err, "create user")
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		executionstore.CreateMachinePoolInput{OrgID: testOrgID, Name: "Archive Pool", Provider: "test", MaxTotalMachines: 2},
	))

	require.NoError(t, err, "create machine pool")
	poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-pmpg-pool-archive",
		})

	require.NoError(t, err, "create pool grant")
	agent := createLaunchTestAgent(t, ctx, store, "idem-pool-archive-agent", `
instruction: Use a pool machine.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
tools:
  run_command: {}
`)
	launch := mustLaunchAgent(t, ctx, store, agent.ID, agent.CurrentConfigID, user.ID, "idem-pool-archive-launch")
	generated := getProjectMachineGrantByMachineForTest(t, ctx, store, testOrgID, testProjectID,
		launch.MachineBindings[0].MachineID)
	agentID := launch.Agent.ID
	machineID := launch.MachineBindings[0].MachineID
	claim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID, machineID)
	require.NoError(t, err, "claim pool machine for provisioning ok")
	require.True(t, ok, "claim pool machine for provisioning ok")
	claimed := claim.Machine
	providerProvisioning, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            testOrgID,
			MachineID:        machineID,
			ProvisionAttempt: claimed.ProvisionAttempts,
			TokenName:        "test bootstrap",
		},
	)
	require.NoError(t, err, "create system token")
	recordPoolMachineProvisioningResourceForTest(t, ctx, store, machineID, claimed.ProvisionAttempts,
		"archive-pool-resource")
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID, machineID,
		"archive-pool-resource", "", claimed.ProvisionAttempts), "complete pool machine provisioning")
	_, err = store.Execution().BootstrapMachineDaemon(ctx, executionstore.MachineDaemonBootstrapInput{
		OrgID:         testOrgID,
		MachineID:     machineID,
		DaemonTokenID: providerProvisioning.DaemonToken.Record.ID,
	})
	require.NoError(t, err, "bootstrap pool daemon")
	runtime, err := store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        machineID,
		DaemonTokenID:    providerProvisioning.DaemonToken.Record.ID,
		DaemonInstanceID: testID("daemon-pool-archive"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "register daemon runtime")
	binding := getAgentMachineBindingForTest(t, ctx, store, testProjectID, agentID, launch.MachineBindings[0].ID)
	require.Equal(t, executionstore.AgentMachineBindingState("attached"), binding.State,
		"binding after runtime registration = %+v, want attached", binding)
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agentID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	fixture := processDaemonFixture{
		Store:     store,
		OrgID:     testOrgID,
		AgentID:   agentID,
		MachineID: machineID,
		BindingID: binding.ID,
		TokenID:   providerProvisioning.DaemonToken.Record.ID,
		RuntimeID: runtime.ID,
		DaemonID:  testID("daemon-pool-archive"),
		UserID:    user.ID,
		Lock:      lock,
		GrantID:   generated.ID,
		Now:       now,
	}
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "pool_archive_process", "run_command")
	process, err := startProcessForTest(
		ctx, store, executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       agentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: lock.ID,
		}, executionstore.CreateProcessInput{
			ExecutionSpec:         processcmd.ForShell("echo archive", "sh", ""),
			AgentMachineBindingID: binding.ID,
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "start process before archive")
	orphanCPU := int32(1)
	orphanMemoryMB := int32(1024)
	orphanCwd := ""
	orphanEnv := json.RawMessage(`{}`)
	orphanSecretEnv := json.RawMessage(`{}`)
	orphanProviderOptions := json.RawMessage(`{}`)
	orphan, err := store.q.InsertMachine(ctx, dbsqlc.InsertMachineParams{
		OrgID:                  testOrgID,
		MachinePoolID:          &machinePool.ID,
		SourceKind:             "pool",
		DisplayName:            "orphan pool machine",
		Provider:               "test",
		LifecycleState:         "provisioning",
		Cpu:                    &orphanCPU,
		MemoryMb:               &orphanMemoryMB,
		Cwd:                    orphanCwd,
		Env:                    orphanEnv,
		SecretEnv:              orphanSecretEnv,
		ProviderOptions:        &orphanProviderOptions,
		LifecycleReasonMessage: "",
		ProvisionAttempts:      1,
		Metadata:               json.RawMessage(`{}`),
	})
	require.NoError(t, err, "insert orphan pool machine")
	beginAndRecordPoolMachineProvisioningForTest(t, ctx, store, orphan.ID, 1, "orphan-pool-resource")
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID, orphan.ID,
		"orphan-pool-resource", "", 1), "complete orphan pool machine provisioning")
	seedProviderRuntimeMismatchForTest(t, ctx, pool, machineID, orphan.ID)
	archivedMachines, err := store.Execution().DeleteMachinePool(ctx, testOrgID, machinePool.ID)
	require.NoError(t, err, "archive machine pool")
	markedMachineIDs := make(map[uuid.UUID]bool, len(archivedMachines))
	for _, machine := range archivedMachines {
		markedMachineIDs[machine.ID] = true
	}
	if len(markedMachineIDs) != 2 || !markedMachineIDs[launch.MachineBindings[0].MachineID] ||
		!markedMachineIDs[orphan.ID] {
		t.Fatalf("archived machines = %+v", archivedMachines)
	}
	assertProviderRuntimeMismatchClearedForTest(t, ctx, pool, machineID, orphan.ID)
	_, err = store.Execution().GetMachinePool(ctx, testOrgID, machinePool.ID)
	require.True(t, storeerr.IsNotFound(err), "get archived machine pool error = %v, want not found", err)
	pools, err := store.Execution().ListMachinePools(ctx,
		executionstore.ListMachinePoolsInput{OrgID: testOrgID, Limit: 10})
	require.NoError(t, err, "list machine pools after archive")
	for _, pool := range pools.Pools {
		require.NotEqual(t, machinePool.ID, pool.ID, "archived pool still listed: %+v", pools)
	}
	_, err = store.Execution().GetProjectMachinePoolGrant(ctx, testOrgID, testProjectID, poolGrant.ID)
	require.True(t, storeerr.IsNotFound(err), "deleted pool grant lookup error = %v, want not found", err)
	_, err = store.Execution().GetProjectMachineGrant(ctx, testOrgID, testProjectID, generated.ID)
	require.True(t, storeerr.IsNotFound(err), "deleted generated grant lookup error = %v, want not found", err)
	current, err := store.Execution().GetProcess(ctx, testProjectID, agentID, process.ID)
	require.NoError(t, err, "get archived pool process")
	if current.State != executionstore.ProcessStateFailed || current.StateReasonCode != "project_machine_grant_revoked" ||
		current.StateChangedAt.IsZero() {
		t.Fatalf("archived pool process = %+v, want failed/project_machine_grant_revoked", current)
	}
	toolCall, err := store.Execution().GetToolCall(ctx, testProjectID, agentID, toolCallID)
	require.NoError(t, err, "get archived pool tool call")
	assertCompletedToolCallWithResult(t, store, agentID, toolCall, "project_machine_grant_revoked")
	machine, err := store.Execution().GetMachine(ctx, testOrgID, launch.MachineBindings[0].MachineID)
	require.NoError(t, err, "get pool machine after pool archive")
	if machine.LifecycleState != "deleting" || machine.LifecycleReasonCode != "machine_pool_deleted" {
		t.Fatalf("machine after pool archive = %+v", machine)
	}
	orphanAfterArchive, err := store.Execution().GetMachine(ctx, testOrgID, orphan.ID)
	require.NoError(t, err, "get orphan pool machine after pool archive")
	if orphanAfterArchive.LifecycleState != "deleting" ||
		orphanAfterArchive.LifecycleReasonCode != "machine_pool_deleted" {
		t.Fatalf("orphan pool machine after pool archive = %+v", orphanAfterArchive)
	}
	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-pmpg-pool-archive-after-archive",
	})
	require.True(t, storeerr.IsNotFound(err), "create pool grant after pool archive error = %v, want not found", err)
	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list pool machines for cleanup after pool archive")
	cleanupMachineIDs := make(map[uuid.UUID]bool, len(cleanup))
	for _, candidate := range cleanup {
		require.Empty(t, candidate.ReasonCode, "cleanup after pool archive = %+v", cleanup)
		cleanupMachineIDs[candidate.Machine.ID] = true
	}
	if len(cleanupMachineIDs) != 2 || !cleanupMachineIDs[machine.ID] || !cleanupMachineIDs[orphan.ID] {
		t.Fatalf("cleanup after pool archive = %+v", cleanup)
	}
}

func TestMachinePoolDeletionAndGrantRevocationSerialize(t *testing.T) {
	t.Parallel()
	for _, revokeFirst := range []bool{false, true} {
		name := "pool deletion first"
		if revokeFirst {
			name = "grant revocation first"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := openIntegrationDB(t, ctx)
			seedMigratedDB(t, ctx, pool)
			store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
			machinePool, err := store.Execution().CreateMachinePool(
				ctx,
				completeMachinePoolCreateInputForTest(t, ctx, store, executionstore.CreateMachinePoolInput{
					OrgID:            testOrgID,
					Name:             "Revoke Lock Pool",
					Provider:         "test",
					MaxTotalMachines: 1,
				}),
			)
			require.NoError(t, err, "create machine pool")
			poolGrant := mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-pmpg-revoke-lock")

			// Pause the winner after it owns the pool, so the competing operation
			// must wait before enumerating or removing the pool's grants.
			controlTx := integrationdb.BeginTx(t, ctx, pool)
			_, err = dbsqlc.New(controlTx).LockProjectMachinePoolGrantForLifecycle(ctx,
				dbsqlc.LockProjectMachinePoolGrantForLifecycleParams{ID: poolGrant.ID})
			require.NoError(t, err, "lock pool grant")
			deletePool := func() error {
				_, err := store.Execution().IntegrationDeleteMachinePoolOnce(ctx, testOrgID, machinePool.ID)
				return err
			}
			revokeGrant := func() error {
				_, err := store.Execution().IntegrationDeleteProjectMachinePoolGrantOnce(ctx, testOrgID, testProjectID,
					poolGrant.ID)
				return err
			}
			var deleteDone, revokeDone <-chan error
			if revokeFirst {
				revokeDone = integrationdb.RunAsyncError(revokeGrant)
			} else {
				deleteDone = integrationdb.RunAsyncError(deletePool)
			}
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockProjectMachinePoolGrantForLifecycle", 1)
			if revokeFirst {
				deleteDone = integrationdb.RunAsyncError(deletePool)
			} else {
				revokeDone = integrationdb.RunAsyncError(revokeGrant)
			}
			integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockMachinePoolForUpdate", 1)
			require.NoError(t, controlTx.Commit(ctx), "release pool grant")

			require.NoError(t, integrationdb.Await(t, deleteDone, "pool deletion"), "delete pool in one transaction attempt")
			revokeErr := integrationdb.Await(t, revokeDone, "grant revocation")
			if revokeFirst {
				require.NoError(t, revokeErr, "revoke grant before pool deletion")
			} else if !errors.Is(revokeErr, storeerr.ErrNotFound) {
				t.Fatalf("revoke grant after pool deletion = %v, want not found", revokeErr)
			}
			_, err = store.Execution().GetMachinePool(ctx, testOrgID, machinePool.ID)
			require.True(t, storeerr.IsNotFound(err), "deleted pool lookup = %v, want not found", err)
			var remainingGrants int
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT count(*) FROM project_machine_pool_grants WHERE machine_pool_id = $1`,
				machinePool.ID).Scan(&remainingGrants), "count remaining pool grants")
			require.Equal(t, 0, remainingGrants, "remaining pool grants")
			_, err = store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, poolGrant.ID)
			require.ErrorIs(t, err, storeerr.ErrNotFound, "repeat grant deletion")
		})
	}
}

func TestProjectMachinePoolGrantRevocationRevokesGeneratedGrantsAndRequestsMachineDeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user, err := store.Identity().CreateVerifiedUser(ctx,
		storagetest.CreateVerifiedUserInput{Email: "pool-revoke-tester@example.com", DisplayName: "Pool Revoke Tester"})
	require.NoError(t, err, "create user")
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(t, ctx, store,
		executionstore.CreateMachinePoolInput{OrgID: testOrgID, Name: "Pool", Provider: "test", MaxTotalMachines: 1}))

	require.NoError(t, err, "create machine pool")
	poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-pmpg-pool-revoke",
		})

	require.NoError(t, err, "create pool grant")
	agent := createLaunchTestAgent(t, ctx, store, "idem-pool-revoke-agent", `
instruction: Use a agent pool machine.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
tools:
  run_command: {}
`)
	launch := mustLaunchAgent(t, ctx, store, agent.ID, agent.CurrentConfigID, user.ID, "idem-pool-revoke-launch")
	generated := getProjectMachineGrantByMachineForTest(t, ctx, store, testOrgID, testProjectID,
		launch.MachineBindings[0].MachineID)
	if generated.SourceKind != "pool" || generated.ProjectMachinePoolGrantID != poolGrant.ID {
		t.Fatalf("unexpected generated grant: %+v", generated)
	}
	_, err = store.Execution().DeleteProjectMachineGrant(ctx, testOrgID, testProjectID, generated.ID)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "direct revoke of generated pool grant error")
	seedProviderRuntimeMismatchForTest(t, ctx, pool, launch.MachineBindings[0].MachineID)
	revokedResult, err := store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, poolGrant.ID)
	require.NoError(t, err, "revoke pool grant")
	require.Len(t, revokedResult.Machines, 1, "revoked result machines")
	require.Equal(t, launch.MachineBindings[0].MachineID, revokedResult.Machines[0].ID, "revoked result machines")
	_, err = store.Execution().GetProjectMachineGrant(ctx, testOrgID, testProjectID, generated.ID)
	require.True(t, storeerr.IsNotFound(err), "deleted generated grant lookup error = %v, want not found", err)
	machine, err := store.Execution().GetMachine(ctx, testOrgID, launch.MachineBindings[0].MachineID)
	require.NoError(t, err, "get pool machine after pool revoke")
	if machine.LifecycleState != "deleting" || machine.LifecycleReasonCode != "pool_grant_revoked" {
		t.Fatalf("machine after pool grant revoke = %+v", machine)
	}
	assertProviderRuntimeMismatchClearedForTest(t, ctx, pool, machine.ID)
	_, claimed, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID, machine.ID)
	require.NoError(t, err, "claim revoked pool machine for provisioning claimed")
	require.False(t, claimed, "claim revoked pool machine for provisioning claimed")
	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list pool machines for cleanup after pool revoke")
	if len(cleanup) != 1 || cleanup[0].Machine.ID != machine.ID || cleanup[0].ReasonCode != "" {
		t.Fatalf("cleanup after pool grant revoke = %+v", cleanup)
	}
	replayed := mustLaunchAgent(t, ctx, store, agent.ID, agent.CurrentConfigID, user.ID, "idem-pool-revoke-launch")
	requireCurrentAgentLaunchReplay(t, replayed, launch.Agent)
	if _, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      agent.ID,
		AgentConfigID:  agent.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-pool-revoke-launch-after-revoke",
	}); !storeerr.IsNotFound(err) {
		t.Fatalf("expected revoked pool grant to be unavailable for future launch, got %v", err)
	}
}

func TestProjectMachinePoolGrantRevocationFencesInFlightProvisioning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "pool-revoke-provisioning@example.com",
		DisplayName: "Pool Revoke Provisioning Tester",
	})
	require.NoError(t, err, "create user")
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Name:             "Provisioning Pool",
			Provider:         "test",
			MaxTotalMachines: 1,
		},
	))

	require.NoError(t, err, "create machine pool")
	poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-pmpg-provisioning-revoke",
		})

	require.NoError(t, err, "create pool grant")
	agent := createLaunchTestAgent(t, ctx, store, "idem-pool-revoke-provisioning-agent", `
instruction: Use a agent pool machine.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
tools:
  run_command: {}
`)
	launch := mustLaunchAgent(t, ctx, store, agent.ID, agent.CurrentConfigID, user.ID,
		"idem-pool-revoke-provisioning-launch")
	claim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID,
		launch.MachineBindings[0].MachineID)
	require.NoError(t, err, "claim pool machine for provisioning ok")
	require.True(t, ok, "claim pool machine for provisioning ok")
	claimed := claim.Machine
	require.Equal(t, executionstore.MachineLifecycleState("provisioning"), claimed.LifecycleState, "claimed machine state")
	_, err = store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, poolGrant.ID)
	require.NoError(t, err, "revoke pool grant")
	require.Error(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID, claimed.ID,
		"late-provider-resource", "",
		claimed.ProvisionAttempts), "expected provisioning completion after pool grant revoke to fail")
	current, err := store.Execution().GetMachine(ctx, testOrgID, claimed.ID)
	require.NoError(t, err, "get revoked provisioning machine")
	if current.LifecycleState != "deleting" || current.LifecycleReasonCode != "pool_grant_revoked" ||
		current.ProviderResourceID != "" {
		t.Fatalf("machine after revoked provisioning completion = %+v", current)
	}
	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list cleanup after provisioning revoke")
	if len(cleanup) != 1 || cleanup[0].Machine.ID != claimed.ID || cleanup[0].ReasonCode != "" {
		t.Fatalf("cleanup after provisioning revoke = %+v", cleanup)
	}
}

func TestProjectMachinePoolGrantRevocationOverwritesProviderNotConfiguredReason(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "pool-revoke-provider-not-configured@example.com",
		DisplayName: "Pool Revoke Provider Config Tester",
	})
	require.NoError(t, err, "create user")
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Name:             "Provider Not Configured Pool",
			Provider:         "test",
			MaxTotalMachines: 1,
		},
	))

	require.NoError(t, err, "create machine pool")
	poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-pmpg-provider-not-configured-revoke",
		})

	require.NoError(t, err, "create pool grant")
	agent := createLaunchTestAgent(t, ctx, store, "idem-pool-revoke-provider-not-configured-agent", `
instruction: Use a pool machine with missing provider config.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
tools:
  run_command: {}
`)
	launch := mustLaunchAgent(t, ctx, store, agent.ID, agent.CurrentConfigID, user.ID,
		"idem-pool-revoke-provider-not-configured-launch")
	claim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID,
		launch.MachineBindings[0].MachineID)
	require.NoError(t, err, "claim pool machine for provisioning ok")
	require.True(t, ok, "claim pool machine for provisioning ok")
	claimed := claim.Machine
	require.NoError(t, store.Execution().MarkPoolMachineProvisionFailed(
		ctx,
		executionstore.PoolMachineProvisionFailureInput{
			OrgID:                  testOrgID,
			MachineID:              claimed.ID,
			ProvisionAttempt:       claimed.ProvisionAttempts,
			LifecycleReasonCode:    "provider_not_configured",
			LifecycleReasonMessage: "machine provider is not configured",
			RetryDelay:             10 * time.Second,
		},
	), "mark pool machine provision failed")
	failed, err := store.Execution().GetMachine(ctx, testOrgID, claimed.ID)
	require.NoError(t, err, "get failed pool machine")
	if failed.LifecycleState != "provision_failed" || failed.LifecycleReasonCode != "provider_not_configured" ||
		failed.ProvisionAttempts == 0 {
		t.Fatalf("failed provider-not-configured machine = %+v", failed)
	}
	_, err = store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, poolGrant.ID)
	require.NoError(t, err, "revoke pool grant")
	current, err := store.Execution().GetMachine(ctx, testOrgID, claimed.ID)
	require.NoError(t, err, "get revoked provider-not-configured machine")
	if current.LifecycleState != "deleting" || current.LifecycleReasonCode != "pool_grant_revoked" ||
		current.ProviderResourceID != "" {
		t.Fatalf("machine after provider-not-configured pool revoke = %+v", current)
	}
	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list cleanup after provider-not-configured revoke")
	if len(cleanup) != 1 || cleanup[0].Machine.ID != claimed.ID || cleanup[0].ReasonCode != "" ||
		cleanup[0].Machine.LifecycleReasonCode != "pool_grant_revoked" {
		t.Fatalf("cleanup after provider-not-configured revoke = %+v", cleanup)
	}
}

func TestProjectMachinePoolGrantRevocationStopsActivePoolMachineExecution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 18, 16, 0, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "pool-revoke-active@example.com",
		DisplayName: "Pool Revoke Active Tester",
	})
	require.NoError(t, err, "create user")
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:            testOrgID,
				Name:             "Active Pool",
				Provider:         "test",
				DefaultCwd:       "/pool",
				MaxTotalMachines: 1,
			},
			storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        1024,
				DefaultMachineProviderOptions: json.RawMessage(`{"image":"active"}`),
			},
		),
	))

	require.NoError(t, err, "create machine pool")
	poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-pmpg-active-revoke",
		})

	require.NoError(t, err, "create pool grant")
	agent := createLaunchTestAgent(t, ctx, store, "idem-pool-revoke-active-agent", `
instruction: Use an active pool machine.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
tools:
  run_command: {}
`)
	launch := mustLaunchAgent(t, ctx, store, agent.ID, agent.CurrentConfigID, user.ID, "idem-pool-revoke-active-launch")
	agentID := launch.Agent.ID
	machineID := launch.MachineBindings[0].MachineID
	claim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID, machineID)
	require.NoError(t, err, "claim pool machine for provisioning ok")
	require.True(t, ok, "claim pool machine for provisioning ok")
	claimed := claim.Machine
	providerProvisioning, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            testOrgID,
			MachineID:        machineID,
			ProvisionAttempt: claimed.ProvisionAttempts,
			TokenName:        "test bootstrap",
		},
	)
	require.NoError(t, err, "create system token")
	recordPoolMachineProvisioningResourceForTest(t, ctx, store, machineID, claimed.ProvisionAttempts,
		"active-pool-resource")
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID, machineID,
		"active-pool-resource", "", claimed.ProvisionAttempts), "complete pool machine provisioning")
	_, err = store.Execution().BootstrapMachineDaemon(ctx, executionstore.MachineDaemonBootstrapInput{
		OrgID:         testOrgID,
		MachineID:     machineID,
		DaemonTokenID: providerProvisioning.DaemonToken.Record.ID,
	})
	require.NoError(t, err, "bootstrap pool daemon")
	runtime, err := store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        machineID,
		DaemonTokenID:    providerProvisioning.DaemonToken.Record.ID,
		DaemonInstanceID: testID("daemon-pool-revoke-active"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "register daemon runtime")
	authority := executionstore.DaemonRuntimeAuthority{
		OrgID:           testOrgID,
		MachineID:       machineID,
		DaemonRuntimeID: runtime.ID,
		DaemonTokenID:   providerProvisioning.DaemonToken.Record.ID,
	}
	binding := getAgentMachineBindingForTest(t, ctx, store, testProjectID, agentID, launch.MachineBindings[0].ID)
	require.Equal(t, executionstore.AgentMachineBindingState("attached"), binding.State,
		"binding after runtime registration = %+v, want attached", binding)
	generated := getProjectMachineGrantByMachineForTest(t, ctx, store, testOrgID, testProjectID,
		launch.MachineBindings[0].MachineID)
	executable, err := store.Execution().ListExecutableAgentMachineBindings(ctx, testProjectID, agentID)
	require.NoError(t, err, "list executable bindings before revoke")
	if len(executable) != 1 || executable[0].ID != binding.ID || executable[0].Cwd != "/pool" {
		t.Fatalf("executable bindings before revoke = %+v", executable)
	}
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agentID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	fixture := processDaemonFixture{
		Store:     store,
		OrgID:     testOrgID,
		AgentID:   agentID,
		MachineID: machineID,
		BindingID: binding.ID,
		TokenID:   providerProvisioning.DaemonToken.Record.ID,
		RuntimeID: runtime.ID,
		DaemonID:  testID("daemon-pool-revoke-active"),
		UserID:    user.ID,
		Lock:      lock,
		GrantID:   generated.ID,
		Now:       now,
	}
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "pool_revoke_active_process", "run_command")
	process, err := startProcessForTest(
		ctx, store, executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       agentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: lock.ID,
		}, executionstore.CreateProcessInput{
			ExecutionSpec:         processcmd.ForShell("echo active", "sh", ""),
			AgentMachineBindingID: binding.ID,
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "start process before revoke")
	offers, err := store.Execution().ListDaemonProcessOffers(ctx,
		executionstore.DaemonWorkInput{Authority: authority, Limit: 10})
	require.NoError(t, err, "list daemon process offers before revoke")
	require.Len(t, offers, 1, "daemon process offers before revoke")
	require.Equal(t, process.ID, offers[0].Process.ID, "daemon process offers before revoke")
	_, err = store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, poolGrant.ID)
	require.NoError(t, err, "revoke pool grant")
	current, err := store.Execution().GetProcess(ctx, testProjectID, agentID, process.ID)
	require.NoError(t, err, "get pool revoked process")
	if current.State != executionstore.ProcessStateFailed || current.StateReasonCode != "project_machine_grant_revoked" ||
		current.StateChangedAt.IsZero() {
		t.Fatalf("pool revoked process = %+v, want failed/project_machine_grant_revoked", current)
	}
	toolCall, err := store.Execution().GetToolCall(ctx, testProjectID, agentID, toolCallID)
	require.NoError(t, err, "get pool revoked tool call")
	assertCompletedToolCallWithResult(t, store, agentID, toolCall, "project_machine_grant_revoked")
	machine, err := store.Execution().GetMachine(ctx, testOrgID, machineID)
	require.NoError(t, err, "get revoked active pool machine")
	if machine.LifecycleState != "deleting" || machine.ConnectionState != "offline" {
		t.Fatalf("machine after active pool revoke = %+v", machine)
	}
	executable, err = store.Execution().ListExecutableAgentMachineBindings(ctx, testProjectID, agentID)
	require.NoError(t, err, "list executable bindings after revoke")
	require.Len(t, executable, 0, "executable bindings after revoke")
	offers, err = store.Execution().ListDaemonProcessOffers(ctx,
		executionstore.DaemonWorkInput{Authority: authority, Limit: 10})
	require.NoError(t, err, "list daemon process offers after revoke")
	require.Len(t, offers, 0, "daemon process offers after revoke")
	_, found, err := acceptDaemonProcessForTest(ctx, store, testOrgID, machineID, runtime.ID, process.ID)
	require.NoError(t, err, "accept daemon process after revoke found")
	require.False(t, found, "accept daemon process after revoke found")
	expireDaemonRuntimeForTest(t, ctx, fixture)
	ended, err := store.Execution().EndExpiredDaemonRuntimes(ctx, 10)
	require.NoError(t, err, "end expired daemon runtime after pool revoke")
	require.Len(t, ended, 1, "ended expired daemon runtimes after pool revoke")
	require.Equal(t, runtime.ID, ended[0].ID, "ended expired daemon runtimes after pool revoke")
	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list cleanup after active pool revoke")
	if len(cleanup) != 1 || cleanup[0].Machine.ID != machineID || cleanup[0].ReasonCode != "" {
		t.Fatalf("cleanup after active pool revoke = %+v", cleanup)
	}
}

func TestListProjectMachinePoolGrantsSearchSortAndEmbeddedPool(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	betaPool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		executionstore.CreateMachinePoolInput{OrgID: testOrgID, Name: "beta-workers", Provider: "test", MaxTotalMachines: 2},
	))
	require.NoError(t, err, "create beta pool")
	alphaPool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		executionstore.CreateMachinePoolInput{OrgID: testOrgID, Name: "alpha-pool", Provider: "test", MaxTotalMachines: 2},
	))
	require.NoError(t, err, "create alpha pool")
	for i, poolID := range []uuid.UUID{betaPool.ID, alphaPool.ID} {
		_, err := store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:         testOrgID,
			ProjectID:     testProjectID,
			MachinePoolID: poolID,
		})
		require.NoError(t, err, "grant pool %d", i)
	}

	page, err := store.Execution().ListProjectMachinePoolGrants(ctx, executionstore.ListProjectMachinePoolGrantsInput{
		OrgID: testOrgID, ProjectID: testProjectID, Limit: 10,
		List: listing.Options{SortField: "name"},
	})
	require.NoError(t, err, "list pool grants")
	require.Len(t, page.Grants, 2, "pool grant list = %+v, want 2 rows without more", page)
	require.False(t, page.HasMore, "pool grant list = %+v, want 2 rows without more", page)
	if page.Grants[0].MachinePool.Name != "alpha-pool" || page.Grants[1].MachinePool.Name != "beta-workers" {
		t.Fatalf("pool grants not sorted by pool name: %+v", page.Grants)
	}
	first := page.Grants[0]
	if first.Grant.MachinePoolID != alphaPool.ID || first.MachinePool.ID != alphaPool.ID ||
		first.MachinePool.Provider != "test" || first.MachinePool.ManagementKind != management.Tenant {
		t.Fatalf("embedded pool summary mismatch: %+v", first)
	}

	filtered, err := store.Execution().ListProjectMachinePoolGrants(ctx, executionstore.ListProjectMachinePoolGrantsInput{
		OrgID: testOrgID, ProjectID: testProjectID, Limit: 10,
		List: listing.Options{SortField: "name", NamePattern: "%beta%"},
	})
	require.NoError(t, err, "list filtered pool grants")
	require.Len(t, filtered.Grants, 1, "filtered pool grants")
	require.Equal(t, "beta-workers", filtered.Grants[0].MachinePool.Name, "filtered pool grants")
}

func TestMachinePoolListSupportsServerSideSearchSortAndPagination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	machinePools := make(map[string]executionstore.MachinePoolRecord)
	for _, name := range []string{"list-beta", "list-alpha", "list-gamma"} {
		created, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
			t,
			ctx,
			store,
			executionstore.CreateMachinePoolInput{
				OrgID:            testOrgID,
				Name:             name,
				Provider:         "test",
				MaxTotalMachines: 2,
			},
		))
		require.NoError(t, err, "create machine pool %q", name)
		machinePools[name] = created
	}
	now := time.Now().UTC()
	_, err := pool.Exec(ctx, `
INSERT INTO machines(
    id, org_id, machine_pool_id, source_kind, provider, display_name, lifecycle_state,
    lifecycle_changed_at, active_started_at, provider_resource_id, cpu, memory_mb, provider_options,
    deleted_at, created_at, updated_at
) VALUES
    ($1, $2, $3, 'pool', 'test', 'list-alpha-active', 'active', $4, $4, 'list-alpha-active', 3, 2048, '{}'::jsonb, NULL,
        $4, $4),
    ($5, $2, $3, 'pool', 'test', 'list-alpha-deleted', 'deleted', $4, NULL, 'list-alpha-deleted', 8, 8192, '{}'::jsonb,
        $4, $4, $4),
    ($6, $2, $7, 'pool', 'test', 'list-beta-known', 'active', $4, $4, 'list-beta-known', 2, 2048, '{}'::jsonb, NULL, $4,
        $4),
    ($8, $2, $7, 'pool', 'test', 'list-beta-resolved', 'active', $4, $4, 'list-beta-resolved', NULL, 1024, '{}'::jsonb,
        NULL, $4, $4)
`,
		testID("list_alpha_active"),
		testOrgID,
		machinePools["list-alpha"].ID,
		now,
		testID("list_alpha_deleted"),
		testID("list_beta_known"),
		machinePools["list-beta"].ID,
		testID("list_beta_resolved"),
	)
	require.NoError(t, err, "seed machine pool usage")

	first, err := store.Execution().ListMachinePools(ctx, executionstore.ListMachinePoolsInput{
		OrgID: testOrgID,
		Limit: 2,
		List:  listing.Options{SortField: "name", NamePattern: "list-%"},
	})
	require.NoError(t, err, "list first machine pool page")
	if len(first.Pools) != 2 || !first.HasMore ||
		first.Pools[0].Name != "list-alpha" || first.Pools[1].Name != "list-beta" {
		t.Fatalf("first machine pool page = %+v, want alpha and beta with more", first)
	}
	if usage := first.Pools[0].Usage; usage.Machines != 1 || usage.CPU != 3 || usage.MemoryMB != 2048 {
		t.Fatalf("list-alpha usage = %+v, want 1 machine, 3 CPU, 2048 MB", usage)
	}
	if usage := first.Pools[1].Usage; usage.Machines != 2 || usage.CPU != 2 || usage.MemoryMB != 3072 {
		t.Fatalf("list-beta usage = %+v, want 2 machines, 2 CPU, 3072 MB", usage)
	}
	second, err := store.Execution().ListMachinePools(ctx, executionstore.ListMachinePoolsInput{
		OrgID: testOrgID,
		Limit: 2,
		List:  listing.Options{SortField: "name", NamePattern: "list-%", After: first.Next},
	})
	require.NoError(t, err, "list second machine pool page")
	if len(second.Pools) != 1 || second.HasMore || second.Pools[0].Name != "list-gamma" {
		t.Fatalf("second machine pool page = %+v, want gamma without more", second)
	}
	if usage := second.Pools[0].Usage; usage.Machines != 0 || usage.CPU != 0 || usage.MemoryMB != 0 {
		t.Fatalf("list-gamma usage = %+v, want zero usage", usage)
	}

	descending, err := store.Execution().ListMachinePools(ctx, executionstore.ListMachinePoolsInput{
		OrgID: testOrgID,
		Limit: 10,
		List:  listing.Options{SortField: "name", SortDesc: true, NamePattern: "list-%"},
	})
	require.NoError(t, err, "list machine pools descending")
	if len(descending.Pools) != 3 || descending.Pools[0].Name != "list-gamma" ||
		descending.Pools[1].Name != "list-beta" || descending.Pools[2].Name != "list-alpha" {
		t.Fatalf("descending machine pools = %+v, want gamma, beta, alpha", descending.Pools)
	}

	filtered, err := store.Execution().ListMachinePools(ctx, executionstore.ListMachinePoolsInput{
		OrgID: testOrgID,
		Limit: 10,
		List:  listing.Options{SortField: "name", NamePattern: "%list-b%"},
	})
	require.NoError(t, err, "list filtered machine pools")
	require.Len(t, filtered.Pools, 1, "filtered machine pools")
	require.Equal(t, "list-beta", filtered.Pools[0].Name, "filtered machine pools")
}

func TestUpdateProjectMachinePoolGrantAppliesPatchSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	providerAuthSecretID := createMachinePoolProviderAuthSecretForTest(t, ctx, store, "test-token")
	maxCPU, maxMemoryMB := 16, 32768
	machinePool, err := store.Execution().CreateMachinePool(ctx, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:                testOrgID,
			Name:                 "Grant Update Pool",
			Provider:             "test.provider",
			ProviderAuthSecretID: providerAuthSecretID,
			MaxTotalMachines:     5,
			MaxTotalCPU:          new(maxCPU),
			MaxTotalMemoryMB:     new(maxMemoryMB),
			MaxMachineCPU:        new(maxCPU),
			MaxMachineMemoryMB:   new(maxMemoryMB),
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             4,
			DefaultMachineMemoryMB:        8192,
			DefaultMachineEnv:             json.RawMessage(`{}`),
			DefaultMachineProviderOptions: json.RawMessage(`{}`),
		},
	))
	require.NoError(t, err, "create machine pool")
	grant, err := store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:                    testOrgID,
		ProjectID:                testProjectID,
		MachinePoolID:            machinePool.ID,
		Description:              "before",
		DefaultMachineCPU:        new(2),
		DefaultMachineEnvOverlay: json.RawMessage(`{"KEEP":"yes"}`),
		DefaultCwd:               "/before",
		MaxTotalCPU:              new(8),
		MinMachineCPU:            new(0),
		MaxMachineCPU:            new(4),
		DeleteAfterIdleMinutes:   new(15),
	})
	require.NoError(t, err, "create grant")

	description := "after"
	memory4096 := 4096
	deleteAfterIdleMinutes := 30
	envOverlay := json.RawMessage(`{"NEW":"value"}`)
	updated, err := store.Execution().UpdateProjectMachinePoolGrant(ctx, executionstore.UpdateProjectMachinePoolGrantInput{
		OrgID:                    testOrgID,
		ProjectID:                testProjectID,
		ID:                       grant.ID,
		Description:              &description,
		DefaultMachineMemoryMB:   patch.NullableInt{Set: true, Value: &memory4096},
		DefaultMachineEnvOverlay: &envOverlay,
		MaxTotalCPU:              patch.NullableInt{Set: true},
		DeleteAfterIdleMinutes:   patch.NullableInt{Set: true, Value: &deleteAfterIdleMinutes},
	})
	require.NoError(t, err, "update grant")
	if updated.Description != "after" ||
		updated.DefaultMachineCPU == nil || *updated.DefaultMachineCPU != 2 ||
		updated.DefaultMachineMemoryMB == nil || *updated.DefaultMachineMemoryMB != 4096 ||
		!sameJSON(updated.DefaultMachineEnvOverlay, envOverlay) ||
		updated.DefaultCwd != "/before" ||
		updated.MaxTotalCPU != nil ||
		updated.MinMachineCPU == nil || *updated.MinMachineCPU != 0 ||
		updated.MaxMachineCPU == nil || *updated.MaxMachineCPU != 4 ||
		updated.DeleteAfterIdleMinutes == nil || *updated.DeleteAfterIdleMinutes != 30 ||
		updated.MachinePoolID != machinePool.ID {
		t.Fatalf("updated grant patch mismatch: %+v", updated)
	}
	require.True(t, updated.CreatedAt.Equal(grant.CreatedAt), "updated grant timestamps mismatch: %+v", updated)
	require.False(t, updated.UpdatedAt.Before(grant.UpdatedAt), "updated grant timestamps mismatch: %+v", updated)
	fetched, err := store.Execution().GetProjectMachinePoolGrant(ctx, testOrgID, testProjectID, grant.ID)
	require.NoError(t, err, "get updated grant")
	if fetched.Description != "after" || fetched.MaxTotalCPU != nil ||
		fetched.DeleteAfterIdleMinutes == nil || *fetched.DeleteAfterIdleMinutes != 30 ||
		fetched.MinMachineCPU == nil || *fetched.MinMachineCPU != 0 {
		t.Fatalf("fetched grant did not persist patch: %+v", fetched)
	}
	cleared, err := store.Execution().UpdateProjectMachinePoolGrant(ctx, executionstore.UpdateProjectMachinePoolGrantInput{
		OrgID:                  testOrgID,
		ProjectID:              testProjectID,
		ID:                     grant.ID,
		MinMachineCPU:          patch.NullableInt{Set: true},
		DeleteAfterIdleMinutes: patch.NullableInt{Set: true},
	})
	require.NoError(t, err, "clear grant minimum")
	if cleared.MinMachineCPU != nil || cleared.DeleteAfterIdleMinutes != nil {
		t.Fatalf("cleared grant overrides = %+v, want nil minimum and idle deletion policy", cleared)
	}

	two := 2
	_, err = store.Execution().UpdateProjectMachinePoolGrant(ctx, executionstore.UpdateProjectMachinePoolGrantInput{
		OrgID:         testOrgID,
		ProjectID:     testProjectID,
		ID:            grant.ID,
		MaxMachineCPU: patch.NullableInt{Set: true, Value: &two},
	})
	require.NoError(t, err, "lower per-machine cap to grant default")
	if _, err := store.Execution().UpdateProjectMachinePoolGrant(ctx, executionstore.UpdateProjectMachinePoolGrantInput{
		OrgID:             testOrgID,
		ProjectID:         testProjectID,
		ID:                grant.ID,
		DefaultMachineCPU: patch.NullableInt{Set: true},
	}); err == nil || !strings.Contains(err.Error(), "cpu exceeds max_machine_cpu") {
		t.Fatalf("clearing default cpu should fail against merged per-machine cap, got %v", err)
	}

	tooLarge := maxCPU * 2
	if _, err := store.Execution().UpdateProjectMachinePoolGrant(ctx, executionstore.UpdateProjectMachinePoolGrantInput{
		OrgID:         testOrgID,
		ProjectID:     testProjectID,
		ID:            grant.ID,
		MaxMachineCPU: patch.NullableInt{Set: true, Value: &tooLarge},
	}); err == nil || !strings.Contains(err.Error(), "cannot exceed machine pool max_machine_cpu") {
		t.Fatalf("raising per-machine cap above pool cap should fail, got %v", err)
	}

	_, err = store.Execution().UpdateProjectMachinePoolGrant(ctx, executionstore.UpdateProjectMachinePoolGrantInput{
		OrgID:       testOrgID,
		ProjectID:   testProjectID,
		ID:          uuid.New(),
		Description: &description,
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "update missing grant error")
}
