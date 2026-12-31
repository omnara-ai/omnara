//go:build integration

package machinepool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/bearertoken"
	"github.com/omnara-ai/omnara/internal/machinepool/provideroptions"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

type poolMachineProvisioningScenario uint8

func managerUserPrincipal(userID uuid.UUID) identitystore.PrincipalRecord {
	return identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: userID}
}

const (
	provisioningFacts poolMachineProvisioningScenario = iota
	provisioningCapacityRejection
	provisioningFactDrift
	provisioningFinalFailure
	provisioningAdmissionFinalFailure
	provisioningPermanentFailure
)

func TestPoolMachineManagerPersistsResolvedProviderFacts(t *testing.T) {
	testPoolMachineManagerProvisioningScenario(t, provisioningFacts)
}

func TestPoolMachineManagerFinishesProvisioningAfterManagedWorkAdmissionCloses(t *testing.T) {
	ctx := context.Background()
	pool := openManagerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
		storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
	now := time.Date(2026, 8, 10, 9, 0, 0, 0, time.UTC)
	orgID := seedManagerOrg(t, ctx, pool, "admitted-provision", now)
	projectID, _ := seedManagerProjectActor(t, ctx, pool, store, orgID, "admitted-provision-project",
		"admitted-provision@example.com", now)
	t.Setenv("TEST_ADMITTED_PROVISION_TOKEN", "pool-token")
	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin default pool provisioning")
	defer func() { _ = tx.Rollback(ctx) }()
	require.NoError(t, store.Execution().ProvisionOrganizationDefaultsTx(
		ctx,
		tx,
		orgID,
		projectID,
		[]executionstore.DefaultMachinePoolTemplate{{
			Name:                          "Admitted Provision Pool",
			Provider:                      "capture",
			DefaultMachineCPU:             new(1),
			DefaultMachineMemoryMB:        new(1024),
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"admitted"}`),
			ProviderAuthEnvVar:            "TEST_ADMITTED_PROVISION_TOKEN",
			MaxTotalMachines:              1,
			MaxTotalCPU:                   new(1),
			MaxTotalMemoryMB:              new(1024),
			MaxMachineCPU:                 new(1),
			MaxMachineMemoryMB:            new(1024),
		}},
	), "provision default pool")
	require.NoError(t, tx.Commit(ctx), "commit default pool provisioning")
	var machinePoolID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
SELECT id
FROM machine_pools
WHERE org_id = $1 AND name = 'Admitted Provision Pool' AND deleted_at IS NULL
`, orgID).Scan(&machinePoolID), "load default pool id")
	machinePool, err := store.Execution().GetMachinePool(ctx, orgID, machinePoolID)
	require.NoError(t, err, "load default pool")
	machineID := insertPoolMachineForManagerTest(t, ctx, pool, machinePool, "provisioning", "", now)
	poolGrant, err := store.Execution().GetActiveProjectMachinePoolGrantForMachinePool(ctx, projectID, machinePool.ID)
	require.NoError(t, err, "load default pool grant")
	_, err = pool.Exec(ctx, `
INSERT INTO project_machine_grants(
    org_id,
    project_id,
    machine_id,
    source_kind,
    project_machine_pool_grant_id,
    description,
    metadata,
    created_at,
    updated_at
) VALUES ($1, $2, $3, 'pool', $4, '', '{}'::jsonb, $5, $5)
`, orgID, projectID, machineID, poolGrant.ID, now)
	require.NoError(t, err, "grant admitted machine to project")
	_, err = pool.Exec(ctx, `
INSERT INTO org_managed_work_admission(org_id, new_managed_work_allowed)
VALUES ($1, false)
`, orgID)
	require.NoError(t, err, "close managed work admission")
	provider := &captureProvider{provisionResourceID: "admitted-resource"}
	manager := Manager{
		Execution:    store.Execution(),
		Identity:     store.Identity(),
		Catalog:      testProviderCatalog(&testProviderDefinition{provider: provider}),
		PublicAPIURL: "https://api.omnara.test/v1",
	}
	require.NoError(t, manager.ProvisionMachine(ctx, orgID, machineID), "finish admitted machine provisioning")
	require.NotNil(t, provider.provisioning, "provider was not called for admitted machine")
	machine, err := store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "load provisioned machine")
	require.Equal(t, executionstore.MachineLifecycleStateActive, machine.LifecycleState, "provisioned machine = %+v",
		machine)
	require.Equal(t, "admitted-resource", machine.ProviderResourceID, "provisioned machine = %+v", machine)
}

func TestPoolMachineManagerRejectsResolvedFactsAbovePoolCapacity(t *testing.T) {
	testPoolMachineManagerProvisioningScenario(t, provisioningCapacityRejection)
}

func TestPoolMachineManagerRejectsResolvedFactDrift(t *testing.T) {
	testPoolMachineManagerProvisioningScenario(t, provisioningFactDrift)
}

func TestPoolMachineManagerCleansUpResourceAfterFinalProvisionFailure(t *testing.T) {
	testPoolMachineManagerProvisioningScenario(t, provisioningFinalFailure)
}

func TestPoolMachineManagerFinalizesCleanupAfterAdmissionExhaustion(t *testing.T) {
	testPoolMachineManagerProvisioningScenario(t, provisioningAdmissionFinalFailure)
}

func TestPoolMachineManagerCleansUpImmediatelyAfterPermanentProviderError(t *testing.T) {
	testPoolMachineManagerProvisioningScenario(t, provisioningPermanentFailure)
}

