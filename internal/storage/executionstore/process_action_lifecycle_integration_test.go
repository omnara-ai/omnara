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
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestQueuedProcessActionFailureSkipsCompletedToolCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "queued_action_failure_skips_completed_tool")
	processToolCallID := createToolCallForProcessTest(t, ctx, fixture,
		"queued_action_failure_skips_completed_tool_process", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(2*time.Second))
	actionToolCallID := createToolCallForProcessTest(t, ctx, fixture, "queued_action_failure_skips_completed_tool",
		"write_process")
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello\n"}`))
	cancelToolCallForTest(t, ctx, fixture.Store, fixture.AgentID, actionToolCallID)

	rows, err := fixture.Store.q.MarkQueuedProcessActionsFailedForProcess(
		ctx,
		dbsqlc.MarkQueuedProcessActionsFailedForProcessParams{
			OrgID:              fixture.OrgID,
			ProcessID:          process.ID,
			StateReasonCode:    storeutil.TextFromEmpty(executionstore.ProcessToolReasonMachineUnreachable),
			StateReasonMessage: "",
		},
	)
	require.NoError(t, err, "mark queued action with completed tool call")
	require.Equal(t, 0, len(rows), "marked queued actions")
	current, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		actionToolCallID)
	require.NoError(t, err, "get process action")
	if !found || current.ID != action.ID || current.State != executionstore.ProcessActionStateQueued {
		t.Fatalf("action after completed-tool failure attempt found=%v action=%+v, want queued", found, current)
	}
}

func TestAcceptDaemonProcessActionRechecksLeaseAfterActionLockWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "accept_action_post_lock_lease")
	processToolCallID := createToolCallForProcessTest(t, ctx, fixture, "accept_action_post_lock_lease_process",
		"run_command")
	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    processToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("cat", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
	})
	require.NoError(t, err, "start process")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(time.Second))
	actionToolCallID := createToolCallForProcessTest(t, ctx, fixture, "accept_action_post_lock_lease_action",
		"write_process")
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello"}`))

	blockingTx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin action accept blocker")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID),
		"get action accept blocker backend")
	_, err = blockingTx.Exec(ctx, `
SELECT id
FROM process_actions
WHERE org_id = $1 AND process_id = $2 AND id = $3
FOR UPDATE
`, fixture.OrgID, process.ID, action.ID)
	require.NoError(t, err, "lock process action before daemon accept")
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE daemon_runtimes
SET last_seen_at = statement_timestamp(),
    lease_expires_at = statement_timestamp() + interval '250 milliseconds',
    updated_at = statement_timestamp()
WHERE org_id = $1 AND machine_id = $2 AND id = $3
`, fixture.OrgID, fixture.MachineID, fixture.RuntimeID)
	require.NoError(t, err, "shorten daemon runtime lease")

	type acceptResult struct {
		found bool
		err   error
	}
	done := make(chan acceptResult, 1)
	go func() {
		_, found, acceptErr := fixture.Store.Execution().AcceptDaemonProcessAction(
			context.Background(),
			executionstore.AcceptDaemonProcessActionInput{
				Authority: fixture.authority(),
				ProcessID: process.ID,
				ID:        action.ID,
			},
		)
		done <- acceptResult{found: found, err: acceptErr}
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, fixture.Store.pool, "-- name: LockDaemonProcessActionForAccept",
		blockingPID)
	_, err = blockingTx.Exec(ctx, `SELECT pg_sleep(0.3)`)
	require.NoError(t, err, "wait for daemon runtime lease expiry")
	require.NoError(t, blockingTx.Commit(ctx), "release action accept blocker")
	result := <-done
	require.NoError(t, result.err, "accept daemon process action after lease expiry")
	require.False(t, result.found,
		"process action was accepted after its runtime lease expired during the action lock wait")
	current, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		actionToolCallID)
	require.NoError(t, err, "get process action found")
	require.True(t, found, "get process action found")
	require.Equal(t, executionstore.ProcessActionStateQueued, current.State,
		"process action after rejected accept = %+v, want queued", current)
}

func TestCreateProcessActionRechecksRuntimeLeaseAfterProcessLockWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "create_action_post_lock_lease")
	processToolCallID := createToolCallForProcessTest(t, ctx, fixture, "create_action_post_lock_lease_process",
		"run_command")
	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    processToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("cat", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
	})
	require.NoError(t, err, "start process")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(time.Second))
	actionToolCallID := createToolCallForProcessTest(t, ctx, fixture, "create_action_post_lock_lease_action",
		"write_process")

	blockingTx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin process action creation blocker")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID),
		"get process action creation blocker backend")
	_, err = blockingTx.Exec(ctx, `
SELECT id
FROM processes
WHERE project_id = $1 AND agent_id = $2 AND id = $3
FOR UPDATE
`, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "lock process before action creation")
	_, err = fixture.Store.pool.Exec(ctx, `
UPDATE agent_runtime_locks
SET renewed_at = statement_timestamp(),
    lease_expires_at = statement_timestamp() + interval '250 milliseconds'
WHERE agent_id = $1 AND id = $2
`, fixture.AgentID, fixture.Lock.ID)
	require.NoError(t, err, "shorten agent runtime lease")

	done := make(chan error, 1)
	go func() {
		_, createErr := createProcessActionForTest(
			context.Background(),
			fixture.Store,
			executionstore.ExecuteToolCallInput{
				ProjectID:     testProjectID,
				AgentID:       fixture.AgentID,
				ToolCallID:    actionToolCallID,
				RuntimeLockID: fixture.Lock.ID,
			},
			executionstore.CreateProcessActionInput{
				ProcessID:  process.ID,
				ActionKind: executionstore.ProcessActionKindWrite,
				Payload:    json.RawMessage(`{"data":"hello"}`),
			},
		)
		done <- createErr
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, fixture.Store.pool, "-- name: LockProcessForActionCreation",
		blockingPID)
	_, err = blockingTx.Exec(ctx, `SELECT pg_sleep(0.3)`)
	require.NoError(t, err, "wait for agent runtime lease expiry")
	require.NoError(t, blockingTx.Commit(ctx), "release process action creation blocker")
	require.ErrorIs(t, <-done, storeerr.ErrRuntimeLockInactive, "create process action after runtime lease expiry error")
	if _, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		actionToolCallID); err != nil || found {
		t.Fatalf("process action after runtime lease expiry found=%v err=%v", found, err)
	}
}

func TestAcceptedProcessActionUnknownSkipsCompletedToolCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "accepted_action_unknown_skips_completed_tool")
	processToolCallID := createToolCallForProcessTest(t, ctx, fixture,
		"accepted_action_unknown_skips_completed_tool_process", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(2*time.Second))
	actionToolCallID := createToolCallForProcessTest(t, ctx, fixture, "accepted_action_unknown_skips_completed_tool",
		"write_process")
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello\n"}`))
	fixture.mustAcceptProcessAction(t, ctx, process.ID, action.ID)
	cancelToolCallForTest(t, ctx, fixture.Store, fixture.AgentID, actionToolCallID)

	processRows, err := fixture.Store.q.ResolveAcceptedProcessActionsWithoutEvidence(
		ctx,
		dbsqlc.ResolveAcceptedProcessActionsWithoutEvidenceParams{
			OrgID:              fixture.OrgID,
			ProcessID:          process.ID,
			StateReasonCode:    storeutil.TextFromEmpty(executionstore.ProcessToolReasonMachineUnreachable),
			StateReasonMessage: "",
		},
	)
	require.NoError(t, err, "mark accepted action unknown for process")
	require.Equal(t, 0, len(processRows), "process unknown rows")
	current, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		actionToolCallID)
	require.NoError(t, err, "get process action")
	if !found || current.ID != action.ID || current.State != executionstore.ProcessActionStateAccepted {
		t.Fatalf("action after completed-tool unknown attempt found=%v action=%+v, want accepted", found, current)
	}
}

