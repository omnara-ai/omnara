//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/patch"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

type rejectingMachinePoolProviders struct {
	mergingMachinePoolProviders
	reject bool
}

func requireCurrentAgentLaunchReplay(
	t *testing.T,
	replayed executionstore.LaunchAgentResult,
	current executionstore.AgentRecord,
) {
	t.Helper()
	sameArchivedAt := replayed.Agent.ArchivedAt == nil && current.ArchivedAt == nil
	if replayed.Agent.ArchivedAt != nil && current.ArchivedAt != nil {
		sameArchivedAt = replayed.Agent.ArchivedAt.Equal(*current.ArchivedAt)
	}
	if replayed.Created ||
		replayed.Agent.ID != current.ID ||
		replayed.Agent.State != current.State ||
		replayed.Agent.CurrentConfigID != current.CurrentConfigID ||
		!sameArchivedAt {
		t.Fatalf("launch replay agent = %+v, want current agent %+v", replayed.Agent, current)
	}
	require.Equal(t, uuid.Nil, replayed.AgentConfig.ID, "launch replay included launch-only data: %+v", replayed)
	require.Equal(t, uuid.Nil, replayed.ConfigChange.AgentInput.ID, "launch replay included launch-only data: %+v",
		replayed)
	require.Equal(t, uuid.Nil, replayed.ConfigChange.Event.ID, "launch replay included launch-only data: %+v", replayed)
	require.Len(t, replayed.MCPServers, 0, "launch replay included launch-only data: %+v", replayed)
	require.Len(t, replayed.MCPConnections, 0, "launch replay included launch-only data: %+v", replayed)
	require.Len(t, replayed.MachineBindings, 0, "launch replay included launch-only data: %+v", replayed)
	require.Len(t, replayed.ProvisionMachineIDs, 0, "launch replay included launch-only data: %+v", replayed)
	require.Equal(t, uuid.Nil, replayed.AgentInput.ID, "launch replay included launch-only data: %+v", replayed)
	require.Len(t, replayed.InputContentBlocks, 0, "launch replay included launch-only data: %+v", replayed)
}

func (p *rejectingMachinePoolProviders) ValidatePool(
	_ string,
	_ executionstore.MachinePoolProviderPolicy,
) error {
	if p.reject {
		return errors.New("provider validation rejected")
	}
	return nil
}

func (p *rejectingMachinePoolProviders) BuildMachineProvisioningIntent(
	provider string,
	policy executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineProvisioningConfig, error) {
	if err := p.ValidatePool(provider, policy); err != nil {
		return executionstore.MachineProvisioningConfig{}, err
	}
	return machineProvisioning, nil
}

func createLaunchTestMachinePool(
	t *testing.T,
	ctx context.Context,
	store *Store,
	name, provider string,
	defaultMachineFields storagefixture.DefaultMachineFields,
	maxActiveMachines int32,
	now time.Time,
) executionstore.MachinePoolRecord {
	t.Helper()
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:              testOrgID,
				Name:               name,
				Provider:           provider,
				MaxTotalMachines:   maxActiveMachines,
				MaxTotalCPU:        new(32),
				MaxTotalMemoryMB:   new(65536),
				MaxMachineCPU:      new(32),
				MaxMachineMemoryMB: new(65536),
			},
			defaultMachineFields,
		),
	))

	require.NoError(t, err, "create machine pool")
	return machinePool
}

func createDefaultMachinePoolForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	input executionstore.CreateMachinePoolInput,
) executionstore.MachinePoolRecord {
	t.Helper()
	input = storagefixture.CompleteMachinePoolInput(input)
	if input.Name == "" {
		input.Name = "test-default-pool"
	}
	if input.ProviderAuthEnvVar == "" {
		input.ProviderAuthEnvVar = "TEST_DEFAULT_POOL_TOKEN"
	}
	input.DefaultMachineEnv = storagefixture.NormalizedJSON(input.DefaultMachineEnv)
	input.DefaultMachineSecretEnv = storagefixture.NormalizedJSON(input.DefaultMachineSecretEnv)
	input.DefaultMachineProviderOptions = storagefixture.NormalizedJSON(input.DefaultMachineProviderOptions)
	input.ProviderConfig = storagefixture.NormalizedJSON(input.ProviderConfig)
	metadata, err := input.Metadata.JSON()
	require.NoError(t, err, "encode machine pool metadata")
	row, err := store.q.InsertMachinePool(ctx, dbsqlc.InsertMachinePoolParams{
		OrgID:                         input.OrgID,
		Name:                          input.Name,
		ManagementKind:                string(management.Cluster),
		Description:                   input.Description,
		Provider:                      input.Provider,
		DefaultMachineCpu:             storeutil.Int32Ptr(input.DefaultMachineCPU),
		DefaultMachineMemoryMb:        storeutil.Int32Ptr(input.DefaultMachineMemoryMB),
		DefaultMachineEnv:             input.DefaultMachineEnv,
		DefaultMachineSecretEnv:       input.DefaultMachineSecretEnv,
		DefaultMachineProviderOptions: input.DefaultMachineProviderOptions,
		DefaultCwd:                    input.DefaultCwd,
		ProviderConfig:                input.ProviderConfig,
		ProviderAuthSecretID:          storeutil.IDFromNil(input.ProviderAuthSecretID),
		ProviderAuthEnvVar:            input.ProviderAuthEnvVar,
		MaxTotalMachines:              input.MaxTotalMachines,
		MaxTotalCpu:                   storeutil.Int32Ptr(input.MaxTotalCPU),
		MaxTotalMemoryMb:              storeutil.Int32Ptr(input.MaxTotalMemoryMB),
		MaxMachineCpu:                 storeutil.Int32Ptr(input.MaxMachineCPU),
		MaxMachineMemoryMb:            storeutil.Int32Ptr(input.MaxMachineMemoryMB),
		DeleteAfterIdleMinutes:        storeutil.Int32Ptr(input.DeleteAfterIdleMinutes),
		Metadata:                      metadata,
	})
	require.NoError(t, err, "create default machine pool")
	record, err := store.Execution().GetMachinePool(ctx, input.OrgID, row.ID)
	require.NoError(t, err, "load default machine pool")
	return record
}

func getAgentMachineBindingForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	projectID, agentID, bindingID uuid.UUID,
) executionstore.AgentMachineBindingRecord {
	t.Helper()
	var row dbsqlc.AgentMachineBinding
	err := store.pool.QueryRow(ctx, `
		SELECT id, org_id, project_id, agent_id, create_tool_call_id, delete_tool_call_id,
		       machine_id, binding_kind, state, description, cwd, env_overlay,
		       secret_env_overlay, metadata, created_at, updated_at, delete_after_idle_minutes
		FROM agent_machine_bindings
		WHERE project_id = $1 AND agent_id = $2 AND id = $3
	`, projectID, agentID, bindingID).Scan(&row.ID, &row.OrgID, &row.ProjectID, &row.AgentID, &row.CreateToolCallID,
		&row.DeleteToolCallID, &row.MachineID, &row.BindingKind, &row.State, &row.Description, &row.Cwd,
		&row.EnvOverlay, &row.SecretEnvOverlay, &row.Metadata, &row.CreatedAt, &row.UpdatedAt,
		&row.DeleteAfterIdleMinutes)
	require.NoError(t, err, "get agent machine binding")
	return executionstore.AgentMachineBindingRecord{
		ID:                     row.ID,
		OrgID:                  row.OrgID,
		ProjectID:              row.ProjectID,
		AgentID:                row.AgentID,
		CreateToolCallID:       storeutil.IDFromPtr(row.CreateToolCallID),
		DeleteToolCallID:       storeutil.IDFromPtr(row.DeleteToolCallID),
		MachineID:              row.MachineID,
		BindingKind:            executionstore.AgentMachineBindingKind(row.BindingKind),
		State:                  executionstore.AgentMachineBindingState(row.State),
		Description:            row.Description,
		Cwd:                    row.Cwd,
		EnvOverlay:             row.EnvOverlay,
		SecretEnvOverlay:       row.SecretEnvOverlay,
		DeleteAfterIdleMinutes: storeutil.IntPtr(row.DeleteAfterIdleMinutes),
		Metadata:               row.Metadata,
		CreatedAt:              row.CreatedAt,
		UpdatedAt:              row.UpdatedAt,
	}
}

func launchPoolAgentForTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	userID uuid.UUID,
	machinePool executionstore.MachinePoolRecord,
	profileKey, profileName, idempotencyKey string,
) executionstore.LaunchAgentResult {
	t.Helper()
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, profileKey, profileName, `
instruction: Use a project machine pool.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
    cwd: /workspace
tools:
  run_command: {}
`)
	result := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, userID, idempotencyKey)
	if len(result.MachineBindings) != 1 || len(result.ProvisionMachineIDs) != 1 ||
		result.ProvisionMachineIDs[0] != result.MachineBindings[0].MachineID {
		t.Fatalf("pool launch should create one attached binding and provisioning request, result=%+v", result)
	}
	return result
}

func TestLaunchAgentValidatesProviderPoolConfigAtLaunch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	providers := &rejectingMachinePoolProviders{}
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(providers))
	now := time.Date(2026, 6, 16, 10, 0, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "launch-provider-validation@example.com",
		"Launch Provider Validation")
	machinePool := createLaunchTestMachinePool(
		t,
		ctx,
		store,
		"Launch Provider Validation Pool",
		"test",
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"launch-provider-validation"}`),
		},
		1,
		now,
	)
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-launch-provider-validation-grant")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"launch-provider-validation",
		"Launch Provider Validation Agent",
		`
instruction: Trigger provider validation at launch.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
    max_machines: 1
    initial_num_machines: 1
tools:
  run_command: {}
`,
	)

	providers.reject = true
	_, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-launch-provider-validation-agent",
	})
	require.Error(t, err, "launch provider validation error")
	require.Contains(t, err.Error(), "provider validation rejected", "launch provider validation error")
}

func TestConcurrentSameKeyLaunchIgnoresLosingBody(t *testing.T) {
	t.Parallel()
	tests := map[string]func(*executionstore.LaunchAgentInput){
		"missing config": func(input *executionstore.LaunchAgentInput) {
			input.AgentConfigID = testID("missing-concurrent-retry-config")
		},
		"invalid initial content": func(input *executionstore.LaunchAgentInput) {
			input.InitialInput = &executionstore.LaunchInitialInput{ContentBlocks: json.RawMessage(`{}`)}
		},
		"missing origin integration": func(input *executionstore.LaunchAgentInput) {
			input.InitialInput = &executionstore.LaunchInitialInput{
				ContentBlocks:    json.RawMessage(`[{"type":"text","text":"losing input"}]`),
				SemanticEventKey: "losing-event",
				Origin: &executionstore.AgentInputOrigin{
					IntegrationID: testID("missing-concurrent-retry-integration"),
					Address:       integrationstore.ConversationAddress{Kind: "thread", Ref: "C123:1.2"},
				},
			}
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testConcurrentSameKeyLaunchIgnoresLosingBody(t, mutate)
		})
	}
}

func testConcurrentSameKeyLaunchIgnoresLosingBody(
	t *testing.T,
	mutate func(*executionstore.LaunchAgentInput),
) {
	t.Helper()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "concurrent-launch-replay@example.com",
		"Concurrent Launch Replay")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"concurrent-launch-replay",
		"Concurrent Launch Replay",
		`
instruction: Test same-key launch serialization.
model:
  provider_config: openai-prod
  name: gpt-test
tools: {}
`,
	)

	const idempotencyKey = "idem-concurrent-same-key-launch"
	losingInput := executionstore.LaunchAgentInput{
		ProjectID: testProjectID, AgentConfigID: profile.CurrentConfigID,
		LaunchedBy: userPrincipal(user.ID), IdempotencyKey: idempotencyKey,
	}
	mutate(&losingInput)
	if _, err := store.Execution().LaunchAgent(ctx, losingInput); err == nil {
		t.Fatal("invalid losing body succeeded without an existing launch")
	}
	blocker, err := pool.Begin(ctx)
	require.NoError(t, err, "begin idempotency lock blocker")
	defer func() { _ = blocker.Rollback(ctx) }()
	require.NoError(t, dbsqlc.New(blocker).LockAgentLaunchIdempotencyKey(
		ctx,
		dbsqlc.LockAgentLaunchIdempotencyKeyParams{ProjectID: testProjectID, IdempotencyKey: idempotencyKey},
	), "lock launch idempotency key")
	var blockerPID int32
	require.NoError(t, blocker.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID),
		"load idempotency lock blocker pid")

	type launchOutcome struct {
		result executionstore.LaunchAgentResult
		err    error
	}
	winnerDone := make(chan launchOutcome, 1)
	go func() {
		result, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
			ProjectID:      testProjectID,
			ProfileID:      profile.ID,
			AgentConfigID:  profile.CurrentConfigID,
			LaunchedBy:     userPrincipal(user.ID),
			IdempotencyKey: idempotencyKey,
		})
		winnerDone <- launchOutcome{result: result, err: err}
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, pool, "-- name: LockAgentLaunchIdempotencyKey", blockerPID)

	replayDone := make(chan launchOutcome, 1)
	go func() {
		result, err := store.Execution().LaunchAgent(ctx, losingInput)
		replayDone <- launchOutcome{result: result, err: err}
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentLaunchIdempotencyKey", 2)
	require.NoError(t, blocker.Commit(ctx), "release launch idempotency key")

	winner := <-winnerDone
	require.NoError(t, winner.err, "same-key launch winner = %+v", winner.result)
	require.True(t, winner.result.Created, "same-key launch winner = %+v", winner.result)
	replayed := <-replayDone
	require.NoError(t, replayed.err, "same-key launch replay")
	requireCurrentAgentLaunchReplay(t, replayed.result, winner.result.Agent)
}

func TestLaunchAgentPersistsProviderIntentWithoutExternalResolution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	providers := &externalMachinePoolProviders{}
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(providers))
	now := time.Date(2026, 6, 16, 10, 15, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "launch-provider-intent@example.com",
		"Launch Provider Intent")
	machinePool := createLaunchTestMachinePool(
		t,
		ctx,
		store,
		"Launch Provider Intent Pool",
		"daytona",
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             8,
			DefaultMachineMemoryMB:        8192,
			DefaultMachineProviderOptions: json.RawMessage(`{"snapshot":"configured"}`),
		},
		1,
		now,
	)
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-launch-provider-intent-grant")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"launch-provider-intent",
		"Launch Provider Intent Agent",
		`
instruction: Persist a machine intent.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
    initial_num_machines: 1
tools:
  run_command: {}
`,
	)
	result := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"idem-launch-provider-intent-agent")
	require.Len(t, result.ProvisionMachineIDs, 1, "provision machine ids")
	machine, err := store.Execution().GetMachine(ctx, testOrgID, result.ProvisionMachineIDs[0])
	require.NoError(t, err, "get provider intent machine")
	require.Nil(t, machine.CPU, "provider-owned resources were persisted before preparation")
	require.Nil(t, machine.MemoryMB, "provider-owned resources were persisted before preparation")
}
func TestLaunchAgentWithDefaultPool(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	defaultPool := createDefaultMachinePoolForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Provider:         "test",
			DefaultCwd:       "/workspace",
			MaxTotalMachines: 2,
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"default"}`),
		},
	))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "launch-default-pool@example.com", "Launch Cluster Pool")
	require.NoError(t, provisionDefaultMachinePoolGrantsForProject(ctx, store, testOrgID,
		testProjectID), "create default project pool grant")
	overCapacity := mustCompileAgentYAMLWithMachineSourceResolvers(t, ctx, store, `
instruction: Request too many default pool machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+defaultPool.Name+`
    max_machines: 3
tools:
  run_command: {}
`)
	require.NoError(t, store.Execution().ValidateAgentConfigMachineSources(ctx, testProjectID,
		json.RawMessage(overCapacity.CanonicalJSON),
		overCapacity.Hash), "validate config with max_machines above the pool budget")
	imageOverride := mustCompileAgentYAMLWithMachineSourceResolvers(t, ctx, store, `
instruction: Override the default pool image.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+defaultPool.Name+`
    machine_provider_options_overlay:
      image: registry.example.com/other:latest
tools:
  run_command: {}
`)
	require.NoError(t, store.Execution().ValidateAgentConfigMachineSources(ctx, testProjectID,
		json.RawMessage(imageOverride.CanonicalJSON),
		imageOverride.Hash), "default pool image override validation error")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "default-pool", "Cluster Pool", `
instruction: Use the default pool.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+defaultPool.Name+`
    max_machines: 2
    initial_num_machines: 2
    cwd: /work
    description: Cluster pool machine
    machine_cpu: 1
    machine_memory_mb: 1024
    env_overlay:
      APP_ENV: test