func testPoolMachineManagerProvisioningScenario(t *testing.T, scenario poolMachineProvisioningScenario) {
	ctx := context.Background()
	pool := openManagerIntegrationDB(t, ctx)

	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
		storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
	now := time.Date(2026, 6, 2, 9, 0, 0, 0, time.UTC)
	orgID := seedManagerOrg(t, ctx, pool, "provider-config-provision", now)
	projectID, actorID := seedManagerProjectActor(t, ctx, pool, store, orgID, "provider-config-provision-project",
		"provider-config-provision@example.com", now)
	providerAuthSecretID := createProviderAuthSecretForManagerTest(t, ctx, pool, store, orgID,
		"provision-provider-auth", "pool-token")
	machineSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     orgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "provision-runtime-env",
		Material:  secrets.GenericMaterial{Value: "runtime-secret"},
		Actor:     managerUserPrincipal(actorID),
	})
	require.NoError(t, err, "create machine secret")
	machineSecretID := machineSecret.ID.String()
	maxCPU, maxMemoryMB := 100, 1024*1024
	machinePool, err := store.Execution().CreateMachinePool(ctx, machinePoolInputWithDefaultMachineForManagerTest(
		t,
		executionstore.CreateMachinePoolInput{
			OrgID:                orgID,
			Name:                 "Provider Config Pool",
			Provider:             "capture",
			ProviderConfig:       json.RawMessage(`{"mode":"provision"}`),
			ProviderAuthSecretID: providerAuthSecretID,
			MaxTotalMachines:     4,
			MaxTotalCPU:          new(maxCPU),
			MaxTotalMemoryMB:     new(maxMemoryMB),
			MaxMachineCPU:        new(maxCPU),
			MaxMachineMemoryMB:   new(1024),
		},
		1,
		1024,
		map[string]string{"PLAIN": "plain"},
		map[string]string{"API_TOKEN": machineSecretID},
		map[string]any{},
	))

	require.NoError(t, err, "create machine pool")
	_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           orgID,
		SecretID:        machineSecret.ID,
		TargetProjectID: projectID,
		Actor:           managerUserPrincipal(actorID),
	})
	require.NoError(t, err, "grant machine secret")
	poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:         orgID,
			ProjectID:     projectID,
			MachinePoolID: machinePool.ID,
		},
	)

	require.NoError(t, err, "create project pool grant")
	intent := defaultMachineProvisioningForManagerTest(t, machinePool)
	intent.CPU = nil
	intent.MemoryMB = nil
	machineID := insertPoolMachineForManagerTestWithFields(t, ctx, pool, machinePool, "provisioning", "", intent,
		machinePool.DefaultMachineEnv, machinePool.DefaultMachineSecretEnv, now)
	if _, err := pool.Exec(
		ctx,
		`INSERT INTO project_machine_grants(org_id, project_id, machine_id, source_kind, project_machine_pool_grant_id, description, metadata, created_at, updated_at) VALUES ($1, $2, $3, 'pool', $4, 'secret resolution machine', '{}'::jsonb, $5, $5)`,
		orgID,
		projectID,
		machineID,
		poolGrant.ID,
		now,
	); err != nil {
		t.Fatalf("insert project machine grant: %v", err)
	}
	provider := &captureProvider{
		provisionResourceID: "resource-1",
		prepare: func(provisioning executionstore.MachineProvisioningConfig) (executionstore.MachineResourceFacts, error) {
			require.Nil(t, provisioning.CPU, "preparation input resources")
			require.Nil(t, provisioning.MemoryMB, "preparation input resources")
			return executionstore.MachineResourceFacts{CPU: new(1), MemoryMB: new(1024)}, nil
		},
	}
	definition := &testProviderDefinition{provider: provider}
	manager := Manager{
		Execution:    store.Execution(),
		Identity:     store.Identity(),
		Catalog:      testProviderCatalog(definition),
		PublicAPIURL: "https://api.omnara.test/v1",
	}
	provisionErr := errors.New("provider provision failed")

	switch scenario {
	case provisioningFacts:
		require.NoError(t, manager.ProvisionMachine(ctx, orgID, machineID), "provision machine")
		if got := providerConfigField(t, definition.rawConfig, "mode"); got != "provision" {
			t.Fatalf("provider config = %s, want pool config", definition.rawConfig)
		}
		require.Equal(t, "pool-token", definition.authToken, "provider auth token")
		provisioning := provider.provisioning
		require.NotNil(t, provisioning, "expected provider to be called with provision config")
		require.NoError(t, bearertoken.Validate(provider.machineToken, bearertoken.KindDaemon),
			"managed provider machine token is not canonical")
		if provisioning.CPU == nil || *provisioning.CPU != 1 ||
			provisioning.MemoryMB == nil || *provisioning.MemoryMB != 1024 {
			t.Fatalf("captured machine provisioning = %+v", provisioning)
		}
		require.Len(t, provider.machineEnv, 2, "captured machine env")
		require.Equal(t, "plain", provider.machineEnv["PLAIN"], "captured machine env")
		require.Equal(t, "runtime-secret", provider.machineEnv["API_TOKEN"], "captured machine env")
		installationID, err := store.Identity().GetInstallationID(ctx)
		require.NoError(t, err, "get installation id")
		require.Equal(t, installationID, provider.installationID, "provider identity")
		require.Equal(t, machineID, provider.machineID, "provider identity")
		machine, err := store.Execution().GetMachine(ctx, orgID, machineID)
		require.NoError(t, err, "get machine")
		if machine.LifecycleState != "active" || machine.ConnectionState != "offline" ||
			machine.ProviderResourceID != "resource-1" ||
			machine.ProviderProvisionAttemptedAt == nil {
			t.Fatalf("unexpected provisioned machine: %+v", machine)
		}
		if machine.CPU == nil || *machine.CPU != 1 || machine.MemoryMB == nil || *machine.MemoryMB != 1024 {
			t.Fatalf("persisted provider facts = cpu %v memory %v", machine.CPU, machine.MemoryMB)
		}

	case provisioningCapacityRejection:
		secondMachineID := insertPoolMachineForManagerTestWithFields(t, ctx, pool, machinePool, "provisioning", "",
			intent, machinePool.DefaultMachineEnv, machinePool.DefaultMachineSecretEnv, now)
		if _, err := pool.Exec(
			ctx,
			`INSERT INTO project_machine_grants(org_id, project_id, machine_id, source_kind, project_machine_pool_grant_id, description, metadata, created_at, updated_at) VALUES ($1, $2, $3, 'pool', $4, 'over-cap preparation machine', '{}'::jsonb, $5, $5)`,
			orgID,
			projectID,
			secondMachineID,
			poolGrant.ID,
			now,
		); err != nil {
			t.Fatalf("insert second project machine grant: %v", err)
		}
		provider.prepare = func(executionstore.MachineProvisioningConfig) (executionstore.MachineResourceFacts, error) {
			return executionstore.MachineResourceFacts{CPU: new(1), MemoryMB: new(2048)}, nil
		}
		provider.provisioning = nil
		require.ErrorIs(t, manager.ProvisionMachine(ctx, orgID,
			secondMachineID), storeerr.ErrStateTransitionConflict, "over-cap provisioning error")
		secondMachine, err := store.Execution().GetMachine(ctx, orgID, secondMachineID)
		require.NoError(t, err, "get over-cap machine")
		if secondMachine.LifecycleState != "provision_failed" ||
			secondMachine.LifecycleReasonCode != "provisioning_admission_failed" ||
			secondMachine.CPU != nil || secondMachine.MemoryMB != nil {
			t.Fatalf("over-cap machine = %+v", secondMachine)
		}
		require.Nil(t, provider.provisioning, "provider provisioned an over-cap machine")

	case provisioningFactDrift:
		driftMachineID := insertPoolMachineForManagerTestWithFields(t, ctx, pool, machinePool, "provisioning", "",
			intent, machinePool.DefaultMachineEnv, machinePool.DefaultMachineSecretEnv, now)
		if _, err := pool.Exec(
			ctx,
			`INSERT INTO project_machine_grants(org_id, project_id, machine_id, source_kind, project_machine_pool_grant_id, description, metadata, created_at, updated_at) VALUES ($1, $2, $3, 'pool', $4, 'provider fact drift machine', '{}'::jsonb, $5, $5)`,
			orgID,
			projectID,
			driftMachineID,
			poolGrant.ID,
			now,
		); err != nil {
			t.Fatalf("insert drift project machine grant: %v", err)
		}
		provider.prepare = func(executionstore.MachineProvisioningConfig) (executionstore.MachineResourceFacts, error) {
			return executionstore.MachineResourceFacts{CPU: new(1), MemoryMB: new(1024)}, nil
		}
		provider.provisionResourceID = ""
		provider.provisionErr = provisionErr
		require.ErrorIs(t, manager.ProvisionMachine(ctx, orgID, driftMachineID), provisionErr, "initial provider failure")
		provider.prepare = func(executionstore.MachineProvisioningConfig) (executionstore.MachineResourceFacts, error) {
			return executionstore.MachineResourceFacts{CPU: new(2), MemoryMB: new(1024)}, nil
		}
		provider.provisionErr = nil
		provider.provisioning = nil
		makePoolMachineReadyForManagerReconcile(t, ctx, pool, orgID, driftMachineID)
		require.ErrorIs(t, manager.ProvisionMachine(ctx, orgID, driftMachineID), storeerr.ErrStateTransitionConflict,
			"provider fact drift error")
		driftMachine, err := store.Execution().GetMachine(ctx, orgID, driftMachineID)
		require.NoError(t, err, "get provider fact drift machine")
		if driftMachine.LifecycleState != "provision_failed" ||
			driftMachine.LifecycleReasonCode != "provisioning_admission_failed" ||
			driftMachine.CPU == nil || *driftMachine.CPU != 1 ||
			driftMachine.MemoryMB == nil || *driftMachine.MemoryMB != 1024 {
			t.Fatalf("provider fact drift machine = %+v", driftMachine)
		}
		require.Nil(t, provider.provisioning, "provider provisioned a machine after fact drift")
		provider.inspectResourceID = "resource-from-ambiguous-first-attempt"
		provider.inspectFound = true
		makePoolMachineReadyForManagerReconcile(t, ctx, pool, orgID, driftMachineID)
		require.ErrorIs(t, manager.ProvisionMachine(ctx, orgID, driftMachineID), storeerr.ErrStateTransitionConflict,
			"final provider fact drift error")
		driftMachine, err = store.Execution().GetMachine(ctx, orgID, driftMachineID)
		require.NoError(t, err, "get cleaned-up provider fact drift machine")
		if driftMachine.LifecycleState != "deleted" || driftMachine.DeletedAt == nil {
			t.Fatalf("provider fact drift machine was not cleaned up: %+v", driftMachine)
		}
		require.Len(t, provider.deletedResourceIDs, 1, "deleted resources after provider fact drift")
		require.Equal(t, "resource-from-ambiguous-first-attempt", provider.deletedResourceIDs[0],
			"deleted resources after provider fact drift")

	case provisioningFinalFailure:
		cleanupMachineID := insertPoolMachineForManagerTestWithFields(t, ctx, pool, machinePool, "provisioning", "",
			intent, machinePool.DefaultMachineEnv, machinePool.DefaultMachineSecretEnv, now)
		if _, err := pool.Exec(
			ctx,
			`INSERT INTO project_machine_grants(org_id, project_id, machine_id, source_kind, project_machine_pool_grant_id, description, metadata, created_at, updated_at) VALUES ($1, $2, $3, 'pool', $4, 'final attempt cleanup machine', '{}'::jsonb, $5, $5)`,
			orgID,
			projectID,
			cleanupMachineID,
			poolGrant.ID,
			now,
		); err != nil {
			t.Fatalf("insert cleanup project machine grant: %v", err)
		}
		_, err := pool.Exec(ctx, `UPDATE machines SET provision_attempts = $3 WHERE org_id = $1 AND id = $2`, orgID,
			cleanupMachineID, executionstore.DefaultPoolMachineProvisionFailureLimit-1)
		require.NoError(t, err, "seed final provisioning attempt")
		provider.prepare = func(executionstore.MachineProvisioningConfig) (executionstore.MachineResourceFacts, error) {
			return executionstore.MachineResourceFacts{CPU: new(1), MemoryMB: new(1024)}, nil
		}
		provider.provisionResourceID = "resource-returned-with-provider-error"
		provider.provisionErr = provisionErr
		provider.inspectResourceID = "resource-after-provider-error"
		provider.inspectFound = true
		provider.deletedResourceIDs = nil
		require.ErrorIs(t, manager.ProvisionMachine(ctx, orgID, cleanupMachineID), provisionErr, "final provider failure")
		cleanupMachine, err := store.Execution().GetMachine(ctx, orgID, cleanupMachineID)
		require.NoError(t, err, "get final attempt cleanup machine")
		if cleanupMachine.LifecycleState != "deleted" || cleanupMachine.DeletedAt == nil {
			t.Fatalf("final attempt machine was not cleaned up: %+v", cleanupMachine)
		}
		require.Len(t, provider.deletedResourceIDs, 1, "deleted resources")
		require.Equal(t, "resource-returned-with-provider-error", provider.deletedResourceIDs[0], "deleted resources")
		require.Equal(t, uuid.Nil, provider.inspectMachineID, "provider resource was inspected despite checkpointed identity")

	case provisioningPermanentFailure:
		permanentMachineID := insertPoolMachineForManagerTestWithFields(t, ctx, pool, machinePool, "provisioning", "",
			intent, machinePool.DefaultMachineEnv, machinePool.DefaultMachineSecretEnv, now)
		if _, err := pool.Exec(
			ctx,
			`INSERT INTO project_machine_grants(org_id, project_id, machine_id, source_kind, project_machine_pool_grant_id, description, metadata, created_at, updated_at) VALUES ($1, $2, $3, 'pool', $4, 'permanent failure machine', '{}'::jsonb, $5, $5)`,
			orgID,
			projectID,
			permanentMachineID,
			poolGrant.ID,
			now,
		); err != nil {
			t.Fatalf("insert permanent failure project machine grant: %v", err)
		}
		permanentErr := fmt.Errorf("snapshot exceeds configured size: %w", providers.ErrPermanent)
		provider.provisionResourceID = "resource-with-permanent-error"
		provider.provisionErr = permanentErr
		provider.deletedResourceIDs = nil
		require.ErrorIs(t, manager.ProvisionMachine(ctx, orgID, permanentMachineID), providers.ErrPermanent,
			"permanent provider failure")
		permanentMachine, err := store.Execution().GetMachine(ctx, orgID, permanentMachineID)
		require.NoError(t, err, "get permanent failure machine")
		if permanentMachine.LifecycleState != "deleted" || permanentMachine.ProvisionAttempts != 1 {
			t.Fatalf("permanent failure machine was not cleaned up on its first attempt: %+v", permanentMachine)
		}
		require.Len(t, provider.deletedResourceIDs, 1, "deleted resources")
		require.Equal(t, "resource-with-permanent-error", provider.deletedResourceIDs[0], "deleted resources")

	case provisioningAdmissionFinalFailure:
		_, err := pool.Exec(ctx, `UPDATE machines SET provision_attempts = $3 WHERE org_id = $1 AND id = $2`, orgID,
			machineID, executionstore.DefaultPoolMachineProvisionFailureLimit-1)
		require.NoError(t, err, "seed final admission attempt")
		provider.prepare = func(executionstore.MachineProvisioningConfig) (executionstore.MachineResourceFacts, error) {
			return executionstore.MachineResourceFacts{CPU: new(1), MemoryMB: new(2048)}, nil
		}
		require.ErrorIs(t, manager.ProvisionMachine(ctx, orgID, machineID), storeerr.ErrStateTransitionConflict,
			"final admission error")
		machine, err := store.Execution().GetMachine(ctx, orgID, machineID)
		require.NoError(t, err, "get admission-rejected machine")
		if machine.LifecycleState != "deleted" || machine.DeletedAt == nil ||
			machine.ProviderProvisionAttemptedAt != nil {
			t.Fatalf("admission-rejected machine = %+v, want finalized without provider attempt", machine)
		}
		require.Nil(t, provider.provisioning, "provider was used during admission cleanup")
		require.Equal(t, uuid.Nil, provider.inspectMachineID, "provider was used during admission cleanup")
		require.Len(t, provider.deletedResourceIDs, 0, "provider was used during admission cleanup")
		var grantCount int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM project_machine_grants WHERE org_id = $1 AND machine_id = $2`, orgID,
			machineID).Scan(&grantCount), "load admission-rejected machine grant")
		require.Equal(t, 0, grantCount, "admission-rejected machine grants")
	default:
		t.Fatalf("unknown provisioning scenario %d", scenario)
	}
}

func TestManagerValidatesPoolPolicyBeforeProvisioning(t *testing.T) {
	ctx := context.Background()
	pool := openManagerIntegrationDB(t, ctx)

	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
		storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
	now := time.Date(2026, 6, 2, 9, 15, 0, 0, time.UTC)
	orgID := seedManagerOrg(t, ctx, pool, "provider-policy-provision", now)
	providerAuthSecretID := createProviderAuthSecretForManagerTest(t, ctx, pool, store, orgID, "provider-policy-auth",
		"pool-token")
	machinePool, err := store.Execution().CreateMachinePool(ctx, machinePoolInputWithDefaultMachineForManagerTest(
		t,
		executionstore.CreateMachinePoolInput{
			OrgID:                orgID,
			Name:                 "Provider Policy Pool",
			Provider:             "capture",
			ProviderConfig:       json.RawMessage(`{}`),
			ProviderAuthSecretID: providerAuthSecretID,
			MaxTotalMachines:     1,
			MaxTotalCPU:          new(100),
			MaxTotalMemoryMB:     new(1024 * 1024),
			MaxMachineCPU:        new(100),
			MaxMachineMemoryMB:   new(1024 * 1024),
		},
		1,
		1024,
		nil,
		nil,
		map[string]any{"image": "default"},
	))
	require.NoError(t, err, "create machine pool")
	machineID := insertPoolMachineForManagerTestWithFields(t, ctx, pool, machinePool, "provisioning", "",
		machineProvisioningForManagerTest(t, 1, 1024, map[string]any{"image": "other"}), json.RawMessage(`{}`),
		json.RawMessage(`{}`), now)
	provider := &captureProvider{provisionResourceID: "resource-1"}
	policyErr := errors.New("provider policy rejected machine config")
	definition := &testProviderDefinition{
		provider: provider,
		validate: func(
			_ executionstore.MachinePoolProviderPolicy,
			machineProvisioning executionstore.MachineProvisioningConfig,
		) error {
			var image string
			if err := json.Unmarshal(machineProvisioning.ProviderOptions["image"], &image); err != nil {
				return err
			}
			if image != "default" {
				return policyErr
			}
			return nil
		},
	}
	manager := Manager{
		Execution:    store.Execution(),
		Identity:     store.Identity(),
		Catalog:      testProviderCatalog(definition),
		PublicAPIURL: "https://api.omnara.test/v1",
	}

	require.ErrorIs(t, manager.ProvisionMachine(ctx, orgID, machineID), policyErr, "provision error")
	require.Nil(t, provider.provisioning, "provider was called with policy-rejected config")
	machine, err := store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get machine")
	if machine.LifecycleState != "provision_failed" || machine.LifecycleReasonCode != "provider_config_invalid" {
		t.Fatalf("unexpected machine failure state: %+v", machine)
	}
}

func TestManagerProvisioningEnvironmentSecrets(t *testing.T) {
	for _, scenario := range []string{"deleted", "grant_revoked", "invalid_value"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			pool := openManagerIntegrationDB(t, ctx)

			store := storage.NewStore(pool, storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
				storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
			now := time.Date(2026, 6, 2, 9, 30, 0, 0, time.UTC)
			orgID := seedManagerOrg(t, ctx, pool, "secret-resolution-failure", now)
			projectID, actorID := seedManagerProjectActor(t, ctx, pool, store, orgID, "secret-resolution-project",
				"secret-resolution@example.com", now)
			providerAuthSecretID := createProviderAuthSecretForManagerTest(t, ctx, pool, store, orgID,
				"secret-resolution-provider-auth", "pool-token")
			machineSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
				OrgID:     orgID,
				OwnerKind: secretstore.SecretOwnerOrg,
				Name:      "runtime-env-secret",
				Material:  secrets.GenericMaterial{Value: "runtime-secret"},
				Actor:     managerUserPrincipal(actorID),
			})
			require.NoError(t, err, "create machine secret")
			machineSecretID := machineSecret.ID.String()
			machinePool, err := store.Execution().CreateMachinePool(ctx, machinePoolInputWithDefaultMachineForManagerTest(
				t,
				executionstore.CreateMachinePoolInput{
					OrgID:                orgID,
					Name:                 "Secret Resolution Pool",
					Provider:             "capture",
					ProviderConfig:       json.RawMessage(`{"mode":"provision"}`),
					ProviderAuthSecretID: providerAuthSecretID,
					MaxTotalMachines:     1,
					MaxTotalCPU:          new(100),
					MaxTotalMemoryMB:     new(1024 * 1024),
					MaxMachineCPU:        new(100),
					MaxMachineMemoryMB:   new(1024 * 1024),
				},
				1,
				1024,
				map[string]string{"PLAIN": "plain"},
				map[string]string{"API_TOKEN": machineSecretID},
				map[string]any{},
			))

			require.NoError(t, err, "create machine pool")
			secretGrant, err := store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
				OrgID:           orgID,
				SecretID:        machineSecret.ID,
				TargetProjectID: projectID,
				Actor:           managerUserPrincipal(actorID),
			})
			require.NoError(t, err, "grant machine secret")
			poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
				ctx,
				executionstore.CreateProjectMachinePoolGrantInput{
					OrgID:         orgID,
					ProjectID:     projectID,
					MachinePoolID: machinePool.ID,
				},
			)

			require.NoError(t, err, "create project pool grant")
			machineID := insertPoolMachineForManagerTest(t, ctx, pool, machinePool, "provisioning", "", now)
			if _, err := pool.Exec(
				ctx,
				`INSERT INTO project_machine_grants(org_id, project_id, machine_id, source_kind, project_machine_pool_grant_id, description, metadata, created_at, updated_at) VALUES ($1, $2, $3, 'pool', $4, 'secret resolution machine', '{}'::jsonb, $5, $5)`,
				orgID,
				projectID,
				machineID,
				poolGrant.ID,
				now,
			); err != nil {
				t.Fatalf("insert project machine grant: %v", err)
			}
			switch scenario {
			case "deleted":
				_, err = store.Secrets().DeleteSecret(ctx, secretstore.DeleteSecretInput{
					OrgID: orgID, SecretID: machineSecret.ID, Actor: managerUserPrincipal(actorID),
				})
			case "grant_revoked":
				_, err = store.Secrets().DeleteSecretGrant(ctx, secretstore.DeleteSecretGrantInput{
					OrgID: orgID, SecretID: secretGrant.SecretID,
					GrantID: secretGrant.ID, Actor: managerUserPrincipal(actorID),
				})
			case "invalid_value":
				_, _, err = store.Secrets().CreateSecretVersion(ctx, secretstore.CreateSecretVersionInput{
					OrgID: orgID, SecretID: machineSecret.ID,
					Material: secrets.GenericMaterial{Value: "invalid\x00value"}, Actor: managerUserPrincipal(actorID),
				})
			}
			require.NoError(t, err, "change environment secret")
			provider := &captureProvider{provisionResourceID: "resource-1"}
			definition := &testProviderDefinition{provider: provider}
			manager := Manager{
				Execution:    store.Execution(),
				Identity:     store.Identity(),
				Catalog:      testProviderCatalog(definition),
				PublicAPIURL: "https://api.omnara.test/v1",
			}

			err = manager.ProvisionMachine(ctx, orgID, machineID)
			if scenario == "invalid_value" {
				require.ErrorIs(t, err, storeerr.ErrPermanentEnvironment, "provision machine error")
				require.Contains(t, err.Error(), "secret_env.API_TOKEN", "provision machine error")
			} else if err != nil {
				t.Fatalf("provision machine with unavailable secret: %v", err)
			}
			machine, err := store.Execution().GetMachine(ctx, orgID, machineID)
			require.NoError(t, err, "get machine")
			require.Equal(t, int32(1), machine.ProvisionAttempts, "provision attempts")
			if scenario == "invalid_value" {
				if machine.LifecycleState != "deleted" || machine.DeletedAt == nil ||
					machine.ProviderProvisionAttemptedAt != nil || provider.provisioning != nil {
					t.Fatalf("invalid environment was not rejected before provisioning: machine=%+v provider=%+v",
						machine, provider.provisioning)
				}
				return
			}
			if machine.LifecycleState != "active" || machine.DeletedAt != nil ||
				machine.ProviderProvisionAttemptedAt == nil || provider.provisioning == nil {
				t.Fatalf("machine was not provisioned: machine=%+v provider=%+v", machine, provider.provisioning)
			}
			require.Len(t, provider.machineEnv, 1, "provider environment")
			require.Equal(t, "plain", provider.machineEnv["PLAIN"], "provider environment")
		})
	}
}

func TestManagerUsesArchivedPoolProviderConfigForCleanup(t *testing.T) {
	ctx := context.Background()
	pool := openManagerIntegrationDB(t, ctx)

	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
		storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
	now := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)
	orgID := seedManagerOrg(t, ctx, pool, "provider-config-cleanup", now)
	providerAuthSecretID := createProviderAuthSecretForManagerTest(t, ctx, pool, store, orgID, "cleanup-provider-auth",
		"cleanup-token")
	machinePool, err := createCleanupPoolForManagerTest(t, ctx, store, orgID, providerAuthSecretID, "Cleanup Pool",
		`{"mode":"cleanup"}`, 1)

	require.NoError(t, err, "create machine pool")
	machineID := insertPoolMachineForManagerTest(t, ctx, pool, machinePool, "active", "resource-cleanup", now)
	_, err = pool.Exec(ctx, `UPDATE machine_pools SET deleted_at = $3, updated_at = $3 WHERE org_id = $1 AND id = $2`,
		orgID, machinePool.ID, now.Add(time.Second))
	require.NoError(t, err, "archive machine pool")
	machine, err := store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get machine")
	provider := &captureProvider{}
	definition := &testProviderDefinition{provider: provider}
	manager := Manager{
		Execution:    store.Execution(),
		Identity:     store.Identity(),
		Catalog:      testProviderCatalog(definition),
		PublicAPIURL: "https://api.omnara.test/v1",
	}

	require.NoError(t, manager.DeleteMachine(ctx, executionstore.PoolMachineCleanupCandidate{
		Machine:       machine,
		ReasonCode:    "agent_archived_cleanup",
		ReasonMessage: "cleaning up machine after agent archived",
	}), "delete machine")
	if got := providerConfigField(t, definition.rawConfig, "mode"); got != "cleanup" {
		t.Fatalf("provider config = %s, want archived pool config", definition.rawConfig)
	}
	require.Equal(t, "cleanup-token", definition.authToken, "provider auth token")
	require.Len(t, provider.deletedResourceIDs, 1, "deleted resources")
	require.Equal(t, "resource-cleanup", provider.deletedResourceIDs[0], "deleted resources")
	installationID, err := store.Identity().GetInstallationID(ctx)
	require.NoError(t, err, "get installation id")
	require.Equal(t, installationID, provider.deleteInstallationID, "deleted identity")
	require.Equal(t, machineID, provider.deleteMachineID, "deleted identity")
	machine, err = store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get deleted machine")
	if machine.LifecycleState != "deleted" || machine.DeletedAt == nil {
		t.Fatalf("machine was not deleted after cleanup: %+v", machine)
	}
}

func TestManagerWakeMachineRetriesDatabaseAndProviderWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sqlstate     string
		failures, attempts int
		wantError          bool
	}{
		{"no database conflict", "40001", 0, 1, false},
		{"deadlock recovery", "40P01", 2, 3, false},
		{"serialization recovery", "40001", 2, 3, false},
		{"deadlock exhaustion", "40P01", 3, 3, true},
		{"serialization exhaustion", "40001", 3, 3, true},
		{"nonretryable failure", "23505", 1, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := openManagerIntegrationDB(t, ctx)

			publisher := &wakeNotificationRecorder{}
			store := storage.NewStore(pool, storage.WithPostCommitPublisher(publisher),
				storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
				storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
			now := time.Date(2026, 6, 2, 9, 30, 0, 0, time.UTC)
			orgID := seedManagerOrg(t, ctx, pool, "provider-wake", now)
			providerAuthSecretID := createProviderAuthSecretForManagerTest(t, ctx, pool, store, orgID,
				"provider-wake-auth", "pool-token")
			machinePool, err := store.Execution().CreateMachinePool(
				ctx,
				machinePoolInputWithDefaultMachineForManagerTest(
					t,
					executionstore.CreateMachinePoolInput{
						OrgID:                orgID,
						Name:                 "Provider Wake Pool",
						Provider:             "capture",
						ProviderConfig:       json.RawMessage(`{}`),
						ProviderAuthSecretID: providerAuthSecretID,
						MaxTotalMachines:     1,
						MaxTotalCPU:          new(1),
						MaxTotalMemoryMB:     new(1024),
						MaxMachineCPU:        new(1),
						MaxMachineMemoryMB:   new(1024),
					},
					1,
					1024,
					nil,
					nil,
					map[string]any{},
				),
			)
			require.NoError(t, err, "create machine pool")
			machineID := insertPoolMachineForManagerTest(t, ctx, pool, machinePool, "active", "resource-1", now)
			sandboxURL := "https://sandbox.example.test"
			wakeErr := errors.New("provider wake failed")
			provider := &captureProvider{wakeErrors: []error{wakeErr, wakeErr}}
			manager := Manager{
				Execution:    store.Execution(),
				Identity:     store.Identity(),
				Catalog:      testProviderCatalog(&testProviderDefinition{provider: provider}),
				PublicAPIURL: "https://api.omnara.test/v1",
			}

			shouldRetry, err := manager.WakeMachine(ctx, orgID, machineID)
			require.NoError(t, err, "wake non-asleep machine")
			require.False(t, shouldRetry, "should retry = true for offline machine")
			require.Equal(t, 0, len(provider.wakeInputs), "offline wake attempts")

			tokenID := uuid.New()
			_, err = pool.Exec(
				ctx,
				`INSERT INTO machine_daemon_tokens(id, org_id, machine_id, name, token_hash, created_at)
		 VALUES ($1, $2, $3, 'provider-wake', $4, $5)`,
				tokenID,
				orgID,
				machineID,
				uuid.NewString(),
				now,
			)
			require.NoError(t, err, "insert daemon token")
			registration, err := store.Execution().RegisterDaemonRuntimeWithReconciliation(
				ctx,
				executionstore.RegisterDaemonRuntimeInput{
					OrgID:            orgID,
					MachineID:        machineID,
					DaemonTokenID:    tokenID,
					DaemonInstanceID: uuid.New(),
					DaemonVersion:    "1.0.0",
				},
			)
			require.NoError(t, err, "register daemon runtime")
			runtime := registration.Runtime
			shouldRetry, err = manager.WakeMachine(ctx, orgID, machineID)
			require.NoError(t, err, "wake online machine")
			require.True(t, shouldRetry, "should retry = false for online machine")
			require.Equal(t, 0, len(provider.wakeInputs), "online wake attempts")
			_, err = store.Execution().EndDaemonRuntime(ctx, executionstore.DaemonRuntimeAuthority{
				OrgID:           orgID,
				MachineID:       machineID,
				DaemonRuntimeID: runtime.ID,
				DaemonTokenID:   tokenID,
			})
			require.NoError(t, err, "end daemon runtime")

			_, err = pool.Exec(ctx,
				`UPDATE machines SET sandbox_url = $1, asleep_since = $2 WHERE org_id = $3 AND id = $4`, sandboxURL,
				now, orgID, machineID)
			require.NoError(t, err, "mark machine asleep")
			// A deferred constraint trigger rejects the claim at commit, after its UPDATE.
			// The sequence counts aborted attempts; the audit row commits only with the claim.
			installWakeCommitFailure(t, ctx, pool, tc.sqlstate, tc.failures)
			provider.beforeWake = func(ctx context.Context) error {
				var committed bool
				if err := pool.QueryRow(ctx, `
SELECT wake_attempt_expires_at IS NOT NULL
  AND EXISTS (SELECT 1 FROM test_committed_wakes WHERE machine_id = $1)
FROM machines WHERE id = $1`, machineID).Scan(&committed); err != nil {
					return err
				}
				if !committed {
					return errors.New("provider wake preceded committed wake intent")
				}
				return nil
			}
			beforeNotifications := publisher.count
			shouldRetry, err = manager.WakeMachine(ctx, orgID, machineID)
			var attempts, commits int
			var wakeExpiresAt *time.Time
			require.NoError(t, pool.QueryRow(ctx, `
SELECT (SELECT last_value FROM test_wake_attempts),
       (SELECT count(*) FROM test_committed_wakes),
       wake_attempt_expires_at
FROM machines WHERE id = $1`, machineID).Scan(&attempts, &commits, &wakeExpiresAt), "read wake retry effects")
			if attempts != tc.attempts || publisher.count != beforeNotifications {
				t.Fatalf("wake attempts=%d notifications=%d; want %d, unchanged",
					attempts, publisher.count-beforeNotifications, tc.attempts)
			}
			if tc.wantError {
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != tc.sqlstate || shouldRetry {
					t.Fatalf("failed database wake = (%t, %v), want false/SQLSTATE %s", shouldRetry, err, tc.sqlstate)
				}
				require.Equal(t, 0, commits, "failed wake leaked effects")
				require.Nil(t, wakeExpiresAt, "failed wake leaked effects")
				require.Len(t, provider.wakeInputs, 0, "failed wake leaked effects")
				return
			}
			require.NoError(t, err, "wake machine")
			require.Equal(t, 1, commits, "successful wake commits")
			require.NotNil(t, wakeExpiresAt, "successful wake commits")
			require.True(t, shouldRetry, "should retry = false after successful wake")
			require.Equal(t, machineWakeAttempts, len(provider.wakeInputs), "wake attempts")
			for _, input := range provider.wakeInputs {
				require.Equal(t, "resource-1", input.ProviderResourceID, "wake input = %+v", input)
				require.Equal(t, sandboxURL, input.SandboxURL, "wake input = %+v", input)
			}
			shouldRetry, err = manager.WakeMachine(ctx, orgID, machineID)
			require.NoError(t, err, "repeat pending wake")
			require.True(t, shouldRetry, "repeat pending wake")
			require.Equal(t, machineWakeAttempts, len(provider.wakeInputs), "pending wake made another provider call")
			var replayExpiresAt *time.Time
			require.NoError(t, pool.QueryRow(ctx, `SELECT wake_attempt_expires_at FROM machines WHERE id = $1`,
				machineID).Scan(&replayExpiresAt), "read pending wake marker")
			require.NotNil(t, replayExpiresAt, "pending wake changed intent from %v", wakeExpiresAt)
			require.True(t, replayExpiresAt.Equal(*wakeExpiresAt), "pending wake changed intent from %v", wakeExpiresAt)

			runtimeProtectionEnabled := true
			_, err = store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
				OrgID:                    orgID,
				ID:                       machinePool.ID,
				RuntimeProtectionEnabled: &runtimeProtectionEnabled,
			})
			require.NoError(t, err, "enable runtime protection")
			_, err = pool.Exec(ctx, `
UPDATE machines
SET wake_attempt_expires_at = statement_timestamp() - interval '1 millisecond'
WHERE org_id = $1 AND id = $2
`, orgID, machineID)
			require.NoError(t, err, "expire protected wake attempt")
			shouldRetry, err = manager.WakeMachine(ctx, orgID, machineID)
			require.ErrorIs(t, err, storeerr.ErrMachineWakeUnresolved, "unresolved protected wake")
			require.False(t, shouldRetry, "unresolved protected wake")
			require.Equal(t, machineWakeAttempts, len(provider.wakeInputs),
				"unresolved protected wake made another provider call")
			runtimeProtectionEnabled = false
			_, err = store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
				OrgID:                    orgID,
				ID:                       machinePool.ID,
				RuntimeProtectionEnabled: &runtimeProtectionEnabled,
			})
			require.NoError(t, err, "disable runtime protection")

			provider.wakeInputs = nil
			provider.wakeErrors = []error{wakeErr, wakeErr, wakeErr}
			_, err = pool.Exec(ctx, `
UPDATE machines
SET wake_attempt_expires_at = statement_timestamp() - interval '5 minutes'
WHERE org_id = $1 AND id = $2
`, orgID, machineID)
			require.NoError(t, err, "expire unprotected wake intent")
			shouldRetry, err = manager.WakeMachine(ctx, orgID, machineID)
			require.ErrorIs(t, err, wakeErr, "wake error = %v, want %v", err, wakeErr)
			require.False(t, shouldRetry, "should retry = true after failed wake")
			require.Equal(t, machineWakeAttempts, len(provider.wakeInputs), "failed wake attempts")
		})
	}
}

func TestManagerDeletesMachineWithoutProviderProvisionAttempt(t *testing.T) {
	ctx := context.Background()
	pool := openManagerIntegrationDB(t, ctx)

	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
		storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
	now := time.Date(2026, 6, 2, 10, 30, 0, 0, time.UTC)
	orgID := seedManagerOrg(t, ctx, pool, "unattempted-deleting-no-provider", now)
	providerAuthSecretID := createProviderAuthSecretForManagerTest(t, ctx, pool, store, orgID,
		"unattempted-delete-provider-auth", "must-not-load")
	machinePool, err := createCleanupPoolForManagerTest(t, ctx, store, orgID, providerAuthSecretID,
		"Unattempted Deleting Pool", `{"api_token":"must-not-load"}`, 1)

	require.NoError(t, err, "create machine pool")
	machineID := insertPoolMachineForManagerTestWithFields(t, ctx, pool, machinePool, "deleting", "",
		executionstore.MachineProvisioningConfig{ProviderOptions: map[string]json.RawMessage{}},
		machinePool.DefaultMachineEnv, machinePool.DefaultMachineSecretEnv, now)
	_, err = pool.Exec(ctx, `UPDATE machines SET provision_attempts = $3 WHERE org_id = $1 AND id = $2`, orgID,
		machineID, executionstore.DefaultPoolMachineProvisionFailureLimit)
	require.NoError(t, err, "seed exhausted pre-provider attempts")
	bindingID, grantID := seedPoolMachineCleanupBindingForManagerTest(t, ctx, pool, orgID, machinePool.ID, machineID,
		now)
	machine, err := store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get deleting machine")
	require.Equal(t, int32(executionstore.DefaultPoolMachineProvisionFailureLimit), machine.ProvisionAttempts,
		"seeded machine = %+v, want no provider work", machine)
	require.Empty(t, machine.ProviderResourceID, "seeded machine = %+v, want no provider work", machine)
	require.Nil(t, machine.ProviderProvisionAttemptedAt, "seeded machine = %+v, want no provider work", machine)
	provider := &captureProvider{}
	definition := &testProviderDefinition{provider: provider}
	manager := Manager{
		Execution:    store.Execution(),
		Identity:     store.Identity(),
		Catalog:      testProviderCatalog(definition),
		PublicAPIURL: "https://api.omnara.test/v1",
	}

	require.NoError(t, manager.DeleteMachine(ctx, executionstore.PoolMachineCleanupCandidate{
		Machine:       machine,
		ReasonCode:    "machine_tool_delete",
		ReasonMessage: "deleted by machine tool",
	}), "delete machine")
	require.Len(t, definition.rawConfig, 0, "provider config was loaded for unattempted delete")
	require.Len(t, provider.deletedResourceIDs, 0, "deleted resources")
	machine, err = store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get deleted machine")
	if machine.LifecycleState != "deleted" || machine.DeletedAt == nil {
		t.Fatalf("machine was not deleted after cleanup: %+v", machine)
	}
	var bindingState string
	require.NoError(t, pool.QueryRow(ctx, `SELECT state FROM agent_machine_bindings WHERE org_id = $1 AND id = $2`,
		orgID, bindingID).
		Scan(&bindingState), "load binding state")
	require.Equal(t, "released", bindingState, "binding state")
	var grantRows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM project_machine_grants WHERE org_id = $1 AND id = $2`,
		orgID, grantID).
		Scan(&grantRows), "count generated grant rows")
	require.Equal(t, 0, grantRows, "generated grant rows after teardown")
}

