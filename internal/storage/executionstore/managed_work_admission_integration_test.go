//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

func TestManagedWorkAdmissionGatesNewPoolMachineCreation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "managed-machine-admission@example.com",
		"Managed Machine Admission")
	machinePool := createDefaultMachinePoolForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Provider:         "test.provider",
			MaxTotalMachines: 3,
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"default"}`),
		},
	))
	require.NoError(t, provisionDefaultMachinePoolGrantsForProject(ctx, store, testOrgID,
		testProjectID), "create default project pool grant")
	config := mustCreateAgentConfigFromYAML(t, ctx, store, `
instruction: Create machines.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+machinePool.Name+`
    max_machines: 3
    initial_num_machines: 0
tools:
  create_machine: {}
`)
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
		"managed-admission",
		[]poolMachineToolCallSpec{
			{Label: "allowed", Name: "create_machine", Input: json.RawMessage(`{}`)},
			{Label: "denied", Name: "create_machine", Input: json.RawMessage(`{}`)},
		},
	)
	transaction := func(toolCallID uuid.UUID) executionstore.ExecuteToolCallInput {
		return executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       agent.ID,
			ToolCallID:    toolCallID,
			RuntimeLockID: lock.ID,
		}
	}
	machineInput := executionstore.CreatePoolMachineInput{MachinePoolID: machinePool.ID}
	created, err := createPoolMachineForTest(ctx, store, transaction(toolCalls["allowed"]), machineInput)
	require.NoError(t, err, "create pool machine before admission closes")

	setManagedWorkAdmissionForTest(t, ctx, pool, testOrgID, false)

	replayed, err := createPoolMachineForTest(ctx, store, transaction(toolCalls["allowed"]), machineInput)
	require.NoError(t, err, "replay admitted pool machine creation")
	require.Equal(t, created.Machine.Machine.ID, replayed.Machine.Machine.ID, "replayed machine")
	_, err = createPoolMachineForTest(ctx, store, transaction(toolCalls["denied"]), machineInput)
	require.ErrorIs(t, err, storeerr.ErrManagedWorkAdmissionDenied, "new pool machine error")
	var machineCount int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*)::integer
FROM machines
WHERE org_id = $1 AND machine_pool_id = $2 AND deleted_at IS NULL
`, testOrgID, machinePool.ID).Scan(&machineCount), "count pool machines")
	require.Equal(t, 1, machineCount, "pool machine count after denial")

	setManagedWorkAdmissionForTest(t, ctx, pool, testOrgID, true)
	_, err = createPoolMachineForTest(ctx, store, transaction(toolCalls["denied"]), machineInput)
	require.NoError(t, err, "create pool machine after admission reopens")
}

func TestManagedWorkAdmissionGatesInitialPoolAllocation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	user := mustCreateProjectDeveloperUser(t, ctx, store, "managed-launch-admission@example.com",
		"Managed Launch Admission")
	managedPool := createDefaultMachinePoolForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Provider:         "test.provider",
			MaxTotalMachines: 3,
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"default"}`),
		},
	))
	require.NoError(t, provisionDefaultMachinePoolGrantsForProject(ctx, store, testOrgID,
		testProjectID), "create default project pool grant")
	tenantPool := createLaunchTestMachinePool(
		t,
		ctx,
		store,
		"Tenant Admission Pool",
		"test.provider",
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"tenant"}`),
		},
		1,
		time.Date(2026, 8, 10, 9, 0, 0, 0, time.UTC),
	)
	mustGrantMachinePool(t, ctx, store, tenantPool.ID, "tenant-admission-pool-grant")
	profile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"managed-launch-admission",
		"Managed Launch Admission",
		`
