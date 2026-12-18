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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/machinepool"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestListMachinePoolSourcesUsesCurrentNamesAfterSwap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 6, 15, 8, 0, 0, 0, time.UTC)

	machinePools := make([]executionstore.MachinePoolRecord, 2)
	for index, name := range []string{"First Pool", "Second Pool"} {
		machinePools[index] = createLaunchTestMachinePool(t, ctx, store, name, "test.provider",
			storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`)}, 2,
			now.Add(time.Duration(index)*time.Second))
		mustGrantMachinePool(t, ctx, store, machinePools[index].ID, fmt.Sprintf("idem-agent-pool-name-swap-grant-%d", index))
	}
	firstPool, secondPool := machinePools[0], machinePools[1]
	config := mustCreateAgentConfigFromYAML(t, ctx, store, fmt.Sprintf(`
instruction: Use pool machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: %s
    max_machines: 1
    initial_num_machines: 0
  - machine_pool_name: %s
    max_machines: 1
    initial_num_machines: 0
tools:
  create_machine:
    type: built_in
`, firstPool.Name, secondPool.Name))
	agent, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID:       testProjectID,
		CurrentConfigID: config.ID,
	})
	require.NoError(t, err, "create agent")
	renamePool := func(machinePoolID uuid.UUID, name string) {
		t.Helper()
		_, err := store.Execution().UpdateMachinePool(ctx, executionstore.UpdateMachinePoolInput{
			OrgID: testOrgID,
			ID:    machinePoolID,
			Name:  &name,
		})
		require.NoError(t, err, "rename machine pool")
	}
	renamePool(firstPool.ID, "Temporary Pool")
	renamePool(secondPool.ID, firstPool.Name)
	renamePool(firstPool.ID, secondPool.Name)

	sources, err := store.Execution().ListMachinePoolSources(ctx, testProjectID, agent.ID, config.ID)
	require.NoError(t, err, "list machine pool sources")
	if len(sources) != 2 ||
		sources[0].MachinePoolName != "Second Pool" || sources[0].MachinePoolID != firstPool.ID ||
		sources[1].MachinePoolName != "First Pool" || sources[1].MachinePoolID != secondPool.ID {
		t.Fatalf("machine pool sources after name swap = %+v", sources)
	}
	derived, err := store.Execution().CreateAgentConfig(ctx, executionstore.CreateAgentConfigInput{
		ProjectID:         testProjectID,
		ConfiguredModelID: config.ConfiguredModelID, CompiledDefinition: config.CompiledDefinition,
		EffectiveDefinitionHash: config.EffectiveDefinitionHash,
	})
	require.NoError(t, err, "create source-less config")
	child, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID: testProjectID, CurrentConfigID: derived.ID,
	})
	require.NoError(t, err, "create source-less agent")
	sources, err = store.Execution().ListMachinePoolSources(ctx, testProjectID, child.ID, derived.ID)
	require.NoError(t, err, "list source-less machine pool sources")
	if len(sources) != 2 ||
		sources[0].MachinePoolName != "Second Pool" || sources[0].MachinePoolID != firstPool.ID ||
		sources[1].MachinePoolName != "First Pool" || sources[1].MachinePoolID != secondPool.ID {
		t.Fatalf("source-less machine pool sources after name swap = %+v", sources)
	}
}

//nolint:tparallel // rollback checks must finish before the parent changes the pool configuration
func TestCreatePoolMachineUsesCurrentSourceWhilePoolRemainsConfigured(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 6, 15, 9, 0, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-pool-machine-config@example.com",
		"Agent Pool Machine Config")

	capturedPool := createLaunchTestMachinePool(t, ctx, store, "Captured Pool", "test.provider",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"captured"}`)}, 2,
		now)
	mustGrantMachinePool(t, ctx, store, capturedPool.ID, "idem-agent-pool-machine-captured-grant")
	capturedConfig := mustCreateAgentConfigFromYAML(
		t,
		ctx,
		store,
		agentPoolMachineConfigYAMLWithDefaultMachineFields(capturedPool.Name, 2, `
    cwd: /captured
    description: Captured source
    machine_provider_options_overlay:
      startup_script: captured
`),
	)
	currentConfig := mustCreateAgentConfigFromYAML(
		t,
		ctx,
		store,
		agentPoolMachineConfigYAMLWithDefaultMachineFields(capturedPool.Name, 1, `
    cwd: /current
    description: Current source
    machine_provider_options_overlay:
      startup_script: current
`),
	)
	removedConfig := mustCreateAgentConfigFromYAML(t, ctx, store, testAgentConfigYAML())
	agent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: capturedConfig.ID})
	require.NoError(t, err, "create agent")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	toolCalls := createPoolMachineToolCalls(
		t,
		ctx,
		store,
		agent.ID,
		user.ID,
		capturedConfig.ID,
		lock,
		"captured-config",
		[]poolMachineToolCallSpec{
			{Label: "create", Name: "create_machine", Input: json.RawMessage(`{}`)},
			{Label: "rollback", Name: "create_machine", Input: json.RawMessage(`{}`)},
			{Label: "stale", Name: "create_machine", Input: json.RawMessage(`{}`)},
		},
	)
	activateAgentConfigForPoolMachineTest(t, ctx, store, agent.ID, currentConfig.ID,
		"pool-machine-current-config-change")
	currentAgent, err := store.Execution().GetAgentInProject(ctx, testProjectID, agent.ID)
	require.NoError(t, err, "load current-config agent")
	require.Equal(t, currentConfig.ID, currentAgent.CurrentConfigID, "agent current config")
	t.Run("rolls back command mutation when completion building fails", func(t *testing.T) {
		rollbackErr := errors.New("completion builder failed")
		var rolledBackResult executionstore.CreatePoolMachineResult
		_, err := store.Execution().ExecuteToolCall(
			ctx,
			executionstore.ExecuteToolCallInput{
				ProjectID:     testProjectID,
				AgentID:       agent.ID,
				ToolCallID:    toolCalls["rollback"],
				RuntimeLockID: lock.ID,
			},
			func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
				return executionstore.CreatePoolMachineForToolCall(
					executionstore.CreatePoolMachineInput{MachinePoolID: capturedPool.ID},
					func(result executionstore.CreatePoolMachineResult) (executionstore.ToolCallCompletionInput, error) {
						rolledBackResult = result
						return executionstore.ToolCallCompletionInput{}, rollbackErr
					},
				), nil
			},
		)
		require.ErrorIs(t, err, rollbackErr, "create pool machine completion error = %v, want %v", err, rollbackErr)
		require.True(t, rolledBackResult.Created, "pool machine mutation result = %+v, want created before rollback",
			rolledBackResult)
		_, err = store.Execution().GetMachine(ctx, testOrgID, rolledBackResult.Machine.Machine.ID)
		require.True(t, storeerr.IsNotFound(err), "load rolled-back pool machine error = %v, want not found", err)
		rolledBackToolCall, err := store.Execution().GetToolCall(ctx, testProjectID, agent.ID, toolCalls["rollback"])
		require.NoError(t, err, "load rolled-back tool call")
		require.Equal(t, executionstore.ToolCallStateReady, rolledBackToolCall.State, "rolled-back tool call state/runtime")
		require.Equal(t, uuid.Nil, rolledBackToolCall.RuntimeLockID, "rolled-back tool call state/runtime")
		var rolledBackResultCount int
		require.NoError(t, store.pool.QueryRow(ctx, `SELECT count(*) FROM tool_call_results WHERE tool_call_id = $1`,
			toolCalls["rollback"]).Scan(&rolledBackResultCount), "count rolled-back tool results")
		require.Equal(t, 0, rolledBackResultCount, "rolled-back tool results")
	})
	createTransaction := executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       agent.ID,
		ToolCallID:    toolCalls["create"],
		RuntimeLockID: lock.ID,
	}
	createInput := executionstore.CreatePoolMachineInput{MachinePoolID: capturedPool.ID}
	result, err := createPoolMachineForTest(ctx, store, createTransaction, createInput)
	require.NoError(t, err, "create pool machine after config change")
	if result.Machine.Binding.Cwd != "/current" || result.Machine.Binding.Description != "Current source" {
		t.Fatalf("created machine binding = %+v, want current source configuration", result.Machine.Binding)
	}
	require.True(t, sameJSON(
		result.Machine.Machine.ProviderOptions,
		json.RawMessage(`{"image":"captured","startup_script":"current"}`),
	), "created machine provider options = %s, want current provisioning", result.Machine.Machine.ProviderOptions)
	staleTransaction := executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       agent.ID,
		ToolCallID:    toolCalls["stale"],
		RuntimeLockID: lock.ID,
	}
	staleInput := executionstore.CreatePoolMachineInput{MachinePoolID: capturedPool.ID}
	if _, err := createPoolMachineForTest(
		ctx, store, staleTransaction, staleInput,
	); !errors.Is(err, storeerr.ErrStateTransitionConflict) || err.Error() != `this agent's machine limit for `+
		`machine pool "Captured Pool" is 1 and it already has 1; use list_machines to see them and `+
		`delete_machine to free a slot (a machine counts until its deletion finishes)` {
		t.Fatalf("stale create after lower max_machines error = %v, want agent machine limit conflict", err)
	}
	activateAgentConfigForPoolMachineTest(t, ctx, store, agent.ID, removedConfig.ID,
		"pool-machine-removed-config-change")
	if _, err := createPoolMachineForTest(ctx, store, staleTransaction,
		staleInput); !errors.Is(err, storeerr.ErrStateTransitionConflict) ||
		!strings.Contains(err.Error(), "machine pool is no longer configured") {
		t.Fatalf("stale create after pool source removal error = %v, want source removal conflict", err)
	}
}