func TestManagerRetriesDeletingAttemptedMachineWithoutResource(t *testing.T) {
	ctx := context.Background()
	pool := openManagerIntegrationDB(t, ctx)

	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
		storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
	now := time.Date(2026, 6, 2, 11, 0, 0, 0, time.UTC)
	orgID := seedManagerOrg(t, ctx, pool, "attempted-deleting-missing-resource", now)
	providerAuthSecretID := createProviderAuthSecretForManagerTest(t, ctx, pool, store, orgID,
		"attempted-delete-provider-auth", "attempted-delete-token")
	machinePool, err := createCleanupPoolForManagerTest(t, ctx, store, orgID, providerAuthSecretID,
		"Attempted Cleanup Pool", `{}`, 1)

	require.NoError(t, err, "create machine pool")
	machineID := insertPoolMachineForManagerTest(t, ctx, pool, machinePool, "deleting", "", now)
	if _, err := pool.Exec(
		ctx,
		`UPDATE machines SET lifecycle_reason_code = 'provider_not_configured', lifecycle_reason_message = 'machine provider is not configured', provision_attempts = 1, provider_provision_attempted_at = $3 WHERE org_id = $1 AND id = $2`,
		orgID,
		machineID,
		now,
	); err != nil {
		t.Fatalf("mark machine provider not configured: %v", err)
	}
	machine, err := store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get machine")
	provider := &captureProvider{}
	definition := &testProviderDefinition{provider: provider}
	manager := Manager{
		Execution:    store.Execution(),
		Identity:     store.Identity(),
		Catalog:      testProviderCatalog(definition),
		PublicAPIURL: "https://api.omnara.test/v1",
	}

	require.Error(t, manager.DeleteMachine(ctx, executionstore.PoolMachineCleanupCandidate{
		Machine:       machine,
		ReasonCode:    "machine_tool_delete",
		ReasonMessage: "deleted by machine tool",
	}), "expected delete machine to retry missing provider resource")
	installationID, err := store.Identity().GetInstallationID(ctx)
	require.NoError(t, err, "get installation id")
	require.Equal(t, installationID, provider.inspectInstallationID, "inspected identity")
	require.Equal(t, machineID, provider.inspectMachineID, "inspected identity")
	machine, err = store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get delete failed machine")
	if machine.LifecycleState != "delete_failed" || machine.LifecycleReasonCode != "provider_resource_not_found" ||
		machine.DeleteAttempts != 1 {
		t.Fatalf("machine did not enter provider missing-resource retry: %+v", machine)
	}
	require.Len(t, provider.deletedResourceIDs, 0, "deleted resources")
}

