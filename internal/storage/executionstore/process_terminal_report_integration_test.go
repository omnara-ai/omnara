//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestQueuedProcessFailureSkipsCompletedToolCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "queued_process_failure_skips_completed_tool")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "queued_process_failure_skips_completed_tool",
		"run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 3600")
	cancelToolCallForTest(t, ctx, fixture.Store, fixture.AgentID, toolCallID)

	_, err := fixture.Store.q.MarkQueuedProcessFailedByMachine(ctx, dbsqlc.MarkQueuedProcessFailedByMachineParams{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		OrgID:           fixture.OrgID,
		MachineID:       fixture.MachineID,
		StateReasonCode: storeutil.TextFromEmpty(executionstore.ProcessToolReasonMachineUnreachable),
	})
	require.ErrorIs(t, err, pgx.ErrNoRows, "mark queued process with completed tool call err=%v, want no rows", err)
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	if current.State != executionstore.ProcessStateQueued || current.SourceEndedAt != nil {
		t.Fatalf("process after completed-tool failure attempt = %+v, want queued", current)
	}
}

func TestDaemonReportsRejectTerminalProcessThatWasNeverGranted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "ungranted_terminal_report")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "ungranted_terminal_report", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "echo should-not-run")
	appendStopEventForProcessTest(t, ctx, fixture)

	terminal, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get canceled process")
	if terminal.State != executionstore.ProcessStateFailed ||
		terminal.ExecutionGrantedAt != nil ||
		terminal.StateReasonCode != "agent_canceled_before_grant" {
		t.Fatalf("canceled process = %+v, want terminal without an execution grant", terminal)
	}

	_, err = fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		SourceStartedAt: fixture.Now.Add(2 * time.Second),
	})
	require.ErrorIs(t, err, storeerr.ErrProcessExecutionNotGranted, "started report for never-granted process error")
	exitCode := 0
	_, err = fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		State:           executionstore.ProcessStateExited,
		ExitCode:        &exitCode,
		SourceStartedAt: fixture.Now.Add(2 * time.Second),
		SourceEndedAt:   fixture.Now.Add(3 * time.Second),
	})
	require.ErrorIs(t, err, storeerr.ErrProcessExecutionNotGranted, "terminal report for never-granted process error")

	unchanged, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process after rejected reports")
	if unchanged.State != terminal.State ||
		unchanged.StateReasonCode != terminal.StateReasonCode ||
		unchanged.ExecutionGrantedAt != nil {
		t.Fatalf("rejected reports changed process: before=%+v after=%+v", terminal, unchanged)
	}
}

func TestDaemonProcessFailureBeforeStartHasNoSourceTimes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "failed_before_start_source_times")
	toolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "failed_before_start_source_times")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "invalid launch")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	input := executionstore.CompleteDaemonProcessInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 process.ID,
		Authority:          fixture.authority(),
		State:              executionstore.ProcessStateFailed,
		StateReasonCode:    "start_failed",
		StateReasonMessage: "command did not start",
	}
	application, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, input)
	require.NoError(t, err, "complete failed process")
	require.Equal(t, executionstore.ProcessStateFailed, application.Process.State, "failed-before-start process = %+v",
		application.Process)
	require.Nil(t, application.Process.SourceStartedAt, "failed-before-start process = %+v", application.Process)
	require.Nil(t, application.Process.SourceEndedAt, "failed-before-start process = %+v", application.Process)
	require.False(t, application.Process.StateChangedAt.IsZero(), "failed-before-start process = %+v", application.Process)
	replay, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, input)
	require.NoError(t, err, "replay failed process completion")
	require.Equal(t, process.ID, replay.Process.ID, "failed-before-start replay = %+v", replay.Process)
	require.Nil(t, replay.Process.SourceEndedAt, "failed-before-start replay = %+v", replay.Process)
}

func TestProcessCompletionDoesNotOverwriteCompletedObservationToolCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "completed_observation_skips_completed_tool")
	processToolCallID := createToolCallForProcessTest(t, ctx, fixture,
		"completed_observation_skips_completed_tool_process", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(2*time.Second))
	actionToolCallID := createToolCallForProcessTest(t, ctx, fixture, "completed_observation_skips_completed_tool",
		"write_process")
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello"}`))
	endedAt := fixture.Now.Add(4 * time.Second)
	cancelToolCallForTest(t, ctx, fixture.Store, fixture.AgentID, actionToolCallID)

	exitCode := 0
	fixture.mustCompleteProcess(t, ctx, process.ID, executionstore.ProcessStateExited, &exitCode,
		json.RawMessage(`{"output":"done","cursor":0,"next_cursor":4,"truncated":false}`), endedAt)
	current, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		actionToolCallID)
	require.NoError(t, err, "get write action")
	if !found || current.ID != action.ID || current.State != executionstore.ProcessActionStateQueued {
		t.Fatalf("write action after process completion found=%v action=%+v, want queued", found, current)
	}
}