instruction: Use a managed machine.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+managedPool.Name+`
    max_machines: 1
    initial_num_machines: 1
tools:
  run_command: {}
`,
	)
	tenantProfile := mustCreateConfigAndProfileBookmarkFromYAML(
		t,
		ctx,
		store,
		"tenant-launch-admission",
		"Tenant Launch Admission",
		`
instruction: Use a tenant-managed machine.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+tenantPool.Name+`
    max_machines: 1
    initial_num_machines: 1
tools:
  run_command: {}
`,
	)
	launch := func(idempotencyKey string) (executionstore.LaunchAgentResult, error) {
		return store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
			ProjectID:      testProjectID,
			ProfileID:      profile.ID,
			AgentConfigID:  profile.CurrentConfigID,
			LaunchedBy:     userPrincipal(user.ID),
			IdempotencyKey: idempotencyKey,
		})
	}
	first, err := launch("managed-launch-admission-first")
	require.NoError(t, err, "launch before admission closes")
	setManagedWorkAdmissionForTest(t, ctx, pool, testOrgID, false)
	replayed, err := launch("managed-launch-admission-first")
	require.NoError(t, err, "replay admitted launch")
	requireCurrentAgentLaunchReplay(t, replayed, first.Agent)
	_, err = launch("managed-launch-admission-second")
	require.ErrorIs(t, err, storeerr.ErrManagedWorkAdmissionDenied, "new managed launch error")
	mustLaunchAgent(t, ctx, store, tenantProfile.ID, tenantProfile.CurrentConfigID, user.ID, "tenant-launch-admission")
	setManagedWorkAdmissionForTest(t, ctx, pool, testOrgID, true)
	_, err = launch("managed-launch-admission-second")
	require.NoError(t, err, "launch after admission reopens")
}

func TestManagedWorkAdmissionGatesNewProcessesOnManagedMachines(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	machinePool := createDefaultMachinePoolForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{
			OrgID:            testOrgID,
			Provider:         "test.provider",
			MaxTotalMachines: 3,
		},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"default"}`),
		},
	))
	providerFixture := providerRuntimeStorageFixture{pool: pool, store: store, machinePool: machinePool}
	machine := providerFixture.insertInactiveMachine(t, ctx, "process-admission")
	fixture := providerFixture.createProcessFixture(t, ctx, machine, "process-admission")
	toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, "process-admission", []processToolCallBatchItem{
		builtInProcessToolCallBatchItem("process-admission-first", "run_command"),
		builtInProcessToolCallBatchItem("process-admission-second", "run_command"),
	})
	transaction := func(toolCallID uuid.UUID) executionstore.ExecuteToolCallInput {
		return executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: fixture.Lock.ID,
		}
	}
	processInput := executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 3600", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	}
	firstProcess, err := startProcessForTest(ctx, fixture.Store, transaction(toolCallIDs[0]), processInput)
	require.NoError(t, err, "start process before admission closes")
	setManagedWorkAdmissionForTest(t, ctx, providerFixture.pool, testOrgID, false)
	replayed, err := startProcessForTest(ctx, fixture.Store, transaction(toolCallIDs[0]), processInput)
	require.NoError(t, err, "replay admitted process")
	require.Equal(t, firstProcess.ID, replayed.ID, "replayed process")
	_, err = startProcessForTest(ctx, fixture.Store, transaction(toolCallIDs[1]), processInput)
	require.ErrorIs(t, err, storeerr.ErrManagedWorkAdmissionDenied, "new process error")
	var processCount int
	require.NoError(t, providerFixture.pool.QueryRow(ctx, `
SELECT count(*)::integer
FROM processes
WHERE project_id = $1 AND agent_id = $2
`, testProjectID, fixture.AgentID).Scan(&processCount), "count processes")
	require.Equal(t, 1, processCount, "process count after denial")
	setManagedWorkAdmissionForTest(t, ctx, providerFixture.pool, testOrgID, true)
	_, err = startProcessForTest(ctx, fixture.Store, transaction(toolCallIDs[1]), processInput)
	require.NoError(t, err, "start process after admission reopens")
}

func TestManagedWorkAdmissionDoesNotGateBYOProcesses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "byo-managed-work-admission")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "byo-managed-work-admission", "run_command")
	setManagedWorkAdmissionForTest(t, ctx, fixture.Store.pool, testOrgID, false)
	fixture.mustStartShellProcess(t, ctx, toolCallID, "echo allowed")
}