func TestTerminalProcessDoesNotReofferAcceptedMutation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "terminal_process_keeps_accepted_mutation")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"terminal_process_keeps_accepted_mutation",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("terminal_process_keeps_accepted_mutation_process", "run_command"),
			builtInProcessToolCallBatchItem("terminal_process_keeps_accepted_mutation_close", "write_process"),
		},
	)
	processToolCallID, writeInputToolCallID := toolCallIDs[0], toolCallIDs[1]

	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(1500*time.Millisecond))
	action := fixture.mustCreateProcessAction(t, ctx, writeInputToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"x"}`))
	fixture.mustAcceptProcessAction(t, ctx, process.ID, uuid.Nil)
	exitCode := 0
	endedAt := fixture.Now.Add(3 * time.Second)
	fixture.mustCompleteProcess(t, ctx, process.ID, executionstore.ProcessStateExited, &exitCode,
		json.RawMessage(`{"output":"","cursor":0,"next_cursor":0,"truncated":false}`), endedAt)
	if _, found, err := acceptDaemonProcessActionForTest(ctx, fixture.Store, fixture.OrgID, fixture.MachineID,
		fixture.RuntimeID, process.ID, uuid.Nil); err != nil {
		t.Fatalf("accept after process completion: %v", err)
	} else if found {
		t.Fatal("terminal process should not accept a new mutating action")
	}
	pending, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		writeInputToolCallID)
	require.NoError(t, err, "get resolved write input action")
	if !found || pending.ID != action.ID ||
		pending.State != executionstore.ProcessActionStateAccepted ||
		pending.StateReasonCode != "" {
		t.Fatalf("write action after process completion = found %v %+v", found, pending)
	}
}

func TestProcessCompletionKeepsTerminalReadsAvailable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "terminal_reads_available")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"terminal_reads_available",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("terminal_reads_available_process", "run_command"),
			builtInProcessToolCallBatchItem("terminal_reads_available_accepted_read", "read_process"),
			builtInProcessToolCallBatchItem("terminal_reads_available_read", "read_process"),
			builtInProcessToolCallBatchItem("terminal_reads_available_late_read", "read_process"),
		},
	)
	processToolCallID, acceptedReadToolCallID := toolCallIDs[0], toolCallIDs[1]
	readToolCallID, lateReadToolCallID := toolCallIDs[2], toolCallIDs[3]

	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(1500*time.Millisecond))
	exitCode := 0
	endedAt := fixture.Now.Add(5 * time.Second)
	acceptedReadTransaction := executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    acceptedReadToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}
	acceptedReadInput := executionstore.CreateProcessActionInput{
		ProcessID:  process.ID,
		ActionKind: executionstore.ProcessActionKindRead,
		Payload:    json.RawMessage(`{"cursor":64}`),
	}
	acceptedAction, err := createProcessActionForTest(ctx, fixture.Store, acceptedReadTransaction, acceptedReadInput)
	require.NoError(t, err, "create accepted read action")
	acceptedAction, found, err := acceptDaemonProcessActionForTest(ctx, fixture.Store, testOrgID, fixture.MachineID,
		fixture.RuntimeID, process.ID, acceptedAction.ID)

	require.NoError(t, err, "accept read action")
	if !found || acceptedAction.State != executionstore.ProcessActionStateAccepted {
		t.Fatalf("accepted read action = found %v %+v", found, acceptedAction)
	}
	readTransaction := executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    readToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}
	readInput := executionstore.CreateProcessActionInput{
		ProcessID:  process.ID,
		ActionKind: executionstore.ProcessActionKindRead,
		Payload:    json.RawMessage(`{"cursor":0}`),
	}
	action, err := createProcessActionForTest(ctx, fixture.Store, readTransaction, readInput)
	require.NoError(t, err, "create queued read action")
	replayed, err := createProcessActionForTest(ctx, fixture.Store, readTransaction, readInput)
	require.NoError(t, err, "replay queued read action")
	require.Equal(t, action.ID, replayed.ID, "replayed read action = %+v", replayed)
	require.Equal(t, executionstore.ProcessActionStateQueued, replayed.State, "replayed read action = %+v", replayed)
	replayedAccepted, err := createProcessActionForTest(ctx, fixture.Store, acceptedReadTransaction, acceptedReadInput)
	require.NoError(t, err, "replay accepted read action")
	if replayedAccepted.ID != acceptedAction.ID || replayedAccepted.State != executionstore.ProcessActionStateAccepted {
		t.Fatalf("replayed accepted read action = %+v, want accepted action %s", replayedAccepted, acceptedAction.ID)
	}
	fixture.mustCompleteProcess(t, ctx, process.ID, executionstore.ProcessStateExited, &exitCode,
		json.RawMessage(`{"output":"done","cursor":0,"next_cursor":4,"truncated":false}`), endedAt)
	acceptedUpdated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID,
		fixture.AgentID, acceptedReadToolCallID)
	require.NoError(t, err, "get accepted observation after process completion")
	if !found || acceptedUpdated.ID != acceptedAction.ID ||
		acceptedUpdated.State != executionstore.ProcessActionStateAccepted ||
		acceptedUpdated.StateReasonCode != "" {
		t.Fatalf("accepted observation after process completion = found %v %+v", found, acceptedUpdated)
	}
	updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		readToolCallID)
	require.NoError(t, err, "get queued observation after process completion")
	if !found || updated.ID != action.ID || updated.State != executionstore.ProcessActionStateQueued ||
		updated.StateReasonCode != "" {
		t.Fatalf("queued observation after process completion = found %v %+v", found, updated)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, readToolCallID)
	require.NoError(t, err, "get queued observation tool call")
	require.Equal(t, executionstore.ToolCallStateWaiting, toolCall.State, "queued terminal read tool call = %+v", toolCall)
	require.Nil(t, toolCall.CompletedAt, "queued terminal read tool call = %+v", toolCall)
	lateRead := fixture.mustCreateProcessAction(t, ctx, lateReadToolCallID, process.ID,
		executionstore.ProcessActionKindRead, json.RawMessage(`{"cursor":0}`))
	require.Equal(t, executionstore.ProcessActionStateQueued, lateRead.State, "late terminal read = %+v", lateRead)
	require.Equal(t, int64(3), lateRead.Seq, "late terminal read = %+v", lateRead)
}

func TestDaemonHeartbeatKeepsQueuedTerminalRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "heartbeat_keeps_terminal_read")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"heartbeat_keeps_terminal_read",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("heartbeat_keeps_terminal_read_process", "run_command"),
			builtInProcessToolCallBatchItem("heartbeat_keeps_terminal_read_read", "read_process"),
		},
	)
	processToolCallID, readToolCallID := toolCallIDs[0], toolCallIDs[1]

	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(1500*time.Millisecond))
	exitCode := 0
	endedAt := fixture.Now.Add(4 * time.Second)
	action := fixture.mustCreateProcessAction(t, ctx, readToolCallID, process.ID, executionstore.ProcessActionKindRead,
		json.RawMessage(`{"cursor":0}`))
	_, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ID:            process.ID,
		Authority:     fixture.authority(),
		State:         executionstore.ProcessStateExited,
		ExitCode:      &exitCode,
		Result:        json.RawMessage(`{"output":"done","cursor":0,"next_cursor":4,"truncated":false}`),
		SourceEndedAt: endedAt,
	})
	require.NoError(t, err, "complete daemon process")
	_, err = fixture.Store.Execution().HeartbeatDaemonRuntime(ctx, executionstore.DaemonRuntimeLeaseInput{
		Authority:        fixture.authority(),
		DaemonInstanceID: fixture.DaemonID,
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "heartbeat daemon runtime")
	updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		readToolCallID)
	require.NoError(t, err, "get terminal read action")
	if !found || updated.ID != action.ID || updated.State != executionstore.ProcessActionStateQueued ||
		updated.StateReasonCode != "" {
		t.Fatalf("queued read action after process completion = found %v %+v", found, updated)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, readToolCallID)
	require.NoError(t, err, "get terminal read tool call")
	require.Equal(t, executionstore.ToolCallStateWaiting, toolCall.State, "queued terminal read tool call = %+v", toolCall)
	require.Nil(t, toolCall.CompletedAt, "queued terminal read tool call = %+v", toolCall)
}

func TestAcceptedProcessActionRemainsOwnedAfterParentTerminalizes(t *testing.T) {
	t.Parallel()
	readResult := `{"output":"done","cursor":0,"next_cursor":4,"truncated":false}`
	writeResult := `{"output":"","cursor":0,"next_cursor":0,"truncated":false}`
	for _, tc := range []struct {
		name, tool, payload, result string
		kind                        executionstore.ProcessActionKind
		heartbeat                   bool
	}{
		{"read", "read_process", `{"cursor":0}`, readResult, executionstore.ProcessActionKindRead, false},
		{"write", "write_process", `{"data":"x"}`, writeResult, executionstore.ProcessActionKindWrite, false},
		{"write_after_heartbeat", "write_process", `{"data":"x"}`, writeResult, executionstore.ProcessActionKindWrite, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			seed := "keeps_accepted_" + tc.name
			fixture := newProcessDaemonFixture(t, ctx, seed)
			toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, seed, []processToolCallBatchItem{
				builtInProcessToolCallBatchItem(seed+"_process", "run_command"),
				builtInProcessToolCallBatchItem(seed+"_action", tc.tool),
			})
			processToolCallID, actionToolCallID := toolCallIDs[0], toolCallIDs[1]

			process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
			fixture.mustAcceptProcess(t, ctx, process.ID)
			fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(1500*time.Millisecond))
			action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID, tc.kind,
				json.RawMessage(tc.payload))
			accepted, found, err := acceptDaemonProcessActionForTest(ctx, fixture.Store, fixture.OrgID,
				fixture.MachineID, fixture.RuntimeID, process.ID, uuid.Nil)
			require.NoError(t, err, "accept %s action", tc.name)
			if !found || accepted.ID != action.ID || accepted.State != executionstore.ProcessActionStateAccepted {
				t.Fatalf("%s action accept = found %v %+v", tc.name, found, accepted)
			}
			exitCode := 0
			fixture.mustCompleteProcess(t, ctx, process.ID, executionstore.ProcessStateExited, &exitCode,
				json.RawMessage(tc.result), fixture.Now.Add(4*time.Second))
			if tc.heartbeat {
				_, err := fixture.Store.Execution().HeartbeatDaemonRuntime(ctx, executionstore.DaemonRuntimeLeaseInput{
					Authority:        fixture.authority(),
					DaemonInstanceID: fixture.DaemonID,
					LeaseTimeout:     time.Hour,
				})
				require.NoError(t, err, "heartbeat daemon runtime")
			}
			updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID,
				fixture.AgentID, actionToolCallID)
			require.NoError(t, err, "get %s action", tc.name)
			if !found || updated.ID != action.ID || updated.State != executionstore.ProcessActionStateAccepted ||
				updated.StateReasonCode != "" {
				t.Fatalf("%s action after process completion = found %v %+v", tc.name, found, updated)
			}
			toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, actionToolCallID)
			require.NoError(t, err, "get %s tool call", tc.name)
			if toolCall.State != executionstore.ToolCallStateWaiting || toolCall.CompletedAt != nil {
				t.Fatalf("accepted %s tool call = %+v", tc.name, toolCall)
			}
		})
	}
}

func TestInterruptRemainsFIFOBehindQueuedWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "interrupt_fifo_queued_action")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"interrupt_fifo_queued_action",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("interrupt_fifo_queued_process", "run_command"),
			builtInProcessToolCallBatchItem("interrupt_fifo_queued_write", "write_process"),
			builtInProcessToolCallBatchItem("interrupt_fifo_queued_interrupt", "stop_process"),
		},
	)
	processToolCallID, writeToolCallID, interruptToolCallID := toolCallIDs[0], toolCallIDs[1], toolCallIDs[2]

	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))
	writeAction := fixture.mustCreateProcessAction(t, ctx, writeToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"queued\n"}`))
	interruptAction := fixture.mustCreateProcessAction(t, ctx, interruptToolCallID, process.ID,
		executionstore.ProcessActionKindInterrupt, json.RawMessage(`{}`))
	require.Equal(t, executionstore.ProcessActionStateQueued, interruptAction.State, "interrupt action = %+v, want queued",
		interruptAction)
	updatedWrite, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID,
		fixture.AgentID, writeToolCallID)
	require.NoError(t, err, "get queued write action")
	require.True(t, found, "queued write action = found %+v", updatedWrite)
	require.Equal(t, writeAction.ID, updatedWrite.ID, "queued write action = found %+v", updatedWrite)
	require.Equal(t, executionstore.ProcessActionStateQueued, updatedWrite.State, "queued write action = found %+v",
		updatedWrite)
	require.Empty(t, updatedWrite.StateReasonCode, "queued write action = found %+v", updatedWrite)
	writeToolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, writeToolCallID)
	require.NoError(t, err, "get write tool call")
	require.Equal(t, executionstore.ToolCallStateWaiting, writeToolCall.State, "queued write tool call = %+v",
		writeToolCall)
	require.Nil(t, writeToolCall.CompletedAt, "queued write tool call = %+v", writeToolCall)
}