func TestDuplicateDaemonProcessFinishedReportReplaysTerminalState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "process_finished_replay")
	toolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "process_finished_replay")

	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "echo hi")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	exitCode := 0
	input := executionstore.CompleteDaemonProcessInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		State:           executionstore.ProcessStateExited,
		ExitCode:        &exitCode,
		Result:          json.RawMessage(`{"output":"hi\n","cursor":0,"next_cursor":3,"truncated":false}`),
		SourceStartedAt: fixture.Now.Add(time.Second),
		SourceEndedAt:   fixture.Now.Add(2 * time.Second),
	}
	first, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, input)
	require.NoError(t, err, "complete daemon process")
	require.True(t, first.ToolResultCommitted, "first terminal report was not committed: %+v", first)
	second, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, input)
	require.NoError(t, err, "duplicate complete daemon process should replay")
	require.True(t, second.ToolResultCommitted, "unexpected replay record: %+v", second)
	require.Equal(t, first.Process.ID, second.Process.ID, "unexpected replay record: %+v", second)
	require.Equal(t, executionstore.ProcessStateExited, second.Process.State, "unexpected replay record: %+v", second)
	require.NotNil(t, second.Process.ExitCode, "unexpected replay record: %+v", second)
	require.Equal(t, exitCode, *second.Process.ExitCode, "unexpected replay record: %+v", second)
	input.Result = json.RawMessage(`{"output":"different\n"}`)
	conflict, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, input)
	require.NoError(t, err, "conflicting duplicate complete daemon process = %+v", conflict)
	require.False(t, conflict.ToolResultCommitted, "conflicting duplicate complete daemon process = %+v", conflict)
}

func TestCompleteDaemonProcessRejectsReversedSourceTimes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "process_finished_fast_command")
	toolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "process_finished_fast_command")

	process, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("echo fast", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start process")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	exitCode := 0
	endedAt := fixture.Now.Add(1500 * time.Millisecond)
	_, err = fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		State:           executionstore.ProcessStateExited,
		ExitCode:        &exitCode,
		Result:          json.RawMessage(`{"output":"fast\n","cursor":0,"next_cursor":5,"truncated":false}`),
		SourceStartedAt: fixture.Now.Add(2 * time.Second),
		SourceEndedAt:   endedAt,
	})
	require.Error(t, err, "complete daemon process with reversed source times succeeded")
}

func TestDaemonProcessFinishedPreservesAcceptedWriteEvidence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "process_finished_late_write")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"process_finished_late_write",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("process_finished_late_write_process", "run_command"),
			builtInProcessToolCallBatchItem("process_finished_late_write_action", "write_process"),
		},
	)
	processToolCallID, writeInputToolCallID := toolCallIDs[0], toolCallIDs[1]

	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(1500*time.Millisecond))
	action := fixture.mustCreateProcessAction(t, ctx, writeInputToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"x"}`))
	fixture.mustAcceptProcessAction(t, ctx, process.ID, action.ID)
	exitCode := 0
	endedAt := fixture.Now.Add(3 * time.Second)
	fixture.mustCompleteProcess(t, ctx, process.ID, executionstore.ProcessStateExited, &exitCode,
		json.RawMessage(`{"output":"","cursor":0,"next_cursor":0,"truncated":false}`), endedAt)
	resolved, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		writeInputToolCallID)
	require.NoError(t, err, "get resolved write input action")
	if !found || resolved.ID != action.ID ||
		resolved.State != executionstore.ProcessActionStateAccepted ||
		resolved.StateReasonCode != "" {
		t.Fatalf("write action after process terminal = found %v %+v", found, resolved)
	}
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
	require.NoError(t, err, "late write action report = %+v", application)
	require.True(t, application.ToolResultCommitted, "late write action report = %+v", application)
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, writeInputToolCallID)
	require.NoError(t, err, "get write input tool call")
	assertCompletedProcessActionResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessActionStateApplied)
}