func TestManagedWorkAdmissionDoesNotGateTenantPoolProcesses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	machinePool := createLaunchTestMachinePool(
		t,
		ctx,
		store,
		"Tenant Process Admission Pool",
		"test.provider",
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU:             1,
			DefaultMachineMemoryMB:        1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"tenant"}`),
		},
		1,
		time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC),
	)
	providerFixture := providerRuntimeStorageFixture{pool: pool, store: store, machinePool: machinePool}
	machine := providerFixture.insertInactiveMachine(t, ctx, "tenant-process-admission")
	fixture := providerFixture.createProcessFixture(t, ctx, machine, "tenant-process-admission")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "tenant-process-admission", "run_command")
	setManagedWorkAdmissionForTest(t, ctx, pool, testOrgID, false)
	_, err := startProcessForTest(
		ctx,
		store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessInput{
			ExecutionSpec:         processcmd.ForShell("echo allowed", "sh", ""),
			AgentMachineBindingID: fixture.BindingID,
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "start tenant-pool process while managed admission is closed")
}

func TestManagedWorkDeniedPoolMachinesWaitForContinuousDenial(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	defaultMachine := storagefixture.DefaultMachineFields{
		DefaultMachineCPU:             1,
		DefaultMachineMemoryMB:        1024,
		DefaultMachineProviderOptions: json.RawMessage(`{"image":"default"}`),
	}
	cluster := providerRuntimeStorageFixture{
		pool:  pool,
		store: store,
		machinePool: createDefaultMachinePoolForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
			executionstore.CreateMachinePoolInput{
				OrgID:            testOrgID,
				Provider:         "test.provider",
				MaxTotalMachines: 3,
			},
			defaultMachine,
		)),
	}
	busy := cluster.insertInactiveMachine(t, ctx, "denied-busy")
	cluster.createQueuedProcess(t, ctx, busy, "denied-busy")
	deletingID := cluster.insertNeverConnectedMachine(t, ctx, "denied-deleting")
	deleting, err := store.Execution().GetMachine(ctx, testOrgID, deletingID)
	require.NoError(t, err, "get deleting machine")
	if _, marked, err := store.Execution().MarkPoolMachineDeleting(ctx, executionstore.MachineDeletingInput{
		OrgID:                    testOrgID,
		MachineID:                deletingID,
		LifecycleReasonCode:      "machine_tool_delete",
		LifecycleReasonMessage:   "deleted by machine tool",
		ExpectedLifecycleVersion: deleting.LifecycleVersion,
	}); err != nil || !marked {
		t.Fatalf("mark machine deleting marked=%v err=%v", marked, err)
	}
	tenant := providerRuntimeStorageFixture{
		pool:  pool,
		store: store,
		machinePool: createLaunchTestMachinePool(t, ctx, store, "Denied tenant pool", "test.provider", defaultMachine,
			1, time.Now().UTC()),
	}
	tenant.insertNeverConnectedMachine(t, ctx, "denied-tenant")
	tenant.insertInactiveBYOMachine(t, ctx, "denied-byo")

	requireListed := func(step string, want ...uuid.UUID) []executionstore.ManagedWorkDeniedPoolMachine {
		t.Helper()
		machines, err := store.Execution().ListManagedWorkDeniedPoolMachines(ctx, 40)
		require.NoError(t, err, "%s: list managed work denied pool machines", step)
		got := make([]uuid.UUID, 0, len(machines))
		for _, machine := range machines {
			got = append(got, machine.MachineID)
		}
		require.True(t, slices.Equal(got, want), "%s: listed %v, want %v", step, got, want)
		return machines
	}
	backdateDenial := func() {
		t.Helper()
		_, err := pool.Exec(ctx, `
UPDATE org_managed_work_admission
SET admission_changed_at = statement_timestamp() - interval '2 hours'
WHERE org_id = $1
`, testOrgID)
		require.NoError(t, err, "backdate managed work admission change")
	}
	setDeletionDelay := func(minutes *int) {
		t.Helper()
		_, err := pool.Exec(ctx, `
UPDATE org_managed_work_admission
SET delete_machines_after_minutes = $2
WHERE org_id = $1
`, testOrgID, minutes)
		require.NoError(t, err, "set machine deletion delay")
	}

	requireListed("no admission row")
	setManagedWorkAdmissionForTest(t, ctx, pool, testOrgID, true)
	setDeletionDelay(new(60))
	backdateDenial()
	requireListed("allowed past deadline")
	setManagedWorkAdmissionForTest(t, ctx, pool, testOrgID, false)
	requireListed("denied before deadline")
	backdateDenial()
	requireListed("denied past deadline", busy.machineID)
	setManagedWorkAdmissionForTest(t, ctx, pool, testOrgID, false)
	requireListed("repeated denial keeps deadline", busy.machineID)
	setDeletionDelay(nil)
	requireListed("no deletion delay")
	setDeletionDelay(new(60))
	candidates := requireListed("deletion delay restored", busy.machineID)

	blocker := integrationdb.BeginTx(t, ctx, pool)
	_, err = blocker.Exec(ctx, `SELECT id FROM machines WHERE id = $1 FOR UPDATE`, busy.machineID)
	require.NoError(t, err, "lock denied machine")
	done := integrationdb.RunAsync(func() (bool, error) {
		return store.Execution().MarkManagedWorkDeniedPoolMachineDeleting(ctx, candidates[0])
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockMachineForLifecycle", 1)
	setManagedWorkAdmissionForTest(t, ctx, pool, testOrgID, true)
	require.NoError(t, blocker.Commit(ctx), "commit mark blocker")
	require.False(t, integrationdb.AwaitSuccess(t, done, "mark after admission restored"),
		"machine was marked after admission was restored")
}