func TestTerminateActionRejectsLaterMutationsButAllowsReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "terminate_blocks_later_actions")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"terminate_blocks_later_actions",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("terminate_blocks_later_actions_process", "run_command"),
			builtInProcessToolCallBatchItem("terminate_blocks_later_actions_terminate", "read_process"),
			builtInProcessToolCallBatchItem("terminate_blocks_later_actions_write", "read_process"),
			builtInProcessToolCallBatchItem("terminate_blocks_later_actions_read", "read_process"),
		},
	)
	processToolCallID, terminateToolCallID := toolCallIDs[0], toolCallIDs[1]
	writeToolCallID, readToolCallID := toolCallIDs[2], toolCallIDs[3]

	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    processToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("cat", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))
	_, err = createProcessActionForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    terminateToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessActionInput{
		ProcessID:  process.ID,
		ActionKind: executionstore.ProcessActionKindTerminate,
		Payload:    json.RawMessage(`{}`),
	})
	require.NoError(t, err, "create terminate action")
	_, err = createProcessActionForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    writeToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessActionInput{
		ProcessID:  process.ID,
		ActionKind: executionstore.ProcessActionKindWrite,
		Payload:    json.RawMessage(`{"data":"late\n"}`),
	})
	require.ErrorIs(t, err, storeerr.ErrProcessTerminating,
		"late write after terminate error = %v, want ErrProcessTerminating", err)
	fixture.mustCreateProcessAction(t, ctx, readToolCallID, process.ID, executionstore.ProcessActionKindRead,
		json.RawMessage(`{"cursor":0}`))
}

