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
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestDeleteMachineEndsDaemonRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	mustCreateProjectOperatorUser(t, ctx, store, "archive-machine@example.com", "Archive Machine Tester")
	createdMachine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:          testOrgID,
		DisplayName:    "Archive Machine Machine",
		IdempotencyKey: "idem-archive-machine",
	})
	require.NoError(t, err, "create machine")
	_, machine, err := store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:          testOrgID,
		ProjectID:      testProjectID,
		MachineID:      createdMachine.ID,
		IdempotencyKey: "idem-pmg-archive-machine",
	})
	require.NoError(t, err, "create project machine grant")
	token, err := store.Execution().CreateBYOMachineDaemonToken(ctx, executionstore.CreateBYOMachineDaemonTokenInput{
		OrgID:     testOrgID,
		MachineID: createdMachine.ID,
		Name:      "daemon",
	})
	require.NoError(t, err, "create daemon token")
	_, err = store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            createdMachine.OrgID,
		MachineID:        createdMachine.ID,
		DaemonTokenID:    token.Record.ID,
		DaemonInstanceID: testID("daemon-delete-machine"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "register daemon runtime")
	assertMachineState(t, ctx, store, machine.ID, executionstore.MachineLifecycleStateActive,
		executionstore.MachineConnectionStateOnline)
	_, err = store.Execution().DeleteMachine(ctx,
		executionstore.DeleteMachineInput{OrgID: testOrgID, MachineID: createdMachine.ID})
	require.NoError(t, err, "delete machine")
	assertMachineState(t, ctx, store, machine.ID, executionstore.MachineLifecycleStateDeleted,
		executionstore.MachineConnectionStateOffline)
}

func TestDaemonUninstalledReportCompletesProcessWork(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "daemon_uninstalled_process_work")
	runningToolCallID := createToolCallForProcessTest(t, ctx, fixture, "daemon_uninstalled_running", "run_command")
	running := fixture.mustStartShellProcess(t, ctx, runningToolCallID, "sleep 3600")
	fixture.mustAcceptProcess(t, ctx, running.ID)
	markProcessStartedForTest(t, ctx, fixture, running, fixture.Now)
	report := executionstore.MachineFailureReportInput{
		OrgID:         fixture.OrgID,
		MachineID:     fixture.MachineID,
		DaemonTokenID: fixture.TokenID,
		Stage:         executionstore.MachineFailureStageDaemonUninstalled,
	}
	require.ErrorIs(t, fixture.Store.Execution().RecordMachineFailureReport(ctx,
		report), storeerr.ErrUnauthorized, "active-runtime uninstall report error")
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, running.ID)
	require.NoError(t, err, "get process after rejected report")
	require.Equal(t, executionstore.ProcessStateRunning, current.State,
		"process after rejected report = %+v, want running", current)
	_, err = fixture.Store.Execution().EndDaemonRuntime(ctx, fixture.authority())
	require.NoError(t, err, "end daemon runtime")
	failureReport := report
	failureReport.Stage = executionstore.MachineFailureStageDaemonUninstall
	failureReport.OutputTail = []byte("remove service: permission denied")
	require.NoError(t, fixture.Store.Execution().RecordMachineFailureReport(ctx, failureReport),
		"record failed daemon uninstall")
	current, err = fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, running.ID)
	require.NoError(t, err, "get process after failed uninstall")
	require.Equal(t, executionstore.ProcessStateRunning, current.State,
		"process after failed uninstall = %+v, want running", current)
	require.NoError(t, fixture.Store.Execution().RecordMachineFailureReport(ctx, report), "record daemon uninstall")
	current, err = fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, running.ID)
	require.NoError(t, err, "get running process")
	if current.State != executionstore.ProcessStateUnknown ||
		current.StateReasonCode != executionstore.MachineFailureStageDaemonUninstalled {
		t.Fatalf("running process after uninstall = %+v, want unknown/daemon_uninstalled", current)
	}
}

func TestDeleteMachineFailsQueuedProcessBeforeExecutionGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "delete_machine_queued_process")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "delete_machine_queued_process", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 3600")
	_, err := fixture.Store.Execution().DeleteMachine(ctx,
		executionstore.DeleteMachineInput{OrgID: fixture.OrgID, MachineID: fixture.MachineID})
	require.NoError(t, err, "delete machine")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "machine_deleted")
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	if current.State != executionstore.ProcessStateFailed ||
		current.StateReasonCode != "machine_deleted" ||
		current.SourceEndedAt != nil ||
		current.ExecutionGrantedAt != nil {
		t.Fatalf("deleted-machine queued process = %+v, want failed/machine_deleted", current)
	}
}

func TestStartProcessFailsAfterMachineDeleted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "delete_machine_rejects_new_process")
	_, err := fixture.Store.Execution().DeleteMachine(ctx,
		executionstore.DeleteMachineInput{OrgID: fixture.OrgID, MachineID: fixture.MachineID})
	require.NoError(t, err, "delete machine")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "delete_machine_rejects_new_process", "run_command")
	_, err = startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 3600", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.ErrorIs(t, err, storeerr.ErrMachineNotReachable, "start process after machine delete err")
	_, found, err := fixture.Store.Execution().GetProcessByToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "process by tool call after delete found")
	require.False(t, found, "process by tool call after delete found")
}