tools:
  run_command: {}
`)
	result := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-launch-default-pool")
	if len(result.MachineBindings) != 2 || len(result.ProvisionMachineIDs) != 2 {
		t.Fatalf("default pool launch should create two bindings and provisioning requests: %+v", result)
	}
	var poolGrantCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)::int FROM project_machine_pool_grants WHERE project_id = $1`,
		testProjectID).
		Scan(&poolGrantCount), "count project machine pool grants")
	require.Equal(t, 1, poolGrantCount, "default pool project machine pool grants")
	var defaultPoolGrantID uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM project_machine_pool_grants WHERE project_id = $1`, testProjectID).
		Scan(&defaultPoolGrantID); err != nil {
		t.Fatalf("load default project machine pool grant: %v", err)
	}
	var generatedGrants int
	for _, binding := range result.MachineBindings {
		generatedGrant := getProjectMachineGrantByMachineForTest(t, ctx, store, testOrgID, testProjectID,
			binding.MachineID)
		require.Equal(t, executionstore.ProjectMachineGrantSourceKind("pool"), generatedGrant.SourceKind,
			"generated grant source_kind")
		require.Equal(t, defaultPoolGrantID, generatedGrant.ProjectMachinePoolGrantID, "generated grant source_kind")
		generatedGrants++
	}
	require.Equal(t, 2, generatedGrants, "generated default pool grants")
	replayed := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-launch-default-pool")
	requireCurrentAgentLaunchReplay(t, replayed, result.Agent)
	_, err := store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, defaultPoolGrantID)
	require.NoError(t, err, "delete default project machine pool grant")
	_, err = store.Execution().GetProjectMachinePoolGrant(ctx, testOrgID, testProjectID, defaultPoolGrantID)
	require.True(t, storeerr.IsNotFound(err), "deleted pool grant lookup error = %v, want not found", err)
	replayedAfterRevoke := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"idem-launch-default-pool")
	requireCurrentAgentLaunchReplay(t, replayedAfterRevoke, result.Agent)
	if _, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-launch-default-pool-after-revoke",
	}); !errors.Is(err, storeerr.ErrNotFound) {
		t.Fatalf("launch default pool agent after grant revoke error = %v, want ErrNotFound", err)
	}
}

func TestArchiveAgentMarksPoolMachinesDeletingAndStopsExecution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 47, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "archive-agent@example.com", "Archive Agent User")
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Archive Agent Pool", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)}, 2, now)
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-archive-agent-pool-grant")
	result := launchPoolAgentForTest(t, ctx, store, user.ID, machinePool, "archive-agent-pool",
		"Archive Agent Pool Agent", "idem-archive-agent")

	backlogInput, _, _, err := store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        result.Agent.ID,
			Actor:          mustOmnaraActorParams(t, user.ID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"queued before archive"}]`),
			IdempotencyKey: "idem-archive-agent-backlog-input",
		},
	)
	require.NoError(t, err, "create queued backlog input")
	backlogBeforeArchive, err := store.Execution().ListQueuedBacklogInputs(
		ctx,
		executionstore.ListQueuedBacklogInputsInput{
			ProjectID: testProjectID,
			AgentID:   result.Agent.ID,
			Limit:     10,
		},
	)
	require.NoError(t, err, "list queued backlog before archive")
	var foundBacklogInput bool
	for _, input := range backlogBeforeArchive.Inputs {
		if input.ID == backlogInput.ID {
			foundBacklogInput = true
			break
		}
	}
	require.True(t, foundBacklogInput, "queued backlog before archive = %+v, missing %s", backlogBeforeArchive,
		backlogInput.ID)

	directMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Archive Agent Direct Machine",
		IdempotencyKey: "idem-archive-agent-direct-machine",
	})
	require.NoError(t, err, "create direct machine")
	directGrant, _, err := store.Execution().CreateProjectMachineGrant(
		ctx,
		executionstore.CreateProjectMachineGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachineID:      directMachine.ID,
			IdempotencyKey: "idem-archive-agent-direct-grant",
		},
	)
	require.NoError(t, err, "create direct grant")
	directBinding, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               result.Agent.ID,
			ProjectMachineGrantID: directGrant.ID,
			BindingKind:           executionstore.MachineBindingKindExplicit,
		},
	)
	require.NoError(t, err, "bind direct machine")
	runtime, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, result.Agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	seedProviderRuntimeMismatchForTest(t, ctx, pool, result.MachineBindings[0].MachineID)
	archivedAgent, archivedMachines, err := store.Execution().ArchiveAgent(ctx, testProjectID, result.Agent.ID,
		userPrincipal(user.ID))
	require.NoError(t, err, "archive agent")
	require.Equal(t, executionstore.AgentStateArchived, archivedAgent.State, "archived agent = %+v", archivedAgent)
	require.NotNil(t, archivedAgent.ArchivedAt, "archived agent = %+v", archivedAgent)
	require.True(t, archivedAgent.ArchivedAt.Equal(archivedAgent.UpdatedAt), "archived agent = %+v", archivedAgent)
	archivedAt := *archivedAgent.ArchivedAt
	loaded, err := store.Execution().GetAgentInProject(ctx, testProjectID, result.Agent.ID)
	require.NoError(t, err, "archived agent should stay readable")
	require.Equal(t, executionstore.AgentStateArchived, loaded.State, "archived agent state")
	replayed, _, err := store.Execution().ArchiveAgent(ctx, testProjectID, result.Agent.ID, userPrincipal(user.ID))
	require.NoError(t, err, "replay archive agent")
	require.NotNil(t, replayed.ArchivedAt, "replayed archive should keep the original archived_at")
	require.True(t, replayed.ArchivedAt.Equal(archivedAt), "replayed archive should keep the original archived_at")
	require.Len(t, archivedMachines, 1, "archived machines")
	require.Equal(t, result.MachineBindings[0].MachineID, archivedMachines[0].ID, "archived machines")
	machine, err := store.Execution().GetMachine(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "get archived pool machine")
	if machine.LifecycleState != "deleting" || machine.LifecycleReasonCode != "agent_archived_cleanup" ||
		machine.LifecycleReasonMessage != "cleaning up machine after agent archived" {
		t.Fatalf("pool machine after archive = %+v", machine)
	}
	require.NotNil(t, machine.NextReconcileAfter, "pool machine next reconcile want %v", archivedAt)
	require.True(t, machine.NextReconcileAfter.Equal(archivedAt), "pool machine next reconcile want %v", archivedAt)
	assertProviderRuntimeMismatchClearedForTest(t, ctx, pool, machine.ID)
	directAfter, err := store.Execution().GetMachine(ctx, testOrgID, directMachine.ID)
	require.NoError(t, err, "get direct machine after archive")
	require.Equal(t, executionstore.MachineLifecycleState("active"), directAfter.LifecycleState,
		"direct machine lifecycle after archive = %+v", directAfter)
	directBindingAfter := getAgentMachineBindingForTest(t, ctx, store, testProjectID, result.Agent.ID, directBinding.ID)
	if directBindingAfter.State != "released" || !directBindingAfter.UpdatedAt.Equal(archivedAt) {
		t.Fatalf("direct binding after archive = %+v, want released at %v", directBindingAfter, archivedAt)
	}
	var runtimeCancelRequested bool
	require.NoError(t, pool.QueryRow(ctx, `
SELECT runtime_lock.cancel_requested_at IS NOT NULL
FROM agent_runtime_locks runtime_lock
JOIN agents agent ON agent.id = runtime_lock.agent_id
WHERE agent.project_id = $1
  AND runtime_lock.agent_id = $2
  AND runtime_lock.id = $3
`, testProjectID, result.Agent.ID, runtime.ID).
		Scan(&runtimeCancelRequested), "query runtime cancel")
	require.True(t, runtimeCancelRequested, "archive did not request runtime cancellation")
	backlogAfterArchive, err := store.Execution().ListQueuedBacklogInputs(
		ctx,
		executionstore.ListQueuedBacklogInputsInput{
			ProjectID: testProjectID,
			AgentID:   result.Agent.ID,
			Limit:     10,
		},
	)
	require.NoError(t, err, "list queued backlog after archive")
	require.Len(t, backlogAfterArchive.Inputs, 0, "queued backlog after archive = %+v, want empty", backlogAfterArchive)
	var backlogState string
	var backlogCanceledAt time.Time
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT state, canceled_at FROM agent_inputs WHERE project_id = $1 AND agent_id = $2 AND id = $3`,
		testProjectID, result.Agent.ID, backlogInput.ID).
		Scan(&backlogState, &backlogCanceledAt), "query archived backlog input")
	require.Equal(t, "canceled", backlogState,
		"archived backlog input state canceled_at=%v, want canceled no earlier than %v", backlogCanceledAt, archivedAt)
	require.False(t, backlogCanceledAt.Before(archivedAt),
		"archived backlog input state canceled_at=%v, want canceled no earlier than %v", backlogCanceledAt, archivedAt)
	require.NoError(t, store.Execution().RepairExecutionForTest(ctx, testProjectID,
		result.Agent.ID), "mark archived wakeup")
	var wakeups int
	if err := pool.QueryRow(
		ctx,
		`SELECT count(*)::integer FROM agent_wakeups wake JOIN agents agent ON agent.id = wake.agent_id WHERE agent.project_id = $1 AND wake.agent_id = $2`,
		testProjectID,
		result.Agent.ID,
	).
		Scan(&wakeups); err != nil {
		t.Fatalf("count archived wakeups: %v", err)
	}
	require.Equal(t, 0, wakeups, "archived agent wakeups")
	_, err = store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, result.Agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.ErrorIs(t, err, storeerr.ErrAgentNotAdvanceable, "acquire archived runtime lock error")
}

func TestChangeAgentConfigReconcilesPoolMachineSources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 48, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "live-pool-sources@example.com", "Live Pool Sources")
	machinePool := createLaunchTestMachinePool(
		t,
		ctx,
		store,
		"Live Source Pool",
		"test.provider",
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"baseline"}`),
		},
		5,
		now,
	)
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-live-pool-grant")
	emptyYAML := `
instruction: Use pool machines.
model:
  provider_config: openai-prod
  name: gpt-test
tools:
  run_command: {}
`
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "live-pool-sources", "Live Pool Sources",
		emptyYAML)
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-live-pool-launch")
	addedYAML := `
instruction: Use pool machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: ` + machinePool.Name + `
    max_machines: 3
    initial_num_machines: 1
    cwd: /initial
tools:
  create_machine:
    type: built_in
`
	added := changeAgentConfigFromYAMLForTest(t, ctx, store, launch.Agent.ID, user.ID, "live-pool-added", addedYAML,
		"idem-live-pool-added")
	require.Len(t, added.DeleteMachines, 0, "added pool source deleted machines")
	machines, err := executionstore.IntegrationListPoolMachinesTx(ctx, store.q, testProjectID, launch.Agent.ID)
	require.NoError(t, err, "list added pool machines")
	require.Len(t, machines, 0, "live pool source addition created machines")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, launch.Agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire live pool runtime lock")
	initialToolCalls := createPoolMachineToolCalls(t, ctx, store, launch.Agent.ID, user.ID, added.AgentConfig.ID, lock,
		"live-pool-initial",
		[]poolMachineToolCallSpec{{Label: "create", Name: "create_machine", Input: json.RawMessage(`{}`)}})
	initial, err := createPoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       launch.Agent.ID,
		ToolCallID:    initialToolCalls["create"],
		RuntimeLockID: lock.ID,
	}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	require.NoError(t, err, "create initial pool machine explicitly")
	require.Equal(t, "/initial", initial.Machine.Binding.Cwd, "explicitly created initial pool machine = %+v",
		initial.Machine)
	originalMachine := initial.Machine
	changedYAML := `
instruction: Use pool machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: ` + machinePool.Name + `
    max_machines: 3
    initial_num_machines: 2
    cwd: /changed
    machine_cpu: 2
    machine_memory_mb: 2048
    machine_provider_options_overlay:
      image: changed
tools:
  create_machine:
    type: built_in
`
	changed := changeAgentConfigFromYAMLForTest(t, ctx, store, launch.Agent.ID, user.ID, "live-pool-changed",
		changedYAML, "idem-live-pool-changed")
	require.Len(t, changed.DeleteMachines, 0, "changed pool source deleted machines")
	machines, err = executionstore.IntegrationListPoolMachinesTx(ctx, store.q, testProjectID, launch.Agent.ID)
	require.NoError(t, err, "list changed pool machines")
	if len(machines) != 1 || machines[0].Machine.ID != originalMachine.Machine.ID ||
		machines[0].Binding.Cwd != "/changed" || machines[0].Machine.CPU == nil || *machines[0].Machine.CPU != 1 ||
		machines[0].Machine.MemoryMB == nil || *machines[0].Machine.MemoryMB != 1024 ||
		!sameJSON(machines[0].Machine.ProviderOptions, json.RawMessage(`{"image":"baseline"}`)) {
		t.Fatalf("existing pool machine changed provisioning: %+v", machines)
	}
	toolCalls := createPoolMachineToolCalls(t, ctx, store, launch.Agent.ID, user.ID, changed.AgentConfig.ID, lock,
		"live-pool-future",
		[]poolMachineToolCallSpec{{Label: "create", Name: "create_machine", Input: json.RawMessage(`{}`)}})
	future, err := createPoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       launch.Agent.ID,
		ToolCallID:    toolCalls["create"],
		RuntimeLockID: lock.ID,
	}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	require.NoError(t, err, "create future pool machine")
	if future.Machine.Machine.CPU == nil || *future.Machine.Machine.CPU != 2 ||
		future.Machine.Machine.MemoryMB == nil || *future.Machine.Machine.MemoryMB != 2048 ||
		!sameJSON(future.Machine.Machine.ProviderOptions, json.RawMessage(`{"image":"changed"}`)) {
		t.Fatalf("future pool machine provisioning = %+v", future.Machine.Machine)
	}
	loweredYAML := strings.ReplaceAll(changedYAML, "max_machines: 3\n    initial_num_machines: 2",
		"max_machines: 0\n    initial_num_machines: 0")
	loweredConfig := mustCreateAgentConfigFromYAML(t, ctx, store, loweredYAML)
	type configChangeResult struct {
		result executionstore.ChangeAgentConfigResult
		err    error
	}
	lockOrderTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin pool lock transaction")
	defer func() { _ = lockOrderTx.Rollback(ctx) }()
	lockOrderQ := dbsqlc.New(lockOrderTx)
	_, err = lockOrderQ.LockMachinePoolForUpdate(ctx,
		dbsqlc.LockMachinePoolForUpdateParams{OrgID: testOrgID, ID: machinePool.ID})
	require.NoError(t, err, "lock machine pool before config change")
	loweredDone := make(chan configChangeResult, 1)
	go func() {
		result, changeErr := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
			CreateAgentConfigInput: changeInputFromRecord(loweredConfig),
			AgentID:                launch.Agent.ID,
			ActorType:              identitystore.PrincipalTypeUser,
			ActorID:                user.ID,
			IdempotencyKey:         "idem-live-pool-lowered",
		})
		loweredDone <- configChangeResult{result: result, err: changeErr}
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockMachinePoolForLifecycle", 1)
	select {
	case change := <-loweredDone:
		t.Fatalf("config change completed before waiting on pool lock: %v", change.err)
	default:
	}
	_, err = lockOrderQ.LockMachineForLifecycle(ctx,
		dbsqlc.LockMachineForLifecycleParams{OrgID: testOrgID, ID: originalMachine.Machine.ID})
	require.NoError(t, err, "lock machine after pool while config change waits")
	poolAgentLockCtx, cancelPoolAgentLock := context.WithTimeout(ctx, time.Second)
	defer cancelPoolAgentLock()
	_, err = lockOrderQ.LockAgentInProject(poolAgentLockCtx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: launch.Agent.ID})
	require.NoError(t, err, "lock agent after pool and machine while config change waits")
	require.NoError(t, lockOrderTx.Commit(ctx), "commit pool-first transaction")
	var lowered executionstore.ChangeAgentConfigResult
	select {
	case change := <-loweredDone:
		require.NoError(t, change.err, "lower pool maximum after pool lock release")
		lowered = change.result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for lowered pool maximum")
	}
	require.Len(t, lowered.DeleteMachines, 0, "lowered pool maximum deleted machines")
	current, err := store.Execution().GetMachine(ctx, testOrgID, originalMachine.Machine.ID)
	require.NoError(t, err, "load machine after lowering maximum")
	require.NotEqual(t, executionstore.MachineLifecycleState("deleting"), current.LifecycleState,
		"lowering max_machines marked machine deleting: %+v", current)
	removedConfig := mustCreateAgentConfigFromYAML(t, ctx, store, emptyYAML)
	seedProviderRuntimeMismatchForTest(t, ctx, pool, originalMachine.Machine.ID, future.Machine.Machine.ID)
	machineTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin machine lock transaction")
	defer func() { _ = machineTx.Rollback(ctx) }()
	machineQ := dbsqlc.New(machineTx)
	_, err = machineQ.LockMachineForLifecycle(ctx,
		dbsqlc.LockMachineForLifecycleParams{OrgID: testOrgID, ID: originalMachine.Machine.ID})
	require.NoError(t, err, "lock pool machine before config removal")
	removalDone := make(chan configChangeResult, 1)
	go func() {
		result, changeErr := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
			CreateAgentConfigInput: changeInputFromRecord(removedConfig),
			AgentID:                launch.Agent.ID,
			ActorType:              identitystore.PrincipalTypeUser,
			ActorID:                user.ID,
			IdempotencyKey:         "idem-live-pool-removed",
		})
		removalDone <- configChangeResult{result: result, err: changeErr}
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockMachineForLifecycle", 1)
	select {
	case change := <-removalDone:
		t.Fatalf("config removal completed before waiting on machine lock: %v", change.err)
	default:
	}
	machineAgentLockCtx, cancelMachineAgentLock := context.WithTimeout(ctx, time.Second)
	defer cancelMachineAgentLock()
	_, err = machineQ.LockAgentInProject(machineAgentLockCtx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: launch.Agent.ID})
	require.NoError(t, err, "lock agent after machine while config removal waits")
	require.NoError(t, machineTx.Commit(ctx), "commit machine-first transaction")
	var removed executionstore.ChangeAgentConfigResult
	select {
	case change := <-removalDone:
		require.NoError(t, change.err, "remove pool source after machine lock release")
		removed = change.result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pool source removal")
	}
	require.Len(t, removed.DeleteMachines, 2, "removed pool source deletions")
	removedIDs := map[uuid.UUID]bool{}
	for _, machine := range removed.DeleteMachines {
		removedIDs[machine.ID] = true
	}
	if !removedIDs[originalMachine.Machine.ID] || !removedIDs[future.Machine.Machine.ID] {
		t.Fatalf("removed pool source machines = %+v", removed.DeleteMachines)
	}
	deleted, err := store.Execution().GetMachine(ctx, testOrgID, originalMachine.Machine.ID)
	require.NoError(t, err, "load removed pool machine")
	if deleted.LifecycleState != "deleting" || deleted.LifecycleReasonCode != "agent_config_machine_source_removed" {
		t.Fatalf("removed pool machine = %+v", deleted)
	}
	assertProviderRuntimeMismatchClearedForTest(t, ctx, pool, originalMachine.Machine.ID, future.Machine.Machine.ID)
	_, err = pool.Exec(ctx, `UPDATE machines SET lifecycle_reason_code = 'provider_delete_error' WHERE id = $1`,
		removed.DeleteMachines[0].ID)
	require.NoError(t, err, "record provider delete error")
	replayedRemoval, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(removedConfig),
		AgentID:                launch.Agent.ID,
		ActorType:              identitystore.PrincipalTypeUser,
		ActorID:                user.ID,
		IdempotencyKey:         "idem-live-pool-removed",
	})
	require.NoError(t, err, "replay removed pool config")
	if replayedRemoval.ConfigChange.AgentInput.ID != removed.ConfigChange.AgentInput.ID ||
		replayedRemoval.ConfigChange.Event.ID != removed.ConfigChange.Event.ID {
		t.Fatalf("removed pool config replay = %+v, want %+v", replayedRemoval.ConfigChange, removed.ConfigChange)
	}
	require.Len(t, replayedRemoval.DeleteMachines, len(removed.DeleteMachines), "replayed pool source deletions want %+v",
		removed.DeleteMachines)
	for _, machine := range replayedRemoval.DeleteMachines {
		if !removedIDs[machine.ID] {
			t.Fatalf("replayed unexpected pool source deletion: %+v", machine)
		}
	}
	_, err = store.Execution().DeleteMachinePool(ctx, testOrgID, machinePool.ID)
	require.NoError(t, err, "delete removed machine pool")
	replayed, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: changeInputFromRecord(lowered.AgentConfig),
		AgentID:                launch.Agent.ID,
		ActorType:              identitystore.PrincipalTypeUser,
		ActorID:                user.ID,
		IdempotencyKey:         "idem-live-pool-lowered",
	})
	require.NoError(t, err, "replay old pool config after pool archive")
	if replayed.ConfigChange.AgentInput.ID != lowered.ConfigChange.AgentInput.ID ||
		replayed.ConfigChange.Event.ID != lowered.ConfigChange.Event.ID {
		t.Fatalf("old pool config replay = %+v, want %+v", replayed.ConfigChange, lowered.ConfigChange)
	}
	currentAgent, err := store.Execution().GetAgentInProject(ctx, testProjectID, launch.Agent.ID)
	require.NoError(t, err, "load agent after old pool config replay")
	require.Equal(t, removed.AgentConfig.ID, currentAgent.CurrentConfigID,
		"old pool config replay changed current config: %+v", currentAgent)
}