func TestManagerFinalizesStaleMissingProviderResource(t *testing.T) {
	ctx := context.Background()
	pool := openManagerIntegrationDB(t, ctx)

	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
		storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
	now := time.Date(2026, 6, 2, 11, 30, 0, 0, time.UTC)
	orgID := seedManagerOrg(t, ctx, pool, "stale-missing-provider-resource", now)
	providerAuthSecretID := createProviderAuthSecretForManagerTest(t, ctx, pool, store, orgID,
		"stale-missing-provider-auth", "stale-missing-token")
	machinePool, err := createCleanupPoolForManagerTest(t, ctx, store, orgID, providerAuthSecretID,
		"Stale Missing Provider Resource Pool", `{}`, 1)

	require.NoError(t, err, "create machine pool")
	machineID := insertPoolMachineForManagerTest(t, ctx, pool, machinePool, "deleting", "", now)
	_, err = pool.Exec(
		ctx,
		`UPDATE machines
		 SET lifecycle_state = 'delete_failed',
		     lifecycle_reason_code = 'provider_resource_not_found',
		     lifecycle_reason_message = 'provider resource was not found by allocation name',
		     provision_attempts = 1,
		     delete_attempts = 3,
		     provider_provision_attempted_at = statement_timestamp() - interval '25 hours',
		     next_reconcile_after = statement_timestamp() - interval '1 second',
		     updated_at = statement_timestamp()
		 WHERE org_id = $1 AND id = $2`,
		orgID,
		machineID,
	)
	require.NoError(t, err, "mark stale missing provider resource")
	machine, err := store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get stale delete failed machine")
	provider := &captureProvider{}
	definition := &testProviderDefinition{provider: provider}
	manager := Manager{
		Execution:    store.Execution(),
		Identity:     store.Identity(),
		Catalog:      testProviderCatalog(definition),
		PublicAPIURL: "https://api.omnara.test/v1",
	}

	require.NoError(t, manager.DeleteMachine(ctx, executionstore.PoolMachineCleanupCandidate{
		Machine:       machine,
		ReasonCode:    machine.LifecycleReasonCode,
		ReasonMessage: machine.LifecycleReasonMessage,
	}), "delete stale missing provider resource")
	machine, err = store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get finalized machine")
	if machine.LifecycleState != "deleted" || machine.DeletedAt == nil {
		t.Fatalf("machine was not finalized after stale missing provider resource: %+v", machine)
	}
	require.Len(t, provider.deletedResourceIDs, 0, "deleted resources")
}

