//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestProcessReadCursorAdvancesOnlyForCommittedImplicitResults(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "read_cursor")
	process := startRunningProcessForReadTest(t, ctx, fixture, "read_cursor",
		json.RawMessage(`{"output":"boot","cursor":0,"next_cursor":4,"truncated":false}`))
	assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 4)

	implicitToolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "read_cursor_implicit")
	implicit, err := createProcessActionForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    implicitToolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ID,
			ActionKind: executionstore.ProcessActionKindRead,
			Payload:    json.RawMessage(`{}`),
		},
	)
	require.NoError(t, err)
	implicitGrant, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        implicit.ID,
		},
	)
	require.NoError(t, err, "accept implicit read found")
	require.True(t, found, "accept implicit read found")
	require.Equal(t, int64(4), implicitGrant.DefaultOutputCursor, "implicit read grant = %+v", implicitGrant)
	require.Equal(t, executionstore.ProcessStateRunning, implicitGrant.ProcessState, "implicit read grant = %+v",
		implicitGrant)
	publicProcessID := publicResourceID(publicid.KindProcess, process.ID)
	implicitResult := json.RawMessage(`{"process_id":"` + publicProcessID +
		`","output":"next","cursor":4,"next_cursor":8,"truncated":false}`)
	applied, err := fixture.Store.Execution().ApplyDaemonProcessAction(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			ProcessID: process.ID,
			ID:        implicit.ID,
			Authority: fixture.authority(),
			Result:    implicitResult,
		},
	)
	require.NoError(t, err, "apply implicit read = %+v", applied)
	require.True(t, applied.ToolResultCommitted, "apply implicit read = %+v", applied)
	assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 8)

	replayed, err := fixture.Store.Execution().ApplyDaemonProcessAction(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			ProcessID: process.ID,
			ID:        implicit.ID,
			Authority: fixture.authority(),
			Result:    implicitResult,
		},
	)
	require.NoError(t, err, "replay implicit read = %+v", replayed)
	require.True(t, replayed.ToolResultCommitted, "replay implicit read = %+v", replayed)
	require.Equal(t, executionstore.ProcessActionStateApplied, replayed.Action.State, "replay implicit read = %+v",
		replayed)
	assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 8)

	explicitToolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "read_cursor_explicit")
	explicit, err := createProcessActionForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    explicitToolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ID,
			ActionKind: executionstore.ProcessActionKindRead,
			Payload:    json.RawMessage(`{"cursor":0}`),
		},
	)
	require.NoError(t, err)
	if _, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        explicit.ID,
		},
	); err != nil || !found {
		t.Fatalf("accept explicit read found=%t err=%v", found, err)
	}
	explicitResult := json.RawMessage(`{"process_id":"` + publicProcessID +
		`","output":"allbytes","cursor":0,"next_cursor":8,"truncated":false}`)
	if application, err := fixture.Store.Execution().ApplyDaemonProcessAction(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			ProcessID: process.ID,
			ID:        explicit.ID,
			Authority: fixture.authority(),
			Result:    explicitResult,
		},
	); err != nil || !application.ToolResultCommitted {
		t.Fatalf("apply explicit read = %+v err=%v", application, err)
	}
	assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 8)

	exitCode := 7
	endedAt := fixture.Now.Add(10 * time.Second)
	_, err = fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 process.ID,
		Authority:          fixture.authority(),
		State:              executionstore.ProcessStateExited,
		ExitCode:           &exitCode,
		StateReasonCode:    "command_failed",
		StateReasonMessage: "command exited with status 7",
		SourceEndedAt:      endedAt,
	})
	require.NoError(t, err)
	assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 8)
	terminalToolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "read_cursor_terminal")
	terminalRead, err := createProcessActionForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    terminalToolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ID,
			ActionKind: executionstore.ProcessActionKindRead,
			Payload:    json.RawMessage(`{}`),
		},
	)
	require.NoError(t, err)
	terminalGrant, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        terminalRead.ID,
		},
	)
	require.NoError(t, err, "accept terminal read found")
	require.True(t, found, "accept terminal read found")
	require.Equal(t, executionstore.ProcessStateExited, terminalGrant.ProcessState, "terminal read grant = %+v",
		terminalGrant)
	require.Equal(t, int64(8), terminalGrant.DefaultOutputCursor, "terminal read grant = %+v", terminalGrant)
	terminalObservation := json.RawMessage(`{"process_id":"` + publicProcessID +
		`","state":"running","output":"tail","cursor":8,"next_cursor":12,"truncated":false,"done":false}`)
	if application, err := fixture.Store.Execution().ApplyDaemonProcessAction(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			ProcessID: process.ID,
			ID:        terminalRead.ID,
			Authority: fixture.authority(),
			Result:    terminalObservation,
		},
	); err != nil || !application.ToolResultCommitted {
		t.Fatalf("apply terminal read = %+v err=%v", application, err)
	}
	assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 12)

	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, terminalToolCallID)
	require.NoError(t, err)
	completed := completedToolCallForTest(t, fixture.Store, fixture.AgentID, toolCall.TurnID, terminalToolCallID)
	var parts []struct {
		Type  string `json:"type"`
		Value struct {
			State           executionstore.ProcessState `json:"state"`
			Done            bool                        `json:"done"`
			ExitCode        *int                        `json:"exit_code"`
			StateReasonCode string                      `json:"state_reason_code"`
		} `json:"value"`
	}
	require.NoError(t, json.Unmarshal(completed.ResultContentParts, &parts))
	if len(parts) != 1 ||
		parts[0].Type != "structured_data" ||
		parts[0].Value.State != executionstore.ProcessStateExited ||
		parts[0].Value.ExitCode == nil ||
		*parts[0].Value.ExitCode != 7 ||
		parts[0].Value.StateReasonCode != "command_failed" {
		t.Fatalf("terminal read result = %s", completed.ResultContentParts)
	}
}