func TestDefaultPoolGrantAllowsSecretEnvBeforeProjectSecretGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := createSecretTestUser(t, ctx, store, "default-pool-secret-env-admin", "admin")
	_, err := store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		UserID:    user.ID,
		Role:      "admin",
	})
	require.NoError(t, err, "add project membership")
	orgSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:     testOrgID,
		OwnerKind: secretstore.SecretOwnerOrg,
		Name:      "default-pool-env",
		Material:  secrets.GenericMaterial{Value: "default-secret-value"},
		Actor:     userPrincipal(user.ID),
	})
	require.NoError(t, err, "create org secret")
	defaultPool := createDefaultMachinePoolForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Name:             "default-pool-secret-env",
			Provider:         "test",
			MaxTotalMachines: 2,
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineSecretEnv:       json.RawMessage(`{"API_TOKEN":"` + orgSecret.ID.String() + `"}`),
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"default"}`),
		},
	))
	require.NoError(t, provisionDefaultMachinePoolGrantsForProject(ctx, store, testOrgID,
		testProjectID), "create default project pool grant")
	compiled := mustCompileAgentYAMLWithMachineSourceResolvers(t, ctx, store, `
instruction: Use default pool machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+defaultPool.Name+`
tools:
  run_command: {}
`)
	err = store.Execution().ValidateAgentConfigMachineSources(ctx, testProjectID,
		json.RawMessage(compiled.CanonicalJSON), compiled.Hash)

	if err == nil || !strings.Contains(err.Error(), "secret_env.API_TOKEN secret is not available to the project") {
		t.Fatalf("default pool secret_env validation error = %v", err)
	}
	_, err = store.Secrets().CreateSecretGrant(ctx, secretstore.CreateSecretGrantInput{
		OrgID:           testOrgID,
		SecretID:        orgSecret.ID,
		TargetProjectID: testProjectID,
		Actor:           userPrincipal(user.ID),
	})
	require.NoError(t, err, "grant default pool secret to project")
	require.NoError(t, store.Execution().ValidateAgentConfigMachineSources(ctx, testProjectID,
		json.RawMessage(compiled.CanonicalJSON), compiled.Hash), "validate default pool after secret grant")
}

func TestLaunchAgentCreatesMachineBindingsInputAndConfigChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "launch@example.com", "Launch User")
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Launch Machine",
		IdempotencyKey: "idem-launch-machine",
	})
	require.NoError(t, err, "create machine")
	grant, _, err := store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      machine.ID,
		IdempotencyKey: "idem-launch-grant",
	})
	require.NoError(t, err, "create project machine grant")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "launch-machine", "Launch Agent", `
instruction: Inspect the repo and report progress.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_name: `+machine.DisplayName+`
    cwd: /workspace
    description: Primary launch machine
    env_overlay:
      APP_MODE: initial
tools:
  run_command: {}
`)

	result, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		Message:        "start here",
		IdempotencyKey: "idem-launch-agent",
	})
	require.NoError(t, err, "launch agent")
	require.True(t, result.Created, "unexpected launched agent: %+v", result.Agent)
	require.Equal(t, profile.CurrentConfigID, result.Agent.CurrentConfigID, "unexpected launched agent: %+v", result.Agent)
	if result.ConfigChange.AgentInput.InputKind != "config_change" ||
		result.ConfigChange.AgentInput.AgentConfigID != result.AgentConfig.ID {
		t.Fatalf("unexpected config change: %+v", result.ConfigChange)
	}
	require.Len(t, result.MachineBindings, 1, "unexpected machine binding")
	require.Equal(t, machine.ID, result.MachineBindings[0].MachineID, "unexpected machine binding")
	require.Equal(t, "/workspace", result.MachineBindings[0].Cwd, "unexpected machine binding")
	if !sameJSON(result.MachineBindings[0].EnvOverlay, json.RawMessage(`{"APP_MODE":"initial"}`)) {
		t.Fatalf("initial machine binding env overlay = %s", result.MachineBindings[0].EnvOverlay)
	}
	listed, err := store.Execution().ListAgentMachineBindings(ctx, testProjectID, result.Agent.ID)
	require.NoError(t, err, "list agent machine bindings")
	if len(listed) != 1 || listed[0].ID != result.MachineBindings[0].ID ||
		listed[0].MachineID != machine.ID || listed[0].Cwd != "/workspace" {
		t.Fatalf("unexpected listed bindings: %+v", listed)
	}
	launchActorID := mustEnsureOmnaraActor(t, ctx, store, testOrgID, testProjectID, user.ID)
	require.NotEqual(t, uuid.Nil, result.AgentInput.ID, "expected initial content input, got input=%+v content=%s",
		result.AgentInput, result.InputContentBlocks)
	require.Equal(t, launchActorID, result.AgentInput.ActorID, "expected initial content input, got input=%+v content=%s",
		result.AgentInput, result.InputContentBlocks)
	require.NotEmpty(t, string(result.InputContentBlocks), "expected initial content input, got input=%+v content=%s",
		result.AgentInput, result.InputContentBlocks)
	eventsPage, err := store.Execution().ListAgentEventsForRead(
		ctx, testProjectID, result.Agent.ID, 0, executionstore.HistoryPageRequest{Limit: 10},
	)
	require.NoError(t, err, "list events")
	events := eventsPage.Events
	require.Len(t, events, 1, "launch should append initial config_change event only")
	require.Equal(t, "agent_input", events[0].EventKind, "launch should append initial config_change event only")

	replayed, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		Message:        "start here",
		IdempotencyKey: "idem-launch-agent",
	})
	require.NoError(t, err, "replay launch")
	requireCurrentAgentLaunchReplay(t, replayed, result.Agent)
	updatedYAML := `
instruction: Inspect the repo and report progress with extra detail.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_name: ` + machine.DisplayName + `
    cwd: /workspace
    description: Primary launch machine
    env_overlay:
      APP_MODE: initial
tools:
  run_command: {}
`
	compiled := mustCompileAgentYAMLResolved(t, ctx, store, updatedYAML)
	change, err := store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: executionstore.CreateAgentConfigInput{
			ProjectID:               testProjectID,
			Source:                  updatedYAML,
			ConfiguredModelID:       parseConfiguredModelID(t, compiled),
			CompiledDefinition:      json.RawMessage(compiled.CanonicalJSON),
			EffectiveDefinitionHash: compiled.Hash,
		},
		AgentID:        result.Agent.ID,
		ActorType:      identitystore.PrincipalTypeUser,
		ActorID:        user.ID,
		Reason:         "test",
		IdempotencyKey: "idem-launch-agent-config-change",
	})
	require.NoError(t, err, "change launched agent config")
	replayedAfterChange, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		Message:        "start here",
		IdempotencyKey: "idem-launch-agent",
	})
	require.NoError(t, err, "replay launch after config change")
	loadedAfterReplay, err := store.Execution().GetAgentInProject(ctx, testProjectID, result.Agent.ID)
	require.NoError(t, err, "load agent after launch replay")
	require.Equal(t, change.AgentConfig.ID, loadedAfterReplay.CurrentConfigID,
		"launch replay rolled back current config: loaded=%+v change=%+v", loadedAfterReplay, change.AgentConfig)
	requireCurrentAgentLaunchReplay(t, replayedAfterChange, loadedAfterReplay)
	changedReplay, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  change.AgentConfig.ID,
		LaunchedBy:     userPrincipal(user.ID),
		Message:        "different",
		IdempotencyKey: "idem-launch-agent",
	})
	require.NoError(t, err, "replay launch with changed body")
	requireCurrentAgentLaunchReplay(t, changedReplay, loadedAfterReplay)
	archived, _, err := store.Execution().ArchiveAgent(ctx, testProjectID, result.Agent.ID, userPrincipal(user.ID))
	require.NoError(t, err, "archive launched agent")
	require.Equal(t, executionstore.AgentStateArchived, archived.State, "archived agent = %+v", archived)
	require.NotNil(t, archived.ArchivedAt, "archived agent = %+v", archived)
	replayedAfterArchive, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  change.AgentConfig.ID,
		LaunchedBy:     userPrincipal(user.ID),
		Message:        "ignored after archive",
		IdempotencyKey: "idem-launch-agent",
	})
	require.NoError(t, err, "replay launch after archive")
	requireCurrentAgentLaunchReplay(t, replayedAfterArchive, archived)
	loadedAfterArchiveReplay, err := store.Execution().GetAgentInProject(ctx, testProjectID, result.Agent.ID)
	require.NoError(t, err, "load archived agent after launch replay")
	if loadedAfterArchiveReplay.State != executionstore.AgentStateArchived ||
		loadedAfterArchiveReplay.ArchivedAt == nil {
		t.Fatalf("launch replay resurrected archived agent: %+v", loadedAfterArchiveReplay)
	}
	_, err = store.Execution().DeleteProjectMachineGrant(ctx, testOrgID, testProjectID, grant.ID)
	require.NoError(t, err, "revoke project machine grant")
	replayedAfterGrantRevoke, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		Message:        "start here",
		IdempotencyKey: "idem-launch-agent",
	})
	require.NoError(t, err, "replay launch after project machine grant revoke")
	requireCurrentAgentLaunchReplay(t, replayedAfterGrantRevoke, loadedAfterArchiveReplay)
	_, err = store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-launch-after-revoke",
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "expected fresh launch after grant revoke to fail")
	var failedAgents int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*)::int FROM agents WHERE project_id = $1 AND idempotency_key = 'idem-launch-after-revoke'`,
		testProjectID).
		Scan(&failedAgents), "count failed launch agents")
	require.Equal(t, 0, failedAgents, "failed launch after revoke left agent rows behind")
}

func TestLaunchAgentCreatesMultipleMachineBindings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user, err := store.Identity().CreateVerifiedUser(ctx,
		storagetest.CreateVerifiedUserInput{Email: "launch-multi@example.com", DisplayName: "Launch Multi User"})
	require.NoError(t, err, "create user")
	firstMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "First Launch Machine",
		IdempotencyKey: "idem-launch-multi-machine-1",
	})
	require.NoError(t, err, "create first machine")
	secondMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Second Launch Machine",
		IdempotencyKey: "idem-launch-multi-machine-2",
	})
	require.NoError(t, err, "create second machine")
	_, _, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      firstMachine.ID,
		IdempotencyKey: "idem-launch-multi-grant-1",
	})
	require.NoError(t, err, "create first grant")
	_, _, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      secondMachine.ID,
		IdempotencyKey: "idem-launch-multi-grant-2",
	})
	require.NoError(t, err, "create second grant")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "launch-multi", "Multi Launch Agent", `