func TestManagerAbandonsUnreachableTenantProviderResource(t *testing.T) {
	ctx := context.Background()
	pool := openManagerIntegrationDB(t, ctx)

	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
		storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
	now := time.Date(2026, 6, 2, 11, 30, 0, 0, time.UTC)
	orgID := seedManagerOrg(t, ctx, pool, "abandon-provider-resource", now)
	providerAuthSecretID := createProviderAuthSecretForManagerTest(t, ctx, pool, store, orgID, "abandon-provider-auth",
		"abandon-token")
	tenantPool, err := createCleanupPoolForManagerTest(t, ctx, store, orgID, providerAuthSecretID, "Tenant Pool",
		`{}`, 3)
	require.NoError(t, err, "create tenant machine pool")
	var clusterPoolID uuid.UUID
	require.NoError(t, pool.QueryRow(
		ctx,
		`INSERT INTO machine_pools (
		   org_id, name, management_kind, provider, provider_auth_env_var,
		   default_machine_cpu, default_machine_memory_mb, max_total_machines, created_at, updated_at
		 )
		 VALUES ($1, 'Cluster Pool', 'cluster', 'capture', 'OMNARA_TEST_CAPTURE_TOKEN', 1, 1024, 1, $2, $2)
		 RETURNING id`,
		orgID,
		now,
	).Scan(&clusterPoolID), "insert cluster machine pool")
	clusterPool, err := store.Execution().GetMachinePool(ctx, orgID, clusterPoolID)
	require.NoError(t, err, "get cluster machine pool")
	t.Setenv("OMNARA_TEST_CAPTURE_TOKEN", "cluster-token")

	for _, test := range []struct {
		name           string
		machinePool    executionstore.MachinePoolRecord
		deleteAttempts int
		wantState      string
		wantReasonCode string
	}{
		{
			name:           "tenant pool after six attempts",
			machinePool:    tenantPool,
			deleteAttempts: 6,
			wantState:      "deleted",
			wantReasonCode: "provider_resource_abandoned",
		},
		{
			name:           "tenant pool after five attempts",
			machinePool:    tenantPool,
			deleteAttempts: 5,
			wantState:      "delete_failed",
			wantReasonCode: "provider_inspect_error",
		},
		{
			name:           "cluster pool",
			machinePool:    clusterPool,
			deleteAttempts: 6,
			wantState:      "delete_failed",
			wantReasonCode: "provider_inspect_error",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			machineID := insertPoolMachineForManagerTest(t, ctx, pool, test.machinePool, "deleting", "", now)
			_, err := pool.Exec(
				ctx,
				`UPDATE machines
				 SET lifecycle_state = 'delete_failed',
				     lifecycle_reason_code = 'provider_inspect_error',
				     lifecycle_reason_message = 'provider API returned HTTP 401',
				     provision_attempts = 1,
				     delete_attempts = $3,
				     provider_provision_attempted_at = statement_timestamp(),
				     next_reconcile_after = statement_timestamp() - interval '1 second',
				     updated_at = statement_timestamp()
				 WHERE org_id = $1 AND id = $2`,
				orgID,
				machineID,
				test.deleteAttempts,
			)
			require.NoError(t, err, "mark machine delete failed")
			machine, err := store.Execution().GetMachine(ctx, orgID, machineID)
			require.NoError(t, err, "get delete failed machine")
			manager := Manager{
				Execution: store.Execution(),
				Identity:  store.Identity(),
				Catalog: testProviderCatalog(&testProviderDefinition{
					provider: &captureProvider{inspectErr: errors.New("provider API returned HTTP 401")},
				}),
				PublicAPIURL: "https://api.omnara.test/v1",
			}

			require.Error(t, manager.DeleteMachine(ctx, executionstore.PoolMachineCleanupCandidate{
				Machine:       machine,
				ReasonCode:    machine.LifecycleReasonCode,
				ReasonMessage: machine.LifecycleReasonMessage,
			}), "expected delete machine to report the provider error")
			machine, err = store.Execution().GetMachine(ctx, orgID, machineID)
			require.NoError(t, err, "get machine")
			require.Equal(t, test.wantState, string(machine.LifecycleState), "lifecycle = %q", machine.LifecycleState)
			require.Equal(t, test.wantReasonCode, machine.LifecycleReasonCode, "lifecycle = %q", machine.LifecycleState)
			require.Equal(t, "provider API returned HTTP 401", machine.LifecycleReasonMessage, "lifecycle = %q",
				machine.LifecycleState)
		})
	}
}