func TestDaemonProcessActionsGrantOneFIFOActionAtATime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "action_offer_prefix_batch")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"action_offer_prefix_batch",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("action_offer_prefix_batch_process", "run_command"),
			builtInProcessToolCallBatchItem("action_offer_prefix_batch_0", "read_process"),
			builtInProcessToolCallBatchItem("action_offer_prefix_batch_1", "read_process"),
			builtInProcessToolCallBatchItem("action_offer_prefix_batch_2", "read_process"),
		},
	)
	processToolCallID := toolCallIDs[0]

	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))

	var actions []executionstore.ProcessActionRecord
	for i, kind := range []executionstore.ProcessActionKind{
		executionstore.ProcessActionKindWrite,
		executionstore.ProcessActionKindWrite,
		executionstore.ProcessActionKindWrite,
	} {
		payload := json.RawMessage(`{}`)
		if kind == executionstore.ProcessActionKindWrite {
			payload = json.RawMessage(`{"data":"chunk\n"}`)
		}
		action := fixture.mustCreateProcessAction(t, ctx, toolCallIDs[i+1], process.ID, kind, payload)
		actions = append(actions, action)
	}

	offers, err := fixture.Store.Execution().ListDaemonProcessActionOffers(ctx,
		executionstore.DaemonWorkInput{Authority: fixture.authority(), Limit: 10})
	require.NoError(t, err, "list action offers")
	require.Len(t, offers, 1, "initial action offers")
	require.Equal(t, actions[0].ID, offers[0].ID, "initial action offers")
	require.Equal(t, int64(1), offers[0].Seq, "initial action offers")
	if accepted, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        actions[1].ID,
		},
	); err != nil {
		t.Fatalf("accept out-of-order action: %v", err)
	} else if found {
		t.Fatalf("out-of-order accept found %+v, want not found", accepted)
	}
	for i, action := range actions {
		offers, err = fixture.Store.Execution().ListDaemonProcessActionOffers(ctx,
			executionstore.DaemonWorkInput{Authority: fixture.authority(), Limit: 10})
		require.NoError(t, err, "list action offers before action %d", i)
		require.Len(t, offers, 1, "offers before action %d", i)
		require.Equal(t, action.ID, offers[0].ID, "offers before action %d", i)
		accepted, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
			ctx,
			executionstore.AcceptDaemonProcessActionInput{
				Authority: fixture.authority(),
				ProcessID: process.ID,
				ID:        action.ID,
			},
		)
		require.NoError(t, err, "accept action %d", i)
		require.True(t, found, "accepted action %d %+v", i, accepted)
		require.Equal(t, action.ID, accepted.Action.ID, "accepted action %d %+v", i, accepted)
		require.Equal(t, executionstore.ProcessActionStateAccepted, accepted.Action.State, "accepted action %d %+v", i,
			accepted)
		blocked, err := fixture.Store.Execution().ListDaemonProcessActionOffers(ctx,
			executionstore.DaemonWorkInput{Authority: fixture.authority(), Limit: 10})
		require.NoError(t, err, "list offers while action %d accepted", i)
		require.Len(t, blocked, 0, "offers while action %d", i)
		_, err = fixture.Store.Execution().ApplyDaemonProcessAction(
			ctx,
			executionstore.CompleteDaemonProcessActionInput{
				ProjectID: testProjectID,
				AgentID:   fixture.AgentID,
				ProcessID: process.ID,
				ID:        action.ID,
				Authority: fixture.authority(),
				Result:    json.RawMessage(`{}`),
			},
		)
		require.NoError(t, err, "complete action %d", i)
	}
	queued, err := createProcessActionForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    createToolCallForProcessActionTest(t, ctx, fixture, "action_offer_after_accepted_prefix"),
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ID,
			ActionKind: executionstore.ProcessActionKindRead,
			Payload:    json.RawMessage(`{"cursor":0}`),
		},
	)
	require.NoError(t, err, "create action after accepted prefix")
	offers, err = fixture.Store.Execution().ListDaemonProcessActionOffers(ctx,
		executionstore.DaemonWorkInput{Authority: fixture.authority(), Limit: 1})
	require.NoError(t, err, "list action offers after accepted prefix")
	require.Len(t, offers, 1, "offers after accepted prefix")
	require.Equal(t, queued.ID, offers[0].ID, "offers after accepted prefix")
}