instruction: Use the selected machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_name: `+firstMachine.DisplayName+`
    cwd: /workspace/a
    description: First machine
  - machine_name: `+secondMachine.DisplayName+`
    cwd: /workspace/b
    description: Second machine
tools:
  run_command: {}
`)

	result := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-launch-multi-agent")
	require.Len(t, result.MachineBindings, 2, "expected two machine bindings")
	if result.MachineBindings[0].MachineID != firstMachine.ID ||
		result.MachineBindings[0].Cwd != "/workspace/a" ||
		result.MachineBindings[0].Description != "First machine" {
		t.Fatalf("unexpected first binding: %+v", result.MachineBindings[0])
	}
	if result.MachineBindings[1].MachineID != secondMachine.ID ||
		result.MachineBindings[1].Cwd != "/workspace/b" ||
		result.MachineBindings[1].Description != "Second machine" {
		t.Fatalf("unexpected second binding: %+v", result.MachineBindings[1])
	}
	if result.MachineBindings[0].MachineID == uuid.Nil ||
		result.MachineBindings[0].MachineID == result.MachineBindings[1].MachineID {
		t.Fatalf("expected distinct machine IDs, got %+v", result.MachineBindings)
	}
	replayed := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-launch-multi-agent")
	requireCurrentAgentLaunchReplay(t, replayed, result.Agent)
	for index, binding := range result.MachineBindings {
		token, err := store.Execution().CreateBYOMachineDaemonToken(
			ctx,
			executionstore.CreateBYOMachineDaemonTokenInput{
				OrgID:     testOrgID,
				MachineID: binding.MachineID,
				Name:      "multi daemon",
			},
		)
		require.NoError(t, err, "create daemon token %d", index)
		_, err = store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
			OrgID:            testOrgID,
			MachineID:        binding.MachineID,
			DaemonTokenID:    token.Record.ID,
			DaemonInstanceID: testID("daemon-launch-multi-" + binding.MachineID.String()),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
		})
		require.NoError(t, err, "register daemon runtime %d", index)
	}
	executable, err := store.Execution().ListExecutableAgentMachineBindings(ctx, testProjectID, result.Agent.ID)
	require.NoError(t, err, "list executable bindings")
	require.Len(t, executable, 2, "unexpected executable bindings")
	require.Equal(t, result.MachineBindings[0].MachineID, executable[0].MachineID, "unexpected executable bindings")
	require.Equal(t, result.MachineBindings[1].MachineID, executable[1].MachineID, "unexpected executable bindings")
}

func TestLaunchAgentExpandsPoolInitialMachinesInStableOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 12, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-pool-initial@example.com",
		DisplayName: "Launch Pool Initial User",
	})
	require.NoError(t, err, "create user")
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Explicit Initial Machine",
		IdempotencyKey: "idem-launch-initial-explicit-machine",
	})
	require.NoError(t, err, "create explicit machine")
	_, _, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      machine.ID,
		IdempotencyKey: "idem-launch-initial-explicit-grant",
	})
	require.NoError(t, err, "create explicit grant")
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Launch Initial Pool", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"initial"}`)}, 5,
		now)
	poolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			IdempotencyKey: "idem-launch-initial-pool-grant",
		})

	require.NoError(t, err, "create pool grant")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"launch-initial-pool",
		"Launch Initial Pool Agent",
		`
instruction: Use explicit and pool machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_name: `+machine.DisplayName+`
    cwd: /workspace/explicit
    description: Explicit machine
  - machine_pool_name: `+machinePool.Name+`
    max_machines: 5
    initial_num_machines: 3
    cwd: /workspace/pool
    description: Pool machine
tools:
  run_command: {}
`,
	)

	result := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"idem-launch-initial-pool-agent")
	require.Len(t, result.MachineBindings, 4, "machine bindings")
	require.Len(t, result.ProvisionMachineIDs, 3, "provision ids")
	if result.MachineBindings[0].MachineID != machine.ID ||
		result.MachineBindings[0].State != "attached" ||
		result.MachineBindings[0].Cwd != "/workspace/explicit" {
		t.Fatalf("unexpected explicit binding: %+v", result.MachineBindings[0])
	}
	for slotIndex := range 3 {
		binding := result.MachineBindings[slotIndex+1]
		if binding.State != "attached" || binding.Cwd != "/workspace/pool" ||
			binding.Description != "Pool machine" {
			t.Fatalf("unexpected pool slot %d binding: %+v", slotIndex, binding)
		}
		require.Equal(t, executionstore.MachineBindingKindPool, binding.BindingKind, "pool slot %d", slotIndex)
		require.Equal(t, binding.MachineID, result.ProvisionMachineIDs[slotIndex],
			"provision id order mismatch at slot %d: ids=%v binding=%+v", slotIndex, result.ProvisionMachineIDs, binding)
		if binding.MachineID == uuid.Nil || binding.MachineID == result.MachineBindings[0].MachineID {
			t.Fatalf("unexpected pool machine ID at slot %d: %+v", slotIndex, binding)
		}
		require.True(t, sameJSON(binding.Metadata, json.RawMessage(`{}`)), "pool binding metadata = %s, want empty object",
			binding.Metadata)
		generatedGrant := getProjectMachineGrantByMachineForTest(t, ctx, store, testOrgID, testProjectID,
			binding.MachineID)
		if generatedGrant.ProjectMachinePoolGrantID != poolGrant.ID || generatedGrant.SourceKind != "pool" {
			t.Fatalf("unexpected generated grant %d: %+v binding=%+v", slotIndex, generatedGrant, binding)
		}
	}
	poolMachines, err := executionstore.IntegrationListPoolMachinesTx(ctx, store.q, testProjectID, result.Agent.ID)
	require.NoError(t, err, "list launched pool machines")
	require.Len(t, poolMachines, 3, "listed launched pool machines")

	replayed := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"idem-launch-initial-pool-agent")
	requireCurrentAgentLaunchReplay(t, replayed, result.Agent)
}

func TestLaunchAgentPoolGrantReplacementUsesNewResolvedConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 12, 15, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-pool-config-replace@example.com",
		DisplayName: "Launch Pool Config Replace User",
	})
	require.NoError(t, err, "create user")
	machinePool := createLaunchTestMachinePool(
		t,
		ctx,
		store,
		"Launch Config Replace Pool",
		"test",
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             4,
			DefaultMachineMemoryMB:        8192,
			DefaultMachineEnv:             json.RawMessage(`{"POOL":"base","SHARED":"pool"}`),
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"pool-base"}`),
		},
		5,
		now,
	)
	firstGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		projectGrantInputWithDefaultMachineOverlayForTest(
			executionstore.CreateProjectMachinePoolGrantInput{
				OrgID:          testOrgID,
				ProjectID:      testProjectID,
				MachinePoolID:  machinePool.ID,
				IdempotencyKey: "idem-launch-config-replace-grant-1",
			},
			defaultMachineOverlayFieldsForTest{
				DefaultMachineEnvOverlay:             json.RawMessage(`{"GRANT":"one","SHARED":"grant-one"}`),
				DefaultMachineProviderOptionsOverlay: json.RawMessage(`{"image":"grant-one"}`),
			},
		))

	require.NoError(t, err, "create first pool grant")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"launch-config-replace",
		"Launch Config Replace Agent",
		`
instruction: Use a mutable project machine pool grant.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
    env_overlay:
      SOURCE: overlay
tools:
  run_command: {}
`,
	)

	firstLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"idem-launch-config-replace-1")
	require.Len(t, firstLaunch.MachineBindings, 1, "first launch bindings")
	firstMachine, err := store.Execution().GetMachine(ctx, testOrgID, firstLaunch.MachineBindings[0].MachineID)
	require.NoError(t, err, "get first generated machine")
	firstProvisioning := testMachineProvisioning(t, 4, 8192, map[string]any{"image": "grant-one"})
	firstEnvironment := executionstore.MachineEnvironment{
		Env: map[string]string{"POOL": "base", "GRANT": "one", "SHARED": "grant-one"},
	}
	requireMachineProvisioningForTest(t, machineProvisioningFromRecordForTest(t, firstMachine), firstProvisioning)
	requireMachineEnvironmentForTest(t, machineEnvironmentFromRecordForTest(t, firstMachine), firstEnvironment)
	if !sameJSON(firstLaunch.MachineBindings[0].EnvOverlay, json.RawMessage(`{"SOURCE":"overlay"}`)) {
		t.Fatalf("first binding env overlay = %s", firstLaunch.MachineBindings[0].EnvOverlay)
	}

	_, err = store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, firstGrant.ID)
	require.NoError(t, err, "revoke first pool grant")
	secondGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		projectGrantInputWithDefaultMachineOverlayForTest(
			executionstore.CreateProjectMachinePoolGrantInput{
				OrgID:          testOrgID,
				ProjectID:      testProjectID,
				MachinePoolID:  machinePool.ID,
				IdempotencyKey: "idem-launch-config-replace-grant-2",
			},
			defaultMachineOverlayFieldsForTest{
				DefaultMachineEnvOverlay:             json.RawMessage(`{"GRANT":"two","SHARED":"grant-two"}`),
				DefaultMachineProviderOptionsOverlay: json.RawMessage(`{"image":"grant-two"}`),
			},
		))

	require.NoError(t, err, "create second pool grant")

	secondLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"idem-launch-config-replace-2")
	require.Len(t, secondLaunch.MachineBindings, 1, "second launch bindings")
	secondGeneratedGrant := getProjectMachineGrantByMachineForTest(t, ctx, store, testOrgID, testProjectID,
		secondLaunch.MachineBindings[0].MachineID)
	require.Equal(t, secondGrant.ID, secondGeneratedGrant.ProjectMachinePoolGrantID, "second generated grant pool grant")
	secondMachine, err := store.Execution().GetMachine(ctx, testOrgID, secondLaunch.MachineBindings[0].MachineID)
	require.NoError(t, err, "get second generated machine")
	secondProvisioning := testMachineProvisioning(t, 4, 8192, map[string]any{"image": "grant-two"})
	secondEnvironment := executionstore.MachineEnvironment{
		Env: map[string]string{"POOL": "base", "GRANT": "two", "SHARED": "grant-two"},
	}
	requireMachineProvisioningForTest(t, machineProvisioningFromRecordForTest(t, secondMachine), secondProvisioning)
	requireMachineEnvironmentForTest(t, machineEnvironmentFromRecordForTest(t, secondMachine), secondEnvironment)
	if !sameJSON(secondLaunch.MachineBindings[0].EnvOverlay, json.RawMessage(`{"SOURCE":"overlay"}`)) {
		t.Fatalf("second binding env overlay = %s", secondLaunch.MachineBindings[0].EnvOverlay)
	}
	reloadedFirstMachine, err := store.Execution().GetMachine(ctx, testOrgID, firstMachine.ID)
	require.NoError(t, err, "reload first generated machine")
	requireMachineProvisioningForTest(t, machineProvisioningFromRecordForTest(t, reloadedFirstMachine),
		firstProvisioning)
	requireMachineEnvironmentForTest(t, machineEnvironmentFromRecordForTest(t, reloadedFirstMachine), firstEnvironment)
}

func TestLaunchAgentMultiplePoolSourcesKeepSourceOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 12, 30, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-two-pools@example.com",
		DisplayName: "Launch Two Pools User",
	})
	require.NoError(t, err, "create user")
	firstPool := createLaunchTestMachinePool(t, ctx, store, "Launch Two Pools A", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"pool-a"}`)}, 5,
		now)
	secondPool := createLaunchTestMachinePool(t, ctx, store, "Launch Two Pools B", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"pool-b"}`)}, 5,
		now)
	if firstPool.ID.String() < secondPool.ID.String() {
		firstPool, secondPool = secondPool, firstPool
	}
	firstGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  firstPool.ID,
			IdempotencyKey: "idem-launch-two-pools-grant-1",
		})

	require.NoError(t, err, "create first pool grant")
	secondGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  secondPool.ID,
			IdempotencyKey: "idem-launch-two-pools-grant-2",
		})

	require.NoError(t, err, "create second pool grant")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "launch-two-pools", "Launch Two Pools Agent", `
instruction: Use independent pool machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+firstPool.Name+`
    max_machines: 3
    initial_num_machines: 2
    cwd: /workspace/first-pool
    description: First pool machine
  - machine_pool_name: `+secondPool.Name+`
    max_machines: 3
    initial_num_machines: 2
    cwd: /workspace/second-pool
    description: Second pool machine
tools:
  run_command: {}
`)

	result := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-launch-two-pools-agent")
	require.Len(t, result.MachineBindings, 4, "two-pool launch result bindings")
	require.Len(t, result.ProvisionMachineIDs, 4, "two-pool launch result bindings")
	want := []struct {
		cwd     string
		grantID uuid.UUID
	}{
		{cwd: "/workspace/first-pool", grantID: firstGrant.ID},
		{cwd: "/workspace/first-pool", grantID: firstGrant.ID},
		{cwd: "/workspace/second-pool", grantID: secondGrant.ID},
		{cwd: "/workspace/second-pool", grantID: secondGrant.ID},
	}
	seenMachines := map[uuid.UUID]bool{}
	for index, binding := range result.MachineBindings {
		if binding.Cwd != want[index].cwd || binding.State != "attached" ||
			result.ProvisionMachineIDs[index] != binding.MachineID {
			t.Fatalf("binding %d order/provision mismatch: binding=%+v provision=%v want=%+v", index, binding,
				result.ProvisionMachineIDs, want[index])
		}
		if binding.MachineID == uuid.Nil || seenMachines[binding.MachineID] {
			t.Fatalf("binding %d has missing or duplicate machine ID: %+v", index, result.MachineBindings)
		}
		seenMachines[binding.MachineID] = true
		generatedGrant := getProjectMachineGrantByMachineForTest(t, ctx, store, testOrgID, testProjectID,
			binding.MachineID)
		require.Equal(t, want[index].grantID, generatedGrant.ProjectMachinePoolGrantID,
			"binding %d generated grant pool mismatch: grant=%+v", index, generatedGrant)
		require.True(t, sameJSON(binding.Metadata, json.RawMessage(`{}`)), "binding %d metadata = %s, want empty object",
			index, binding.Metadata)
	}

	replayed := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-launch-two-pools-agent")
	requireCurrentAgentLaunchReplay(t, replayed, result.Agent)
}