func TestManagerReconcilesDeletingMachineWithProviderResource(t *testing.T) {
	ctx := context.Background()
	pool := openManagerIntegrationDB(t, ctx)

	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
		storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
	now := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	orgID := seedManagerOrg(t, ctx, pool, "deleting-provider-resource", now)
	providerAuthSecretID := createProviderAuthSecretForManagerTest(t, ctx, pool, store, orgID,
		"deleting-resource-provider-auth", "deleting-resource-token")
	machinePool, err := createCleanupPoolForManagerTest(t, ctx, store, orgID, providerAuthSecretID,
		"Deleting Resource Pool", `{"api_token":"deleting-token"}`, 1)

	require.NoError(t, err, "create machine pool")
	machineID := insertPoolMachineForManagerTest(t, ctx, pool, machinePool, "deleting", "resource-deleting", now)
	bindingID, grantID := seedPoolMachineCleanupBindingForManagerTest(t, ctx, pool, orgID, machinePool.ID, machineID,
		now)
	machine, err := store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get deleting machine")
	if machine.LifecycleState != "deleting" || machine.ProviderResourceID != "resource-deleting" {
		t.Fatalf("seeded machine = %+v, want deleting with provider resource", machine)
	}
	provider := &captureProvider{}
	definition := &testProviderDefinition{provider: provider}
	manager := Manager{
		Execution:    store.Execution(),
		Identity:     store.Identity(),
		Catalog:      testProviderCatalog(definition),
		PublicAPIURL: "https://api.omnara.test/v1",
	}

	reconciled, err := manager.ReconcileCleanup(ctx, 10)
	require.NoError(t, err, "reconcile cleanup")
	require.Equal(t, 1, reconciled, "reconciled cleanup count")
	if got := providerConfigField(t, definition.rawConfig, "api_token"); got != "deleting-token" {
		t.Fatalf("provider config = %s, want deleting pool config", definition.rawConfig)
	}
	require.Len(t, provider.deletedResourceIDs, 1, "deleted resources")
	require.Equal(t, "resource-deleting", provider.deletedResourceIDs[0], "deleted resources")
	machine, err = store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get deleted machine")
	if machine.LifecycleState != "deleted" || machine.DeletedAt == nil {
		t.Fatalf("machine was not deleted after reconcile cleanup: %+v", machine)
	}
	var bindingState string
	require.NoError(t, pool.QueryRow(ctx, `SELECT state FROM agent_machine_bindings WHERE org_id = $1 AND id = $2`,
		orgID, bindingID).
		Scan(&bindingState), "load binding state")
	require.Equal(t, "released", bindingState, "binding state")
	var grantRows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM project_machine_grants WHERE org_id = $1 AND id = $2`,
		orgID, grantID).
		Scan(&grantRows), "count generated grant rows")
	require.Equal(t, 0, grantRows, "generated grant rows after teardown")
}

func TestManagerDeletesManagedWorkDeniedMachine(t *testing.T) {
	ctx := context.Background()
	pool := openManagerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
		storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
	now := time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC)
	orgID := seedManagerOrg(t, ctx, pool, "managed-work-denied", now)
	projectID, _ := seedManagerProjectActor(t, ctx, pool, store, orgID, "managed-work-denied-project",
		"managed-work-denied@example.com", now)
	t.Setenv("TEST_MANAGED_WORK_DENIED_TOKEN", "pool-token")
	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin default pool provisioning")
	defer func() { _ = tx.Rollback(ctx) }()
	require.NoError(t, store.Execution().ProvisionOrganizationDefaultsTx(
		ctx,
		tx,
		orgID,
		projectID,
		[]executionstore.DefaultMachinePoolTemplate{{
			Name:                          "Managed Work Denied Pool",
			Provider:                      "capture",
			DefaultMachineCPU:             new(1),
			DefaultMachineMemoryMB:        new(1024),
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"denied"}`),
			ProviderAuthEnvVar:            "TEST_MANAGED_WORK_DENIED_TOKEN",
			MaxTotalMachines:              1,
			MaxTotalCPU:                   new(1),
			MaxTotalMemoryMB:              new(1024),
			MaxMachineCPU:                 new(1),
			MaxMachineMemoryMB:            new(1024),
		}},
	), "provision default pool")
	require.NoError(t, tx.Commit(ctx), "commit default pool provisioning")
	var machinePoolID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
SELECT id
FROM machine_pools
WHERE org_id = $1 AND name = 'Managed Work Denied Pool' AND deleted_at IS NULL
`, orgID).Scan(&machinePoolID), "load default pool id")
	machinePool, err := store.Execution().GetMachinePool(ctx, orgID, machinePoolID)
	require.NoError(t, err, "load default pool")
	machineID := insertPoolMachineForManagerTest(t, ctx, pool, machinePool, "active", "resource-denied", now)
	_, err = pool.Exec(ctx, `