func TestStartProcessReplaySucceedsAfterMachineDeleted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "delete_machine_replays_existing_process")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "delete_machine_replays_existing_process", "run_command")
	transaction := executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}
	input := executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 3600", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	}
	process, err := startProcessForTest(ctx, fixture.Store, transaction, input)
	require.NoError(t, err, "start process")
	_, err = fixture.Store.Execution().DeleteMachine(ctx,
		executionstore.DeleteMachineInput{OrgID: fixture.OrgID, MachineID: fixture.MachineID})
	require.NoError(t, err, "delete machine")
	replay, err := startProcessForTest(ctx, fixture.Store, transaction, input)
	require.NoError(t, err, "replay start process after machine delete")
	require.Equal(t, process.ID, replay.ID, "replay process id")
}

func TestDeleteMachineUnknownsGrantedProcessAfterRuntimeEnds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "delete_machine_ended_runtime_process")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "delete_machine_ended_runtime_process", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 3600")
	grant := fixture.mustAcceptProcess(t, ctx, process.ID)
	require.NotNil(t, grant.Process.ExecutionGrantedAt, "accepted process is missing execution grant time")
	expireDaemonRuntimeForTest(t, ctx, fixture)
	if records, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10); err != nil ||
		len(records) != 1 {
		t.Fatalf("end expired daemon runtime records=%d err=%v", len(records), err)
	}
	_, err := fixture.Store.Execution().DeleteMachine(ctx,
		executionstore.DeleteMachineInput{OrgID: fixture.OrgID, MachineID: fixture.MachineID})
	require.NoError(t, err, "delete machine")
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	if current.State != executionstore.ProcessStateUnknown ||
		current.StateReasonCode != "machine_deleted" ||
		current.SourceEndedAt != nil ||
		current.ExecutionGrantedAt == nil ||
		!current.ExecutionGrantedAt.Equal(*grant.Process.ExecutionGrantedAt) {
		t.Fatalf("deleted-machine ended-runtime process = %+v, want unknown/machine_deleted", current)
	}
}

func TestDeleteMachineResolvesTerminalProcessActions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "delete_machine_terminal_actions")
	cases := []struct {
		name      string
		toolName  string
		kind      executionstore.ProcessActionKind
		accepted  bool
		wantState executionstore.ProcessActionState
	}{
		{
			name:      "queued_read",
			toolName:  "read_process",
			kind:      executionstore.ProcessActionKindRead,
			wantState: executionstore.ProcessActionStateFailed,
		},
		{
			name:      "accepted_read",
			toolName:  "read_process",
			kind:      executionstore.ProcessActionKindRead,
			accepted:  true,
			wantState: executionstore.ProcessActionStateFailed,
		},
		{
			name:      "accepted_write",
			toolName:  "write_process",
			kind:      executionstore.ProcessActionKindWrite,
			accepted:  true,
			wantState: executionstore.ProcessActionStateUnknown,
		},
	}
	type seededAction struct {
		processID  uuid.UUID
		actionID   uuid.UUID
		toolCallID uuid.UUID
		wantState  executionstore.ProcessActionState
	}
	inputs := make([]terminalProcessActionTestInput, len(cases))
	for index, testCase := range cases {
		inputs[index] = terminalProcessActionTestInput{
			Name:     "delete_machine_terminal_" + testCase.name,
			ToolName: testCase.toolName,
			Kind:     testCase.kind,
			Accepted: testCase.accepted,
		}
	}
	results := createTerminalProcessActionsForLifecycleTest(t, ctx, fixture, inputs)
	seeded := make([]seededAction, 0, len(cases))
	for index, testCase := range cases {
		result := results[index]
		seeded = append(seeded, seededAction{
			processID:  result.Process.ID,
			actionID:   result.Action.ID,
			toolCallID: result.ToolCallID,
			wantState:  testCase.wantState,
		})
	}
	_, err := fixture.Store.Execution().DeleteMachine(ctx,
		executionstore.DeleteMachineInput{OrgID: fixture.OrgID, MachineID: fixture.MachineID})
	require.NoError(t, err, "delete machine")
	for _, expected := range seeded {
		action, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
			expected.toolCallID)
		require.NoError(t, err, "get terminal process action")
		if !found ||
			action.ID != expected.actionID ||
			action.State != expected.wantState ||
			action.StateReasonCode != "machine_deleted" {
			t.Fatalf("terminal process action after machine deletion = found %t %+v", found, action)
		}
		toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, expected.toolCallID)
		require.NoError(t, err, "get terminal process action tool call")
		assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "machine_deleted")
		process, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, expected.processID)
		require.NoError(t, err, "get terminal process")
		require.Equal(t, executionstore.ProcessStateExited, process.State, "machine deletion rewrote terminal process: %+v",
			process)
	}
}