func TestLaunchAgentZeroInitialPoolValidatesGrantWithoutCreatingMachines(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 13, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-pool-zero@example.com",
		DisplayName: "Launch Pool Zero User",
	})
	require.NoError(t, err, "create user")
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Launch Zero Pool", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"zero"}`)}, 1, now)
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-launch-zero-pool-grant")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "launch-zero-pool", "Launch Zero Pool Agent", `
instruction: Use a pool later.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
    max_machines: 0
tools:
  run_command: {}
`)

	result := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-launch-zero-pool-agent")
	require.Len(t, result.MachineBindings, 0, "zero-initial pool created rows")
	require.Len(t, result.ProvisionMachineIDs, 0, "zero-initial pool created rows")
	executable, err := store.Execution().ListExecutableAgentMachineBindings(ctx, testProjectID, result.Agent.ID)
	require.NoError(t, err, "list zero-initial executable bindings")
	require.Len(t, executable, 0, "zero-initial pool should not create executable bindings")
	replayed := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "idem-launch-zero-pool-agent")
	requireCurrentAgentLaunchReplay(t, replayed, result.Agent)

	ungrantedPool := createLaunchTestMachinePool(t, ctx, store, "Launch Zero Ungranted Pool", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"ungranted"}`)}, 1,
		now)
	ungrantedPoolGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  ungrantedPool.ID,
			IdempotencyKey: "idem-launch-zero-ungranted-pool-grant",
		})

	require.NoError(t, err, "create ungranted pool grant")
	ungrantedProfile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"launch-zero-ungranted-pool",
		"Launch Zero Ungranted Pool Agent",
		`
instruction: Use a pool later.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+ungrantedPool.Name+`
    max_machines: 1
    initial_num_machines: 0
tools:
  run_command: {}
`,
	)
	_, err = store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, ungrantedPoolGrant.ID)
	require.NoError(t, err, "revoke ungranted pool grant")
	_, err = store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      ungrantedProfile.ID,
		AgentConfigID:  ungrantedProfile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-launch-zero-ungranted-pool-agent",
	})
	require.True(t, storeerr.IsNotFound(err), "expected zero-initial ungranted pool to fail, got %v", err)
	var failedAgents int
	if err := pool.QueryRow(
		ctx,
		`SELECT count(*)::int FROM agents WHERE project_id = $1 AND idempotency_key = 'idem-launch-zero-ungranted-pool-agent'`,
		testProjectID,
	).
		Scan(&failedAgents); err != nil {
		t.Fatalf("count failed zero-initial agents: %v", err)
	}
	require.Equal(t, 0, failedAgents, "failed zero-initial ungranted launch left agent rows behind")
}

func TestLaunchAgentZeroInitialPoolSkipsCapacityCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 14, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-pool-zero-capacity@example.com",
		DisplayName: "Launch Pool Zero Capacity User",
	})
	require.NoError(t, err, "create user")
	machinePool := createLaunchTestMachinePool(
		t,
		ctx,
		store,
		"Launch Zero Capacity Pool",
		"test",
		storagefixture.DefaultMachineFields{
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"zero-capacity"}`),
		},
		1,
		now,
	)
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-launch-zero-capacity-pool-grant")
	if result := launchPoolAgentForTest(t, ctx, store, user.ID, machinePool, "launch-zero-capacity-fill",
		"Launch Zero Capacity Fill Agent", "idem-launch-zero-capacity-fill-agent"); len(result.MachineBindings) != 1 {
		t.Fatalf("fill pool capacity result = %+v", result)
	}
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"launch-zero-capacity-pool",
		"Launch Zero Capacity Pool Agent",
		`
instruction: Use a pool later.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
    max_machines: 1
    initial_num_machines: 0
tools:
  run_command: {}
`,
	)

	result := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"idem-launch-zero-capacity-agent")
	require.Len(t, result.MachineBindings, 0, "zero-initial pool created rows at capacity")
	require.Len(t, result.ProvisionMachineIDs, 0, "zero-initial pool created rows at capacity")
}

func TestLaunchAgentPoolCPUCapacityRollsBackAllRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-pool-cpu-capacity@example.com",
		DisplayName: "Launch Pool CPU Capacity User",
	})
	require.NoError(t, err, "create user")
	grantMaxTotalCPU := 4
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:            testOrgID,
				Name:             "Launch CPU Capacity Pool",
				Provider:         "test",
				MaxTotalMachines: 5,
				MaxTotalCPU:      &grantMaxTotalCPU,
			},
			storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             2,
				DefaultMachineProviderOptions: json.RawMessage(`{"image":"cpu-capacity"}`),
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
			MaxTotalCPU:    &grantMaxTotalCPU,
			IdempotencyKey: "idem-launch-cpu-capacity-pool-grant",
		})

	require.NoError(t, err, "create pool grant")
	maxTotalCPU := 3
	maxMachineCPU := 3
	_, err = store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
		OrgID:         testOrgID,
		ID:            machinePool.ID,
		MaxTotalCPU:   patch.NullableInt{Set: true, Value: &maxTotalCPU},
		MaxMachineCPU: patch.NullableInt{Set: true, Value: &maxMachineCPU},
	})
	require.NoError(t, err, "lower machine pool cpu cap")
	sourceYAML := `
instruction: Use too much cpu.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: ` + machinePool.Name + `
    max_machines: 2
    initial_num_machines: 2
tools:
  run_command: {}
`
	compiled := mustCompileAgentYAMLWithMachineSourceResolvers(t, ctx, store, sourceYAML)
	require.NoError(t, store.Execution().ValidateAgentConfigMachineSources(ctx, testProjectID,
		json.RawMessage(compiled.CanonicalJSON), compiled.Hash), "validate agent config over the pool cpu budget")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "launch-cpu-capacity-pool",
		"Launch CPU Capacity Pool Agent", sourceYAML)

	_, err = store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-launch-cpu-capacity-agent",
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "launch cpu capacity error")
	var agents, machines, grants, bindings int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*)::int FROM agents WHERE project_id = $1 AND idempotency_key = 'idem-launch-cpu-capacity-agent'`,
		testProjectID).
		Scan(&agents), "count rolled back agents")
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*)::int FROM machines WHERE org_id = $1 AND machine_pool_id = $2`, testOrgID, machinePool.ID).
		Scan(&machines), "count pool machines")
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*)::int FROM project_machine_grants WHERE project_id = $1 AND project_machine_pool_grant_id = $2`,
		testProjectID, poolGrant.ID).
		Scan(&grants), "count generated grants")
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)::int FROM agent_machine_bindings WHERE project_id = $1`,
		testProjectID).
		Scan(&bindings), "count machine bindings")
	require.Equal(t, 0, agents, "cpu capacity rollback counts agents")
	require.Equal(t, 0, machines, "cpu capacity rollback counts agents")
	require.Equal(t, 0, grants, "cpu capacity rollback counts agents")
	require.Equal(t, 0, bindings, "cpu capacity rollback counts agents")
}

func TestLaunchAgentProjectPoolGrantCapacityIgnoresRevokedGrantDeletingUsage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-project-pool-capacity-replace@example.com",
		DisplayName: "Launch Project Pool Capacity Replace User",
	})
	require.NoError(t, err, "create user")
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:            testOrgID,
				Name:             "Launch Project Pool Capacity Replace Pool",
				Provider:         "test",
				MaxTotalMachines: 5,
				MaxTotalCPU:      new(10),
			},
			storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             2,
				DefaultMachineProviderOptions: json.RawMessage(`{"image":"project-capacity-replace"}`),
			},
		),
	))

	require.NoError(t, err, "create machine pool")
	maxCPU := 2
	firstGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			MaxTotalCPU:    &maxCPU,
			IdempotencyKey: "idem-launch-project-pool-capacity-replace-grant-1",
		})

	require.NoError(t, err, "create first pool grant")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"launch-project-pool-capacity-replace",
		"Launch Project Pool Capacity Replace Agent",
		`
instruction: Use project pool capacity.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
tools:
  run_command: {}
`,
	)

	firstLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"idem-launch-project-pool-capacity-replace-1")
	require.Len(t, firstLaunch.MachineBindings, 1, "first launch bindings")
	_, err = store.Execution().DeleteProjectMachinePoolGrant(ctx, testOrgID, testProjectID, firstGrant.ID)
	require.NoError(t, err, "revoke first pool grant")
	firstMachine, err := store.Execution().GetMachine(ctx, testOrgID, firstLaunch.MachineBindings[0].MachineID)
	require.NoError(t, err, "get first machine after revoke")
	require.Equal(t, executionstore.MachineLifecycleState("deleting"), firstMachine.LifecycleState,
		"first machine lifecycle after grant revoke")
	secondGrant, err := store.Execution().CreateProjectMachinePoolGrant(
		ctx,
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			MaxTotalCPU:    &maxCPU,
			IdempotencyKey: "idem-launch-project-pool-capacity-replace-grant-2",
		})

	require.NoError(t, err, "create second pool grant")
	secondLaunch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"idem-launch-project-pool-capacity-replace-2")
	require.Len(t, secondLaunch.MachineBindings, 1, "second launch bindings")
	secondGeneratedGrant := getProjectMachineGrantByMachineForTest(t, ctx, store, testOrgID, testProjectID,
		secondLaunch.MachineBindings[0].MachineID)
	require.Equal(t, secondGrant.ID, secondGeneratedGrant.ProjectMachinePoolGrantID, "second generated grant pool grant")
}

//nolint:tparallel // cases share a pool limit budget and verify rollback before the next launch
func TestLaunchAgentPoolPerMachineLimitsRollBackAllRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-pool-per-machine-limits@example.com",
		DisplayName: "Launch Pool Per Machine Limits User",
	})
	require.NoError(t, err, "create user")
	maxCPU := 10
	maxMachineCPU := 1
	minMachineMemoryMB := 2048
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:              testOrgID,
				Name:               "Launch Per Machine Limits Pool",
				Provider:           "test",
				MaxTotalMachines:   5,
				MaxTotalCPU:        &maxCPU,
				MinMachineMemoryMB: &minMachineMemoryMB,
				MaxMachineCPU:      &maxMachineCPU,
			},
			storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        2048,
				DefaultMachineProviderOptions: json.RawMessage(`{"image":"per-machine-limits"}`),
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
			IdempotencyKey: "idem-launch-per-machine-limits-pool-grant",
		})

	require.NoError(t, err, "create pool grant")
	for _, test := range []struct {
		name           string
		profileName    string
		displayName    string
		idempotencyKey string
		machines       int
		machineCPU     int
		machineMemory  int
	}{
		{
			name:           "maximum cpu",
			profileName:    "launch-per-machine-maximum-cpu",
			displayName:    "Launch Per Machine Maximum CPU Agent",
			idempotencyKey: "idem-launch-per-machine-maximum-cpu-agent",
			machines:       1,
			machineCPU:     2,
			machineMemory:  2048,
		},
		{
			name:           "minimum memory",
			profileName:    "launch-per-machine-minimum-memory",
			displayName:    "Launch Per Machine Minimum Memory Agent",
			idempotencyKey: "idem-launch-per-machine-minimum-memory-agent",
			machines:       1,
			machineCPU:     1,
			machineMemory:  1024,
		},
		{
			name:           "total machines",
			profileName:    "launch-pool-total-machines",
			displayName:    "Launch Pool Total Machines Agent",
			idempotencyKey: "idem-launch-pool-total-machines-agent",
			machines:       6,
			machineCPU:     1,
			machineMemory:  2048,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			profile := mustCreateConfigAndProfileBookmarkFromYAML(
				t,
				ctx,
				store,
				test.profileName,
				test.displayName,
				fmt.Sprintf(`
instruction: Exercise a per-machine resource limit.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: %s
    max_machines: %d
    initial_num_machines: %d
    machine_cpu: %d
    machine_memory_mb: %d
tools:
  run_command: {}
`, machinePool.Name, test.machines, test.machines, test.machineCPU, test.machineMemory),
			)

			_, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
				ProjectID:      testProjectID,
				ProfileID:      profile.ID,
				AgentConfigID:  profile.CurrentConfigID,
				LaunchedBy:     userPrincipal(user.ID),
				IdempotencyKey: test.idempotencyKey,
			})
			require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "launch per-machine limit error")
			var agents, machines, grants, bindings int
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT count(*)::int FROM agents WHERE project_id = $1 AND idempotency_key = $2`, testProjectID,
				test.idempotencyKey).
				Scan(&agents), "count rolled back agents")
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT count(*)::int FROM machines WHERE org_id = $1 AND machine_pool_id = $2`, testOrgID,
				machinePool.ID).
				Scan(&machines), "count pool machines")
			require.NoError(t, pool.QueryRow(
				ctx,
				`SELECT count(*)::int FROM project_machine_grants WHERE project_id = $1 AND project_machine_pool_grant_id = $2`,
				testProjectID,
				poolGrant.ID,
			).
				Scan(&grants), "count generated grants")
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT count(*)::int FROM agent_machine_bindings WHERE project_id = $1`, testProjectID).
				Scan(&bindings), "count machine bindings")
			require.Equal(t, 0, agents, "per-machine limit rollback counts agents")
			require.Equal(t, 0, machines, "per-machine limit rollback counts agents")
			require.Equal(t, 0, grants, "per-machine limit rollback counts agents")
			require.Equal(t, 0, bindings, "per-machine limit rollback counts agents")
		})
	}
}

func TestConcurrentLaunchesRespectPoolCapacity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 15, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-pool-concurrent-capacity@example.com",
		DisplayName: "Launch Pool Concurrent Capacity User",
	})
	require.NoError(t, err, "create user")
	machinePool := createLaunchTestMachinePool(
		t,
		ctx,
		store,
		"Launch Concurrent Capacity Pool",
		"test",
		storagefixture.DefaultMachineFields{
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"concurrent-capacity"}`),
		},
		1,
		now,
	)
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-launch-concurrent-capacity-pool-grant")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"launch-concurrent-capacity-pool",
		"Launch Concurrent Capacity Pool Agent",
		`
instruction: Use one pool machine.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
    max_machines: 1
    initial_num_machines: 1
tools:
  run_command: {}
`,
	)

	start := make(chan struct{})
	type launchOutcome struct {
		result executionstore.LaunchAgentResult
		err    error
	}
	outcomes := make(chan launchOutcome, 2)
	var wg sync.WaitGroup
	for index := range 2 {

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			result, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
				ProjectID:      testProjectID,
				ProfileID:      profile.ID,
				AgentConfigID:  profile.CurrentConfigID,
				LaunchedBy:     userPrincipal(user.ID),
				IdempotencyKey: fmt.Sprintf("idem-launch-concurrent-capacity-agent-%d", index),
			})
			outcomes <- launchOutcome{result: result, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(outcomes)

	var successes, capacityFailures int
	for outcome := range outcomes {
		switch {
		case outcome.err == nil:
			successes++
			if len(outcome.result.MachineBindings) != 1 || len(outcome.result.ProvisionMachineIDs) != 1 {
				t.Fatalf("successful launch did not allocate one pool machine: %+v", outcome.result)
			}
		case errors.Is(outcome.err, storeerr.ErrStateTransitionConflict):
			capacityFailures++
		default:
			t.Fatalf("unexpected concurrent launch error: %v", outcome.err)
		}
	}
	require.Equal(t, 1, successes, "concurrent launch outcomes successes")
	require.Equal(t, 1, capacityFailures, "concurrent launch outcomes successes")
	var machines, agents int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*)::int FROM machines WHERE org_id = $1 AND machine_pool_id = $2 AND deleted_at IS NULL`,
		testOrgID, machinePool.ID).
		Scan(&machines), "count concurrent pool machines")
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*)::int FROM agents WHERE project_id = $1`, testProjectID).
		Scan(&agents), "count concurrent agents")
	require.Equal(t, 1, machines, "concurrent launch persisted machines")
	require.Equal(t, 1, agents, "concurrent launch persisted machines")
}