func TestLateImplicitReadDoesNotAdvanceCursorWhenAnotherResultWon(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "read_cursor_result_race")
	process := startRunningProcessForReadTest(t, ctx, fixture, "read_cursor_result_race",
		json.RawMessage(`{"output":"boot","cursor":0,"next_cursor":4,"truncated":false}`))
	assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 4)

	toolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "read_cursor_result_race_action")
	action, err := createProcessActionForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ID,
			ActionKind: executionstore.ProcessActionKindRead,
			Payload:    json.RawMessage(`{}`),
		},
	)
	require.NoError(t, err)
	if _, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        action.ID,
		},
	); err != nil || !found {
		t.Fatalf("accept implicit read found=%t err=%v", found, err)
	}
	forceToolCallResultForTest(t, ctx, fixture.Store, testProjectID, fixture.AgentID, toolCallID,
		executionstore.ToolResultOutcomeCanceled,
		json.RawMessage(`{"reason":"canceled before the read report arrived"}`))

	publicProcessID := publicResourceID(publicid.KindProcess, process.ID)
	application, err := fixture.Store.Execution().ApplyDaemonProcessAction(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			ProcessID: process.ID,
			ID:        action.ID,
			Authority: fixture.authority(),
			Result: json.RawMessage(`{"process_id":"` + publicProcessID +
				`","output":"next","cursor":4,"next_cursor":8,"truncated":false}`),
		},
	)
	require.NoError(t, err)
	require.False(t, application.ToolResultCommitted, "late implicit read application = %+v", application)
	require.Equal(t, executionstore.ProcessActionStateApplied, application.Action.State,
		"late implicit read application = %+v", application)
	assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 4)

	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolResultOutcomeCanceled, toolCall.Outcome, "winning tool call outcome")
}

func TestFastTerminalResultAdvancesInitialOutputCursor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "fast_terminal_cursor")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "fast_terminal_cursor", "run_command")
	process, err := startProcessForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessInput{
			ExecutionSpec:         processcmd.ForShell("echo fast", "sh", ""),
			AgentMachineBindingID: fixture.BindingID,
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err)
	fixture.mustAcceptProcess(t, ctx, process.ID)
	exitCode := 0
	input := executionstore.CompleteDaemonProcessInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		State:           executionstore.ProcessStateExited,
		ExitCode:        &exitCode,
		Result:          json.RawMessage(`{"output":"fast\n","cursor":0,"next_cursor":5,"truncated":false}`),
		SourceStartedAt: fixture.Now.Add(1500 * time.Millisecond),
		SourceEndedAt:   fixture.Now.Add(2 * time.Second),
	}
	first, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, input)
	require.NoError(t, err, "complete fast process = %+v", first)
	require.True(t, first.ToolResultCommitted, "complete fast process = %+v", first)
	assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 5)
	replayed, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, input)
	require.NoError(t, err, "replay fast process = %+v", replayed)
	require.True(t, replayed.ToolResultCommitted, "replay fast process = %+v", replayed)
	assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 5)
}

func TestImplicitReadObservationBeforeGrantedCursorIsRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "invalid_read_cursor")
	process := startRunningProcessForReadTest(t, ctx, fixture, "invalid_read_cursor",
		json.RawMessage(`{"output":"boot","cursor":0,"next_cursor":4,"truncated":false}`))
	toolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "invalid_read_cursor_action")
	action, err := createProcessActionForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ID,
			ActionKind: executionstore.ProcessActionKindRead,
			Payload:    json.RawMessage(`{}`),
		},
	)
	require.NoError(t, err)
	grant, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        action.ID,
		},
	)
	require.NoError(t, err, "accept read found")
	require.True(t, found, "accept read found")
	require.Equal(t, int64(4), grant.DefaultOutputCursor, "implicit read grant cursor")
	publicProcessID := publicResourceID(publicid.KindProcess, process.ID)
	application, err := fixture.Store.Execution().ApplyDaemonProcessAction(
		ctx,
		executionstore.CompleteDaemonProcessActionInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			ProcessID: process.ID,
			ID:        action.ID,
			Authority: fixture.authority(),
			Result: json.RawMessage(`{"process_id":"` + publicProcessID +
				`","output":"boot","cursor":0,"next_cursor":4,"truncated":false}`),
		},
	)
	require.NoError(t, err)
	if application.ToolResultCommitted ||
		application.Action.State != executionstore.ProcessActionStateFailed ||
		application.Action.StateReasonCode != "invalid_read_observation" {
		t.Fatalf("invalid read application = %+v", application)
	}
	assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 4)
}