func TestAcceptedActionKeepsLaterControlActionsFIFO(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "action_fifo_control")
	toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, "action_fifo_control", []processToolCallBatchItem{
		builtInProcessToolCallBatchItem("action_fifo_control_process", "run_command"),
		builtInProcessToolCallBatchItem("action_fifo_control_write_1", "write_process"),
		builtInProcessToolCallBatchItem("action_fifo_control_write_2", "write_process"),
		builtInProcessToolCallBatchItem("action_fifo_control_interrupt", "stop_process"),
	})
	processToolCallID := toolCallIDs[0]

	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))

	firstWrite := fixture.mustCreateProcessAction(t, ctx, toolCallIDs[1], process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"first\n"}`))
	if _, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        firstWrite.ID,
		},
	); err != nil {
		t.Fatalf("accept first write: %v", err)
	} else if !found {
		t.Fatal("expected first write accept")
	}
	secondWrite := fixture.mustCreateProcessAction(t, ctx, toolCallIDs[2], process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"second\n"}`))
	interrupt := fixture.mustCreateProcessAction(t, ctx, toolCallIDs[3], process.ID,
		executionstore.ProcessActionKindInterrupt, json.RawMessage(`{}`))

	blockedOffers, err := fixture.Store.Execution().ListDaemonProcessActionOffers(ctx,
		executionstore.DaemonWorkInput{Authority: fixture.authority(), Limit: 10})
	require.NoError(t, err, "list offers while first write is accepted")
	require.Len(t, blockedOffers, 0, "offers while first write is accepted")
	if accepted, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        interrupt.ID,
		},
	); err != nil {
		t.Fatalf("accept interrupt out of order: %v", err)
	} else if found {
		t.Fatalf("accepted interrupt out of order: %+v", accepted)
	}
	_, err = fixture.Store.Execution().ApplyDaemonProcessAction(ctx, executionstore.CompleteDaemonProcessActionInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		ProcessID: process.ID,
		ID:        firstWrite.ID,
		Authority: fixture.authority(),
		Result:    json.RawMessage(`{}`),
	})
	require.NoError(t, err, "report first write")
	offers, err := fixture.Store.Execution().ListDaemonProcessActionOffers(ctx,
		executionstore.DaemonWorkInput{Authority: fixture.authority(), Limit: 10})
	require.NoError(t, err, "list offers after first write")
	require.Len(t, offers, 1, "offers after first write")
	require.Equal(t, secondWrite.ID, offers[0].ID, "offers after first write")
	if _, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        secondWrite.ID,
		},
	); err != nil || !found {
		t.Fatalf("accept second write found=%t err=%v", found, err)
	}
	_, err = fixture.Store.Execution().ApplyDaemonProcessAction(ctx, executionstore.CompleteDaemonProcessActionInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		ProcessID: process.ID,
		ID:        secondWrite.ID,
		Authority: fixture.authority(),
		Result:    json.RawMessage(`{}`),
	})
	require.NoError(t, err, "report second write")
	offers, err = fixture.Store.Execution().ListDaemonProcessActionOffers(ctx,
		executionstore.DaemonWorkInput{Authority: fixture.authority(), Limit: 10})
	require.NoError(t, err, "list offers after second write")
	require.Len(t, offers, 1, "offers after second write")
	require.Equal(t, interrupt.ID, offers[0].ID, "offers after second write")
}

func TestCompleteProcessPreservesAcceptedTerminateEvidence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "complete_process_terminate_action")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"complete_process_terminate_action",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("complete_process_terminate_action_process", "run_command"),
			builtInProcessToolCallBatchItem("complete_process_terminate_action_terminate", "stop_process"),
		},
	)
	processToolCallID, terminateToolCallID := toolCallIDs[0], toolCallIDs[1]

	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))
	action := fixture.mustCreateProcessAction(t, ctx, terminateToolCallID, process.ID,
		executionstore.ProcessActionKindTerminate, json.RawMessage(`{}`))
	fixture.mustAcceptProcessAction(t, ctx, process.ID, uuid.Nil)
	_, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ID:            process.ID,
		Authority:     fixture.authority(),
		State:         executionstore.ProcessStateKilled,
		SourceEndedAt: fixture.Now.Add(4 * time.Second),
	})
	require.NoError(t, err, "complete daemon process")
	updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		terminateToolCallID)
	require.NoError(t, err, "get terminate action")
	if !found || updated.ID != action.ID ||
		updated.State != executionstore.ProcessActionStateAccepted ||
		updated.StateReasonCode != "" {
		t.Fatalf("accepted terminate after complete process = found %v %+v", found, updated)
	}
	reportInput := executionstore.CompleteDaemonProcessActionInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ProcessID:       process.ID,
		ID:              action.ID,
		Authority:       fixture.authority(),
		StateReasonCode: "already_stopped",
	}
	application, err := fixture.Store.Execution().ApplyDaemonProcessAction(ctx, reportInput)
	require.NoError(t, err, "late terminate report = %+v", application)
	require.True(t, application.ToolResultCommitted, "late terminate report = %+v", application)
	require.Equal(t, "already_stopped", application.Action.StateReasonCode, "late terminate application = %+v",
		application)
	replayed, err := fixture.Store.Execution().ApplyDaemonProcessAction(ctx, reportInput)
	require.NoError(t, err, "replayed late terminate report = %+v", replayed)
	require.True(t, replayed.ToolResultCommitted, "replayed late terminate report = %+v", replayed)
	require.Equal(t, "already_stopped", replayed.Action.StateReasonCode, "replayed late terminate report = %+v", replayed)
	resolved, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		terminateToolCallID)
	require.NoError(t, err, "get resolved terminate action")
	if !found || resolved.ID != action.ID ||
		resolved.State != executionstore.ProcessActionStateApplied ||
		resolved.StateReasonCode != "already_stopped" {
		t.Fatalf("terminate action after late report = found %v %+v", found, resolved)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, terminateToolCallID)
	require.NoError(t, err, "get terminate tool call")
	assertCompletedProcessActionResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessActionStateApplied)
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "already_stopped")
}

func TestQueuedTerminateFailsWhenProcessBecomesUnknown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "queued_terminate_process_unknown")
	process := startRunningProcessForReadTest(t, ctx, fixture, "queued_terminate_process_unknown", nil)
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "queued_terminate_process_unknown_stop", "stop_process")
	action := fixture.mustCreateProcessAction(t, ctx, toolCallID, process.ID, executionstore.ProcessActionKindTerminate,
		json.RawMessage(`{}`))
	_, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 process.ID,
		Authority:          fixture.authority(),
		State:              executionstore.ProcessStateUnknown,
		StateReasonCode:    "containment_unproven",
		StateReasonMessage: "the process may still exist",
		SourceEndedAt:      fixture.Now.Add(4 * time.Second),
	})
	require.NoError(t, err, "mark process unknown")
	updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		toolCallID)
	require.NoError(t, err, "get queued terminate")
	if !found ||
		updated.ID != action.ID ||
		updated.State != executionstore.ProcessActionStateFailed ||
		updated.StateReasonCode != "process_state_unknown" {
		t.Fatalf("queued terminate after unknown process = found %t %+v", found, updated)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get terminate tool call")
	assertCompletedProcessActionResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessActionStateFailed)
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "process_state_unknown")

	interruptToolCallID := createToolCallForProcessTest(t, ctx, fixture, "interrupt_unknown_process", "stop_process")
	_, err = createProcessActionForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    interruptToolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ID,
			ActionKind: executionstore.ProcessActionKindInterrupt,
			Payload:    json.RawMessage(`{}`),
		},
	)
	require.ErrorIs(t, err, storeerr.ErrProcessStateUnknown,
		"interrupt unknown process error = %v, want ErrProcessStateUnknown", err)
	if _, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		interruptToolCallID); err != nil || found {
		t.Fatalf("interrupt unknown process action found=%t err=%v", found, err)
	}
}