func TestLaunchAndCreatePoolMachineAfterEnvironmentSecretDeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "deleted_machine_secret")
	store := newIntegrationStore(fixture.Store.pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "deleted-machine-secret@example.com", "Secret Tester")
	secret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "deleted-machine-env",
		Material:       secrets.GenericMaterial{Value: "secret-value"},
		Actor:          userPrincipal(user.ID),
	})
	require.NoError(t, err, "create secret")
	secretRef := secretPublicIDForTest(t, secret.ID)
	machinePool := createLaunchTestMachinePool(t, ctx, store, "Deleted Secret Pool", "test.provider",
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineEnv:             json.RawMessage(`{"PLAIN":"plain"}`),
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"test"}`),
		}, 2, fixture.Now)
	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, projectGrantInputWithDefaultMachineOverlayForTest(
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID: testOrgID, ProjectID: testProjectID, MachinePoolID: machinePool.ID,
		},
		defaultMachineOverlayFieldsForTest{
			DefaultMachineSecretEnvOverlay: json.RawMessage(`{"GRANT_SECRET":"` + secret.ID.String() + `"}`),
		},
	))
	require.NoError(t, err, "grant machine pool")
	machine, err := store.Execution().GetMachine(ctx, testOrgID, fixture.MachineID)
	require.NoError(t, err, "get explicit machine")
	config := mustCreateAgentConfigFromYAML(t, ctx, store, fmt.Sprintf(`
instruction: Use machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_name: %q
    secret_env_overlay:
      AGENT_SECRET: %s
  - machine_pool_name: %q
    max_machines: 2
    initial_num_machines: 1
    secret_env_overlay:
      AGENT_SECRET: %s
tools:
  create_machine:
    type: built_in
`, machine.DisplayName, secretRef, machinePool.Name, secretRef))
	_, err = store.Secrets().DeleteSecret(ctx, secretstore.DeleteSecretInput{
		OrgID: testOrgID, SecretID: secret.ID, Actor: userPrincipal(user.ID),
	})
	require.NoError(t, err, "delete environment secret")
	require.ErrorIs(t, store.Execution().ValidateAgentConfigMachineSources(ctx, testProjectID,
		config.CompiledDefinition, config.EffectiveDefinitionHash,
	), storeerr.ErrNotFound, "validate new config with deleted secret")
	launch, err := store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: testProjectID, AgentConfigID: config.ID, LaunchedBy: userPrincipal(user.ID),
	})
	require.NoError(t, err, "launch saved config after secret deletion")
	require.Len(t, launch.MachineBindings, 2, "launch did not create explicit and pool bindings: %+v", launch)
	require.Len(t, launch.ProvisionMachineIDs, 1, "launch did not create explicit and pool bindings: %+v", launch)
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, launch.Agent.ID,
		testWorkerProcessID, testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire agent runtime")
	toolCalls := createPoolMachineToolCalls(t, ctx, store, launch.Agent.ID, user.ID, config.ID, lock, "deleted_secret",
		[]poolMachineToolCallSpec{{Label: "create", Name: "create_machine", Input: json.RawMessage(`{}`)}})
	created, err := createPoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID, AgentID: launch.Agent.ID, ToolCallID: toolCalls["create"], RuntimeLockID: lock.ID,
	}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	require.NoError(t, err, "agent creates additional machine after secret deletion")
	for _, machineID := range []uuid.UUID{launch.ProvisionMachineIDs[0], created.Machine.Machine.ID} {
		claim, found, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID, machineID)
		require.NoError(t, err, "claim machine %s", machineID)
		require.True(t, found, "claim machine %s", machineID)
		env, err := store.Execution().ResolvePoolMachineProvisioningEnv(ctx, claim)
		require.NoError(t, err, "resolve provisioning environment")
		require.Len(t, env, 1, "provisioning environment")
		require.Equal(t, "plain", env["PLAIN"], "provisioning environment")
	}
}

func TestCreatePoolMachineUsesResolvedConfigAndCwd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-pool-machine-resolved@example.com",
		"Agent Pool Machine Resolved")

	projectSecret, _, err := store.Secrets().CreateSecret(ctx, secretstore.CreateSecretInput{
		OrgID:          testOrgID,
		OwnerKind:      secretstore.SecretOwnerProject,
		OwnerProjectID: testProjectID,
		Name:           "pool-machine-update",
		Material:       secrets.GenericMaterial{Value: "secret-value"},
		Actor:          userPrincipal(user.ID),
	})
	require.NoError(t, err, "create pool machine update secret")
	machinePool, err := store.Execution().CreateMachinePool(
		ctx,
		completeMachinePoolCreateInputForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:            testOrgID,
				Name:             "Resolved Pool",
				Provider:         "test.provider",
				DefaultCwd:       "/pool",
				MaxTotalMachines: 3,
			},
			storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             4,
				DefaultMachineMemoryMB:        8192,
				DefaultMachineEnv:             json.RawMessage(`{"POOL":"base","SHARED":"pool","REMOVE":"pool"}`),
				DefaultMachineProviderOptions: json.RawMessage(`{"image":"pool","pool_only":"pool"}`),
			},
		)),
	)

	require.NoError(t, err, "create machine pool")
	_, err = store.Execution().CreateProjectMachinePoolGrant(ctx, projectGrantInputWithDefaultMachineOverlayForTest(
		executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachinePoolID:  machinePool.ID,
			DefaultCwd:     "/grant",
			IdempotencyKey: "idem-agent-pool-machine-resolved-grant",
		},
		defaultMachineOverlayFieldsForTest{
			DefaultMachineMemoryMB:               new(4096),
			DefaultMachineEnvOverlay:             json.RawMessage(`{"GRANT":"one","SHARED":"grant","REMOVE":null}`),
			DefaultMachineProviderOptionsOverlay: json.RawMessage(`{"image":"grant","grant_only":"grant"}`),
		},
	))
	require.NoError(t, err, "create pool grant")
	config := mustCreateAgentConfigFromYAML(
		t,
		ctx,
		store,
		agentPoolMachineConfigYAMLWithDefaultMachineFields(machinePool.Name, 2, `
    machine_cpu: 2
    env_overlay:
      AGENT: agent
      SHARED: agent
    machine_provider_options_overlay:
      image: agent
      agent_only: agent