INSERT INTO org_managed_work_admission(
    org_id, new_managed_work_allowed, admission_changed_at, delete_machines_after_minutes
)
VALUES ($1, false, statement_timestamp() - interval '2 hours', 60)
`, orgID)
	require.NoError(t, err, "deny managed work")
	provider := &captureProvider{}
	manager := Manager{
		Execution:    store.Execution(),
		Identity:     store.Identity(),
		Catalog:      testProviderCatalog(&testProviderDefinition{provider: provider}),
		PublicAPIURL: "https://api.omnara.test/v1",
	}

	candidates, err := manager.ReconcileManagedWorkDeniedDeletion(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)),
		10)
	require.NoError(t, err, "reconcile managed work denied deletion")
	require.Equal(t, 1, candidates, "reconcile managed work denied deletion")
	machine, err := store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get marked machine")
	if machine.LifecycleState != "deleting" || machine.LifecycleReasonCode != "managed_work_admission_denied" {
		t.Fatalf("marked machine = %+v, want deleting/managed_work_admission_denied", machine)
	}
	_, err = manager.ReconcileCleanup(ctx, 10)
	require.NoError(t, err, "reconcile cleanup")
	require.Len(t, provider.deletedResourceIDs, 1, "deleted resources")
	require.Equal(t, "resource-denied", provider.deletedResourceIDs[0], "deleted resources")
	machine, err = store.Execution().GetMachine(ctx, orgID, machineID)
	require.NoError(t, err, "get deleted machine")
	if machine.LifecycleState != "deleted" || machine.DeletedAt == nil {
		t.Fatalf("machine was not deleted after reconcile cleanup: %+v", machine)
	}
	var deleteReasonCode string
	require.NoError(t, pool.QueryRow(ctx, `SELECT delete_reason_code FROM machines WHERE id = $1`,
		machineID).Scan(&deleteReasonCode), "load delete reason")
	require.Equal(t, "managed_work_admission_denied", deleteReasonCode, "delete reason")
}

func openManagerIntegrationDB(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	return integrationdb.OpenMigratedPool(t, ctx, "../../migrations")
}

func seedManagerOrg(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	seed string,
	now time.Time,
) uuid.UUID {
	t.Helper()
	orgID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("omnara-machinepool-integration:"+seed))
	_, err := pool.Exec(ctx,
		`INSERT INTO orgs(id, name, idempotency_key, created_at, updated_at) VALUES ($1, $2, $3, $4, $4)`, orgID, seed,
		"idem-"+seed, now)
	require.NoError(t, err, "seed org")
	return orgID
}

func seedManagerProjectActor(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	store *storage.Store,
	orgID uuid.UUID,
	seed, email string,
	now time.Time,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	projectID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("omnara-machinepool-integration:"+seed))
	_, err := pool.Exec(
		ctx,
		`INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $5)`,
		projectID,
		orgID,
		seed,
		"idem-"+seed,
		now,
	)
	require.NoError(t, err, "seed project")
	actor, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{Email: email, DisplayName: seed})
	require.NoError(t, err, "create actor")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: orgID, UserID: actor.ID, Role: "admin"})
	require.NoError(t, err, "add actor org membership")
	_, err = store.Identity().AddProjectMembership(ctx,
		identitystore.AddProjectMembershipInput{OrgID: orgID, ProjectID: projectID, UserID: actor.ID, Role: "admin"})
	require.NoError(t, err, "add actor project membership")
	return projectID, actor.ID
}

func managerIntegrationKeyWrapper(t *testing.T) secrets.KeyWrapper {
	t.Helper()
	keyWrapper, err := secrets.NewLocalKeyWrapper("machine-pool-provider-test-key",
		map[string][]byte{"machine-pool-provider-test-key": []byte("0123456789abcdef0123456789abcdef")})
	require.NoError(t, err, "create key wrapper")
	return keyWrapper
}

func createProviderAuthSecretForManagerTest(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	store *storage.Store,
	orgID uuid.UUID,
	name, value string,
) uuid.UUID {
	t.Helper()
	user, err := storagetest.CreateVerifiedUser(ctx, pool,
		storagetest.CreateVerifiedUserInput{Email: name + "@example.com", DisplayName: name})
	require.NoError(t, err, "create provider auth user")
	_, err = store.Identity().AddOrgMembership(ctx,
		identitystore.AddOrgMembershipInput{OrgID: orgID, UserID: user.ID, Role: "admin"})
	require.NoError(t, err, "add provider auth user org membership")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     orgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      name,
		Material:  secrets.GenericMaterial{Value: value},
		Actor:     managerUserPrincipal(user.ID),
	})
	require.NoError(t, err, "create provider auth secret")
	return secret.ID
}

func insertPoolMachineForManagerTest(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	machinePool executionstore.MachinePoolRecord,
	lifecycleState, providerResourceID string,
	now time.Time,
) uuid.UUID {
	t.Helper()
	return insertPoolMachineForManagerTestWithFields(t, ctx, pool, machinePool, lifecycleState, providerResourceID,
		defaultMachineProvisioningForManagerTest(t, machinePool), machinePool.DefaultMachineEnv,
		machinePool.DefaultMachineSecretEnv, now)
}

func machinePoolInputWithDefaultMachineForManagerTest(
	t *testing.T,
	input executionstore.CreateMachinePoolInput,
	cpu, memoryMB int,
	env, secretEnv map[string]string,
	providerOptions map[string]any,
) executionstore.CreateMachinePoolInput {
	t.Helper()
	input.DefaultMachineCPU = new(cpu)
	input.DefaultMachineMemoryMB = new(memoryMB)
	input.DefaultMachineEnv = rawJSONForManagerTest(t, env)
	input.DefaultMachineSecretEnv = rawJSONForManagerTest(t, secretEnv)
	input.DefaultMachineProviderOptions = rawJSONForManagerTest(t, providerOptions)
	return input
}

func machineProvisioningForManagerTest(
	t *testing.T,
	cpu, memoryMB int,
	providerOptions map[string]any,
) executionstore.MachineProvisioningConfig {
	t.Helper()
	var rawProviderOptions map[string]json.RawMessage
	if providerOptions != nil {
		rawProviderOptions = make(map[string]json.RawMessage, len(providerOptions))
		for key, value := range providerOptions {
			rawProviderOptions[key] = rawJSONForManagerTest(t, value)
		}
	}
	return executionstore.MachineProvisioningConfig{
		CPU:             new(cpu),
		MemoryMB:        new(memoryMB),
		ProviderOptions: rawProviderOptions,
	}
}

func makePoolMachineReadyForManagerReconcile(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	orgID, machineID uuid.UUID,
) {
	t.Helper()
	tag, err := pool.Exec(
		ctx,
		`UPDATE machines
		 SET next_reconcile_after = statement_timestamp() - interval '1 millisecond'
		 WHERE org_id = $1 AND id = $2`,
		orgID,
		machineID,
	)
	require.NoError(t, err, "make pool machine ready for reconcile")
	require.Equal(t, int64(1), tag.RowsAffected(), "make pool machine ready for reconcile affected")
}

func defaultMachineProvisioningForManagerTest(
	t *testing.T,
	machinePool executionstore.MachinePoolRecord,
) executionstore.MachineProvisioningConfig {
	t.Helper()
	defaultMachineProvisioning, err := executionstore.MachineProvisioningFromDefaults(machinePool.DefaultMachineCPU,
		machinePool.DefaultMachineMemoryMB, machinePool.DefaultMachineProviderOptions)
	require.NoError(t, err, "default machine provisioning")
	return defaultMachineProvisioning
}

func insertPoolMachineForManagerTestWithFields(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	machinePool executionstore.MachinePoolRecord,
	lifecycleState, providerResourceID string,
	machineProvisioning executionstore.MachineProvisioningConfig,
	env, secretEnv json.RawMessage,
	now time.Time,
) uuid.UUID {
	t.Helper()
	var machineID uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
			INSERT INTO machines(
				org_id, machine_pool_id, source_kind, display_name, provider, lifecycle_state,
				lifecycle_changed_at, provider_resource_id, provider_provision_attempted_at,
				cpu, memory_mb, cwd, env, secret_env, provider_options, next_reconcile_after,
				metadata, created_at, updated_at, delete_reason_code
			)
			VALUES (
				$1, $2, 'pool', 'pool machine', $3, $4, $12, nullif($5, ''),
				CASE WHEN nullif($5, '') IS NULL THEN NULL::timestamptz ELSE $12::timestamptz END,
				$6, $7, $8,
				coalesce(nullif($9::jsonb, 'null'::jsonb), '{}'::jsonb),
				coalesce(nullif($10::jsonb, 'null'::jsonb), '{}'::jsonb),
				coalesce(nullif($11::jsonb, 'null'::jsonb), '{}'::jsonb),
				CASE WHEN $4 IN ('active', 'deleted') THEN NULL::timestamptz ELSE $12::timestamptz END,
				'{}'::jsonb, $12, $12,
				CASE WHEN $4 IN ('deleting', 'delete_failed') THEN 'test_cleanup' END
			)
			RETURNING id
			`,
		machinePool.OrgID,
		machinePool.ID,
		machinePool.Provider,
		lifecycleState,
		providerResourceID,
		machineProvisioning.CPU,
		machineProvisioning.MemoryMB,
		machinePool.DefaultCwd,
		env,
		secretEnv,
		rawJSONForManagerTest(t, machineProvisioning.ProviderOptions),
		now,
	).Scan(&machineID), "insert pool machine")
	return machineID
}

func rawJSONForManagerTest(t *testing.T, value any) json.RawMessage {
	t.Helper()
	if value == nil {
		return json.RawMessage(`{}`)
	}
	switch typed := value.(type) {
	case map[string]string:
		if typed == nil {
			return json.RawMessage(`{}`)
		}
	case map[string]json.RawMessage:
		if typed == nil {
			return json.RawMessage(`{}`)
		}
	}
	raw, err := json.Marshal(value)
	require.NoError(t, err, "marshal JSON")
	return raw
}

func providerConfigField(t *testing.T, raw json.RawMessage, key string) string {
	t.Helper()
	var decoded map[string]string
	require.NoError(t, json.Unmarshal(raw, &decoded), "decode provider config")
	return decoded[key]
}

func seedPoolMachineCleanupBindingForManagerTest(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	orgID, machinePoolID, machineID uuid.UUID,
	now time.Time,
) (uuid.UUID, uuid.UUID) {
	t.Helper()
	userID := uuid.New()
	projectID := uuid.New()
	secretID := uuid.New()
	secretVersionID := uuid.New()
	providerConfigID := uuid.New()
	configuredModelID := uuid.New()
	configuredModelRevisionID := uuid.New()
	configID := uuid.New()
	agentID := uuid.New()
	poolGrantID := uuid.New()
	grantID := uuid.New()
	bindingID := uuid.New()

	tx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin seed pool machine cleanup binding")
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(label, query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, query, args...)
		require.NoError(t, err, "%s", label)
	}

	exec("insert cleanup user", `
INSERT INTO users(id, display_name, created_at, updated_at)
VALUES ($1, 'Manager Cleanup User', $2, $2)
`, userID, now)

	exec("insert cleanup project", `
INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at)
VALUES ($1, $2, 'Manager Cleanup Project', $3, $4, $4)
`, projectID, orgID, "idem-manager-cleanup-project-"+projectID.String(), now)

	exec("insert cleanup provider secret", `
INSERT INTO secrets(id, org_id, management_kind, owner_kind, name, kind, metadata, current_version_id, created_at,
    updated_at)
VALUES ($1, $2, 'tenant', 'org', 'manager-cleanup-provider-key', 'generic', '{}'::jsonb, $3, $4, $4)
`, secretID, orgID, secretVersionID, now)

	exec("insert cleanup provider secret version", `
INSERT INTO secret_versions(id, org_id, secret_id, version_number, payload_keys, encryption_scheme, key_id,
    dek_wrapped_by, encrypted_dek, encrypted_dek_nonce, nonce, ciphertext, created_at)
VALUES ($1, $2, $3, 1, ARRAY['value'], 'aes-256-gcm-envelope-v1', 'test-key', 'local', decode(repeat('01', 48),
    'hex'), decode(repeat('02', 12), 'hex'), decode(repeat('03', 12), 'hex'), decode(repeat('04', 32), 'hex'), $4)
`, secretVersionID, orgID, secretID, now)

	exec("insert cleanup model provider config", `
INSERT INTO model_provider_configs(id, org_id, management_kind, name, api_format, api_variant, base_url,
    endpoint_path, auth_kind, credential_secret_id, created_at, updated_at)
VALUES ($1, $2, 'tenant', 'manager-cleanup-provider', 'openai-responses', 'default', 'https://api.openai.com/v1',
    '/responses', 'bearer_token', $3, $4, $4)
`, providerConfigID, orgID, secretID, now)

	exec("insert cleanup configured model", `
WITH configured_model AS (
INSERT INTO configured_models(id, org_id, model_provider_config_id, management_kind, name, current_revision_id,
    created_at, updated_at)
VALUES ($1, $2, $3, 'tenant', 'manager-cleanup-model', $4, $5, $5)
RETURNING id, org_id, model_provider_config_id, current_revision_id
)
INSERT INTO configured_model_revisions(id, org_id, configured_model_id, model_provider_config_id,
    provider_model_slug, context_window_tokens, max_output_tokens, created_at)
SELECT current_revision_id, org_id, id, model_provider_config_id, 'manager-cleanup-model', 128000, 8192, $5
FROM configured_model
`, configuredModelID, orgID, providerConfigID, configuredModelRevisionID, now)

	exec("insert cleanup agent config", `
WITH definition AS (INSERT INTO agent_config_definitions(org_id, project_id, configured_model_id,
    compiled_definition, effective_definition_hash, created_at)
VALUES ($2, $3, $4,
    '{"name":"manager cleanup","model":{"provider_config":"manager-cleanup-provider","name":"manager-cleanup-model"}}'
    ::jsonb, 'manager-cleanup-effective-hash', $5)
RETURNING id)
INSERT INTO agent_configs(id, org_id, project_id, definition_id, source, source_format, source_hash,
    created_at)
SELECT $1, $2, $3, definition.id,
    'name: manager cleanup', 'yaml', 'manager-cleanup-source-hash', $5
FROM definition
`, configID, orgID, projectID, configuredModelID, now)

	exec("insert cleanup agent", `
WITH inserted AS (INSERT INTO agents(id, root_agent_id, org_id, project_id, state, name,
current_config_id, created_at, updated_at)
VALUES ($1, $1, $2, $3, 'active', 'Manager Cleanup Agent', $4, $5, $5) RETURNING id)
INSERT INTO agent_execution_state(agent_id,incomplete_tools) SELECT id,false FROM inserted
`, agentID, orgID, projectID, configID, now)

	exec("insert cleanup pool grant", `
INSERT INTO project_machine_pool_grants(id, org_id, project_id, machine_pool_id, metadata, created_at, updated_at)
VALUES ($1, $2, $3, $4, '{}'::jsonb, $5, $5)
`, poolGrantID, orgID, projectID, machinePoolID, now)

	exec("insert cleanup machine grant", `
INSERT INTO project_machine_grants(id, org_id, project_id, machine_id, source_kind, project_machine_pool_grant_id,
    metadata, created_at, updated_at)
VALUES ($1, $2, $3, $4, 'pool', $5, '{}'::jsonb, $6, $6)
`, grantID, orgID, projectID, machineID, poolGrantID, now)

	exec("insert cleanup binding", `
INSERT INTO agent_machine_bindings(id, org_id, project_id, agent_id, machine_id, binding_kind, state,
    metadata, created_at, updated_at)
VALUES ($1, $2, $3, $4, $5, 'pool', 'attached', '{}'::jsonb, $6, $6)
`, bindingID, orgID, projectID, agentID, machineID, now)

	require.NoError(t, tx.Commit(ctx), "commit seed pool machine cleanup binding")
	return bindingID, grantID
}

