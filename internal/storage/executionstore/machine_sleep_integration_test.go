//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func setMachineSandboxURL(t *testing.T, ctx context.Context, store *Store, machineID uuid.UUID, sandboxURL string) {
	t.Helper()
	_, err := store.pool.Exec(ctx, `UPDATE machines SET sandbox_url = $3 WHERE org_id = $1 AND id = $2`, testOrgID,
		machineID, sandboxURL)
	require.NoError(t, err, "set machine sandbox url")
}

func startSleepProcess(
	ctx context.Context,
	fixture processDaemonFixture,
	toolCallID uuid.UUID,
	input executionstore.CreateProcessInput,
) (executionstore.ProcessRecord, error) {
	return startProcessForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		input,
	)
}

func TestSleepDaemonRuntimeLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "sleep_lifecycle")
	setMachineSandboxURL(t, ctx, fixture.Store, fixture.MachineID, "https://sleep-lifecycle.test/")

	record, err := fixture.Store.Execution().SleepDaemonRuntime(ctx, fixture.authority())
	require.NoError(t, err, "sleep daemon runtime")
	require.Equal(t, executionstore.DaemonRuntimeState("ended"), record.State, "sleep runtime record")
	require.Equal(t, "machine_asleep", record.StateReasonCode, "sleep runtime record")
	var intervalEndedAt time.Time
	var intervalEndReason string
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT ended_at, end_reason_code
FROM machine_online_intervals
WHERE org_id = $1 AND machine_id = $2 AND daemon_runtime_id = $3
`, fixture.OrgID, fixture.MachineID, fixture.RuntimeID).Scan(&intervalEndedAt,
		&intervalEndReason), "load sleeping machine online interval")
	if record.EndedAt == nil || !intervalEndedAt.Equal(*record.EndedAt) ||
		intervalEndReason != "machine_asleep" {
		t.Fatalf("sleeping online interval = %s/%s, runtime = %+v", intervalEndedAt, intervalEndReason, record)
	}
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, "active", "asleep")

	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "sleep_lifecycle", "run_command")
	process, err := startSleepProcess(ctx, fixture, toolCallID, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo awake", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process against asleep machine")
	require.Equal(t, executionstore.ProcessStateQueued, process.State, "asleep-machine process")
	require.Nil(t, process.ExecutionGrantedAt, "asleep-machine process")

	_, err = fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    fixture.TokenID,
		DaemonInstanceID: fixture.DaemonID,
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "re-register daemon runtime after wake")
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, "active", "online")

	_, err = fixture.Store.Execution().EndDaemonRuntime(ctx,
		fixture.authorityForRuntime(activeDaemonRuntimeID(t, ctx, fixture.Store, fixture.OrgID, fixture.MachineID)))
	require.NoError(t, err, "end daemon runtime")
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, "active", "offline")
}

func activeDaemonRuntimeID(t *testing.T, ctx context.Context, store *Store, orgID, machineID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, store.pool.QueryRow(ctx,
		`SELECT id FROM daemon_runtimes WHERE org_id = $1 AND machine_id = $2 AND state = 'active'`, orgID,
		machineID).Scan(&id), "load active daemon runtime")
	return id
}

func TestSleepDaemonRuntimeVetoes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "sleep_vetoes")

	if _, err := fixture.Store.Execution().SleepDaemonRuntime(ctx,
		fixture.authority()); !errors.Is(err, storeerr.ErrMachineNotWakeCapable) {
		t.Fatalf("sleep without sandbox url = %v, want storeerr.ErrMachineNotWakeCapable", err)
	}
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, "active", "online")

	setMachineSandboxURL(t, ctx, fixture.Store, fixture.MachineID, "https://sleep-vetoes.test/")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "sleep_vetoes", "run_command")
	_, err := startSleepProcess(ctx, fixture, toolCallID, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 3600", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process")
	_, err = fixture.Store.Execution().SleepDaemonRuntime(ctx, fixture.authority())
	require.ErrorIs(t, err, storeerr.ErrMachineSleepPendingWork, "sleep with queued work")
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, "active", "online")
}

func TestAsleepMachineUnreachableExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "sleep_unreachable_expiry")
	setMachineSandboxURL(t, ctx, fixture.Store, fixture.MachineID, "https://sleep-unreachable-expiry.test/")

	_, err := fixture.Store.Execution().SleepDaemonRuntime(ctx, fixture.authority())
	require.NoError(t, err, "sleep daemon runtime")

	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "sleep_unreachable_expiry", "run_command")
	process, err := startSleepProcess(ctx, fixture, toolCallID, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo wake", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process against asleep machine")
	_, err = fixture.Store.Execution().ExpireProcessToolCallsForAllProjects(ctx, 0)
	require.NoError(t, err, "expire at machine-unreachable grace")
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	require.Equal(t, executionstore.ProcessStateFailed, current.State, "expired process")
	require.Equal(t, "machine_unreachable", current.StateReasonCode, "expired process")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "machine_unreachable")
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, "active", "asleep")
}

func TestFailQueuedProcessAfterWakeFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "sleep_sync_wake_failure")
	setMachineSandboxURL(t, ctx, fixture.Store, fixture.MachineID, "https://sleep-sync-failure.test/")
	_, err := fixture.Store.Execution().SleepDaemonRuntime(ctx, fixture.authority())
	require.NoError(t, err, "sleep daemon runtime")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "sleep_sync_wake_failure", "run_command")
	process, err := startSleepProcess(ctx, fixture, toolCallID, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo unreachable", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process against asleep machine")
	failed, err := fixture.Store.Execution().FailQueuedProcessAfterWakeFailure(ctx, process)
	require.NoError(t, err, "fail queued process after wake failure")
	require.True(t, failed, "queued process was not failed")
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get failed process")
	require.Equal(t, executionstore.ProcessStateFailed, current.State, "process")
	require.Equal(t, executionstore.ProcessToolReasonMachineUnreachable, current.StateReasonCode, "process")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get completed tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessToolReasonMachineUnreachable)
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, "active", "asleep")
}

func TestFailQueuedProcessAfterWakeFailureSkipsRegisteredMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "sleep_sync_wake_race")
	setMachineSandboxURL(t, ctx, fixture.Store, fixture.MachineID, "https://sleep-sync-race.test/")
	_, err := fixture.Store.Execution().SleepDaemonRuntime(ctx, fixture.authority())
	require.NoError(t, err, "sleep daemon runtime")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "sleep_sync_wake_race", "run_command")
	process, err := startSleepProcess(ctx, fixture, toolCallID, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo reachable", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process against asleep machine")
	_, err = fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    fixture.TokenID,
		DaemonInstanceID: fixture.DaemonID,
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "re-register daemon runtime")
	failed, err := fixture.Store.Execution().FailQueuedProcessAfterWakeFailure(ctx, process)
	require.NoError(t, err, "check queued process after registration")
	require.False(t, failed, "queued process was failed after daemon registration")
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get queued process")
	require.Equal(t, executionstore.ProcessStateQueued, current.State, "process state")
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, "active", "online")
}

func TestFailQueuedProcessActionAfterWakeFailureIsScoped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "sleep_action_wake_failure_scope")
	setMachineSandboxURL(t, ctx, fixture.Store, fixture.MachineID, "https://sleep-action-wake-failure.test/")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"sleep_action_wake_failure_scope",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("sleep_action_wake_process", "run_command"),
			builtInProcessToolCallBatchItem("sleep_action_wake_first", "read_process"),
			builtInProcessToolCallBatchItem("sleep_action_wake_second", "read_process"),
		},
	)
	process, err := startSleepProcess(ctx, fixture, toolCallIDs[0], executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo done", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(time.Second))
	exitCode := 0
	completed, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		Authority:     fixture.authority(),
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ID:            process.ID,
		State:         executionstore.ProcessStateExited,
		ExitCode:      &exitCode,
		SourceEndedAt: fixture.Now.Add(2 * time.Second),
	})
	require.NoError(t, err, "complete process")
	_, err = fixture.Store.Execution().SleepDaemonRuntime(ctx, fixture.authority())
	require.NoError(t, err, "sleep daemon runtime")
	actions := make([]executionstore.ProcessActionRecord, 2)
	for index, toolCallID := range toolCallIDs[1:] {
		actions[index] = fixture.mustCreateProcessAction(t, ctx, toolCallID, process.ID,
			executionstore.ProcessActionKindRead, json.RawMessage(`{"cursor":0}`))
	}
	failed, err := fixture.Store.Execution().FailQueuedProcessActionsAfterWakeFailure(ctx, completed.Process,
		actions[0])
	require.NoError(t, err, "fail first action after wake failure failed")
	require.True(t, failed, "fail first action after wake failure failed")
	for index, expectedState := range []executionstore.ProcessActionState{
		executionstore.ProcessActionStateFailed,
		executionstore.ProcessActionStateQueued,
	} {
		current, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
			toolCallIDs[index+1])
		require.NoError(t, err, "get read action %d", index)
		if !found || current.ID != actions[index].ID || current.State != expectedState {
			t.Fatalf("read action %d found=%t action=%+v, want state %s", index, found, current, expectedState)
		}
	}
}

func TestAsleepMachineDeletedReadsOffline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "sleep_deleted")
	setMachineSandboxURL(t, ctx, fixture.Store, fixture.MachineID, "https://sleep-deleted.test/")

	_, err := fixture.Store.Execution().SleepDaemonRuntime(ctx, fixture.authority())
	require.NoError(t, err, "sleep daemon runtime")
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, "active", "asleep")

	_, err = fixture.Store.Execution().DeleteMachine(ctx,
		executionstore.DeleteMachineInput{OrgID: fixture.OrgID, MachineID: fixture.MachineID})
	require.NoError(t, err, "delete machine")
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, "deleted", "offline")

}

func TestExecutableBindingsIncludeAsleepMachines(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "sleep_bindings")
	setMachineSandboxURL(t, ctx, fixture.Store, fixture.MachineID, "https://sleep-bindings.test/")

	bindings, err := fixture.Store.Execution().ListExecutableAgentMachineBindings(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "list executable bindings online")
	require.Equal(t, 1, len(bindings), "online executable bindings")
	_, err = fixture.Store.Execution().SleepDaemonRuntime(ctx, fixture.authority())
	require.NoError(t, err, "sleep daemon runtime")
	bindings, err = fixture.Store.Execution().ListExecutableAgentMachineBindings(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "list executable bindings asleep")
	require.Equal(t, 1, len(bindings), "asleep executable bindings")
	_, err = fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    fixture.TokenID,
		DaemonInstanceID: fixture.DaemonID,
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     testDaemonRuntimeLeaseTimeout,
	})
	require.NoError(t, err, "re-register daemon runtime")
	_, err = fixture.Store.Execution().EndDaemonRuntime(ctx,
		fixture.authorityForRuntime(activeDaemonRuntimeID(t, ctx, fixture.Store, fixture.OrgID, fixture.MachineID)))
	require.NoError(t, err, "end daemon runtime")
	bindings, err = fixture.Store.Execution().ListExecutableAgentMachineBindings(ctx, testProjectID, fixture.AgentID)
	require.NoError(t, err, "list executable bindings offline")
	require.Equal(t, 0, len(bindings), "offline executable bindings")
}

func TestAsleepUnreachableExpiryIsPerItemFromWorkArrival(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "sleep_expiry_per_item")
	setMachineSandboxURL(t, ctx, fixture.Store, fixture.MachineID, "https://sleep-expiry-per-item.test/")
	_, err := fixture.Store.Execution().SleepDaemonRuntime(ctx, fixture.authority())
	require.NoError(t, err, "sleep daemon runtime")

	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"sleep_expiry_per_item",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("sleep_expiry_first", "run_command"),
			builtInProcessToolCallBatchItem("sleep_expiry_second", "run_command"),
		},
	)
	firstToolCallID := toolCallIDs[0]
	firstProcess, err := startSleepProcess(ctx, fixture, firstToolCallID, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo first", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start first process")
	waitForDatabaseTime(t, ctx, fixture.Store.pool, firstProcess.CreatedAt.Add(time.Second))
	secondToolCallID := toolCallIDs[1]
	secondProcess, err := startSleepProcess(ctx, fixture, secondToolCallID, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo second", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start second process")
	eligible, err := fixture.Store.q.ListExpirableQueuedProcessToolCallsForMachine(
		ctx,
		dbsqlc.ListExpirableQueuedProcessToolCallsForMachineParams{
			QueueTimeoutSeconds:            int32(executionstore.ProcessQueueTimeout / time.Second),
			OrgID:                          fixture.OrgID,
			MachineID:                      fixture.MachineID,
			MachineUnreachableGraceSeconds: 1,
			LimitCount:                     500,
		},
	)
	require.NoError(t, err, "list eligible queued processes")
	require.Len(t, eligible, 1, "eligible queued processes")
	require.Equal(t, firstProcess.ID, eligible[0].ID, "eligible queued processes")
	_, err = fixture.Store.Execution().ExpireProcessToolCallsForAllProjects(ctx, time.Second)
	require.NoError(t, err, "expire at first-item unreachable grace")
	first, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, firstProcess.ID)
	require.NoError(t, err, "get first process")
	require.Equal(t, executionstore.ProcessStateFailed, first.State, "first process")
	second, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, secondProcess.ID)
	require.NoError(t, err, "get second process")
	require.Equal(t, executionstore.ProcessState("queued"), second.State, "second process")
	assertMachineState(t, ctx, fixture.Store, fixture.MachineID, "active", "asleep")
}

func TestSleepRacingStartProcessKeepsWorkWakeable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "sleep_race_start")
	setMachineSandboxURL(t, ctx, fixture.Store, fixture.MachineID, "https://sleep-race-start.test/")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "sleep_race_start", "run_command")

	sleepErrs := make(chan error, 1)
	startErrs := make(chan error, 1)
	go func() {
		_, err := fixture.Store.Execution().SleepDaemonRuntime(ctx, fixture.authority())
		sleepErrs <- err
	}()
	go func() {
		_, err := startSleepProcess(ctx, fixture, toolCallID, executionstore.CreateProcessInput{
			ExecutionSpec:         processcmd.ForShell("echo race", "sh", ""),
			AgentMachineBindingID: fixture.BindingID,
			Cwd:                   "/work",
		})
		startErrs <- err
	}()
	sleepErr := <-sleepErrs
	require.NoError(t, <-startErrs, "racing start process must always land")
	if sleepErr != nil && !errors.Is(sleepErr, storeerr.ErrMachineSleepPendingWork) {
		t.Fatalf("racing sleep = %v, want success or pending-work veto", sleepErr)
	}
	if sleepErr == nil {
		assertMachineState(t, ctx, fixture.Store, fixture.MachineID, "active", "asleep")
	}
}