func TestPoolLaunchMachineProvisioningActivatesBindingAfterDaemonRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 15, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "launch-pool-runtime@example.com", "Launch Pool Runtime User")
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Launch Runtime Pool", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)}, 1, now)
	_, err := store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-launch-runtime-pool-grant",
	})

	require.NoError(t, err, "create pool grant")
	result := launchPoolAgentForTest(t, ctx, store, user.ID, machinePool, "launch-runtime-pool",
		"Launch Runtime Pool Agent", "idem-launch-runtime-pool-agent")
	initialMachine, err := store.Execution().GetMachine(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "get initial pool machine")
	if result.MachineBindings[0].State != "attached" || initialMachine.LifecycleState != "provisioning" {
		t.Fatalf("initial binding=%+v machine=%+v", result.MachineBindings[0], initialMachine)
	}
	poolDefaultProvisioning, err := executionstore.MachineProvisioningFromDefaults(machinePool.DefaultMachineCPU,
		machinePool.DefaultMachineMemoryMB, machinePool.DefaultMachineProviderOptions)
	require.NoError(t, err, "parse expected pool machine provisioning")
	resolvedProvisioning, err := store.Execution().ResolveMachineProvisioning(
		machinePool.Provider,
		executionstore.MachinePoolProviderPolicy{
			DefaultProvisioning: poolDefaultProvisioning,
			ResourceLimits: executionstore.MachineResourceLimits{
				MaxTotalCPU:        machinePool.MaxTotalCPU,
				MaxTotalMemoryMB:   machinePool.MaxTotalMemoryMB,
				MaxMachineCPU:      machinePool.MaxMachineCPU,
				MaxMachineMemoryMB: machinePool.MaxMachineMemoryMB,
			},
			ProviderConfig: machinePool.ProviderConfig,
		},
		executionstore.MachineProvisioningOverlay{},
		executionstore.MachineProvisioningOverlay{},
	)
	require.NoError(t, err, "resolve expected pool machine provisioning")
	poolEnvironment, err := executionstore.MachineEnvironmentFromColumns(machinePool.DefaultMachineEnv,
		machinePool.DefaultMachineSecretEnv)
	require.NoError(t, err, "parse expected pool machine environment")
	if initialMachine.SourceKind != "pool" || initialMachine.MachinePoolID != machinePool.ID ||
		initialMachine.Provider != machinePool.Provider {
		t.Fatalf("unexpected launched pool machine: %+v pool=%+v", initialMachine, machinePool)
	}
	requireMachineProvisioningForTest(t, machineProvisioningFromRecordForTest(t, initialMachine), resolvedProvisioning)
	requireMachineEnvironmentForTest(t, machineEnvironmentFromRecordForTest(t, initialMachine), poolEnvironment)
	claim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID)
	require.NoError(t, err, "claim pool machine for provisioning ok")
	require.True(t, ok, "claim pool machine for provisioning ok")
	claimed := claim.Machine
	if claimed.LifecycleState != "provisioning" || claimed.ProvisionAttempts != 1 {
		t.Fatalf("claimed machine = %+v", claimed)
	}
	providerProvisioning, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            testOrgID,
			MachineID:        result.MachineBindings[0].MachineID,
			ProvisionAttempt: claimed.ProvisionAttempts,
			TokenName:        "test bootstrap",
		},
	)
	require.NoError(t, err, "create system machine daemon token")
	require.NotEmpty(t, providerProvisioning.DaemonToken.Token, "unexpected system token: %+v",
		providerProvisioning.DaemonToken.Record)
	recordPoolMachineProvisioningResourceForTest(t, ctx, store, result.MachineBindings[0].MachineID,
		claimed.ProvisionAttempts, "test-resource-runtime")
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID, "test-resource-runtime", "",
		claimed.ProvisionAttempts), "complete pool machine provisioning")
	provisioned, err := store.Execution().GetMachine(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "get provisioned machine")
	if provisioned.LifecycleState != "active" || provisioned.ConnectionState != "offline" ||
		provisioned.ProviderResourceID != "test-resource-runtime" {
		t.Fatalf("provisioned machine = %+v", provisioned)
	}
	_, err = store.Execution().BootstrapMachineDaemon(ctx, executionstore.MachineDaemonBootstrapInput{
		OrgID:         testOrgID,
		MachineID:     result.MachineBindings[0].MachineID,
		DaemonTokenID: providerProvisioning.DaemonToken.Record.ID,
	})
	require.NoError(t, err, "bootstrap pool daemon")
	_, err = store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        result.MachineBindings[0].MachineID,
		DaemonTokenID:    providerProvisioning.DaemonToken.Record.ID,
		DaemonInstanceID: testID("daemon-agent-launch"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "register daemon runtime")
	binding := getAgentMachineBindingForTest(t, ctx, store, testProjectID, result.Agent.ID,
		result.MachineBindings[0].ID)
	require.Equal(t, executionstore.AgentMachineBindingState("attached"), binding.State,
		"binding after runtime registration = %+v, want attached", binding)
	_, _, err = store.Execution().ArchiveAgent(ctx, testProjectID, result.Agent.ID, userPrincipal(user.ID))
	require.NoError(t, err, "archive agent")
	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list pool machines for cleanup")
	require.Len(t, cleanup, 1, "cleanup machines")
	require.Equal(t, result.MachineBindings[0].MachineID, cleanup[0].Machine.ID, "cleanup machines")
	require.Error(t, store.Execution().CompletePoolMachineDeletion(ctx, testOrgID, result.MachineBindings[0].MachineID,
		1), "expected deletion completion before delete intent to fail")
	binding = getAgentMachineBindingForTest(t, ctx, store, testProjectID, result.Agent.ID, result.MachineBindings[0].ID)
	require.Equal(t, executionstore.AgentMachineBindingState("attached"), binding.State,
		"rejected deletion completion changed binding: %+v", binding)
	_, err = store.Execution().DeleteMachine(ctx,
		executionstore.DeleteMachineInput{OrgID: testOrgID, MachineID: result.MachineBindings[0].MachineID})
	require.True(t, storeerr.IsNotFound(err), "generic delete pool machine error = %v, want not found", err)
	_, err = pool.Exec(ctx, `
		UPDATE machines
		SET lifecycle_reason_message = 'stale candidate changed',
		    lifecycle_version = lifecycle_version + 1,
		    updated_at = statement_timestamp()
		WHERE org_id = $1 AND id = $2
	`, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "mutate cleanup candidate")
	_, ok, err = store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                result.MachineBindings[0].MachineID,
		LifecycleReasonCode:      "test_cleanup",
		LifecycleReasonMessage:   "test cleanup",
		ExpectedLifecycleVersion: cleanup[0].Machine.LifecycleVersion,
	})
	require.NoError(t, err, "stale claim pool machine deletion ok")
	require.False(t, ok, "stale claim pool machine deletion ok")
	current, err := store.Execution().GetMachine(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "get current machine before deleting")
	deleting, ok, err := store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                result.MachineBindings[0].MachineID,
		LifecycleReasonCode:      "test_cleanup",
		LifecycleReasonMessage:   "test cleanup",
		ExpectedLifecycleVersion: current.LifecycleVersion,
	})
	if err != nil || !ok {
		t.Fatalf("claim pool machine deletion ok=%v err=%v", ok, err)
	} else if deleting.Machine.LifecycleReasonCode != current.LifecycleReasonCode ||
		deleting.Machine.LifecycleReasonMessage != current.LifecycleReasonMessage {
		t.Fatalf("deleting reason code=%q message=%q, want current reason", deleting.Machine.LifecycleReasonCode,
			deleting.Machine.LifecycleReasonMessage)
	}
	_, ok, err = store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                result.MachineBindings[0].MachineID,
		LifecycleReasonCode:      "test_cleanup",
		LifecycleReasonMessage:   "test cleanup",
		ExpectedLifecycleVersion: deleting.Machine.LifecycleVersion,
	})
	require.NoError(t, err, "second claim pool machine deletion ok")
	require.False(t, ok, "second claim pool machine deletion ok")
	require.NoError(t, store.Execution().CompletePoolMachineDeletion(ctx, testOrgID,
		result.MachineBindings[0].MachineID, deleting.Machine.DeleteAttempts), "complete pool machine deletion")
	deletedMachine, err := store.Execution().GetMachine(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "get deleted machine")
	if deletedMachine.LifecycleState != "deleted" || deletedMachine.DeletedAt == nil {
		t.Fatalf("deleted machine = %+v", deletedMachine)
	}
	binding = getAgentMachineBindingForTest(t, ctx, store, testProjectID, result.Agent.ID, result.MachineBindings[0].ID)
	require.Equal(t, executionstore.AgentMachineBindingState("released"), binding.State,
		"binding after cleanup = %+v, want released", binding)
	require.Equal(t, 0, countProjectMachineGrantsForMachineForTest(t, ctx, store, testOrgID, testProjectID,
		result.MachineBindings[0].MachineID), "generated grants after cleanup")
}

func TestPoolProvisionMaxAttemptsCleanupOnlyClaimsStaleProvisioning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 18, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-pool-max-attempts@example.com",
		DisplayName: "Launch Pool Max Attempts User",
	})
	require.NoError(t, err, "create user")
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Launch Max Attempts Pool", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)}, 1, now)
	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-launch-max-attempts-pool-grant",
	})

	require.NoError(t, err, "create pool grant")
	result := launchPoolAgentForTest(t, ctx, store, user.ID, machinePool, "launch-max-attempts-pool",
		"Launch Max Attempts Pool Agent", "idem-launch-max-attempts-agent")
	if _, err := pool.Exec(ctx, `
		UPDATE machines
		SET lifecycle_state = 'provision_failed',
		    provision_attempts = $3,
		    next_reconcile_after = $4,
		    updated_at = $4
		WHERE org_id = $1 AND id = $2
	`, testOrgID, result.MachineBindings[0].MachineID, executionstore.DefaultPoolMachineProvisionFailureLimit, now.Add(2*time.Second)); err != nil {
		t.Fatalf("seed exhausted provision failure: %v", err)
	}
	provisioning, err := store.Execution().ListPoolMachinesForProvisioning(ctx, 10)
	require.NoError(t, err, "list pool machines for provisioning")
	require.Len(t, provisioning, 0, "exhausted provision machine should not be retryable")
	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list pool machines for cleanup")
	require.Len(t, cleanup, 0, "exhausted provision_failed machine should not be cleanup candidate")
	if _, err := pool.Exec(ctx, `
			UPDATE machines
			SET lifecycle_state = 'provisioning',
			    provision_attempts = $3,
			    next_reconcile_after = $4,
			    updated_at = $4
			WHERE org_id = $1 AND id = $2
		`, testOrgID, result.MachineBindings[0].MachineID, executionstore.DefaultPoolMachineProvisionFailureLimit, now.Add(-3*time.Minute)); err != nil {
		t.Fatalf("seed exhausted stale provisioning: %v", err)
	}
	provisioning, err = store.Execution().ListPoolMachinesForProvisioning(ctx, 10)
	require.NoError(t, err, "list pool machines for provisioning after stale exhaustion")
	require.Len(t, provisioning, 0, "exhausted stale provisioning machine should not be retryable")
	cleanup, err = store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list cleanup after stale exhaustion")
	if len(cleanup) != 1 || cleanup[0].Machine.ID != result.MachineBindings[0].MachineID {
		t.Fatalf("cleanup for exhausted stale provisioning machines = %+v", cleanup)
	}
	_, _, err = store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                result.MachineBindings[0].MachineID,
		ExpectedLifecycleVersion: cleanup[0].Machine.LifecycleVersion,
	})
	require.Error(t, err, "claim exhausted stale provisioning machine deletion without a reason succeeded")
	if deleting, ok, err := store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                result.MachineBindings[0].MachineID,
		LifecycleReasonCode:      "provisioning_stale_cleanup",
		LifecycleReasonMessage:   "cleaning up stale provisioning attempt",
		ExpectedLifecycleVersion: cleanup[0].Machine.LifecycleVersion,
	}); err != nil ||
		!ok {
		t.Fatalf("claim exhausted stale provisioning machine deletion ok=%v err=%v", ok, err)
	} else if deleting.Machine.LifecycleState != "deleting" {
		t.Fatalf("exhausted stale provisioning delete claim state = %s, want deleting", deleting.Machine.LifecycleState)
	} else if deleting.Machine.LifecycleReasonCode != "provisioning_stale_cleanup" {
		t.Fatalf("exhausted stale provisioning delete reason = %s, want provisioning_stale_cleanup",
			deleting.Machine.LifecycleReasonCode)
	}
}

func TestPoolProvisioningAttemptFenceRejectsStaleCompletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 19, 0, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-pool-stale-attempt@example.com",
		DisplayName: "Launch Pool Stale Attempt User",
	})
	require.NoError(t, err, "create user")
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Launch Stale Attempt Pool", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)}, 1, now)
	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-launch-stale-attempt-pool-grant",
	})

	require.NoError(t, err, "create pool grant")
	result := launchPoolAgentForTest(t, ctx, store, user.ID, machinePool, "launch-stale-attempt-pool",
		"Launch Stale Attempt Pool Agent", "idem-launch-stale-attempt-agent")
	firstClaim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID)
	require.NoError(t, err, "first claim ok")
	require.True(t, ok, "first claim ok")
	_, ok, err = store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "early second claim ok")
	require.False(t, ok, "early second claim ok")
	_, err = pool.Exec(
		ctx,
		`UPDATE machines
		 SET next_reconcile_after = statement_timestamp() - interval '1 second',
		     failure_report = '{"stage":"startup_script"}'::jsonb
		 WHERE org_id = $1 AND id = $2`,
		testOrgID,
		result.MachineBindings[0].MachineID,
	)
	require.NoError(t, err, "make provisioning claim due")
	secondClaim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID)
	require.NoError(t, err, "second stale claim ok")
	require.True(t, ok, "second stale claim ok")
	if firstClaim.Machine.ProvisionAttempts != 1 || secondClaim.Machine.ProvisionAttempts != 2 {
		t.Fatalf("unexpected attempts first=%+v second=%+v", firstClaim, secondClaim)
	}
	var failureReport *json.RawMessage
	require.NoError(t, pool.QueryRow(ctx, `SELECT failure_report FROM machines WHERE org_id = $1 AND id = $2`,
		testOrgID, result.MachineBindings[0].MachineID).Scan(&failureReport), "load failure report after retry claim")
	if failureReport != nil {
		t.Fatalf("failure report after retry claim = %s, want null", *failureReport)
	}
	_, err = store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            testOrgID,
			MachineID:        result.MachineBindings[0].MachineID,
			ProvisionAttempt: firstClaim.Machine.ProvisionAttempts,
			TokenName:        "stale bootstrap",
		},
	)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "stale provider provisioning start error")
	tokens, err := store.Execution().ListAllMachineDaemonTokens(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "list tokens after stale provider provisioning start")
	require.Len(t, tokens, 0, "stale provider provisioning start created tokens")
	providerProvisioning, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            testOrgID,
			MachineID:        result.MachineBindings[0].MachineID,
			ProvisionAttempt: secondClaim.Machine.ProvisionAttempts,
			TokenName:        "current bootstrap",
		},
	)
	require.NoError(t, err, "begin current provider provisioning")
	if providerProvisioning.ProviderProvisionAttemptedAt.IsZero() ||
		providerProvisioning.DaemonToken.Token == "" {
		t.Fatalf("current provider provisioning start = %+v", providerProvisioning)
	}
	_, err = store.Execution().RecordPoolMachineProvisioningResource(
		ctx,
		executionstore.RecordPoolMachineProvisioningResourceInput{
			OrgID:              testOrgID,
			MachineID:          result.MachineBindings[0].MachineID,
			ProviderResourceID: "stale-resource",
			ProvisionAttempt:   firstClaim.Machine.ProvisionAttempts,
		},
	)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "stale provider resource observation error")
	require.Error(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID, "stale-resource", "",
		firstClaim.Machine.ProvisionAttempts), "expected stale provisioning completion to fail")
	require.ErrorIs(t, store.Execution().MarkPoolMachineProvisionFailed(
		ctx,
		executionstore.PoolMachineProvisionFailureInput{
			OrgID:                  testOrgID,
			MachineID:              result.MachineBindings[0].MachineID,
			ProvisionAttempt:       firstClaim.Machine.ProvisionAttempts,
			LifecycleReasonCode:    "stale_failure",
			LifecycleReasonMessage: "stale failure",
			RetryDelay:             3 * time.Minute,
		},
	), storeerr.ErrStateTransitionConflict, "stale provisioning failure error")
	current, err := store.Execution().GetMachine(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "get current machine")
	if current.LifecycleState != "provisioning" || current.ProvisionAttempts != secondClaim.Machine.ProvisionAttempts ||
		current.ProviderResourceID != "" || current.ProviderProvisionAttemptedAt == nil {
		t.Fatalf("stale attempt changed machine: %+v", current)
	}
	seedProviderRuntimeMismatchForTest(t, ctx, pool, result.MachineBindings[0].MachineID)
	recordPoolMachineProvisioningResourceForTest(t, ctx, store, result.MachineBindings[0].MachineID,
		secondClaim.Machine.ProvisionAttempts, "current-resource")
	assertProviderRuntimeMismatchClearedForTest(t, ctx, pool, result.MachineBindings[0].MachineID)
	replayed, err := store.Execution().RecordPoolMachineProvisioningResource(
		ctx,
		executionstore.RecordPoolMachineProvisioningResourceInput{
			OrgID:              testOrgID,
			MachineID:          result.MachineBindings[0].MachineID,
			ProviderResourceID: "current-resource",
			ProvisionAttempt:   secondClaim.Machine.ProvisionAttempts,
		},
	)
	if err != nil || replayed.ProviderResourceID != "current-resource" {
		t.Fatalf("replay current provider resource observation = %+v err=%v", replayed, err)
	}
	_, err = store.Execution().RecordPoolMachineProvisioningResource(
		ctx,
		executionstore.RecordPoolMachineProvisioningResourceInput{
			OrgID:              testOrgID,
			MachineID:          result.MachineBindings[0].MachineID,
			ProviderResourceID: "different-resource",
			ProvisionAttempt:   secondClaim.Machine.ProvisionAttempts,
		},
	)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "different provider resource observation error")
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID, "current-resource", "",
		secondClaim.Machine.ProvisionAttempts), "complete current provisioning attempt")
	provisioned, err := store.Execution().GetMachine(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "get current provisioned machine")
	if provisioned.LifecycleState != "active" || provisioned.ConnectionState != "offline" ||
		provisioned.ProviderResourceID != "current-resource" {
		t.Fatalf("provisioned current attempt = %+v", provisioned)
	}
}