`),
	)
	agent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: config.ID})
	require.NoError(t, err, "create agent")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	toolCalls := createPoolMachineToolCalls(t, ctx, store, agent.ID, user.ID, config.ID, lock, "resolved",
		[]poolMachineToolCallSpec{{Label: "create", Name: "create_machine", Input: json.RawMessage(`{}`)}})
	sources, err := store.Execution().ListMachinePoolSources(ctx, testProjectID, agent.ID, config.ID)
	require.NoError(t, err, "list machine pool sources")
	require.Len(t, sources, 1, "machine pool sources")

	var statements []string
	tracedConfig := pool.Config()
	tracedConfig.ConnConfig.Tracer = &integrationdb.QueryTrace{OnQuery: func(sql string) {
		statements = append(statements, sql)
	}}
	traced, err := pgxpool.NewWithConfig(ctx, tracedConfig)
	require.NoError(t, err)
	defer traced.Close()
	tracedStore := newIntegrationStore(traced, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	create := func() (executionstore.CreatePoolMachineResult, error) {
		return createPoolMachineForTest(ctx, tracedStore, executionstore.ExecuteToolCallInput{
			ProjectID: testProjectID, AgentID: agent.ID, ToolCallID: toolCalls["create"], RuntimeLockID: lock.ID,
		}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	}
	_, err = pool.Exec(ctx, `INSERT INTO org_resource_limit_overrides(org_id,max_live_machines_per_org) VALUES($1,0)`,
		testOrgID)
	require.NoError(t, err)
	_, err = create()
	require.EqualError(t, err, "live machines limit of 0 reached: resource conflict")
	for _, table := range []string{"machines", "project_machine_grants", "agent_machine_bindings"} {
		var count int
		require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&count))
		require.Zero(t, count, table)
	}
	_, err = pool.Exec(ctx, "DELETE FROM org_resource_limit_overrides WHERE org_id=$1", testOrgID)
	require.NoError(t, err)
	statements = nil
	created, err := create()
	require.NoError(t, err, "create pool machine")
	assertMachineQuotaTail(t, statements)
	require.Equal(t, "", created.Machine.Binding.Cwd, "created binding cwd")
	require.Equal(t, "/grant", created.Machine.Machine.Cwd, "created machine cwd")
	require.True(t, sameJSON(created.Machine.Binding.Metadata, json.RawMessage(`{}`)),
		"created binding metadata = %s, want empty object", created.Machine.Binding.Metadata)
	require.True(t, sameJSON(created.Machine.Binding.EnvOverlay, json.RawMessage(`{"AGENT":"agent","SHARED":"agent"}`)),
		"created binding env overlay = %s", created.Machine.Binding.EnvOverlay)
	requireMachineProvisioningForTest(
		t,
		machineProvisioningFromRecordForTest(t, created.Machine.Machine),
		testMachineProvisioning(t, 2, 4096, map[string]any{
			"image": "agent", "pool_only": "pool", "grant_only": "grant", "agent_only": "agent",
		}),
	)
	requireMachineEnvironmentForTest(t, machineEnvironmentFromRecordForTest(t, created.Machine.Machine),
		executionstore.MachineEnvironment{Env: map[string]string{"POOL": "base", "GRANT": "one", "SHARED": "grant"}})
	cwd := "/mutated"
	env := json.RawMessage(`{"MUTATED":"true"}`)
	secretEnv := json.RawMessage(`{"MUTATED_SECRET":"` + projectSecret.ID.String() + `"}`)
	updated, err := store.Execution().UpdateMachine(ctx, executionstore.UpdateMachineInput{
		OrgID:     testOrgID,
		MachineID: created.Machine.Machine.ID,
		Cwd:       &cwd,
		Env:       &env,
		SecretEnv: &secretEnv,
	})
	require.NoError(t, err, "mutate pool machine execution defaults")
	if updated.Cwd != cwd || !sameJSON(updated.Env, env) || !sameJSON(updated.SecretEnv, secretEnv) {
		t.Fatalf("mutated pool machine execution defaults = %q, %s, %s", updated.Cwd, updated.Env, updated.SecretEnv)
	}
}

func TestCreatePoolMachinePersistsProviderIntentWithoutExternalResolution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	providers := &externalMachinePoolProviders{}
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(providers))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-pool-machine-intent@example.com",
		"Agent Pool Machine Intent")

	maxCPU := 2
	machinePool, err := store.Execution().CreateMachinePool(ctx, completeMachinePoolCreateInputForTest(
		t,
		ctx,
		store,
		storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:              testOrgID,
				Name:               "Provider Intent Pool",
				Provider:           "external",
				MaxTotalMachines:   2,
				MaxTotalCPU:        &maxCPU,
				MaxTotalMemoryMB:   new(2048),
				MaxMachineCPU:      &maxCPU,
				MaxMachineMemoryMB: new(2048),
			},
			storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        1024,
				DefaultMachineProviderOptions: json.RawMessage(`{"snapshot":"configured"}`),
			},
		),
	))
	require.NoError(t, err, "create machine pool")
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-agent-pool-machine-intent-grant")
	config := mustCreateAgentConfigFromYAML(t, ctx, store, agentPoolMachineConfigYAML(machinePool.Name, 1))
	agent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: config.ID})
	require.NoError(t, err, "create agent")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	toolCalls := createPoolMachineToolCalls(t, ctx, store, agent.ID, user.ID, config.ID, lock, "intent",
		[]poolMachineToolCallSpec{{Label: "create", Name: "create_machine", Input: json.RawMessage(`{}`)}})
	created, err := createPoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       agent.ID,
		ToolCallID:    toolCalls["create"],
		RuntimeLockID: lock.ID,
	}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	require.NoError(t, err, "create pool machine")
	require.Nil(t, created.Machine.Machine.CPU, "provider-owned resources were persisted before preparation")
	require.Nil(t, created.Machine.Machine.MemoryMB, "provider-owned resources were persisted before preparation")
	require.NotEqual(t, 0, providers.calls, "provider intent builder was not called")
	for _, update := range []string{
		"id = uuidv7()",
		"org_id = uuidv7()",
		"source_kind = 'byo'",
		"machine_pool_id = NULL",
		"provider = provider || '.changed'",
		`provider_options = '{"changed":true}'::jsonb`,
	} {
		_, err := pool.Exec(ctx, fmt.Sprintf("UPDATE machines SET %s WHERE org_id = $1 AND id = $2", update), testOrgID,
			created.Machine.Machine.ID)
		require.True(t, isPgCode(err, "25006"), "update machine with %q error = %v, want SQLSTATE 25006", update, err)
	}
	_, err = pool.Exec(ctx, `UPDATE machines SET cpu = 2, memory_mb = 2048 WHERE org_id = $1 AND id = $2`, testOrgID,
		created.Machine.Machine.ID)
	require.NoError(t, err, "persist provider facts once")
	if _, err := pool.Exec(
		ctx,
		`UPDATE machines SET cpu = 4, memory_mb = 4096 WHERE org_id = $1 AND id = $2`,
		testOrgID,
		created.Machine.Machine.ID,
	); err == nil || !strings.Contains(err.Error(), "provisioning columns are immutable") {
		t.Fatalf("rewrite provider facts error = %v, want immutable provisioning columns", err)
	}
}

func TestCreatePoolMachineUsesDefaultPoolSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-pool-machine-default@example.com",
		"Agent Pool Machine Default")

	defaultPool := createDefaultMachinePoolForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Provider:         "test.provider",
			DefaultCwd:       "/pool",
			MaxTotalMachines: 3,
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             2,
			DefaultMachineMemoryMB:        2048,
			DefaultMachineEnv:             json.RawMessage(`{"POOL":"base","SHARED":"pool"}`),
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"default","pool_only":"pool"}`),
		},
	))
	require.NoError(t, provisionDefaultMachinePoolGrantsForProject(ctx, store, testOrgID,
		testProjectID), "create default pool grant")
	config := mustCreateAgentConfigFromYAML(t, ctx, store, `
instruction: Use default pool machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+defaultPool.Name+`
    max_machines: 2
    initial_num_machines: 0
    cwd: /agent
    description: Cluster pool tool machine
    machine_cpu: 1
    machine_memory_mb: 1024
    env_overlay:
      AGENT: "yes"
    machine_provider_options_overlay:
      startup_script: echo ready
tools:
  create_machine: {}
`)
	agent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: config.ID})
	require.NoError(t, err, "create agent")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	toolCalls := createPoolMachineToolCalls(t, ctx, store, agent.ID, user.ID, config.ID, lock, "default",
		[]poolMachineToolCallSpec{{Label: "create", Name: "create_machine", Input: json.RawMessage(`{}`)}})
	sources, err := store.Execution().ListMachinePoolSources(ctx, testProjectID, agent.ID, config.ID)
	require.NoError(t, err, "list machine pool sources")
	require.Len(t, sources, 1, "default pool sources")
	require.Equal(t, defaultPool.ID, sources[0].MachinePoolID, "default pool sources")
	require.Equal(t, defaultPool.Name, sources[0].MachinePoolName, "default pool sources")
	require.Equal(t, "Cluster pool tool machine", sources[0].Description, "default pool sources")
	created, err := createPoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       agent.ID,
		ToolCallID:    toolCalls["create"],
		RuntimeLockID: lock.ID,
	}, executionstore.CreatePoolMachineInput{MachinePoolID: defaultPool.ID})
	require.NoError(t, err, "create default pool machine")
	require.Equal(t, defaultPool.ID, created.Machine.Machine.MachinePoolID, "created machine pool")
	require.Equal(t, "/agent", created.Machine.Binding.Cwd, "created binding cwd")
	require.Equal(t, "/pool", created.Machine.Machine.Cwd, "created machine cwd")
	require.True(t, sameJSON(created.Machine.Binding.EnvOverlay, json.RawMessage(`{"AGENT":"yes"}`)),
		"created binding env overlay = %s", created.Machine.Binding.EnvOverlay)
	requireMachineProvisioningForTest(
		t,
		machineProvisioningFromRecordForTest(t, created.Machine.Machine),
		testMachineProvisioning(t, 1, 1024, map[string]any{
			"image": "default", "pool_only": "pool", "startup_script": "echo ready",
		}),
	)
	requireMachineEnvironmentForTest(t, machineEnvironmentFromRecordForTest(t, created.Machine.Machine),
		executionstore.MachineEnvironment{Env: map[string]string{"POOL": "base", "SHARED": "pool"}})
}

func TestCreatePoolMachineRejectsResourceCapacity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-pool-machine-capacity@example.com",
		"Agent Pool Machine Capacity")

	maxCPU := 2
	machinePool, err := store.Execution().CreateMachinePool(
		ctx,
		completeMachinePoolCreateInputForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:            testOrgID,
				Name:             "Capacity Pool",
				Provider:         "test.provider",
				MaxTotalMachines: 5,
				MaxTotalCPU:      new(maxCPU),
				MaxMachineCPU:    new(maxCPU),
			},
			storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             2,
				DefaultMachineProviderOptions: json.RawMessage(`{"image":"capacity"}`),
			},
		)),
	)

	require.NoError(t, err, "create machine pool")
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-agent-pool-machine-capacity-grant")
	config := mustCreateAgentConfigFromYAML(t, ctx, store, agentPoolMachineConfigYAML(machinePool.Name, 2))
	agent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: config.ID})
	require.NoError(t, err, "create agent")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	toolCalls := createPoolMachineToolCalls(
		t,
		ctx,
		store,
		agent.ID,
		user.ID,
		config.ID,
		lock,
		"capacity",
		[]poolMachineToolCallSpec{
			{Label: "first", Name: "create_machine", Input: json.RawMessage(`{}`)},
			{Label: "second", Name: "create_machine", Input: json.RawMessage(`{}`)},
		},
	)
	_, err = createPoolMachineForTest(
		ctx, store, executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       agent.ID,
			ToolCallID:    toolCalls["first"],
			RuntimeLockID: lock.ID,
		}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	require.NoError(t, err, "create first pool machine")
	_, err = createPoolMachineForTest(
		ctx, store, executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       agent.ID,
			ToolCallID:    toolCalls["second"],
			RuntimeLockID: lock.ID,
		}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict,
		"second pool machine error = %v, want state transition conflict", err)
}

func TestZeroCapMachinePoolLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "zero-cap-pool-lifecycle@example.com",
		"Zero Cap Pool Lifecycle")

	machinePool, err := store.Execution().CreateMachinePool(
		ctx,
		completeMachinePoolCreateInputForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:            testOrgID,
				Name:             "Zero Cap Lifecycle Pool",
				Provider:         "test.provider",
				MaxTotalMachines: 0,
			},
			storagefixture.DefaultMachineFields{
				DefaultMachineCPU:             1,
				DefaultMachineMemoryMB:        1024,
				DefaultMachineProviderOptions: json.RawMessage(`{"image":"zero-cap"}`),
			},
		)),
	)
	require.NoError(t, err, "create zero-cap machine pool")
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-zero-cap-lifecycle-grant")
	countPoolMachines := func(label string, want int) {
		t.Helper()
		var machines int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*)::int FROM machines WHERE org_id = $1 AND machine_pool_id = $2`, testOrgID,
			machinePool.ID).Scan(&machines), "%s: count pool machines", label)
		require.Equal(t, want, machines, "%s", label)
	}

	initialMachinesYAML := `
instruction: Launch a pool machine immediately.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: ` + machinePool.Name + `
    max_machines: 2
    initial_num_machines: 1
tools:
  run_command: {}
`
	compiled := mustCompileAgentYAMLWithMachineSourceResolvers(t, ctx, store, initialMachinesYAML)
	require.NoError(t, store.Execution().ValidateAgentConfigMachineSources(ctx, testProjectID,
		json.RawMessage(compiled.CanonicalJSON), compiled.Hash), "validate config against the zero-cap pool")
	initialMachinesProfile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "zero-cap-initial-machines",
		"Zero Cap Initial Machines", initialMachinesYAML)

	_, err = store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      testProjectID,
		ProfileID:      initialMachinesProfile.ID,
		AgentConfigID:  initialMachinesProfile.CurrentConfigID,
		LaunchedBy:     userPrincipal(user.ID),
		IdempotencyKey: "idem-zero-cap-initial-machines-launch",
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "zero-cap launch error")
	var launchedAgents int
	if err := pool.QueryRow(
		ctx,
		`SELECT count(*)::int FROM agents WHERE project_id = $1 AND idempotency_key = 'idem-zero-cap-initial-machines-launch'`,
		testProjectID,
	).Scan(&launchedAgents); err != nil {
		t.Fatalf("count rolled back agents: %v", err)
	}
	require.Equal(t, 0, launchedAgents, "rolled back zero-cap launch left")
	countPoolMachines("after rolled back launch", 0)

	toolMachinesProfile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "zero-cap-tool-machines",
		"Zero Cap Tool Machines", agentPoolMachineConfigYAML(machinePool.Name, 2))
	launched := mustLaunchAgent(t, ctx, store, toolMachinesProfile.ID, toolMachinesProfile.CurrentConfigID, user.ID,
		"idem-zero-cap-tool-machines-launch")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, launched.Agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	toolCalls := createPoolMachineToolCalls(
		t,
		ctx,
		store,
		launched.Agent.ID,
		user.ID,
		toolMachinesProfile.CurrentConfigID,
		lock,
		"zero-cap",
		[]poolMachineToolCallSpec{
			{Label: "blocked", Name: "create_machine", Input: json.RawMessage(`{}`)},
			{Label: "allowed", Name: "create_machine", Input: json.RawMessage(`{}`)},
		},
	)

	_, err = createPoolMachineForTest(
		ctx, store, executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       launched.Agent.ID,
			ToolCallID:    toolCalls["blocked"],
			RuntimeLockID: lock.ID,
		}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "zero-cap create_machine error")
	countPoolMachines("after refused create_machine", 0)

	_, err = pool.Exec(ctx,
		`UPDATE machine_pools SET max_total_machines = 1, updated_at = now() WHERE org_id = $1 AND id = $2`, testOrgID,
		machinePool.ID)
	require.NoError(t, err, "raise machine pool budget")
	created, err := createPoolMachineForTest(
		ctx, store, executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       launched.Agent.ID,
			ToolCallID:    toolCalls["allowed"],
			RuntimeLockID: lock.ID,
		}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	require.NoError(t, err, "create pool machine after raising the budget")
	require.Equal(t, machinePool.ID, created.Machine.Machine.MachinePoolID, "created machine pool")
	countPoolMachines("after raised budget", 1)
}