func TestUnknownTerminateRemainsMutationBarrier(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "unknown_terminate_barrier")
	process := startRunningProcessForReadTest(t, ctx, fixture, "unknown_terminate_barrier", nil)
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"unknown_terminate_barrier_actions",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("unknown_terminate_barrier_stop", "stop_process"),
			builtInProcessToolCallBatchItem("unknown_terminate_barrier_write", "write_process"),
			builtInProcessToolCallBatchItem("unknown_terminate_barrier_interrupt", "stop_process"),
			builtInProcessToolCallBatchItem("unknown_terminate_barrier_terminate", "stop_process"),
			builtInProcessToolCallBatchItem("unknown_terminate_barrier_read", "read_process"),
		},
	)
	toolCallIDsByLabel := map[string]uuid.UUID{
		"unknown_terminate_barrier_stop":      toolCallIDs[0],
		"unknown_terminate_barrier_write":     toolCallIDs[1],
		"unknown_terminate_barrier_interrupt": toolCallIDs[2],
		"unknown_terminate_barrier_terminate": toolCallIDs[3],
		"unknown_terminate_barrier_read":      toolCallIDs[4],
	}
	createAction := func(
		label string,
		kind executionstore.ProcessActionKind,
		at time.Time,
	) (executionstore.ProcessActionRecord, error) {
		return createProcessActionForTest(
			ctx,
			fixture.Store,
			executionstore.ExecuteToolCallInput{
				ProjectID:     testProjectID,
				AgentID:       fixture.AgentID,
				ToolCallID:    toolCallIDsByLabel[label],
				RuntimeLockID: fixture.Lock.ID,
			},
			executionstore.CreateProcessActionInput{
				ProcessID:  process.ID,
				ActionKind: kind,
				Payload:    json.RawMessage(`{}`),
			},
		)
	}

	terminate, err := createAction("unknown_terminate_barrier_stop", executionstore.ProcessActionKindTerminate,
		fixture.Now.Add(3*time.Second))
	require.NoError(t, err, "create terminate")
	fixture.mustAcceptProcessAction(t, ctx, process.ID, terminate.ID)
	application, err := fixture.Store.Execution().MarkDaemonProcessActionUnknown(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			ProjectID:          testProjectID,
			AgentID:            fixture.AgentID,
			ProcessID:          process.ID,
			ID:                 terminate.ID,
			Authority:          fixture.authority(),
			StateReasonCode:    "containment_unproven",
			StateReasonMessage: "the process may still exist",
		},
	)
	if err != nil || application.Action.State != executionstore.ProcessActionStateUnknown {
		t.Fatalf("mark terminate unknown = %+v err=%v", application, err)
	}

	for index, test := range []struct {
		name string
		kind executionstore.ProcessActionKind
	}{
		{name: "write", kind: executionstore.ProcessActionKindWrite},
		{name: "interrupt", kind: executionstore.ProcessActionKindInterrupt},
		{name: "terminate", kind: executionstore.ProcessActionKindTerminate},
	} {
		_, err := createAction("unknown_terminate_barrier_"+test.name, test.kind,
			fixture.Now.Add(time.Duration(6+index)*time.Second))
		require.ErrorIs(t, err, storeerr.ErrProcessTerminating, "%s after unknown terminate error = %v", test.name, err)
	}
	read, err := createAction("unknown_terminate_barrier_read", executionstore.ProcessActionKindRead,
		fixture.Now.Add(9*time.Second))
	require.NoError(t, err, "read after unknown terminate = %+v", read)
	require.Equal(t, executionstore.ProcessActionStateQueued, read.State, "read after unknown terminate = %+v", read)
}

func TestQueuedTerminateSucceedsWhenProcessAlreadyStopped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "queued_terminate_process_killed")
	process := startRunningProcessForReadTest(t, ctx, fixture, "queued_terminate_process_killed", nil)
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "queued_terminate_process_killed_stop", "stop_process")
	action := fixture.mustCreateProcessAction(t, ctx, toolCallID, process.ID, executionstore.ProcessActionKindTerminate,
		json.RawMessage(`{}`))
	_, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ID:            process.ID,
		Authority:     fixture.authority(),
		State:         executionstore.ProcessStateKilled,
		SourceEndedAt: fixture.Now.Add(4 * time.Second),
	})
	require.NoError(t, err, "mark process killed")
	updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		toolCallID)
	require.NoError(t, err, "get queued terminate")
	if !found ||
		updated.ID != action.ID ||
		updated.State != executionstore.ProcessActionStateApplied ||
		updated.StateReasonCode != "already_stopped" ||
		updated.StateReasonMessage != "" {
		t.Fatalf("queued terminate after killed process = found %t %+v", found, updated)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get terminate tool call")
	assertCompletedProcessActionResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessActionStateApplied)
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "already_stopped")

	repeatedToolCallID := createToolCallForProcessTest(t, ctx, fixture, "queued_terminate_process_killed_stop_again",
		"stop_process")
	_, err = createProcessActionForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    repeatedToolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ID,
			ActionKind: executionstore.ProcessActionKindTerminate,
			Payload:    json.RawMessage(`{}`),
		},
	)
	require.ErrorIs(t, err, storeerr.ErrProcessAlreadyStopped,
		"repeated terminate error = %v, want ErrProcessAlreadyStopped", err)
}