func TestPoolDeleteFailureFenceRejectsStaleFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 19, 15, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "launch-pool-stale-delete@example.com",
		"Launch Pool Stale Delete User")
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Launch Stale Delete Pool", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)}, 1, now)
	_, err := store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-launch-stale-delete-pool-grant",
	})

	require.NoError(t, err, "create pool grant")
	result := launchPoolAgentForTest(t, ctx, store, user.ID, machinePool, "launch-stale-delete-pool",
		"Launch Stale Delete Pool Agent", "idem-launch-stale-delete-agent")
	claim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID)
	require.NoError(t, err, "claim pool machine for provisioning ok")
	require.True(t, ok, "claim pool machine for provisioning ok")
	claimed := claim.Machine
	beginAndRecordPoolMachineProvisioningForTest(t, ctx, store, result.MachineBindings[0].MachineID,
		claimed.ProvisionAttempts, "stale-delete-resource")
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID, "stale-delete-resource", "",
		claimed.ProvisionAttempts), "complete pool machine provisioning")
	_, _, err = store.Execution().ArchiveAgent(ctx, testProjectID, result.Agent.ID, userPrincipal(user.ID))
	require.NoError(t, err, "archive agent")
	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list cleanup machines")
	require.Len(t, cleanup, 1, "cleanup machines")
	require.Equal(t, result.MachineBindings[0].MachineID, cleanup[0].Machine.ID, "cleanup machines")
	firstDeleting, ok, err := store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                result.MachineBindings[0].MachineID,
		LifecycleReasonCode:      cleanup[0].ReasonCode,
		LifecycleReasonMessage:   cleanup[0].ReasonMessage,
		ExpectedLifecycleVersion: cleanup[0].Machine.LifecycleVersion,
	})
	require.NoError(t, err, "first claim pool machine deletion ok")
	require.True(t, ok, "first claim pool machine deletion ok")
	if _, err := pool.Exec(
		ctx,
		`UPDATE machines SET next_reconcile_after = statement_timestamp() - interval '1 second' WHERE org_id = $1 AND id = $2`,
		testOrgID,
		result.MachineBindings[0].MachineID,
	); err != nil {
		t.Fatalf("make deletion claim due: %v", err)
	}
	secondDeleting, ok, err := store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                result.MachineBindings[0].MachineID,
		ExpectedLifecycleVersion: firstDeleting.Machine.LifecycleVersion,
	})
	require.NoError(t, err, "second stale claim pool machine deletion ok")
	require.True(t, ok, "second stale claim pool machine deletion ok")
	require.ErrorIs(t, store.Execution().MarkMachineDeleteFailed(ctx, executionstore.MachineDeleteFailureInput{
		OrgID:                  testOrgID,
		MachineID:              result.MachineBindings[0].MachineID,
		LifecycleReasonCode:    "stale_delete_failure",
		LifecycleReasonMessage: "stale delete failure",
		RetryDelay:             3 * time.Minute,
		DeleteAttempt:          firstDeleting.Machine.DeleteAttempts,
	}), storeerr.ErrStateTransitionConflict, "stale delete failure error")
	current, err := store.Execution().GetMachine(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "get current machine")
	if current.LifecycleState != "deleting" || !current.UpdatedAt.Equal(secondDeleting.Machine.UpdatedAt) ||
		current.LifecycleReasonCode != "agent_archived_cleanup" {
		t.Fatalf("stale delete failure changed machine: %+v", current)
	}
	retryDelay := 10 * time.Minute
	require.NoError(t, store.Execution().MarkMachineDeleteFailed(ctx, executionstore.MachineDeleteFailureInput{
		OrgID:                  testOrgID,
		MachineID:              result.MachineBindings[0].MachineID,
		LifecycleReasonCode:    "provider_delete_error",
		LifecycleReasonMessage: "provider delete failed",
		RetryDelay:             retryDelay,
		DeleteAttempt:          secondDeleting.Machine.DeleteAttempts,
	}), "mark machine delete failed")
	failed, err := store.Execution().GetMachine(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "get delete failed machine")
	if failed.LifecycleState != "delete_failed" || failed.NextReconcileAfter == nil ||
		failed.NextReconcileAfter.Sub(failed.UpdatedAt) != retryDelay {
		t.Fatalf("delete failed machine = %+v", failed)
	}
	_, ok, err = store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                result.MachineBindings[0].MachineID,
		ExpectedLifecycleVersion: failed.LifecycleVersion,
	})
	require.NoError(t, err, "early delete_failed claim ok")
	require.False(t, ok, "early delete_failed claim ok")
	_, err = pool.Exec(ctx,
		`UPDATE machines SET next_reconcile_after = statement_timestamp() - interval '1 second' WHERE id = $1`,
		result.MachineBindings[0].MachineID)
	require.NoError(t, err, "age delete retry")
	retryDeleting, ok, err := store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                result.MachineBindings[0].MachineID,
		ExpectedLifecycleVersion: failed.LifecycleVersion,
	})
	require.NoError(t, err, "due delete_failed claim ok")
	require.True(t, ok, "due delete_failed claim ok")
	if retryDeleting.Machine.LifecycleState != "deleting" ||
		retryDeleting.Machine.DeleteAttempts != failed.DeleteAttempts+1 ||
		retryDeleting.Machine.LifecycleReasonCode != "provider_delete_error" {
		t.Fatalf("retry deleting machine = %+v", retryDeleting)
	}
	require.NoError(t, store.Execution().CompletePoolMachineDeletion(ctx, testOrgID,
		result.MachineBindings[0].MachineID, retryDeleting.Machine.DeleteAttempts), "complete pool machine deletion")
	var lifecycleState, deleteReasonCode, deleteReasonMessage string
	require.NoError(t, pool.QueryRow(
		ctx,
		`SELECT lifecycle_state, delete_reason_code, delete_reason_message FROM machines WHERE id = $1`,
		result.MachineBindings[0].MachineID,
	).Scan(&lifecycleState, &deleteReasonCode, &deleteReasonMessage), "load deleted machine")
	require.Equal(t, "deleted", lifecycleState, "deleted machine")
	require.Equal(t, "agent_archived_cleanup", deleteReasonCode, "deleted machine")
	require.Equal(t, "cleaning up machine after agent archived", deleteReasonMessage, "deleted machine")
}

func TestOfflinePoolMachineWithoutRuntimeHistoryMovesToCleanupQueueAfterBootstrapTimeout(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 18, 30, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-pool-bootstrap-timeout@example.com",
		DisplayName: "Launch Pool Bootstrap Timeout User",
	})
	require.NoError(t, err, "create user")
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Launch Bootstrap Timeout Pool", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)}, 1, now)
	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-launch-bootstrap-timeout-pool-grant",
	})

	require.NoError(t, err, "create pool grant")
	result := launchPoolAgentForTest(t, ctx, store, user.ID, machinePool, "launch-bootstrap-timeout-pool",
		"Launch Bootstrap Timeout Pool Agent", "idem-launch-bootstrap-timeout-agent")
	claim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID)
	require.NoError(t, err, "claim pool machine for provisioning ok")
	require.True(t, ok, "claim pool machine for provisioning ok")
	claimed := claim.Machine
	beginAndRecordPoolMachineProvisioningForTest(t, ctx, store, result.MachineBindings[0].MachineID,
		claimed.ProvisionAttempts, "bootstrap-timeout-resource")
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID, "bootstrap-timeout-resource", "",
		claimed.ProvisionAttempts), "complete pool machine provisioning")
	provisioned, err := store.Execution().GetMachine(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "get provisioned machine")
	if provisioned.LifecycleState != "active" || provisioned.ConnectionState != "offline" {
		t.Fatalf("provisioned machine = %+v, want active/offline", provisioned)
	}

	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list cleanup before bootstrap timeout")
	require.Len(t, cleanup, 0, "machine should not be cleanup candidate before bootstrap timeout")
	_, err = pool.Exec(ctx, `
		UPDATE machines
		SET lifecycle_changed_at = statement_timestamp() - $2::bigint * interval '1 second'
		WHERE org_id = $1 AND id = $3
	`, testOrgID, int64(executionstore.StaleMachineBootstrapAge/time.Second)+1, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "age offline machine past bootstrap timeout")

	cleanup, err = store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list cleanup after bootstrap timeout")
	require.Len(t, cleanup, 1, "cleanup after bootstrap timeout")
	require.Equal(t, result.MachineBindings[0].MachineID, cleanup[0].Machine.ID, "cleanup after bootstrap timeout")
	require.Equal(t, "startup_or_daemon_bootstrap_failed", cleanup[0].ReasonCode, "cleanup reason")
	require.Equal(t, "cleaning up machine because startup script or daemon bootstrap did not complete",
		cleanup[0].ReasonMessage, "cleanup reason")

	_, err = pool.Exec(ctx, `
		UPDATE machines
		SET lifecycle_reason_message = 'registered after cleanup list',
		    lifecycle_version = lifecycle_version + 1,
		    lifecycle_changed_at = statement_timestamp(),
		    updated_at = statement_timestamp()
		WHERE org_id = $1 AND id = $2
	`, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "mutate cleanup candidate")
	_, ok, err = store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                result.MachineBindings[0].MachineID,
		LifecycleReasonCode:      "startup_or_daemon_bootstrap_failed",
		LifecycleReasonMessage:   "cleaning up machine because startup script or daemon bootstrap did not complete",
		ExpectedLifecycleVersion: cleanup[0].Machine.LifecycleVersion,
	})
	require.NoError(t, err, "stale offline cleanup claim pool machine deletion ok")
	require.False(t, ok, "stale offline cleanup claim pool machine deletion ok")
}

func TestOfflinePoolMachineWithRuntimeHistoryDoesNotBootstrapTimeoutCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 18, 45, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-pool-bootstrap-history@example.com",
		DisplayName: "Launch Pool Bootstrap History User",
	})
	require.NoError(t, err, "create user")
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Launch Bootstrap History Pool", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)}, 1, now)
	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-launch-bootstrap-history-pool-grant",
	})

	require.NoError(t, err, "create pool grant")
	result := launchPoolAgentForTest(t, ctx, store, user.ID, machinePool, "launch-bootstrap-history-pool",
		"Launch Bootstrap History Pool Agent", "idem-launch-bootstrap-history-agent")
	claim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID)
	require.NoError(t, err, "claim pool machine for provisioning ok")
	require.True(t, ok, "claim pool machine for provisioning ok")
	claimed := claim.Machine
	providerProvisioning, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            testOrgID,
			MachineID:        result.MachineBindings[0].MachineID,
			ProvisionAttempt: claimed.ProvisionAttempts,
			TokenName:        "test bootstrap",
		},
	)
	require.NoError(t, err, "create system machine daemon token")
	recordPoolMachineProvisioningResourceForTest(t, ctx, store, result.MachineBindings[0].MachineID,
		claimed.ProvisionAttempts, "bootstrap-history-resource")
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID, "bootstrap-history-resource", "",
		claimed.ProvisionAttempts), "complete pool machine provisioning")
	_, err = store.Execution().BootstrapMachineDaemon(ctx, executionstore.MachineDaemonBootstrapInput{
		OrgID:         testOrgID,
		MachineID:     result.MachineBindings[0].MachineID,
		DaemonTokenID: providerProvisioning.DaemonToken.Record.ID,
	})
	require.NoError(t, err, "bootstrap pool daemon")
	_, err = store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        result.MachineBindings[0].MachineID,
		DaemonTokenID:    providerProvisioning.DaemonToken.Record.ID,
		DaemonInstanceID: testID("daemon-bootstrap-history"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "register daemon runtime")

	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list cleanup after bootstrap timeout")
	require.Len(t, cleanup, 0, "machine with runtime history should not be bootstrap cleanup candidate")
}