func TestCreatePoolMachineReplayMaxAndDeleteLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-pool-machine-lifecycle@example.com",
		"Agent Pool Machine Lifecycle")

	machinePool := createLaunchTestMachinePool(t, ctx, store, "Lifecycle Pool", "test.provider",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"lifecycle"}`)}, 3,
		now)
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-agent-pool-machine-lifecycle-grant")
	config := mustCreateAgentConfigFromYAML(t, ctx, store, agentPoolMachineConfigYAML(machinePool.Name, 1))
	agent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: config.ID})
	require.NoError(t, err, "create agent")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	toolCalls := createPoolMachineToolCalls(
		t,
		ctx,
		store,
		agent.ID,
		user.ID,
		config.ID,
		lock,
		"lifecycle",
		[]poolMachineToolCallSpec{
			{Label: "create", Name: "create_machine", Input: json.RawMessage(`{}`)},
			{Label: "create_second", Name: "create_machine", Input: json.RawMessage(`{}`)},
			{Label: "delete", Name: "delete_machine", Input: json.RawMessage(`{}`)},
			{Label: "replacement", Name: "create_machine", Input: json.RawMessage(`{}`)},
		},
	)
	createTransaction := executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       agent.ID,
		ToolCallID:    toolCalls["create"],
		RuntimeLockID: lock.ID,
	}
	createInput := executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID}
	created, err := createPoolMachineForTest(ctx, store, createTransaction, createInput)
	require.NoError(t, err, "create pool machine")
	if !created.Created || created.Machine.Binding.State != "attached" ||
		created.Machine.Machine.LifecycleState != "provisioning" {
		t.Fatalf("created machine result = %+v", created)
	}
	require.Equal(t, executionstore.MachineBindingKindPool, created.Machine.Binding.BindingKind,
		"created machine binding kind")
	require.Equal(t, createTransaction.ToolCallID, created.Machine.Binding.CreateToolCallID,
		"created machine binding create tool call")
	require.Equal(t, uuid.Nil, created.Machine.Binding.DeleteToolCallID, "created machine binding delete tool call")
	require.Equal(t, "", created.Machine.Machine.IdempotencyKey, "created machine idempotency key")
	var generatedGrantIdempotencyKey string
	var generatedGrantMetadata json.RawMessage
	generatedGrant := getProjectMachineGrantByMachineForTest(t, ctx, store, testOrgID, testProjectID,
		created.Machine.Machine.ID)
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT coalesce(idempotency_key, ''), metadata FROM project_machine_grants WHERE project_id = $1 AND id = $2`,
		testProjectID, generatedGrant.ID).
		Scan(&generatedGrantIdempotencyKey, &generatedGrantMetadata), "load generated grant fields")
	require.Equal(t, "", generatedGrantIdempotencyKey, "generated grant idempotency key")
	require.True(t, sameJSON(generatedGrantMetadata, json.RawMessage(`{}`)),
		"generated grant metadata = %s, want empty object", generatedGrantMetadata)
	replayed, err := createPoolMachineForTest(ctx, store, createTransaction, createInput)
	require.NoError(t, err, "replay create pool machine")
	if replayed.Created || replayed.Machine.Machine.ID != created.Machine.Machine.ID ||
		replayed.Machine.Binding.ID != created.Machine.Binding.ID {
		t.Fatalf("replay result = %+v, want same machine/binding as %+v", replayed, created)
	}
	require.Equal(t, createTransaction.ToolCallID, replayed.Machine.Binding.CreateToolCallID,
		"replayed machine binding create tool call")
	_, err = createPoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       agent.ID,
		ToolCallID:    toolCalls["create_second"],
		RuntimeLockID: lock.ID,
	}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "second pool machine error")
	sources, err := store.Execution().ListMachinePoolSources(ctx, testProjectID, agent.ID, config.ID)
	require.NoError(t, err, "list machine pool sources")
	require.Len(t, sources, 1, "pool source status")
	deleted, err := deletePoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       agent.ID,
		ToolCallID:    toolCalls["delete"],
		RuntimeLockID: lock.ID,
	}, executionstore.DeletePoolMachineInput{MachineID: created.Machine.Binding.MachineID})
	require.NoError(t, err, "delete pool machine")
	if deleted.Machine.LifecycleState != "deleting" || deleted.Machine.LifecycleReasonCode != "machine_tool_delete" {
		t.Fatalf("deleted machine = %+v", deleted.Machine)
	}
	require.Equal(t, createTransaction.ToolCallID, deleted.Binding.CreateToolCallID, "delete binding create tool call id")
	require.Equal(t, toolCalls["delete"], deleted.Binding.DeleteToolCallID, "delete binding delete tool call id")
	var bindingMetadata map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(deleted.Binding.Metadata, &bindingMetadata), "decode delete metadata")
	_, ok := bindingMetadata["delete_tool_call_id"]
	require.False(t, ok, "delete metadata still has delete_tool_call_id: %s", deleted.Binding.Metadata)
	replayedDelete, err := deletePoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       agent.ID,
		ToolCallID:    toolCalls["delete"],
		RuntimeLockID: lock.ID,
	}, executionstore.DeletePoolMachineInput{MachineID: created.Machine.Binding.MachineID})
	require.NoError(t, err, "replay delete pool machine")
	if replayedDelete.Binding.ID != deleted.Binding.ID ||
		replayedDelete.Binding.DeleteToolCallID != deleted.Binding.DeleteToolCallID {
		t.Fatalf("replayed delete = %+v, want binding %+v", replayedDelete, deleted.Binding)
	}
	replayedCreateAfterDelete, err := createPoolMachineForTest(ctx, store, createTransaction, createInput)
	require.NoError(t, err, "replay create pool machine after delete")
	require.False(t, replayedCreateAfterDelete.Created,
		"replay create after delete = %+v, want same machine/binding as %+v", replayedCreateAfterDelete, created)
	require.Equal(t, created.Machine.Machine.ID, replayedCreateAfterDelete.Machine.Machine.ID,
		"replay create after delete = %+v, want same machine/binding as %+v", replayedCreateAfterDelete, created)
	require.Equal(t, created.Machine.Binding.ID, replayedCreateAfterDelete.Machine.Binding.ID,
		"replay create after delete = %+v, want same machine/binding as %+v", replayedCreateAfterDelete, created)
	require.Equal(t, createTransaction.ToolCallID, replayedCreateAfterDelete.Machine.Binding.CreateToolCallID,
		"replay create after delete binding tool calls")
	require.Equal(t, toolCalls["delete"], replayedCreateAfterDelete.Machine.Binding.DeleteToolCallID,
		"replay create after delete binding tool calls")
	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list cleanup")
	require.Len(t, cleanup, 1, "cleanup")
	require.Equal(t, created.Machine.Machine.ID, cleanup[0].Machine.ID, "cleanup")
	require.Empty(t, cleanup[0].ReasonCode, "cleanup")
	replacementTransaction := executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       agent.ID,
		ToolCallID:    toolCalls["replacement"],
		RuntimeLockID: lock.ID,
	}
	replacementInput := executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID}
	_, err = createPoolMachineForTest(ctx, store, replacementTransaction, replacementInput)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "replacement pool machine while deleting error")

	claimedDelete, ok, err := store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                created.Machine.Machine.ID,
		LifecycleReasonCode:      cleanup[0].ReasonCode,
		LifecycleReasonMessage:   cleanup[0].ReasonMessage,
		ExpectedLifecycleVersion: cleanup[0].Machine.LifecycleVersion,
	})
	require.NoError(t, err, "claim pool machine deletion ok")
	require.True(t, ok, "claim pool machine deletion ok")
	require.NoError(t, store.Execution().MarkMachineDeleteFailed(ctx, executionstore.MachineDeleteFailureInput{
		OrgID:                  testOrgID,
		MachineID:              created.Machine.Machine.ID,
		LifecycleReasonCode:    "provider_delete_error",
		LifecycleReasonMessage: "provider delete failed",
		RetryDelay:             10 * time.Minute,
		DeleteAttempt:          claimedDelete.Machine.DeleteAttempts,
	}), "mark machine delete failed")
	deleteFailed, err := store.Execution().GetMachine(ctx, testOrgID, created.Machine.Machine.ID)
	require.NoError(t, err, "get delete failed machine")
	require.Equal(t, executionstore.MachineLifecycleState("delete_failed"), deleteFailed.LifecycleState,
		"delete failed machine state")
	_, err = createPoolMachineForTest(ctx, store, replacementTransaction, replacementInput)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "replacement pool machine while delete_failed error")
}