func TestDuplicateDaemonProcessActionReportReplaysTerminalState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		state         executionstore.ProcessActionState
		reasonCode    string
		reasonMessage string
		wantError     string
	}{
		{name: "applied", state: executionstore.ProcessActionStateApplied},
		{
			name:          "failed_message",
			state:         executionstore.ProcessActionStateFailed,
			reasonCode:    "read_failed",
			reasonMessage: "read pipe closed",
			wantError:     "read pipe closed",
		},
		{
			name:          "unknown",
			state:         executionstore.ProcessActionStateUnknown,
			reasonCode:    "action_outcome_unknown",
			reasonMessage: "action crossed its effect boundary",
			wantError:     "action crossed its effect boundary",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newProcessDaemonFixture(t, ctx, "action_report_replay_"+tt.name)
			toolCallIDs := createToolCallBatchForProcessTest(
				t,
				ctx,
				fixture,
				"action_report_replay_"+tt.name,
				[]processToolCallBatchItem{
					builtInProcessToolCallBatchItem("action_report_replay_process_"+tt.name, "run_command"),
					builtInProcessToolCallBatchItem("action_report_replay_action_"+tt.name, "read_process"),
				},
			)
			processToolCallID, actionToolCallID := toolCallIDs[0], toolCallIDs[1]

			process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
			fixture.mustAcceptProcess(t, ctx, uuid.Nil)
			markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))
			action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
				executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"replay"}`))
			fixture.mustAcceptProcessAction(t, ctx, process.ID, action.ID)
			if _, found, err := acceptDaemonProcessActionForTest(ctx, fixture.Store, testOrgID, fixture.MachineID,
				fixture.RuntimeID, process.ID, action.ID); err != nil {
				t.Fatalf("repeat action accept: %v", err)
			} else if found {
				t.Fatal("accepted action should not accept a second time")
			}

			input := executionstore.CompleteDaemonProcessActionInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				ProcessID:          process.ID,
				ID:                 action.ID,
				Authority:          fixture.authority(),
				StateReasonCode:    tt.reasonCode,
				StateReasonMessage: tt.reasonMessage,
			}
			first, err := fixture.Store.Execution().IntegrationCompleteDaemonProcessAction(ctx, input, tt.state)
			require.NoError(t, err, "complete process action")
			require.True(t, first.ToolResultCommitted, "first process action report was not committed: %+v", first)
			require.Equal(t, tt.state, first.Action.State, "first process action report was not committed: %+v", first)
			toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID,
				actionToolCallID)
			require.NoError(t, err, "get completed action tool call")
			var resultParts []struct {
				Type  string `json:"type"`
				Value struct {
					Error string `json:"error"`
				} `json:"value"`
			}
			require.NoError(t, json.Unmarshal(toolCall.ResultContentParts, &resultParts), "decode action tool result")
			require.Len(t, resultParts, 1, "action tool result = %s", toolCall.ResultContentParts)
			require.Equal(t, "structured_data", resultParts[0].Type, "action tool result = %s", toolCall.ResultContentParts)
			require.Equal(t, tt.wantError, resultParts[0].Value.Error, "action tool result = %s", toolCall.ResultContentParts)

			second, err := fixture.Store.Execution().IntegrationCompleteDaemonProcessAction(ctx, input, tt.state)
			require.NoError(t, err, "duplicate process action should replay")
			require.True(t, second.ToolResultCommitted, "unexpected replay action: %+v", second)
			require.Equal(t, first.Action.ID, second.Action.ID, "unexpected replay action: %+v", second)
			require.Equal(t, tt.state, second.Action.State, "unexpected replay action: %+v", second)

			input.Result = json.RawMessage(`{"output":"different"}`)
			conflict, err := fixture.Store.Execution().IntegrationCompleteDaemonProcessAction(ctx, input, tt.state)
			require.NoError(t, err, "conflicting duplicate process action = %+v", conflict)
			require.False(t, conflict.ToolResultCommitted, "conflicting duplicate process action = %+v", conflict)
		})
	}
}

func TestDaemonProcessActionReportRetainsEvidenceWhenAnotherToolResultWon(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "action_completion_requires_own_result")
	processToolCallID := createToolCallForProcessTest(t, ctx, fixture, "action_completion_requires_own_result_process",
		"run_command")
	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(2*time.Second))

	actionToolCallID := createToolCallForProcessTest(t, ctx, fixture, "action_completion_requires_own_result_action",
		"write_process")
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello\n"}`))
	fixture.mustAcceptProcessAction(t, ctx, process.ID, action.ID)
	forceToolCallResultForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID, actionToolCallID,
		executionstore.ToolResultOutcomeFailed, json.RawMessage(`{"code":"externally_resolved"}`))

	application, err := fixture.Store.Execution().ApplyDaemonProcessAction(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			ProcessID: process.ID,
			ID:        action.ID,
			Authority: fixture.authority(),
		},
	)
	require.NoError(t, err, "apply process action after another result won")
	require.False(t, application.ToolResultCommitted, "action report incorrectly claimed the existing result: %+v",
		application)
	current, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		actionToolCallID)
	require.NoError(t, err, "get process action found")
	require.True(t, found, "get process action found")
	require.Equal(t, executionstore.ProcessActionStateApplied, current.State, "action state")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, actionToolCallID)
	require.NoError(t, err, "get externally resolved tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "externally_resolved")
}

func TestProcessActionAcceptRequiresCurrentMachineRuntimeAndActiveGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "action_accept")
	toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, "action_accept", []processToolCallBatchItem{
		builtInProcessToolCallBatchItem("action_accept_process", "read_process"),
		builtInProcessToolCallBatchItem("action_accept_write", "read_process"),
		builtInProcessToolCallBatchItem("action_accept_replay", "read_process"),
		builtInProcessToolCallBatchItem("action_accept_after_revoke", "read_process"),
	})
	processToolCallID, actionToolCallID := toolCallIDs[0], toolCallIDs[1]
	replayToolCallID, afterRevokeToolCallID := toolCallIDs[2], toolCallIDs[3]

	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	if _, err := createProcessActionForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    actionToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessActionInput{
		ProcessID:  process.ID,
		ActionKind: executionstore.ProcessActionKindWrite,
		Payload:    json.RawMessage(`{"data":"hello\n"}`),
	}); !errors.Is(err, storeerr.ErrRuntimeLockInactive) {
		t.Fatalf("create process action before process start error = %v, want ErrRuntimeLockInactive", err)
	}
	if _, found, err := acceptDaemonProcessActionForTest(ctx, fixture.Store, testOrgID, fixture.MachineID,
		fixture.RuntimeID, process.ID, uuid.Nil); err != nil {
		t.Fatalf("accept action before process accept: %v", err)
	} else if found {
		t.Fatal("action should not accept before the process is granted and running")
	}
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(3500*time.Millisecond))
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello\n"}`))
	_, err := fixture.Store.Execution().DeleteProjectMachineGrant(ctx, testOrgID, testProjectID, fixture.GrantID)
	require.NoError(t, err, "revoke grant")
	_, err = createProcessActionForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    replayToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessActionInput{
		ProcessID:  process.ID,
		ActionKind: executionstore.ProcessActionKindWrite,
		Payload:    json.RawMessage(`{"data":"hello\n"}`),
	})
	require.Error(t, err,
		"new process action should fail after project machine grant revocation while an earlier action is still queued")
	_, err = createProcessActionForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    afterRevokeToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessActionInput{
		ProcessID:  process.ID,
		ActionKind: executionstore.ProcessActionKindWrite,
		Payload:    json.RawMessage(`{"data":"after revoke\n"}`),
	})
	require.Error(t, err, "create process action should fail after project machine grant revocation")
	if _, found, err := acceptDaemonProcessActionForTest(ctx, fixture.Store, testOrgID, fixture.MachineID,
		fixture.RuntimeID, process.ID, uuid.Nil); err != nil {
		t.Fatalf("accept action after revoke: %v", err)
	} else if found {
		t.Fatalf("action %s should not accept after project machine grant revocation", action.ID)
	}
}