type machinePoolProviderTestResolvers struct{}

func (machinePoolProviderTestResolvers) ResolveMachineProviderOptions(
	_ string,
	defaultOptions map[string]json.RawMessage,
	projectOptions map[string]json.RawMessage,
	agentOptions map[string]json.RawMessage,
) (map[string]json.RawMessage, error) {
	return provideroptions.Merge(defaultOptions, projectOptions, agentOptions), nil
}

func (machinePoolProviderTestResolvers) ValidatePool(
	_ string,
	_ executionstore.MachinePoolProviderPolicy,
) error {
	return nil
}

func (resolvers machinePoolProviderTestResolvers) BuildMachineProvisioningIntent(
	provider string,
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineProvisioningConfig, error) {
	if err := resolvers.ValidatePool(provider, policy); err != nil {
		return executionstore.MachineProvisioningConfig{}, err
	}
	return machineProvisioning, nil
}

type testProviderDefinition struct {
	rawConfig json.RawMessage
	authToken string
	provider  *captureProvider
	validate  func(
		policy executionstore.MachinePoolProviderPolicy,
		machineProvisioning executionstore.MachineProvisioningConfig,
	) error
}

func (d *testProviderDefinition) NewProvider(
	providerConfig json.RawMessage,
	runtimeConfig providers.RuntimeConfig,
) (providers.Provider, error) {
	d.rawConfig = append(json.RawMessage(nil), providerConfig...)
	d.authToken = runtimeConfig.ProviderAuthToken
	return d.provider, nil
}

func (d *testProviderDefinition) ResolveMachineProviderOptions(
	defaultOptions map[string]json.RawMessage,
	projectOptions map[string]json.RawMessage,
	agentOptions map[string]json.RawMessage,
) map[string]json.RawMessage {
	return provideroptions.Merge(defaultOptions, projectOptions, agentOptions)
}

func (d *testProviderDefinition) ValidatePool(
	policy executionstore.MachinePoolProviderPolicy,
) error {
	return nil
}

func (d *testProviderDefinition) ValidateMachineProvisioning(
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) error {
	if d.validate == nil {
		return nil
	}
	return d.validate(policy, machineProvisioning)
}

func (d *testProviderDefinition) BuildMachineProvisioningIntent(
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineProvisioningConfig, error) {
	if err := d.ValidateMachineProvisioning(policy, machineProvisioning); err != nil {
		return executionstore.MachineProvisioningConfig{}, err
	}
	return machineProvisioning, nil
}

func testProviderCatalog(definition providers.Definition) Catalog {
	return Catalog{definitions: map[string]providers.Definition{"capture": definition}}
}

type captureProvider struct {
	provisionResourceID   string
	provisioning          *executionstore.MachineProvisioningConfig
	machineEnv            map[string]string
	machineToken          string
	firstAttempt          bool
	provisionErr          error
	validateConfigErr     error
	prepare               func(executionstore.MachineProvisioningConfig) (executionstore.MachineResourceFacts, error)
	provision             func() (providers.ProvisionMachineResult, error)
	installationID        uuid.UUID
	machineID             uuid.UUID
	inspectResourceID     string
	inspectFound          bool
	inspectErr            error
	inspectInstallationID uuid.UUID
	inspectMachineID      uuid.UUID
	deleteInstallationID  uuid.UUID
	deleteMachineID       uuid.UUID
	deletedResourceIDs    []string
	deleteErrors          []error
	beforeDelete          func(context.Context) error
	wakeInputs            []providers.WakeMachineInput
	wakeErrors            []error
	beforeWake            func(context.Context) error
}

func (*captureProvider) ProvisioningTimeout() time.Duration {
	return 5 * time.Second
}

func (p *captureProvider) PrepareProvisioning(
	_ context.Context,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineResourceFacts, error) {
	if p.prepare != nil {
		return p.prepare(machineProvisioning)
	}
	return executionstore.MachineResourceFacts{
		CPU:      machineProvisioning.CPU,
		MemoryMB: machineProvisioning.MemoryMB,
	}, nil
}

func (p *captureProvider) ProvisionMachine(
	_ context.Context,
	installationID uuid.UUID,
	machineID uuid.UUID,
	machineProvisioning executionstore.MachineProvisioningConfig,
	machineToken string,
	machineEnv map[string]string,
	firstAttempt bool,
) (providers.ProvisionMachineResult, error) {
	p.firstAttempt = firstAttempt
	p.installationID = installationID
	p.machineID = machineID
	p.provisioning = &machineProvisioning
	p.machineEnv = machineEnv
	p.machineToken = machineToken
	if p.provision != nil {
		return p.provision()
	}
	return providers.ProvisionMachineResult{ProviderResourceID: p.provisionResourceID}, p.provisionErr
}

func (p *captureProvider) ValidateMachineConfig(
	executionstore.MachineProvisioningConfig,
	map[string]string,
) error {
	return p.validateConfigErr
}

func (p *captureProvider) WakeMachine(
	ctx context.Context,
	input providers.WakeMachineInput,
) error {
	p.wakeInputs = append(p.wakeInputs, input)
	if p.beforeWake != nil {
		if err := p.beforeWake(ctx); err != nil {
			return err
		}
	}
	attempt := len(p.wakeInputs) - 1
	if attempt < len(p.wakeErrors) {
		return p.wakeErrors[attempt]
	}
	return nil
}

func (p *captureProvider) InspectMachine(
	_ context.Context,
	installationID uuid.UUID,
	machineID uuid.UUID,
	_ executionstore.MachineProvisioningConfig,
	_ string,
) (string, bool, error) {
	p.inspectInstallationID = installationID
	p.inspectMachineID = machineID
	return p.inspectResourceID, p.inspectFound, p.inspectErr
}

func (*captureProvider) CheckConnection(context.Context, executionstore.MachineProvisioningConfig) error {
	return nil
}

func (p *captureProvider) DeleteMachine(
	ctx context.Context,
	installationID uuid.UUID,
	machineID uuid.UUID,
	_ executionstore.MachineProvisioningConfig,
	providerResourceID string,
) error {
	p.deleteInstallationID = installationID
	p.deleteMachineID = machineID
	p.deletedResourceIDs = append(p.deletedResourceIDs, providerResourceID)
	if p.beforeDelete != nil {
		if err := p.beforeDelete(ctx); err != nil {
			return err
		}
	}
	attempt := len(p.deletedResourceIDs) - 1
	if attempt < len(p.deleteErrors) {
		return p.deleteErrors[attempt]
	}
	return nil
}

// Only this test database contains the trigger and its nontransactional counter.
func installWakeCommitFailure(t *testing.T, ctx context.Context, pool *pgxpool.Pool, code string, failures int) {
	t.Helper()
	_, err := pool.Exec(ctx, fmt.Sprintf(`
CREATE SEQUENCE test_wake_attempts;
CREATE TABLE test_committed_wakes (machine_id uuid PRIMARY KEY);
CREATE FUNCTION test_wake_commit_failure() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO test_committed_wakes VALUES (NEW.id);
  IF nextval('test_wake_attempts') <= %d THEN
    RAISE EXCEPTION USING ERRCODE = '%s', MESSAGE = 'test wake transaction conflict';
  END IF;
  RETURN NEW;
END;
$$;
CREATE CONSTRAINT TRIGGER test_wake_commit_failure
AFTER UPDATE ON machines DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW WHEN (OLD.wake_attempt_expires_at IS NULL AND NEW.wake_attempt_expires_at IS NOT NULL)
EXECUTE FUNCTION test_wake_commit_failure();`, failures, code))
	require.NoError(t, err, "install wake commit failure")
}

type wakeNotificationRecorder struct{ count int }

func (p *wakeNotificationRecorder) PublishPostCommit(context.Context, notifications.PostCommitIntent) {
	p.count++
}

func (machinePoolProviderTestResolvers) ConfigurableMachineResources(
	string,
) (executionstore.ConfigurableMachineResources, error) {
	return executionstore.ConfigurableMachineResources{CPU: true, MemoryMB: true}, nil
}

func (*testProviderDefinition) ResourcePolicy() providers.MachineResourcePolicy {
	return providers.MachineResourcePolicy{}
}

func createCleanupPoolForManagerTest(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	orgID, providerAuthSecretID uuid.UUID,
	name, providerConfig string,
	maxMachines int32,
) (executionstore.MachinePoolRecord, error) {
	t.Helper()
	maxCPU, maxMemoryMB := 100, 1024*1024
	return store.Execution().CreateMachinePool(ctx, machinePoolInputWithDefaultMachineForManagerTest(
		t,
		executionstore.CreateMachinePoolInput{
			OrgID:                orgID,
			Name:                 name,
			Provider:             "capture",
			ProviderConfig:       json.RawMessage(providerConfig),
			ProviderAuthSecretID: providerAuthSecretID,
			MaxTotalMachines:     maxMachines,
			MaxTotalCPU:          new(maxCPU),
			MaxTotalMemoryMB:     new(maxMemoryMB),
			MaxMachineCPU:        new(maxCPU),
			MaxMachineMemoryMB:   new(maxMemoryMB),
		},
		1,
		1024,
		map[string]string{},
		nil,
		map[string]any{},
	))
}