func TestDeletePoolMachineAllowsFreshProvisioningMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-pool-machine-provisioning-delete@example.com",
		"Agent Pool Machine Provisioning Delete")

	machinePool := createLaunchTestMachinePool(
		t,
		ctx,
		store,
		"Provisioning Delete Pool",
		"test.provider",
		storagefixture.DefaultMachineFields{
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"provisioning-delete"}`),
		},
		3,
		now,
	)
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-agent-pool-machine-provisioning-delete-grant")
	config := mustCreateAgentConfigFromYAML(t, ctx, store, agentPoolMachineConfigYAML(machinePool.Name, 1))
	agent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: config.ID})
	require.NoError(t, err, "create agent")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	toolCalls := createPoolMachineToolCalls(
		t,
		ctx,
		store,
		agent.ID,
		user.ID,
		config.ID,
		lock,
		"provisioning-delete",
		[]poolMachineToolCallSpec{
			{Label: "create", Name: "create_machine", Input: json.RawMessage(`{}`)},
			{Label: "delete", Name: "delete_machine", Input: json.RawMessage(`{}`)},
		},
	)
	created, err := createPoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       agent.ID,
		ToolCallID:    toolCalls["create"],
		RuntimeLockID: lock.ID,
	}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	require.NoError(t, err, "create pool machine")
	require.Equal(t, int32(0), created.Machine.Machine.ProvisionAttempts, "created provisioning attempts")
	claim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID, created.Machine.Machine.ID)
	require.NoError(t, err, "claim pool machine for provisioning ok")
	require.True(t, ok, "claim pool machine for provisioning ok")
	claimed := claim.Machine
	require.Equal(t, executionstore.MachineLifecycleState("provisioning"), claimed.LifecycleState, "claimed machine state")
	deleted, err := deletePoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       agent.ID,
		ToolCallID:    toolCalls["delete"],
		RuntimeLockID: lock.ID,
	}, executionstore.DeletePoolMachineInput{MachineID: created.Machine.Binding.MachineID})
	require.NoError(t, err, "delete provisioning pool machine")
	if deleted.Machine.LifecycleState != "deleting" || deleted.Machine.LifecycleReasonCode != "machine_tool_delete" {
		t.Fatalf("deleted provisioning machine = %+v", deleted.Machine)
	}
	require.Error(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID, created.Machine.Machine.ID,
		"late-resource", "", claimed.ProvisionAttempts), "expected provisioning completion after delete to fail")
	current, err := store.Execution().GetMachine(ctx, testOrgID, created.Machine.Machine.ID)
	require.NoError(t, err, "get machine after rejected provisioning completion")
	if current.LifecycleState != "deleting" || current.ProviderResourceID != "" {
		t.Fatalf("machine after rejected provisioning completion = %+v", current)
	}
	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list cleanup after provisioning delete request")
	require.Len(t, cleanup, 1, "cleanup after provisioning delete request")
	require.Equal(t, created.Machine.Machine.ID, cleanup[0].Machine.ID, "cleanup after provisioning delete request")
	require.Empty(t, cleanup[0].ReasonCode, "cleanup after provisioning delete request")
}

func TestListMachinePoolSourcesIncludesZeroMaxPool(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 6, 15, 11, 0, 0, 0, time.UTC)

	machinePool := createLaunchTestMachinePool(t, ctx, store, "Zero Max Pool", "test.provider",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"zero"}`)}, 3, now)
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-agent-pool-machine-zero-grant")
	config := mustCreateAgentConfigFromYAML(t, ctx, store, agentPoolMachineConfigYAML(machinePool.Name, 0))
	agent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: config.ID})
	require.NoError(t, err, "create agent")
	sources, err := store.Execution().ListMachinePoolSources(ctx, testProjectID, agent.ID, config.ID)
	require.NoError(t, err, "list machine pool sources")
	require.Len(t, sources, 1, "zero max pool sources")
}