func TestMachineUnreachableProcessToolCallUnblocksWithoutTerminalizingProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_unreachable_process_tool")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "machine_unreachable_process_tool", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 3600")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	expireDaemonRuntimeForTest(t, ctx, fixture)
	records, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10)
	require.NoError(t, err, "end expired daemon runtime records")
	require.Len(t, records, 1, "end expired daemon runtime records")
	expired, err := fixture.Store.Execution().ExpireProcessToolCallsForAllProjects(
		ctx, executionstore.ProcessToolMachineUnreachableGrace)
	require.NoError(t, err, "early machine-unreachable expiry count")
	require.Equal(t, int64(0), expired, "early machine-unreachable expiry count")
	expired, err = fixture.Store.Execution().ExpireProcessToolCallsForAllProjects(ctx, 0)
	require.NoError(t, err, "machine-unreachable expiry count")
	require.Equal(t, int64(1), expired, "machine-unreachable expiry count")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessToolReasonMachineUnreachable)
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	if current.State != executionstore.ProcessStateStarting ||
		current.SourceEndedAt != nil ||
		current.ExecutionGrantedAt == nil {
		t.Fatalf("process after machine-unreachable tool expiry = %+v, want durable starting/non-terminal", current)
	}
}

func TestMachineUnreachableResolvesTerminalProcessActions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_unreachable_terminal_actions")
	cases := []struct {
		name      string
		toolName  string
		kind      executionstore.ProcessActionKind
		accepted  bool
		wantState executionstore.ProcessActionState
	}{
		{
			name:      "queued_read",
			toolName:  "read_process",
			kind:      executionstore.ProcessActionKindRead,
			wantState: executionstore.ProcessActionStateFailed,
		},
		{
			name:      "accepted_read",
			toolName:  "read_process",
			kind:      executionstore.ProcessActionKindRead,
			accepted:  true,
			wantState: executionstore.ProcessActionStateFailed,
		},
		{
			name:      "accepted_write",
			toolName:  "write_process",
			kind:      executionstore.ProcessActionKindWrite,
			accepted:  true,
			wantState: executionstore.ProcessActionStateUnknown,
		},
	}
	type seededAction struct {
		actionID   uuid.UUID
		toolCallID uuid.UUID
		wantState  executionstore.ProcessActionState
	}
	inputs := make([]terminalProcessActionTestInput, len(cases))
	for index, testCase := range cases {
		inputs[index] = terminalProcessActionTestInput{
			Name:     "machine_unreachable_terminal_" + testCase.name,
			ToolName: testCase.toolName,
			Kind:     testCase.kind,
			Accepted: testCase.accepted,
		}
	}
	results := createTerminalProcessActionsForLifecycleTest(t, ctx, fixture, inputs)
	seeded := make([]seededAction, 0, len(cases))
	for index, testCase := range cases {
		result := results[index]
		seeded = append(seeded, seededAction{
			actionID:   result.Action.ID,
			toolCallID: result.ToolCallID,
			wantState:  testCase.wantState,
		})
	}
	expireDaemonRuntimeForTest(t, ctx, fixture)
	if records, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10); err != nil || len(records) != 1 {
		t.Fatalf("end expired daemon runtime records=%d err=%v", len(records), err)
	}
	expired, err := fixture.Store.Execution().ExpireProcessToolCallsForAllProjects(ctx, 0)
	require.NoError(t, err, "terminal action machine-unreachable expiry count")
	require.Equal(t, int64(len(seeded)), expired, "terminal action machine-unreachable expiry count")
	for _, expected := range seeded {
		action, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
			expected.toolCallID)
		require.NoError(t, err, "get terminal process action")
		require.True(t, found, "terminal action after machine unreachable = found %+v", action)
		require.Equal(t, expected.actionID, action.ID, "terminal action after machine unreachable = found %+v", action)
		require.Equal(t, expected.wantState, action.State, "terminal action after machine unreachable = found %+v", action)
		require.Equal(t, executionstore.ProcessToolReasonMachineUnreachable, action.StateReasonCode,
			"terminal action after machine unreachable = found %+v", action)
		toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, expected.toolCallID)
		require.NoError(t, err, "get terminal process action tool call")
		assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall,
			executionstore.ProcessToolReasonMachineUnreachable)
		completed := completedToolCallForTest(t, fixture.Store, fixture.AgentID, toolCall.TurnID, toolCall.ID)
		var parts []struct {
			Type  string `json:"type"`
			Value struct {
				Retryable bool `json:"retryable"`
			} `json:"value"`
		}
		require.NoError(t, json.Unmarshal(completed.ResultContentParts, &parts), "decode machine-unreachable action result")
		if len(parts) != 1 ||
			parts[0].Type != "structured_data" ||
			!parts[0].Value.Retryable {
			t.Fatalf("machine-unreachable action result must be retryable: %s", completed.ResultContentParts)
		}
	}
}