func TestSystemBootstrapTokenRetryDoesNotRevokePriorToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 5, 21, 9, 19, 30, 0, time.UTC)
	user, err := store.Identity().CreateVerifiedUser(ctx, storagetest.CreateVerifiedUserInput{
		Email:       "launch-pool-token-retry@example.com",
		DisplayName: "Launch Pool Token Retry User",
	})
	require.NoError(t, err, "create user")
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Launch Token Retry Pool", "test",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)}, 1, now)
	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachinePoolID:  machinePool.ID,
		IdempotencyKey: "idem-launch-token-retry-pool-grant",
	})

	require.NoError(t, err, "create pool grant")
	result := launchPoolAgentForTest(t, ctx, store, user.ID, machinePool, "launch-token-retry-pool",
		"Launch Token Retry Pool Agent", "idem-launch-token-retry-agent")
	claim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID)
	require.NoError(t, err, "claim pool machine for provisioning ok")
	require.True(t, ok, "claim pool machine for provisioning ok")
	claimed := claim.Machine
	firstProviderProvisioning, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            testOrgID,
			MachineID:        result.MachineBindings[0].MachineID,
			ProvisionAttempt: claimed.ProvisionAttempts,
			TokenName:        "test bootstrap 1",
		},
	)
	require.NoError(t, err, "create first system token")
	secondProviderProvisioning, err := store.Execution().BeginPoolMachineProviderProvisioning(
		ctx,
		executionstore.BeginPoolMachineProviderProvisioningInput{
			OrgID:            testOrgID,
			MachineID:        result.MachineBindings[0].MachineID,
			ProvisionAttempt: claimed.ProvisionAttempts,
			TokenName:        "test bootstrap 2",
		},
	)
	require.NoError(t, err, "create second system token")
	tokens, err := store.Execution().ListAllMachineDaemonTokens(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "list machine daemon tokens")
	require.Len(t, tokens, 2, "tokens")
	for _, token := range tokens {
		if token.ID != firstProviderProvisioning.DaemonToken.Record.ID &&
			token.ID != secondProviderProvisioning.DaemonToken.Record.ID {
			t.Fatalf("unexpected token in list: %+v", token)
		}
		require.Nil(t, token.RevokedAt, "system bootstrap token should remain usable before runtime registration: %+v", token)
	}
	byoTokenPage, err := store.Execution().ListBYOMachineDaemonTokens(
		ctx,
		executionstore.ListBYOMachineDaemonTokensInput{
			OrgID:     testOrgID,
			MachineID: result.MachineBindings[0].MachineID,
			Limit:     10,
		},
	)
	require.NoError(t, err, "list BYO machine daemon tokens")
	byoTokens := byoTokenPage.Tokens
	require.Len(t, byoTokens, 0, "BYO token list should hide system bootstrap tokens")
	if _, err := store.Execution().RevokeBYOMachineDaemonToken(ctx, testOrgID, result.MachineBindings[0].MachineID,
		firstProviderProvisioning.DaemonToken.Record.ID, "revoked"); !storeerr.IsNotFound(err) {
		t.Fatalf("revoke system bootstrap token through BYO path error = %v, want not found", err)
	}
	recordPoolMachineProvisioningResourceForTest(t, ctx, store, result.MachineBindings[0].MachineID,
		claimed.ProvisionAttempts, "resource-token-retry")
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID,
		result.MachineBindings[0].MachineID, "resource-token-retry", "",
		int32(1)), "complete pool machine provisioning")
	provisioned, err := store.Execution().GetMachine(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "get provisioned machine")
	require.Equal(t, executionstore.MachineLifecycleState("active"), provisioned.LifecycleState,
		"provisioned machine state")
	require.Equal(t, executionstore.MachineConnectionState("offline"), provisioned.ConnectionState,
		"provisioned machine state")
	_, err = store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            testOrgID,
		MachineID:        result.MachineBindings[0].MachineID,
		DaemonTokenID:    secondProviderProvisioning.DaemonToken.Record.ID,
		DaemonInstanceID: testID("daemon-agent-launch-retry"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "register daemon runtime with second token")
	tokens, err = store.Execution().ListAllMachineDaemonTokens(ctx, testOrgID, result.MachineBindings[0].MachineID)
	require.NoError(t, err, "list machine daemon tokens after registration")
	for _, token := range tokens {
		switch token.ID {
		case secondProviderProvisioning.DaemonToken.Record.ID:
			require.Nil(t, token.RevokedAt, "active system bootstrap token was revoked: %+v", token)
		case firstProviderProvisioning.DaemonToken.Record.ID:
			if token.RevokedAt == nil || token.RevokeReason != "replaced_by_registered_runtime" {
				t.Fatalf("stale system bootstrap token was not revoked: %+v", token)
			}
		default:
			t.Fatalf("unexpected token after registration: %+v", token)
		}
	}
}

func TestModelCallRetryUsesCurrentConfiguredModelRevision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "model-context-revision@example.com",
		"Model Context Revision User")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"model-context-revision",
		"Model Context Revision Agent",
		`
instruction: Keep resolved revisions durable.
model:
  provider_config: openai-prod
  name: model-context-revision
`,
	)
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"idem-model-context-revision-launch")
	input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        launch.Agent.ID,
		Actor:          mustOmnaraActorParams(t, user.ID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"build context"}]`),
		IdempotencyKey: "model-context-revision-input",
	})
	require.NoError(t, err, "create content input")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, launch.Agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	_, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, store, testProjectID, launch.Agent.ID, lock.ID)
	require.True(t, found, "expected input admission")
	configuredModel, err := store.Models().GetConfiguredModel(ctx, testOrgID, launch.AgentConfig.ConfiguredModelID)
	require.NoError(t, err, "load configured model")
	prepared1, err := store.Execution().PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
		ProjectID:       testProjectID,
		AgentID:         launch.Agent.ID,
		RuntimeLockID:   lock.ID,
		OpeningInputIDs: []uuid.UUID{input.ID},
	})
	initialClaim := prepared1.Claim

	require.NoError(t, err, "claim initial model context")
	require.True(t, initialClaim.Created, "initial model context = %+v", initialClaim)
	require.True(t, initialClaim.Claimed, "initial model context = %+v", initialClaim)
	require.Equal(t, 1, initialClaim.Context.AttemptNumber, "initial model context = %+v", initialClaim)
	require.Equal(t, configuredModel.CurrentRevisionID, initialClaim.Context.ConfiguredModelRevisionID,
		"initial model context = %+v", initialClaim)
	_, err = store.Execution().RecordRetryableModelCallFailure(
		ctx,
		executionstore.RecordRecoverableModelCallFailureInput{
			ProjectID:          testProjectID,
			AgentID:            launch.Agent.ID,
			ModelCallContextID: initialClaim.Context.ID,
			RuntimeLockID:      lock.ID,
			ErrorKind:          "transient",
			ErrorCode:          "test_retry_before_revision_change",
			ErrorMessage:       "retry after configured model revision changes",
		},
	)
	require.NoError(t, err, "record retryable model failure")

	updatedProviderSlug := "model-context-revision-updated"
	updated, err := store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID:                 testOrgID,
		ModelProviderConfigID: configuredModel.ModelProviderConfigID,
		ID:                    configuredModel.ID,
		ProviderModelSlug:     &updatedProviderSlug,
	})
	require.NoError(t, err, "patch configured model")
	require.NotEqual(t, configuredModel.CurrentRevisionID, updated.CurrentRevisionID,
		"configured model patch did not create a new revision")
	retryClaim, err := store.Execution().ClaimNextModelCallContext(ctx, executionstore.ClaimNextModelCallContextInput{
		ProjectID:                     testProjectID,
		AgentID:                       launch.Agent.ID,
		PredecessorModelCallContextID: initialClaim.Context.ID,
		RuntimeLockID:                 lock.ID,
	})
	require.NoError(t, err, "claim same-frontier retry")
	require.True(t, retryClaim.Created, "same-frontier retry = %+v", retryClaim)
	require.True(t, retryClaim.Claimed, "same-frontier retry = %+v", retryClaim)
	require.Equal(t, 2, retryClaim.Context.AttemptNumber, "same-frontier retry = %+v", retryClaim)
	require.Equal(t, initialClaim.Context.InputEventSequence, retryClaim.Context.InputEventSequence,
		"same-frontier retry = %+v", retryClaim)
	require.Equal(t, updated.CurrentRevisionID, retryClaim.Context.ConfiguredModelRevisionID, "same-frontier retry = %+v",
		retryClaim)
	_, err = store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   launch.Agent.ID,
		Actor:     mustOmnaraActorParams(t, user.ID),
	})
	require.NoError(t, err, "cancel retrying frontier")
	require.NoError(t, store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, launch.Agent.ID, lock.ID),
		"release canceled runtime")

	nextInput, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        launch.Agent.ID,
		Actor:          mustOmnaraActorParams(t, user.ID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"build a new frontier"}]`),
		IdempotencyKey: "model-context-revision-new-frontier",
	})
	require.NoError(t, err, "create new-frontier input")
	nextLock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, launch.Agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire new-frontier runtime")
	_, found = admitNextAgentInputAndOpenTurnForTest(t, ctx, store, testProjectID, launch.Agent.ID, nextLock.ID)
	require.True(t, found, "expected new-frontier input admission")
	prepared2, err := store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:       testProjectID,
			AgentID:         launch.Agent.ID,
			RuntimeLockID:   nextLock.ID,
			OpeningInputIDs: []uuid.UUID{nextInput.ID},
		})
	newFrontierClaim := prepared2.Claim

	require.NoError(t, err, "claim model context at new frontier")
	require.True(t, newFrontierClaim.Created, "new-frontier context = %+v", newFrontierClaim)
	require.True(t, newFrontierClaim.Claimed, "new-frontier context = %+v", newFrontierClaim)
	require.Equal(t, 1, newFrontierClaim.Context.AttemptNumber, "new-frontier context = %+v", newFrontierClaim)
	require.Equal(t, updated.CurrentRevisionID, newFrontierClaim.Context.ConfiguredModelRevisionID,
		"new-frontier context = %+v", newFrontierClaim)
}

func TestClaimNormalModelCallDoesNotPinProjectModelGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "model-grant-context@example.com", "Model Grant Context User")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"model-grant-context",
		"Model Grant Context Agent",
		`
instruction: Keep runtime model grants enforced.
model:
  provider_config: openai-prod
  name: model-grant-context
`,
	)
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID,
		"idem-model-grant-context-launch")
	input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        launch.Agent.ID,
		Actor:          mustOmnaraActorParams(t, user.ID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"build context"}]`),
		IdempotencyKey: "model-grant-context-input",
	})
	require.NoError(t, err, "create content input")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, launch.Agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	_, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, store, testProjectID, launch.Agent.ID, lock.ID)
	require.True(t, found, "expected input admission")
	config := launch.AgentConfig
	grant, err := store.Models().GetActiveProjectModelGrantForConfiguredModel(ctx, testOrgID, testProjectID,
		config.ConfiguredModelID)
	require.NoError(t, err, "load active model grant")
	_, err = store.Models().DeleteProjectModelGrant(ctx, testOrgID, testProjectID, grant.ID)
	require.NoError(t, err, "revoke model grant")
	prepared3, err := store.Execution().PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
		ProjectID:       testProjectID,
		AgentID:         launch.Agent.ID,
		RuntimeLockID:   lock.ID,
		OpeningInputIDs: []uuid.UUID{input.ID},
	})
	claim := prepared3.Claim

	require.NoError(t, err, "claim context after grant revocation")
	require.Equal(t, executionstore.ModelCallContextStarted, claim.Context.State,
		"context should exist before live grant preflight: %+v", claim)
}

func TestRetargetAgentProfileAndLaunchLineage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user, err := store.Identity().CreateVerifiedUser(ctx,
		storagetest.CreateVerifiedUserInput{Email: "retarget@example.com", DisplayName: "Retarget User"})
	require.NoError(t, err, "create user")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "retarget", "Retarget Agent", `
instruction: First instruction.
model:
  provider_config: openai-prod
  name: gpt-test
`)
	originalConfigID := profile.CurrentConfigID
	require.Equal(t, 1, profile.CurrentGeneration, "expected initial generation 1")

	retargetInput := func(sourceYAML string, expectedCurrentConfigID uuid.UUID) executionstore.RetargetAgentProfileInput {
		config := mustCreateAgentConfigFromYAML(t, ctx, store, sourceYAML)
		return executionstore.RetargetAgentProfileInput{
			ProjectID:               testProjectID,
			ProfileID:               profile.ID,
			ExpectedCurrentConfigID: expectedCurrentConfigID,
			ConfigID:                config.ID,
		}
	}

	updated, err := store.Execution().RetargetAgentProfile(ctx, retargetInput(`
instruction: Second instruction.
model:
  provider_config: openai-prod
  name: gpt-test
`, originalConfigID))
	require.NoError(t, err, "retarget agent profile")
	if updated.CurrentGeneration != 2 || updated.CurrentConfigID == originalConfigID {
		t.Fatalf("expected generation 2 with new config, got generation %d config change %v", updated.CurrentGeneration,
			updated.CurrentConfigID != originalConfigID)
	}
	retargetedConfigID := updated.CurrentConfigID
	generation1, err := store.q.GetAgentProfileVersionByGeneration(ctx, dbsqlc.GetAgentProfileVersionByGenerationParams{
		ProjectID:  testProjectID,
		ProfileID:  profile.ID,
		Generation: 1,
	})
	require.NoError(t, err, "load profile generation 1")
	if generation1.AgentConfigID != originalConfigID || generation1.Reason != "create" {
		t.Fatalf("generation 1 = %+v, want original create version", generation1)
	}
	generation2, err := store.q.GetAgentProfileVersionByGeneration(ctx, dbsqlc.GetAgentProfileVersionByGenerationParams{
		ProjectID:  testProjectID,
		ProfileID:  profile.ID,
		Generation: 2,
	})
	require.NoError(t, err, "load profile generation 2")
	if generation2.AgentConfigID != retargetedConfigID || generation2.Reason != "retarget" {
		t.Fatalf("generation 2 = %+v, want retarget version", generation2)
	}

	noop, err := store.Execution().RetargetAgentProfile(ctx, retargetInput(`
instruction: Second instruction.
model:
  provider_config: openai-prod
  name: gpt-test
`, retargetedConfigID))
	require.NoError(t, err, "no-op retarget agent profile")
	require.Equal(t, 2, noop.CurrentGeneration, "expected no-op retarget to keep generation 2")
	require.Equal(t, retargetedConfigID, noop.CurrentConfigID, "expected no-op retarget to keep generation 2")
	if _, err := store.Execution().RetargetAgentProfile(ctx, retargetInput(`
instruction: Stale writer instruction.
model:
  provider_config: openai-prod
  name: gpt-test
`, originalConfigID)); !errors.Is(err, storeerr.ErrStateTransitionConflict) {
		t.Fatalf("stale retarget should fail with ErrStateTransitionConflict, got %v", err)
	}

	retargetedLaunch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  retargetedConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		Message:        "retargeted",
		IdempotencyKey: "idem-launch-retargeted",
	})
	require.NoError(t, err, "launch retargeted config")
	require.Equal(t, retargetedConfigID, retargetedLaunch.Agent.CurrentConfigID,
		"retargeted launch should use requested config")
	require.Equal(t, "Retarget Agent", retargetedLaunch.Agent.Name,
		"profile launch should use profile name, got agent=%+v", retargetedLaunch.Agent)

	explicitName := "Explicit Name"
	named, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  retargetedConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		Name:           &explicitName,
		Message:        "named",
		IdempotencyKey: "idem-launch-named",
	})
	require.NoError(t, err, "launch named agent")
	require.Equal(t, "Explicit Name", named.Agent.Name, "explicit launch name should override profile name, got agent=%+v",
		named.Agent)
	emptyName := ""
	unnamed, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  retargetedConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		Name:           &emptyName,
		Message:        "unnamed",
		IdempotencyKey: "idem-launch-unnamed",
	})
	require.NoError(t, err, "launch explicitly unnamed agent")
	require.Empty(t, unnamed.Agent.Name, "explicit empty name should not inherit profile name, got agent=%+v",
		unnamed.Agent)

	configOnly, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		AgentConfigID:  retargetedConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		Message:        "config only",
		IdempotencyKey: "idem-launch-config-only",
	})
	require.NoError(t, err, "launch config-only agent")
	if configOnly.Agent.CurrentConfigID != retargetedConfigID || configOnly.Agent.Name != "" {
		t.Fatalf("config-only launch should use requested config and have no name, got agent=%+v", configOnly.Agent)
	}

	configOnlyName := "Config Only Named"
	configOnlyNamed, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		AgentConfigID:  retargetedConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		Name:           &configOnlyName,
		Message:        "config only named",
		IdempotencyKey: "idem-launch-config-only-named",
	})
	require.NoError(t, err, "launch named config-only agent")
	require.Equal(t, "Config Only Named", configOnlyNamed.Agent.Name,
		"config-only launch with explicit name should set agent name, got agent=%+v", configOnlyNamed.Agent)
}