func TestPoolMachineToolsExcludeExplicitPoolBackedMachineSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-pool-machine-explicit@example.com",
		"Agent Pool Machine Explicit")

	machinePool := createLaunchTestMachinePool(t, ctx, store, "Explicit Source Pool", "test.provider",
		storagefixture.DefaultMachineFields{DefaultMachineProviderOptions: json.RawMessage(`{"image":"explicit"}`)}, 3,
		now)
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-agent-pool-machine-explicit-grant")
	poolConfig := mustCreateAgentConfigFromYAML(t, ctx, store, agentPoolMachineConfigYAML(machinePool.Name, 1))
	poolAgent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: poolConfig.ID})
	require.NoError(t, err, "create pool agent")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, poolAgent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	toolCalls := createPoolMachineToolCalls(
		t,
		ctx,
		store,
		poolAgent.ID,
		user.ID,
		poolConfig.ID,
		lock,
		"explicit",
		[]poolMachineToolCallSpec{
			{Label: "create", Name: "create_machine", Input: json.RawMessage(`{}`)},
			{Label: "delete", Name: "delete_machine", Input: json.RawMessage(`{}`)},
		},
	)
	created, err := createPoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       poolAgent.ID,
		ToolCallID:    toolCalls["create"],
		RuntimeLockID: lock.ID,
	}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	require.NoError(t, err, "create pool machine")
	claim, ok, err := store.Execution().ClaimPoolMachineForProvisioning(ctx, testOrgID, created.Machine.Machine.ID)
	require.NoError(t, err, "claim generated machine")
	require.True(t, ok, "claim generated machine")
	claimed := claim.Machine
	beginAndRecordPoolMachineProvisioningForTest(t, ctx, store, created.Machine.Machine.ID, claimed.ProvisionAttempts,
		"explicit-resource")
	require.NoError(t, store.Execution().CompletePoolMachineProvisioning(ctx, testOrgID, created.Machine.Machine.ID,
		"explicit-resource", "", claimed.ProvisionAttempts), "complete generated machine provisioning")
	generatedGrant := getProjectMachineGrantByMachineForTest(t, ctx, store, testOrgID, testProjectID,
		created.Machine.Machine.ID)
	explicitAgent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: poolConfig.ID})
	require.NoError(t, err, "create explicit-kind binding agent")
	explicitBinding, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               explicitAgent.ID,
			ProjectMachineGrantID: generatedGrant.ID,
			BindingKind:           executionstore.MachineBindingKindExplicit,
		},
	)
	require.NoError(t, err, "create explicit-kind pool-backed binding")
	explicitObservations, err := store.Execution().ListAgentMachineObservations(ctx, testProjectID, explicitAgent.ID)
	require.NoError(t, err, "list explicit pool-backed machine observations")
	if len(explicitObservations) != 1 || explicitObservations[0].MachineID != explicitBinding.MachineID ||
		explicitObservations[0].SourceKind != executionstore.MachineSourceKindPool ||
		explicitObservations[0].BindingKind != executionstore.MachineBindingKindExplicit {
		t.Fatalf("explicit pool-backed machine observations = %+v", explicitObservations)
	}
	listed, err := executionstore.IntegrationListPoolMachinesTx(ctx, store.q, testProjectID, explicitAgent.ID)
	require.NoError(t, err, "list pool machines for explicit agent")
	require.Len(t, listed, 0, "explicit pool-backed machine source should not list as pool tool machine")
	explicitLock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, explicitAgent.ID,
		testWorkerProcessID, testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire explicit agent runtime lock")
	explicitToolCalls := createPoolMachineToolCalls(t, ctx, store, explicitAgent.ID, user.ID, poolConfig.ID,
		explicitLock, "explicit-delete",
		[]poolMachineToolCallSpec{{Label: "delete", Name: "delete_machine", Input: json.RawMessage(`{}`)}})
	_, err = deletePoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       explicitAgent.ID,
		ToolCallID:    explicitToolCalls["delete"],
		RuntimeLockID: explicitLock.ID,
	}, executionstore.DeletePoolMachineInput{MachineID: explicitBinding.MachineID})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "delete explicit pool-backed machine as pool machine error")
	_, archivedMachines, err := store.Execution().ArchiveAgent(ctx, testProjectID, explicitAgent.ID,
		userPrincipal(user.ID))
	require.NoError(t, err, "archive explicit agent")
	require.Len(t, archivedMachines, 0, "explicit pool-backed binding acquired deletion ownership")
	afterArchive, err := store.Execution().GetMachine(ctx, testOrgID, created.Machine.Machine.ID)
	require.NoError(t, err, "load explicit pool-backed machine after archive")
	require.Equal(t, executionstore.MachineLifecycleState("active"), afterArchive.LifecycleState,
		"explicit pool-backed machine after archive = %+v", afterArchive)
	_, err = deletePoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       poolAgent.ID,
		ToolCallID:    toolCalls["delete"],
		RuntimeLockID: lock.ID,
	}, executionstore.DeletePoolMachineInput{MachineID: created.Machine.Binding.MachineID})
	require.NoError(t, err, "delete generated pool machine")
	cleanup, err := store.Execution().ListPoolMachinesForCleanup(ctx,
		executionstore.DefaultPoolMachineProvisionFailureLimit, 10)
	require.NoError(t, err, "list generated pool machine cleanup")
	require.Len(t, cleanup, 1, "pool-backed machine cleanup")
	require.Equal(t, created.Machine.Machine.ID, cleanup[0].Machine.ID, "pool-backed machine cleanup")
	require.Empty(t, cleanup[0].ReasonCode, "pool-backed machine cleanup")
	deleting, ok, err := store.Execution().ClaimPoolMachineDeletion(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                created.Machine.Machine.ID,
		LifecycleReasonCode:      cleanup[0].ReasonCode,
		LifecycleReasonMessage:   cleanup[0].ReasonMessage,
		ExpectedLifecycleVersion: cleanup[0].Machine.LifecycleVersion,
	})
	require.NoError(t, err, "claim generated pool machine deletion")
	require.True(t, ok, "claim generated pool machine deletion")
	require.NoError(t, store.Execution().CompletePoolMachineDeletion(ctx, testOrgID, created.Machine.Machine.ID,
		deleting.Machine.DeleteAttempts), "complete generated pool machine deletion")
	deletedMachine, err := store.Execution().GetMachine(ctx, testOrgID, created.Machine.Machine.ID)
	require.NoError(t, err, "load deleted pool-backed machine")
	if deletedMachine.LifecycleState != executionstore.MachineLifecycleStateDeleted || deletedMachine.DeletedAt == nil {
		t.Fatalf("deleted pool-backed machine = %+v", deletedMachine)
	}
	require.Equal(t, 0, countProjectMachineGrantsForMachineForTest(t, ctx, store, testOrgID, testProjectID,
		created.Machine.Machine.ID), "deleted pool-backed machine grants")
	poolObservations, err := store.Execution().ListAgentMachineObservations(ctx, testProjectID, poolAgent.ID)
	require.NoError(t, err, "list released pool machine observations")
	require.Len(t, poolObservations, 0, "released pool machine observations")
	releasedPoolObservation, err := executionstore.IntegrationGetAgentMachineObservationByMachineID(ctx, store.q,
		testProjectID, poolAgent.ID, created.Machine.Binding.MachineID)
	require.NoError(t, err, "inspect released pool machine")
	if releasedPoolObservation.SourceKind != executionstore.MachineSourceKindPool ||
		releasedPoolObservation.BindingKind != executionstore.MachineBindingKindPool ||
		releasedPoolObservation.BindingState != executionstore.AgentMachineBindingStateReleased ||
		releasedPoolObservation.ProjectGrantMissing ||
		releasedPoolObservation.MachinePoolName != machinePool.Name ||
		releasedPoolObservation.LifecycleState != executionstore.MachineLifecycleStateDeleted ||
		releasedPoolObservation.Executable {
		t.Fatalf("released pool machine observation = %+v", releasedPoolObservation)
	}
}