func TestLateProcessFinishedReportPreservesMachineUnreachableToolResult(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_unreachable_late_process_report")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "machine_unreachable_late_process_report", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 3600")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	expiredAt := fixture.Now.Add(3 * time.Second)
	expireDaemonRuntimeForTest(t, ctx, fixture)
	processPublicID := publicResourceID(publicid.KindProcess, process.ID)
	unreachableResult, err := executionstore.MachineUnreachableToolResult(
		map[string]any{"process_id": processPublicID, "state": process.State},
	)
	require.NoError(t, err, "machine-unreachable result")
	completed, err := fixture.Store.Execution().IntegrationCompleteMachineUnreachableToolCall(ctx, fixture.OrgID,
		fixture.MachineID, process.CreatedAt, testProjectID, fixture.AgentID, toolCallID, unreachableResult, 0)

	require.NoError(t, err, "complete machine-unreachable tool call completed")
	require.True(t, completed, "complete machine-unreachable tool call completed")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call after machine unreachable")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessToolReasonMachineUnreachable)

	exitCode := 0
	input := executionstore.CompleteDaemonProcessInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		State:           executionstore.ProcessStateExited,
		ExitCode:        &exitCode,
		Result:          json.RawMessage(`{"process_id":"prc_late","state":"exited","output":"late\n","done":true}`),
		SourceStartedAt: expiredAt.Add(time.Second),
		SourceEndedAt:   expiredAt.Add(2 * time.Second),
	}
	first, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, input)
	require.NoError(t, err, "complete late daemon process")
	require.False(t, first.ToolResultCommitted, "late result replaced machine-unreachable result: %+v", first)
	replayed, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, input)
	require.NoError(t, err, "replay late daemon process")
	require.False(t, replayed.ToolResultCommitted, "replayed late result replaced machine-unreachable result: %+v",
		replayed)
	require.Equal(t, first.Process.ID, replayed.Process.ID, "replayed process id")
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process after late report")
	require.Equal(t, first.Process.ID, current.ID, "process after late report = %+v", current)
	require.Equal(t, executionstore.ProcessStateExited, current.State, "process after late report = %+v", current)
	toolCall, err = fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call after late daemon process")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessToolReasonMachineUnreachable)
}

func TestMachineUnreachableResolvesAcceptedActionsInSequence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_unreachable_action_tool")
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"machine_unreachable_action_sequence",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("machine_unreachable_action_process", "run_command"),
			builtInProcessToolCallBatchItem("machine_unreachable_action_tool", "write_process"),
			builtInProcessToolCallBatchItem("machine_unreachable_second_action_tool", "read_process"),
		},
	)
	processToolCallID, actionToolCallID, secondToolCallID :=
		toolCallIDs[0], toolCallIDs[1], toolCallIDs[2]
	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(2*time.Second))
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello\n"}`))
	accepted, ok, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        action.ID,
		},
	)
	require.NoError(t, err, "accept write action ok")
	require.True(t, ok, "accept write action ok")
	require.Equal(t, executionstore.ProcessActionStateAccepted, accepted.Action.State, "accepted action state")
	secondAction := fixture.mustCreateProcessAction(t, ctx, secondToolCallID, process.ID,
		executionstore.ProcessActionKindRead, json.RawMessage(`{"cursor":0}`))
	if _, ok, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        secondAction.ID,
		},
	); err != nil {
		t.Fatalf("attempt second action acceptance: %v", err)
	} else if ok {
		t.Fatal("second same-process action accepted before the first resolved")
	}
	require.Equal(t, int64(1), action.Seq, "accepted action sequence")
	require.Equal(t, int64(2), secondAction.Seq, "accepted action sequence")
	expireDaemonRuntimeForTest(t, ctx, fixture)
	records, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10)
	require.NoError(t, err, "end expired daemon runtime records")
	require.Len(t, records, 1, "end expired daemon runtime records")
	expired, err := fixture.Store.Execution().ExpireProcessToolCallsForAllProjects(ctx, 0)
	require.NoError(t, err, "machine-unreachable action expiry count")
	require.Equal(t, int64(2), expired, "machine-unreachable action expiry count")
	for _, expected := range []struct {
		toolCallID uuid.UUID
		actionID   uuid.UUID
		state      executionstore.ProcessActionState
	}{
		{toolCallID: actionToolCallID, actionID: action.ID, state: executionstore.ProcessActionStateUnknown},
		{
			toolCallID: secondToolCallID,
			actionID:   secondAction.ID,
			state:      executionstore.ProcessActionStateFailed,
		},
	} {
		toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, expected.toolCallID)
		require.NoError(t, err, "get action tool call")
		assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall,
			executionstore.ProcessToolReasonMachineUnreachable)
		current, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
			expected.toolCallID)
		require.NoError(t, err, "get action by tool call")
		if !found || current.ID != expected.actionID ||
			current.State != expected.state ||
			current.StateReasonCode !=
				executionstore.ProcessToolReasonMachineUnreachable {
			t.Fatalf("action after machine-unreachable resolution found=%v action=%+v", found, current)
		}
	}
}