func TestAcceptDaemonProcessActionRejectsKnownActionAfterProjectMachineGrantRevocation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "action_direct_accept_after_grant_revoke")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"action_direct_accept_after_grant_revoke",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("action_direct_accept_after_grant_revoke_process", "run_command"),
			builtInProcessToolCallBatchItem("action_direct_accept_after_grant_revoke_write", "read_process"),
		},
	)
	processToolCallID, actionToolCallID := toolCallIDs[0], toolCallIDs[1]
	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(1500*time.Millisecond))
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello\n"}`))
	_, err := fixture.Store.Execution().DeleteProjectMachineGrant(ctx, testOrgID, testProjectID, fixture.GrantID)
	require.NoError(t, err, "revoke grant")
	if _, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        action.ID,
		},
	); err != nil {
		t.Fatalf("direct accept action after grant revoke: %v", err)
	} else if found {
		t.Fatal("direct action accept should not succeed after project machine grant revocation")
	}
}

func TestProcessActionReplayRejectsDifferentTargetProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "action_replay_target")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"action_replay_target",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("action_replay_process_one", "read_process"),
			builtInProcessToolCallBatchItem("action_replay_process_two", "read_process"),
			builtInProcessToolCallBatchItem("action_replay_write", "read_process"),
		},
	)
	processOneToolCallID, processTwoToolCallID := toolCallIDs[0], toolCallIDs[1]
	actionToolCallID := toolCallIDs[2]

	processOne := fixture.mustStartShellProcess(t, ctx, processOneToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, processOne.ID)
	markProcessStartedForTest(t, ctx, fixture, processOne, fixture.Now.Add(750*time.Millisecond))
	processTwo := fixture.mustStartShellProcess(t, ctx, processTwoToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, processTwo.ID)
	markProcessStartedForTest(t, ctx, fixture, processTwo, fixture.Now.Add(1750*time.Millisecond))
	payload := json.RawMessage(`{"data":"hello\n"}`)
	fixture.mustCreateProcessAction(t, ctx, actionToolCallID, processOne.ID, executionstore.ProcessActionKindWrite,
		payload)
	if _, err := createProcessActionForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    actionToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessActionInput{
		ProcessID:  processTwo.ID,
		ActionKind: executionstore.ProcessActionKindWrite,
		Payload:    payload,
	}); !errors.Is(err, storeerr.ErrIdempotencyConflict) {
		t.Fatalf("same tool call replay against a different process error = %v, want ErrIdempotencyConflict", err)
	}
}

func TestProcessAndActionReplayByToolCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "replay_by_tool_call")
	toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, "replay_by_tool_call", []processToolCallBatchItem{
		builtInProcessToolCallBatchItem("replay_new_runtime_process", "read_process"),
		builtInProcessToolCallBatchItem("replay_new_runtime_action", "read_process"),
	})
	processToolCallID, actionToolCallID := toolCallIDs[0], toolCallIDs[1]

	processTransaction := executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    processToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}
	processInput := executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("cat", "sh", "pipe"),
		AgentMachineBindingID: fixture.BindingID,
	}
	process, err := startProcessForTest(ctx, fixture.Store, processTransaction, processInput)
	require.NoError(t, err, "start process")
	binding := getAgentMachineBindingForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID, fixture.BindingID)
	_, err = fixture.Store.q.UpdateAttachedAgentMachineBindingConfig(
		ctx,
		dbsqlc.UpdateAttachedAgentMachineBindingConfigParams{
			Description:      binding.Description,
			Cwd:              "/changed",
			EnvOverlay:       binding.EnvOverlay,
			SecretEnvOverlay: binding.SecretEnvOverlay,
			ProjectID:        testProjectID,
			AgentID:          fixture.AgentID,
			ID:               fixture.BindingID,
		},
	)
	require.NoError(t, err, "update binding defaults before replay")
	replayedProcess, err := startProcessForTest(ctx, fixture.Store, processTransaction, processInput)
	require.NoError(t, err, "replay process by tool call")
	require.Equal(t, process.ID, replayedProcess.ID, "replayed process id")
	require.Equal(t, "/work", replayedProcess.Cwd, "replayed process cwd")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(2300*time.Millisecond))
	otherMachine, err := fixture.Store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Replay target machine",
		IdempotencyKey: "idem-machine-replay-target",
	})
	require.NoError(t, err, "create replay target machine")
	otherGrant, _, err := fixture.Store.Execution().CreateProjectMachineGrant(
		ctx,
		executionstore.CreateProjectMachineGrantInput{
			OrgID:          testOrgID,
			ProjectID:      testProjectID,
			MachineID:      otherMachine.ID,
			IdempotencyKey: "idem-grant-replay-target",
		},
	)
	require.NoError(t, err, "create replay target grant")
	otherBinding, err := executionstore.IntegrationInsertAgentMachineBindingTx(
		ctx,
		fixture.Store.q,
		executionstore.IntegrationInsertAgentMachineBindingInput{
			ProjectID:             testProjectID,
			AgentID:               fixture.AgentID,
			ProjectMachineGrantID: otherGrant.ID,
			BindingKind:           "explicit",
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err, "bind replay target machine")
	conflictingProcessInput := processInput
	conflictingProcessInput.AgentMachineBindingID = otherBinding.ID
	_, err = startProcessForTest(ctx, fixture.Store, processTransaction, conflictingProcessInput)
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict, "replay process against different binding error")

	actionTransaction := executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    actionToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}
	actionInput := executionstore.CreateProcessActionInput{
		ProcessID:  process.ID,
		ActionKind: executionstore.ProcessActionKindWrite,
		Payload:    json.RawMessage(`{"data":"hello\n"}`),
	}
	action, err := createProcessActionForTest(ctx, fixture.Store, actionTransaction, actionInput)
	require.NoError(t, err, "create process action")
	replayedAction, err := createProcessActionForTest(ctx, fixture.Store, actionTransaction, actionInput)
	require.NoError(t, err, "replay action by tool call")
	require.Equal(t, action.ID, replayedAction.ID, "replayed action id")
}

func TestCreateProcessActionMissingProcessReturnsNotFound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "missing_process_action")
	actionToolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "missing_process_action")

	_, err := createProcessActionForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    actionToolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessActionInput{
		ProcessID:  testID("missing-process-action-target"),
		ActionKind: executionstore.ProcessActionKindRead,
		Payload:    json.RawMessage(`{"cursor":0,"max_bytes":4096,"wait_ms":0}`),
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "missing process action error = %v, want ErrNotFound", err)
}