func TestCreatePoolMachineValidatesProviderPoolConfig(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)

	providers := &rejectingMachinePoolProviders{}
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(providers))
	now := time.Date(2026, 6, 16, 10, 30, 0, 0, time.UTC)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "agent-pool-machine-provider-validation@example.com",
		"Agent Pool Machine Provider Validation")

	machinePool := createLaunchTestMachinePool(
		t,
		ctx,
		store,
		"Create Tool Provider Validation Pool",
		"test.provider",
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"create-tool-provider-validation"}`),
		},
		1,
		now,
	)
	mustGrantMachinePool(t, ctx, store, machinePool.ID, "idem-create-tool-provider-validation-grant")
	poolConfig := mustCreateAgentConfigFromYAML(t, ctx, store, agentPoolMachineConfigYAML(machinePool.Name, 1))
	poolAgent, err := store.Execution().CreateAgentFixture(ctx,
		executionstore.AgentFixtureInput{ProjectID: testProjectID, CurrentConfigID: poolConfig.ID})
	require.NoError(t, err, "create pool agent")
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, poolAgent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	toolCalls := createPoolMachineToolCalls(t, ctx, store, poolAgent.ID, user.ID, poolConfig.ID, lock,
		"provider-validation",
		[]poolMachineToolCallSpec{{Label: "create", Name: "create_machine", Input: json.RawMessage(`{}`)}})

	providers.reject = true
	_, err = createPoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       poolAgent.ID,
		ToolCallID:    toolCalls["create"],
		RuntimeLockID: lock.ID,
	}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID})
	require.Error(t, err, "create pool machine provider validation error")
	require.Contains(t, err.Error(), "provider validation rejected", "create pool machine provider validation error")
}

type poolMachineToolCallSpec struct {
	Label string
	Name  string
	Input json.RawMessage
}

type externalMachinePoolProviders struct {
	mergingMachinePoolProviders
	calls int
}

func (p *externalMachinePoolProviders) BuildMachineProvisioningIntent(
	_ string,
	_ executionstore.MachinePoolProviderPolicy,
	machineProvisioning executionstore.MachineProvisioningConfig,
) (executionstore.MachineProvisioningConfig, error) {
	p.calls++
	machineProvisioning.CPU = nil
	machineProvisioning.MemoryMB = nil
	if machineProvisioning.ProviderOptions == nil {
		return executionstore.MachineProvisioningConfig{}, errors.New("provider options are required")
	}
	return machineProvisioning, nil
}

func activateAgentConfigForPoolMachineTest(
	t *testing.T,
	ctx context.Context,
	store *Store,
	agentID, configID uuid.UUID,
	idempotencyKey string,
) {
	t.Helper()
	tx, err := store.Execution().IntegrationBeginUnit(ctx)
	require.NoError(t, err, "begin activate pool machine config")
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = executionstore.IntegrationActivateAgentConfigTx(
		ctx,
		tx,
		dbsqlc.New(tx.DB()),
		executionstore.ActivateAgentConfigInput{
			ProjectID:      testProjectID,
			AgentID:        agentID,
			AgentConfigID:  configID,
			ActorType:      identitystore.PrincipalTypeSystem,
			Reason:         "test",
			IdempotencyKey: idempotencyKey,
		},
	)
	require.NoError(t, err, "activate pool machine config")
	require.NoError(t, tx.Commit(ctx, "config activation"), "commit activate pool machine config")
}

func createPoolMachineToolCalls(
	t *testing.T,
	ctx context.Context,
	store *Store,
	agentID, userID, configID uuid.UUID,
	lock executionstore.AgentRuntimeLockRecord,
	label string,
	specs []poolMachineToolCallSpec,
) map[string]uuid.UUID {
	t.Helper()
	input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID:      testProjectID,
		AgentID:        agentID,
		Actor:          mustOmnaraActorParams(t, userID),
		ContentBlocks:  json.RawMessage(`[{"type":"text","text":"seed machine tool calls"}]`),
		IdempotencyKey: "pool-machine-tool-input-" + label,
		DeliveryMode:   executionstore.DeliveryModeSteering,
	})
	require.NoError(t, err, "create tool-call seed input")
	_, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, store, testProjectID, agentID, lock.ID)
	require.True(t, found, "expected tool-call seed input admission")
	prepared1, err := store.Execution().PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
		ProjectID:       testProjectID,
		AgentID:         agentID,
		RuntimeLockID:   lock.ID,
		OpeningInputIDs: []uuid.UUID{input.ID},
	})
	claim := prepared1.Claim

	require.NoError(t, err, "claim tool-call seed model context")
	bindings := make([]executionstore.ToolCallBindingInput, 0, len(specs))
	parts := make([]modelenvelope.ResponsePart, 0, len(specs))
	for _, spec := range specs {
		providerCallID := "call_" + label + "_" + spec.Label
		bindings = append(bindings, executionstore.ToolCallBindingInput{
			ProviderCallID: providerCallID,
			Type:           toolcatalog.ToolTypeBuiltIn,
		})
		parts = append(parts, modelenvelope.ResponsePart{
			Type:           modelenvelope.ResponsePartTypeToolCall,
			ProviderCallID: providerCallID,
			ToolName:       spec.Name,
			ToolInput:      spec.Input,
		})
	}
	providerResponse := modelenvelope.ResponseEnvelope{
		RequestedProviderModelSlug: "gpt-test",
		ServedProviderModelSlug:    "gpt-test",
		APIFormat:                  modelprotocol.APIFormatOpenAIResponses,
		APIVariant:                 modelprotocol.APIVariantDefault,
		Normalized: modelenvelope.ResponseNormalized{
			ID:         "resp_" + label,
			Content:    parts,
			StopReason: modelenvelope.StopReasonToolUse,
		},
	}
	_, records, err := storagetest.RecordToolCallSourceAndCompleteContext(
		ctx, store.Execution(),
		executionstore.RecordToolCallSourceAndCompleteContextInput{
			ProjectID:          testProjectID,
			AgentID:            agentID,
			RuntimeLockID:      lock.ID,
			ModelCallContextID: claim.Context.ID,
			ProviderResponse:   providerResponse,
			ToolCallBindings:   bindings,
		},
	)
	require.NoError(t, err, "record tool-call seed output")
	require.Equal(t, len(specs), len(records), "recorded tool calls")
	out := make(map[string]uuid.UUID, len(records))
	for index, record := range records {
		_, err := store.Execution().MarkToolCallReady(ctx, executionstore.MarkToolCallReadyInput{
			ProjectID:     testProjectID,
			AgentID:       agentID,
			ID:            record.ID,
			RuntimeLockID: lock.ID,
		})
		require.NoError(t, err, "allow pool machine tool call")
		out[specs[index].Label] = record.ID
	}
	return out
}

func agentPoolMachineConfigYAML(machinePoolName string, maxMachines int) string {
	return `
instruction: Use pool machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: ` + machinePoolName + `
    max_machines: ` + fmt.Sprint(maxMachines) + `
    initial_num_machines: 0
tools:
  create_machine:
    type: built_in
`
}

func agentPoolMachineConfigYAMLWithDefaultMachineFields(
	machinePoolName string,
	maxMachines int,
	defaultMachineFields string,
) string {
	return `
instruction: Use pool machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: ` + machinePoolName + `
    max_machines: ` + fmt.Sprint(maxMachines) + `
    initial_num_machines: 0
` + defaultMachineFields + `tools:
  create_machine:
    type: built_in