func TestLateAcceptedActionReportAfterMachineUnreachableIsCleanupOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_unreachable_late_action_report")
	processToolCallID := createToolCallForProcessTest(t, ctx, fixture, "machine_unreachable_late_action_process",
		"run_command")
	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	fixture.mustMarkProcessStarted(t, ctx, process.ID, fixture.Now.Add(2*time.Second))
	actionToolCallID := createToolCallForProcessTest(t, ctx, fixture, "machine_unreachable_late_action_tool",
		"write_process")
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello\n"}`))
	_, ok, err := fixture.Store.Execution().AcceptDaemonProcessAction(
		ctx,
		executionstore.AcceptDaemonProcessActionInput{
			Authority: fixture.authority(),
			ProcessID: process.ID,
			ID:        action.ID,
		},
	)
	require.NoError(t, err, "accept write action ok")
	require.True(t, ok, "accept write action ok")
	expireDaemonRuntimeForTest(t, ctx, fixture)
	records, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10)
	require.NoError(t, err, "end expired daemon runtime records")
	require.Len(t, records, 1, "end expired daemon runtime records")
	expired, err := fixture.Store.Execution().ExpireProcessToolCallsForAllProjects(ctx, 0)
	require.NoError(t, err, "machine-unreachable action expiry count")
	require.Equal(t, int64(1), expired, "machine-unreachable action expiry count")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, actionToolCallID)
	require.NoError(t, err, "get action tool call after machine unreachable")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessToolReasonMachineUnreachable)

	input := executionstore.CompleteDaemonProcessActionInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		ProcessID: process.ID,
		ID:        action.ID,
		Authority: fixture.authority(),
		Result:    json.RawMessage(`{"output":"","cursor":0,"next_cursor":0}`),
	}
	application, err := fixture.Store.Execution().ApplyDaemonProcessAction(ctx, input)
	require.NoError(t, err, "late action report = %+v", application)
	require.False(t, application.ToolResultCommitted, "late action report = %+v", application)
	current, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		actionToolCallID)
	require.NoError(t, err, "get action after late report")
	if !found || current.ID != action.ID ||
		current.State != executionstore.ProcessActionStateUnknown ||
		current.StateReasonCode != executionstore.ProcessToolReasonMachineUnreachable {
		t.Fatalf("action after late report found=%v action=%+v", found, current)
	}
	toolCall, err = fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, actionToolCallID)
	require.NoError(t, err, "get action tool call after late report")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessToolReasonMachineUnreachable)
}

func TestMachineUnreachableQueuedProcessFailsBeforeExecutionGrant(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_unreachable_queued_process")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "machine_unreachable_queued_process", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 3600")
	var activityBefore time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT last_activity_at FROM processes WHERE id = $1
`, process.ID).Scan(&activityBefore), "load queued process activity")
	expireDaemonRuntimeForTest(t, ctx, fixture)
	records, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10)
	require.NoError(t, err, "end expired daemon runtime records")
	require.Len(t, records, 1, "end expired daemon runtime records")
	expired, err := fixture.Store.Execution().ExpireProcessToolCallsForAllProjects(
		ctx, executionstore.ProcessToolMachineUnreachableGrace)
	require.NoError(t, err, "early machine-unreachable queued process expiry count")
	require.Equal(t, int64(0), expired, "early machine-unreachable queued process expiry count")
	expired, err = fixture.Store.Execution().ExpireProcessToolCallsForAllProjects(ctx, 0)
	require.NoError(t, err, "machine-unreachable queued process expiry count")
	require.Equal(t, int64(1), expired, "machine-unreachable queued process expiry count")
	var activityAfter time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT last_activity_at FROM processes WHERE id = $1
`, process.ID).Scan(&activityAfter), "load failed queued process activity")
	require.True(t, activityAfter.Equal(activityBefore),
		"queued process activity after housekeeping failure = %s, want unchanged at %s", activityAfter, activityBefore)
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall,
		executionstore.ProcessToolReasonMachineUnreachable)
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	if current.State != executionstore.ProcessStateFailed ||
		current.StateReasonCode != executionstore.ProcessToolReasonMachineUnreachable ||
		current.SourceEndedAt != nil ||
		current.ExecutionGrantedAt != nil {
		t.Fatalf("queued process after machine-unreachable expiry = %+v, want failed", current)
	}
}

func TestMachineUnreachableGraceDoesNotRestartWhenExpiredRuntimeIsReaped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_unreachable_late_runtime_reap")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "machine_unreachable_late_runtime_reap", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 3600")
	leaseExpiresAt := expireDaemonRuntimeForTest(t, ctx, fixture)

	const unreachableGrace = time.Second
	waitForDatabaseTime(t, ctx, fixture.Store.pool, leaseExpiresAt.Add(unreachableGrace))
	if records, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10); err != nil || len(records) != 1 {
		t.Fatalf("end expired daemon runtime records=%d err=%v", len(records), err)
	}

	var endedAt, effectiveEndAt time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT runtime.lease_expires_at, runtime.ended_at, fact.effective_end_at