func TestFailedTerminalReadPreservesProcessFactsAndCursor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "read_output_unavailable")
	process := startRunningProcessForReadTest(t, ctx, fixture, "read_output_unavailable",
		json.RawMessage(`{"output":"","cursor":0,"next_cursor":0,"truncated":false}`))
	exitCode := 9
	endedAt := fixture.Now.Add(3 * time.Second)
	_, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 process.ID,
		Authority:          fixture.authority(),
		State:              executionstore.ProcessStateExited,
		ExitCode:           &exitCode,
		StateReasonCode:    "command_failed",
		StateReasonMessage: "command exited with status 9",
		SourceEndedAt:      endedAt,
	})
	require.NoError(t, err)

	toolCallID := createToolCallForProcessActionTest(t, ctx, fixture, "read_output_unavailable_action")
	action, err := createProcessActionForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessActionInput{
			ProcessID:  process.ID,
			ActionKind: executionstore.ProcessActionKindRead,
			Payload:    json.RawMessage(`{}`),
		},
	)
	require.NoError(t, err)
	if _, found, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        action.ID,
		},
	); err != nil || !found {
		t.Fatalf("accept terminal read found=%t err=%v", found, err)
	}
	input := executionstore.CompleteDaemonProcessActionInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ProcessID:          process.ID,
		ID:                 action.ID,
		Authority:          fixture.authority(),
		StateReasonCode:    "output_unavailable",
		StateReasonMessage: "the retained output file is missing",
	}
	first, err := fixture.Store.Execution().FailDaemonProcessAction(ctx, input)
	require.NoError(t, err, "fail terminal read = %+v", first)
	require.True(t, first.ToolResultCommitted, "fail terminal read = %+v", first)
	replayed, err := fixture.Store.Execution().FailDaemonProcessAction(ctx, input)
	require.NoError(t, err, "replay failed terminal read = %+v", replayed)
	require.True(t, replayed.ToolResultCommitted, "replay failed terminal read = %+v", replayed)
	assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 0)

	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err)
	completed := completedToolCallForTest(t, fixture.Store, fixture.AgentID, toolCall.TurnID, toolCallID)
	var parts []struct {
		Type  string `json:"type"`
		Value struct {
			ErrorCode          string                      `json:"error_code"`
			Retryable          bool                        `json:"retryable"`
			State              executionstore.ProcessState `json:"state"`
			Done               bool                        `json:"done"`
			ExitCode           *int                        `json:"exit_code"`
			StateReasonCode    string                      `json:"state_reason_code"`
			StateReasonMessage string                      `json:"state_reason_message"`
		} `json:"value"`
	}
	require.NoError(t, json.Unmarshal(completed.ResultContentParts, &parts))
	if len(parts) != 1 ||
		parts[0].Type != "structured_data" ||
		parts[0].Value.ErrorCode != "output_unavailable" ||
		parts[0].Value.Retryable ||
		parts[0].Value.State != executionstore.ProcessStateExited ||
		parts[0].Value.ExitCode == nil ||
		*parts[0].Value.ExitCode != 9 ||
		parts[0].Value.StateReasonCode != "command_failed" {
		t.Fatalf("failed terminal read result = %s", completed.ResultContentParts)
	}
}

func startRunningProcessForReadTest(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	name string,
	result json.RawMessage,
) executionstore.ProcessRecord {
	t.Helper()
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, name+"_process", "run_command")
	process, err := startProcessForTest(
		ctx,
		fixture.Store,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       fixture.AgentID,
			ToolCallID:    toolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		executionstore.CreateProcessInput{
			ExecutionSpec:         processcmd.ForShell("cat", "sh", ""),
			AgentMachineBindingID: fixture.BindingID,
			Cwd:                   "/work",
		},
	)
	require.NoError(t, err)
	fixture.mustAcceptProcess(t, ctx, process.ID)
	application, err := fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		Result:          result,
		SourceStartedAt: fixture.Now.Add(2 * time.Second),
	})
	require.NoError(t, err)
	require.True(t, application.ToolResultCommitted, "started process result was not committed: %+v", application)
	return application.Process
}

func assertProcessDefaultOutputCursor(
	t *testing.T,
	ctx context.Context,
	fixture processDaemonFixture,
	processID uuid.UUID,
	want int64,
) {
	t.Helper()
	process, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, processID)
	require.NoError(t, err)
	require.Equal(t, want, process.DefaultOutputCursor, "process default output cursor")
}