`
}

func TestCreatePoolMachineSizing(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(machinepool.DefaultCatalog()))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "sizing@example.com", "Sizing")
	machinePool := createLaunchTestMachinePool(
		t,
		ctx,
		store,
		"Sizing Pool",
		"unikraft",
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU: 1, DefaultMachineMemoryMB: 1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"test-image","metro":"sfo"}`),
		},
		8,
		time.Now(),
	)
	_, err := store.Execution().
		CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
			OrgID: testOrgID, ProjectID: testProjectID, MachinePoolID: machinePool.ID, IdempotencyKey: "sizing",
			DefaultMachineCPU: new(2), DefaultMachineMemoryMB: new(4096),
			MinMachineCPU: new(2), MaxMachineCPU: new(4), MinMachineMemoryMB: new(2048), MaxMachineMemoryMB: new(8192),
			MaxTotalCPU: new(12), MaxTotalMemoryMB: new(24576),
		})
	require.NoError(t, err)
	config := mustCreateAgentConfigFromYAML(t, ctx, store,
		agentPoolMachineConfigYAMLWithDefaultMachineFields(machinePool.Name, 8, "    machine_cpu: 3\n"))
	agent, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
		ProjectID: testProjectID, CurrentConfigID: config.ID,
	})
	require.NoError(t, err)
	lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agent.ID, testWorkerProcessID,
		testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err)
	sources, err := store.Execution().ListMachinePoolSources(ctx, testProjectID, agent.ID, config.ID)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	require.Equal(t, []string{"cpu", "memory_mb"}, sources[0].SupportedOverrides)
	require.Equal(t, new(3), sources[0].DefaultCPU)
	require.Equal(t, new(4096), sources[0].DefaultMemoryMB)
	require.Equal(t, new(2), sources[0].MinCPU)
	require.Equal(t, new(4), sources[0].MaxCPU)
	require.Equal(t, new(2048), sources[0].MinMemoryMB)
	require.Equal(t, new(8192), sources[0].MaxMemoryMB)
	tests := []struct {
		name                string
		cpu, memory         *int
		wantCPU, wantMemory int
		wantError           string
	}{
		{name: "defaults", wantCPU: 3, wantMemory: 4096},
		{name: "cpu only", cpu: new(4), wantCPU: 4, wantMemory: 4096},
		{name: "memory only", memory: new(8192), wantCPU: 3, wantMemory: 8192},
		{name: "both", cpu: new(2), memory: new(6144), wantCPU: 2, wantMemory: 6144},
		{name: "pool maximum", cpu: new(33), wantError: "machine pool per-machine cpu capacity exceeded"},
		{
			name:      "project cpu maximum",
			cpu:       new(5),
			wantError: "project machine pool per-machine cpu capacity exceeded",
		},
		{
			name: "project memory maximum", memory: new(16384),
			wantError: "project machine pool per-machine memory capacity exceeded",
		},
		{
			name:      "project cpu minimum",
			cpu:       new(1),
			wantError: "project machine pool per-machine cpu minimum not met",
		},
		{
			name: "project memory minimum", memory: new(1024),
			wantError: "project machine pool per-machine memory minimum not met",
		},
		{name: "aggregate capacity", wantError: "project machine pool cpu capacity exceeded"},
	}
	specs := make([]poolMachineToolCallSpec, 0, len(tests))
	for _, test := range tests {
		specs = append(specs,
			poolMachineToolCallSpec{Label: test.name, Name: "create_machine", Input: json.RawMessage(`{}`)})
	}
	calls := createPoolMachineToolCalls(t, ctx, store, agent.ID, user.ID, config.ID, lock, "sizing", specs)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transaction := executionstore.ExecuteToolCallInput{
				ProjectID: testProjectID, AgentID: agent.ID, ToolCallID: calls[test.name], RuntimeLockID: lock.ID,
			}
			input := executionstore.CreatePoolMachineInput{
				MachinePoolID: machinePool.ID,
				CPU:           test.cpu,
				MemoryMB:      test.memory,
			}
			created, err := createPoolMachineForTest(ctx, store, transaction, input)
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				return
			}
			require.NoError(t, err)
			require.Equal(t, new(test.wantCPU), created.Machine.Machine.CPU)
			require.Equal(t, new(test.wantMemory), created.Machine.Machine.MemoryMB)
			input.CPU = new(32)
			replay, err := createPoolMachineForTest(ctx, store, transaction, input)
			require.NoError(t, err)
			require.False(t, replay.Created)
			require.Equal(t, created.Machine.Machine.ID, replay.Machine.Machine.ID)
			require.Equal(t, created.Machine.Machine.CPU, replay.Machine.Machine.CPU)
		})
	}
	observations, err := store.Execution().ListAgentMachineObservations(ctx, testProjectID, agent.ID)
	require.NoError(t, err)
	require.Len(t, observations, 4)
	for _, observation := range observations {
		require.NotNil(t, observation.CPU)
		require.NotNil(t, observation.MemoryMB)
	}
	sources, err = store.Execution().ListMachinePoolSources(ctx, testProjectID, agent.ID, config.ID)
	require.NoError(t, err)
	require.Equal(t, new(3), sources[0].DefaultCPU)
	require.Equal(t, new(4096), sources[0].DefaultMemoryMB)
}

func TestCreatePoolMachineRejectsUnsupportedSizing(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{"blaxel", "daytona"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			pool := openIntegrationDB(t, ctx)
			seedMigratedDB(t, ctx, pool)
			store := newIntegrationStore(pool, storage.WithMachinePoolProviders(machinepool.DefaultCatalog()))
			user := mustCreateProjectDeveloperUser(t, ctx, store, "unsupported@example.com", "Sizing")
			input := executionstore.CreateMachinePoolInput{
				OrgID: testOrgID, Name: "Sizing Pool", Provider: provider, MaxTotalMachines: 4,
				ProviderAuthSecretID:   createMachinePoolProviderAuthSecretForTest(t, ctx, store, "test-token"),
				DefaultMachineMemoryMB: new(1024), MaxTotalMemoryMB: new(8192), MaxMachineMemoryMB: new(8192),
			}
			if provider == "blaxel" {
				input.ProviderConfig = json.RawMessage(`{"workspace":"test"}`)
				input.DefaultMachineProviderOptions = json.RawMessage(`{"image":"test-image","region":"us-pdx-1"}`)
			} else {
				input.DefaultMachineCPU = new(2)
				input.MaxTotalCPU = new(8)
				input.MaxMachineCPU = new(8)
				input.DefaultMachineProviderOptions = json.RawMessage(`{"snapshot":"test-snapshot","target":"us"}`)
			}
			machinePool, err := store.Execution().CreateMachinePool(ctx, input)
			require.NoError(t, err)
			mustGrantMachinePool(t, ctx, store, machinePool.ID, "sizing")
			config := mustCreateAgentConfigFromYAML(t, ctx, store, agentPoolMachineConfigYAML(machinePool.Name, 4))
			agent, err := store.Execution().CreateAgentFixture(ctx, executionstore.AgentFixtureInput{
				ProjectID: testProjectID, CurrentConfigID: config.ID,
			})
			require.NoError(t, err)
			lock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, agent.ID, testWorkerProcessID,
				testAgentRuntimeLockLeaseDuration)
			require.NoError(t, err)
			sources, err := store.Execution().ListMachinePoolSources(ctx, testProjectID, agent.ID, config.ID)
			require.NoError(t, err)
			require.Len(t, sources, 1)
			require.Nil(t, sources[0].DefaultCPU)
			expected := []string{}
			if provider == "blaxel" {
				expected = []string{"memory_mb"}
			} else {
				require.Nil(t, sources[0].DefaultMemoryMB)
			}
			require.Equal(t, expected, sources[0].SupportedOverrides)
			calls := createPoolMachineToolCalls(
				t, ctx, store, agent.ID, user.ID, config.ID, lock, "unsupported", []poolMachineToolCallSpec{
					{Label: "cpu", Name: "create_machine", Input: json.RawMessage(`{"cpu":2}`)},
					{Label: "memory", Name: "create_machine", Input: json.RawMessage(`{"memory_mb":2048}`)},
				},
			)
			_, err = createPoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
				ProjectID: testProjectID, AgentID: agent.ID, ToolCallID: calls["cpu"], RuntimeLockID: lock.ID,
			}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID, CPU: new(2)})
			require.ErrorContains(t, err, "does not support cpu overrides")
			created, err := createPoolMachineForTest(ctx, store, executionstore.ExecuteToolCallInput{
				ProjectID: testProjectID, AgentID: agent.ID, ToolCallID: calls["memory"], RuntimeLockID: lock.ID,
			}, executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID, MemoryMB: new(2048)})
			if provider == "daytona" {
				require.ErrorContains(t, err, "does not support memory_mb overrides")
			} else {
				require.NoError(t, err)
				require.Nil(t, created.Machine.Machine.CPU)
				require.Equal(t, new(2048), created.Machine.Machine.MemoryMB)
			}
		})
	}
}