FROM daemon_runtimes runtime
JOIN daemon_runtime_connection_facts fact ON fact.id = runtime.id
WHERE runtime.org_id = $1 AND runtime.machine_id = $2 AND runtime.id = $3
`, fixture.OrgID, fixture.MachineID, fixture.RuntimeID).Scan(&leaseExpiresAt, &endedAt,
		&effectiveEndAt), "load ended daemon runtime boundary")
	if !endedAt.After(leaseExpiresAt) || !effectiveEndAt.Equal(leaseExpiresAt) {
		t.Fatalf("ended runtime boundary = lease %s, ended %s, effective %s", leaseExpiresAt, endedAt, effectiveEndAt)
	}
	require.False(t, leaseExpiresAt.Before(process.CreatedAt),
		"test boundaries do not distinguish lease expiry from reaping: process %s, effective %s, ended %s", process.CreatedAt,
		effectiveEndAt, endedAt)
	require.False(t, endedAt.Before(leaseExpiresAt.Add(unreachableGrace)),
		"test boundaries do not distinguish lease expiry from reaping: process %s, effective %s, ended %s", process.CreatedAt,
		effectiveEndAt, endedAt)

	if expired, err := fixture.Store.Execution().ExpireProcessToolCallsForAllProjects(ctx,
		unreachableGrace); err != nil || expired != 1 {
		t.Fatalf("machine-unreachable expiry count=%d err=%v", expired, err)
	}
	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get expired process")
	if current.State != executionstore.ProcessStateFailed ||
		current.StateReasonCode != executionstore.ProcessToolReasonMachineUnreachable {
		t.Fatalf("expired process = %+v, want failed/machine_unreachable", current)
	}
}

func TestStartProcessFailsForNeverConnectedMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessMachineFixtureWithoutDaemonRuntime(t, ctx, "machine_unreachable_never_connected")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "machine_unreachable_never_connected", "run_command")
	_, err := startProcessForTest(ctx, fixture.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ToolCallID:    toolCallID,
		RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 3600", "sh", ""),
		AgentMachineBindingID: fixture.BindingID,
		Cwd:                   "/work",
	})
	require.ErrorIs(t, err, storeerr.ErrMachineNotReachable, "start process err=%v, want ErrMachineNotReachable", err)
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get tool call")
	require.Equal(t, executionstore.ToolCallState("ready"), toolCall.State, "tool call state")
	require.Nil(t, toolCall.CompletedAt, "tool call state")
	_, found, err := fixture.Store.Execution().GetProcessByToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "process by tool call found")
	require.False(t, found, "process by tool call found")
}

func TestMachineUnreachableToolExpiryRecheckPredicate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_unreachable_recheck_predicate")
	require.False(t, machineUnreachableRecheckForTest(t, ctx, fixture,
		fixture.Now), "machine-unreachable recheck for online machine = true, want false")
	expireDaemonRuntimeForTest(t, ctx, fixture)
	if records, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10); err != nil ||
		len(records) != 1 {
		t.Fatalf("end expired daemon runtime records=%d err=%v", len(records), err)
	}
	require.True(t, machineUnreachableRecheckForTest(t, ctx, fixture,
		fixture.Now), "machine-unreachable recheck for offline past-grace machine = false, want true")
	_, err := fixture.Store.Execution().RegisterDaemonRuntime(ctx, executionstore.RegisterDaemonRuntimeInput{
		OrgID:            fixture.OrgID,
		MachineID:        fixture.MachineID,
		DaemonTokenID:    fixture.TokenID,
		DaemonInstanceID: testID("daemon-replacement-recheck-predicate"),
		DaemonVersion:    "1.0.0",
		LeaseTimeout:     time.Hour,
	})
	require.NoError(t, err, "register replacement runtime")
	require.False(t, machineUnreachableRecheckForTest(t, ctx, fixture,
		fixture.Now), "machine-unreachable recheck after replacement runtime = true, want false")
}

func TestMachineUnreachableToolExpiryRecheckUsesTimeAfterMachineLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_unreachable_post_lock_time")

	blockingTx, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin machine-unreachable blocker")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, blockingTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID),
		"get machine-unreachable blocker backend")
	_, err = blockingTx.Exec(ctx, `
SELECT id
FROM machines
WHERE org_id = $1 AND id = $2
FOR UPDATE
`, fixture.OrgID, fixture.MachineID)
	require.NoError(t, err, "lock machine for unreachable boundary")
	type recheckResult struct {
		unreachable bool
		err         error
	}
	done := make(chan recheckResult, 1)
	go func() {
		tx, beginErr := fixture.Store.pool.Begin(context.Background())
		if beginErr != nil {
			done <- recheckResult{err: beginErr}
			return
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		unreachable, recheckErr := executionstore.IntegrationMachineStillUnreachableForToolExpiryTx(
			context.Background(),
			dbsqlc.New(tx),
			fixture.OrgID,
			fixture.MachineID,
			fixture.Now,
			0,
		)
		done <- recheckResult{unreachable: unreachable, err: recheckErr}
	}()
	recheckStartedAt := integrationdb.WaitForLockWaitBlockedBy(t, ctx, fixture.Store.pool,
		"-- name: LockMachineForLifecycle", blockingPID)
	var endedAt time.Time
	require.NoError(t, blockingTx.QueryRow(ctx, `
UPDATE daemon_runtimes
SET state = 'ended',
    state_reason_code = 'test_offline',
    ended_at = statement_timestamp(),
    updated_at = statement_timestamp()
WHERE org_id = $1 AND machine_id = $2 AND id = $3
RETURNING ended_at
`, fixture.OrgID, fixture.MachineID, fixture.RuntimeID).Scan(&endedAt), "end daemon runtime after recheck begins")
	require.True(t, endedAt.After(recheckStartedAt), "runtime ended at %s, want after recheck began at %s", endedAt,
		recheckStartedAt)
	require.NoError(t, blockingTx.Commit(ctx), "release machine-unreachable blocker")
	result := <-done
	require.NoError(t, result.err, "recheck machine unreachable after lock wait")
	require.True(t, result.unreachable, "machine-unreachable recheck used time from before the machine lock wait")
}

func TestMachineUnreachableCandidatesAreOfflineMachineFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	offline := newProcessDaemonFixture(t, ctx, "machine_unreachable_candidate_offline")
	online := newProcessDaemonFixtureInStore(t, ctx, offline.Store, offline.UserID,
		"machine_unreachable_candidate_online", offline.Now)
	offlineToolCallID := createToolCallForProcessTest(t, ctx, offline, "machine_unreachable_candidate_offline",
		"run_command")
	_, err := startProcessForTest(ctx, offline.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       offline.AgentID,
		ToolCallID:    offlineToolCallID,
		RuntimeLockID: offline.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 3600", "sh", ""),
		AgentMachineBindingID: offline.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start offline process")
	onlineToolCallID := createToolCallForProcessTest(t, ctx, online, "machine_unreachable_candidate_online", "run_command")
	_, err = startProcessForTest(ctx, online.Store, executionstore.ExecuteToolCallInput{
		ProjectID:     testProjectID,
		AgentID:       online.AgentID,
		ToolCallID:    onlineToolCallID,
		RuntimeLockID: online.Lock.ID,
	}, executionstore.CreateProcessInput{
		ExecutionSpec:         processcmd.ForShell("sleep 3600", "sh", ""),
		AgentMachineBindingID: online.BindingID,
		Cwd:                   "/work",
	})
	require.NoError(t, err, "start online process")
	expireDaemonRuntimeForTest(t, ctx, offline)
	records, err := offline.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10)
	require.NoError(t, err, "end expired daemon runtime records")
	require.Len(t, records, 1, "end expired daemon runtime records")
	candidates, err := offline.Store.q.ListProcessToolExpiryMachineCandidates(
		ctx,
		dbsqlc.ListProcessToolExpiryMachineCandidatesParams{
			QueueTimeoutSeconds:            int32(executionstore.ProcessQueueTimeout / time.Second),
			MachineUnreachableGraceSeconds: 0,
			LimitCount:                     10,
		},
	)
	require.NoError(t, err, "list machine-unreachable candidates")
	require.Len(t, candidates, 1, "machine-unreachable candidates")
	require.Equal(t, offline.MachineID, candidates[0].MachineID, "machine-unreachable candidates")
	expired, err := offline.Store.Execution().ExpireProcessToolCallsForAllProjects(ctx, 0)
	require.NoError(t, err, "machine-unreachable expiry count")
	require.Equal(t, int64(1), expired, "machine-unreachable expiry count")
	onlineToolCall, err := online.Store.Execution().GetToolCall(ctx, testProjectID, online.AgentID, onlineToolCallID)
	require.NoError(t, err, "get online tool call")
	require.Equal(t, executionstore.ToolCallState("waiting"), onlineToolCall.State, "online machine tool call state")
	require.Nil(t, onlineToolCall.CompletedAt, "online machine tool call state")
}

func TestMachineUnreachableCandidatesUseLatestRuntimeRecency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_unreachable_candidate_latest_runtime")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "machine_unreachable_candidate_latest_runtime",
		"run_command")
	fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 3600")
	expireDaemonRuntimeForTest(t, ctx, fixture)
	records, err := fixture.Store.Execution().EndExpiredDaemonRuntimes(ctx, 10)
	require.NoError(t, err, "end expired daemon runtime records")
	require.Len(t, records, 1, "end expired daemon runtime records")
	replacementRuntime, err := fixture.Store.Execution().RegisterDaemonRuntime(
		ctx,
		executionstore.RegisterDaemonRuntimeInput{
			OrgID:            fixture.OrgID,
			MachineID:        fixture.MachineID,
			DaemonTokenID:    fixture.TokenID,
			DaemonInstanceID: testID("daemon-replacement-latest-runtime"),
			DaemonVersion:    "1.0.0",
			LeaseTimeout:     time.Hour,
		},
	)
	require.NoError(t, err, "register replacement runtime")
	expireDaemonRuntimeLeaseForTest(t, ctx, fixture.Store, fixture.OrgID, fixture.MachineID, replacementRuntime.ID)
	candidates, err := fixture.Store.q.ListProcessToolExpiryMachineCandidates(
		ctx,
		dbsqlc.ListProcessToolExpiryMachineCandidatesParams{
			QueueTimeoutSeconds:            int32(executionstore.ProcessQueueTimeout / time.Second),
			MachineUnreachableGraceSeconds: int32(executionstore.ProcessToolMachineUnreachableGrace / time.Second),
			LimitCount:                     10,
		},
	)
	require.NoError(t, err, "list early machine-unreachable candidates")
	require.Len(t, candidates, 0, "early candidates")
	candidates, err = fixture.Store.q.ListProcessToolExpiryMachineCandidates(
		ctx,
		dbsqlc.ListProcessToolExpiryMachineCandidatesParams{
			QueueTimeoutSeconds:            int32(executionstore.ProcessQueueTimeout / time.Second),
			MachineUnreachableGraceSeconds: 0,
			LimitCount:                     10,
		},
	)
	require.NoError(t, err, "list late machine-unreachable candidates")
	require.Len(t, candidates, 1, "late candidates")
	require.Equal(t, fixture.MachineID, candidates[0].MachineID, "late candidates")
}

func TestMachineUnreachableCandidatesSkipEarlierWorkWithinLatestRuntimeGrace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	recent := newProcessDaemonFixture(t, ctx, "machine_unreachable_candidate_recent_runtime")
	mature := newProcessDaemonFixtureInStore(t, ctx, recent.Store, recent.UserID,
		"machine_unreachable_candidate_mature_runtime", recent.Now)
	for _, fixture := range []processDaemonFixture{recent, mature} {
		toolCallID := createToolCallForProcessTest(t, ctx, fixture,
			"machine_unreachable_candidate_process_"+fixture.MachineID.String(), "run_command")
		fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 3600")
	}
	matureDisconnectedAt := expireDaemonRuntimeForTest(t, ctx, mature)
	waitForDatabaseTime(t, ctx, recent.Store.pool, matureDisconnectedAt.Add(time.Second))
	expireDaemonRuntimeForTest(t, ctx, recent)
	candidates, err := recent.Store.q.ListProcessToolExpiryMachineCandidates(
		ctx,
		dbsqlc.ListProcessToolExpiryMachineCandidatesParams{
			QueueTimeoutSeconds:            int32(executionstore.ProcessQueueTimeout / time.Second),
			MachineUnreachableGraceSeconds: 1,
			LimitCount:                     1,
		},
	)
	require.NoError(t, err, "list machine-unreachable candidates")
	require.Len(t, candidates, 1, "machine-unreachable candidates")
	require.Equal(t, mature.MachineID, candidates[0].MachineID, "machine-unreachable candidates")
}

func TestMachineUnreachableCandidatesIgnoreQueuedMutationsForTerminalProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "machine_unreachable_candidate_terminal_mutations")
	process, _, _ := createTerminalProcessActionForLifecycleTest(t, ctx, fixture,
		"machine_unreachable_candidate_terminal_seed", "write_process", executionstore.ProcessActionKindWrite, false)
	toolCallIDs := createToolCallBatchForProcessTest(
		t,
		ctx,
		fixture,
		"machine_unreachable_candidate_terminal_mutations",
		[]processToolCallBatchItem{
			builtInProcessToolCallBatchItem("terminal_write", "write_process"),
			builtInProcessToolCallBatchItem("terminal_interrupt", "stop_process"),
		},
	)
	for index, kind := range []executionstore.ProcessActionKind{
		executionstore.ProcessActionKindWrite,
		executionstore.ProcessActionKindInterrupt,
	} {
		_, err := fixture.Store.pool.Exec(ctx, `
			INSERT INTO process_actions(
				org_id,
				project_id,
				agent_id,
				process_id,
				tool_call_id,
				runtime_lock_id,
				action_kind,
				seq,
				payload,
				state,
				created_at,
				updated_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, '{}'::jsonb, 'queued',
			        statement_timestamp() - INTERVAL '2 hours', statement_timestamp())
		`,
			fixture.OrgID,
			testProjectID,
			fixture.AgentID,
			process.ID,
			toolCallIDs[index],
			fixture.Lock.ID,
			kind,
			index+2,
		)
		require.NoError(t, err, "insert terminal %s action", kind)
	}
	expireDaemonRuntimeForTest(t, ctx, fixture)
	candidates, err := fixture.Store.q.ListProcessToolExpiryMachineCandidates(
		ctx,
		dbsqlc.ListProcessToolExpiryMachineCandidatesParams{
			QueueTimeoutSeconds:            int32(executionstore.ProcessQueueTimeout / time.Second),
			MachineUnreachableGraceSeconds: 0,
			LimitCount:                     10,
		},
	)
	require.NoError(t, err, "list machine-unreachable candidates")
	require.Len(t, candidates, 0, "terminal queued mutations produced machine-unreachable candidates")
}

func TestToolCallDeleteIsRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "tool_call_delete_immutable")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "tool_call_delete_immutable", "run_command")

	_, err := fixture.Store.pool.Exec(ctx, `
		DELETE FROM tool_calls
		WHERE agent_id = $1 AND id = $2
	`, fixture.AgentID, toolCallID)
	require.True(t, isPgReadOnlySQLTransaction(err), "delete immutable tool call error = %v, want SQLSTATE 25006", err)
}
