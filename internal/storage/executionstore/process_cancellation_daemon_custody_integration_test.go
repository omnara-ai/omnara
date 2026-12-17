//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestCancelAgentTerminatesAcceptedProcessBeforeRunCommandResolves(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "cancel_accepted_unresolved_process")
	publisher := &recordingPostCommitPublisher{}
	fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "cancel_accepted_unresolved_process", "run_command")

	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 30")
	fixture.mustAcceptProcess(t, ctx, uuid.Nil)
	_, err := fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "cancel agent")
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	if updated.State != executionstore.ProcessStateUnknown ||
		updated.StateReasonCode != "agent_canceled_after_grant" {
		t.Fatalf("cancel did not close accepted unresolved process: %+v", updated)
	}
	require.True(t, publisher.hasProcessTermination(fixture.MachineID, process.ID),
		"cancel did not request termination for the accepted process")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get linked tool call")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "canceled")
	result, found, err := fixture.Store.Execution().GetToolCallResultAuthorityByToolCall(ctx, testProjectID,
		fixture.AgentID, toolCallID)
	require.NoError(t, err, "get canceled tool result")
	require.True(t, found, "canceled tool result not found")
	require.Equal(t, executionstore.ToolResultOutcomeCanceled, result.Outcome, "canceled tool result outcome")
	exitCode := 0
	application, err := fixture.Store.Execution().CompleteDaemonProcess(ctx, executionstore.CompleteDaemonProcessInput{
		ProjectID:     testProjectID,
		AgentID:       fixture.AgentID,
		ID:            process.ID,
		Authority:     fixture.authority(),
		State:         executionstore.ProcessStateExited,
		ExitCode:      &exitCode,
		Result:        json.RawMessage(`{"state":"exited","output":"late\n","cursor":0,"next_cursor":5,"truncated":false,"done":true}`),
		SourceEndedAt: fixture.Now.Add(3 * time.Second),
	})
	require.NoError(t, err, "complete daemon process after cancel")
	require.False(t, application.ToolResultCommitted, "late daemon result replaced canceled run_command: %+v", application)
	toolCall, err = fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get linked tool call after daemon completion")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "canceled")
}

func TestCancelAgentPreservesProcessAfterRunCommandReturnsHandle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "cancel_preserves_resolved_process")
	publisher := &recordingPostCommitPublisher{}
	fixture.Store = newIntegrationStore(fixture.Store.pool, storage.WithPostCommitPublisher(publisher))
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "cancel_preserves_resolved_process", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 30")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	started, err := fixture.Store.Execution().MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		ProjectID:       testProjectID,
		AgentID:         fixture.AgentID,
		ID:              process.ID,
		Authority:       fixture.authority(),
		Result:          json.RawMessage(`{"state":"running","done":false}`),
		SourceStartedAt: fixture.Now.Add(2 * time.Second),
	})
	require.NoError(t, err, "commit started process result: application=%+v", started)
	require.True(t, started.ToolResultCommitted, "commit started process result: application=%+v", started)
	_, err = fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "cancel agent")
	updated, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	require.Equal(t, executionstore.ProcessStateRunning, updated.State,
		"cancel changed independently addressable process: %+v", updated)
	require.False(t, publisher.hasProcessTermination(fixture.MachineID, process.ID),
		"cancel requested termination after run_command returned its handle")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get run_command")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, `"state": "running"`)
}

func TestCancelAcceptedProcessActionRestartsProcessActivity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "cancel_accepted_action_activity")
	process, action, toolCallID := createTerminalProcessActionForLifecycleTest(t, ctx, fixture,
		"cancel_accepted_action_activity", "write_process", executionstore.ProcessActionKindWrite, true)
	_, err := fixture.Store.pool.Exec(ctx, `
UPDATE processes
SET last_activity_at = statement_timestamp() - interval '20 minutes'
WHERE id = $1
`, process.ID)
	require.NoError(t, err, "backdate process activity")
	var before time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT last_activity_at FROM processes WHERE id = $1
`, process.ID).Scan(&before), "load process activity before cancel")
	_, err = fixture.Store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   fixture.AgentID,
		Actor:     mustOmnaraActorParams(t, fixture.UserID),
	})
	require.NoError(t, err, "cancel agent")
	updated, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		toolCallID)
	require.NoError(t, err, "get canceled process action")
	if !found || updated.ID != action.ID ||
		updated.State != executionstore.ProcessActionStateUnknown ||
		updated.StateReasonCode != "agent_canceled_after_grant" {
		t.Fatalf("canceled process action = found %t %+v", found, updated)
	}
	var after time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT last_activity_at FROM processes WHERE id = $1
`, process.ID).Scan(&after), "load process activity after cancel")
	require.True(t, after.After(before), "process activity after accepted action cancellation = %s, want after %s", after,
		before)
}

func TestProcessReadinessAndAgentCancellationResolveAtomically(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "process_readiness_cancel_race")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "process_readiness_cancel_race", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 30")
	fixture.mustAcceptProcess(t, ctx, process.ID)

	agentLock, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin agent lock")
	defer func() { _ = agentLock.Rollback(ctx) }()
	_, err = agentLock.Exec(
		ctx,
		`SELECT 1 FROM agents
		 WHERE project_id = $1 AND id = $2
		 FOR UPDATE`,
		testProjectID,
		fixture.AgentID,
	)
	require.NoError(t, err, "hold agent lock")

	type startOutcome struct {
		application executionstore.DaemonProcessReportApplication
		err         error
	}
	startDone := make(chan startOutcome, 1)
	go func() {
		application, startErr := fixture.Store.Execution().MarkProcessStarted(
			context.Background(),
			executionstore.MarkProcessStartedInput{
				ProjectID:       testProjectID,
				AgentID:         fixture.AgentID,
				ID:              process.ID,
				Authority:       fixture.authority(),
				SourceStartedAt: fixture.Now.Add(2 * time.Second),
			},
		)
		startDone <- startOutcome{application: application, err: startErr}
	}()
	cancelDone := make(chan error, 1)
	cancelActor := mustOmnaraActorParams(t, fixture.UserID)
	go func() {
		_, cancelErr := fixture.Store.Execution().CancelAgent(context.Background(), executionstore.CancelAgentInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			Actor:     cancelActor,
		})
		cancelDone <- cancelErr
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.Store.pool, "LockAgentInProject", 2)
	require.NoError(t, agentLock.Commit(ctx), "release agent lock")
	start := <-startDone
	require.NoError(t, start.err, "process started report")
	require.NoError(t, <-cancelDone, "cancel agent")

	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get run_command")
	switch current.State {
	case executionstore.ProcessStateRunning:
		require.True(t, start.application.ToolResultCommitted, "readiness won without committing its result: %+v",
			start.application)
		assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, `"state": "running"`)
	case executionstore.ProcessStateUnknown:
		require.False(t, start.application.ToolResultCommitted,
			"cancellation won with inconsistent report disposition: process=%+v report=%+v", current, start.application)
		require.Equal(t, "agent_canceled_after_grant", current.StateReasonCode,
			"cancellation won with inconsistent report disposition: process=%+v report=%+v", current, start.application)
		assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "canceled")
	default:
		t.Fatalf("readiness/cancel race resolved process to %q", current.State)
	}
	var resultCount int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
SELECT count(*)::int
FROM tool_call_results result
JOIN tool_call_read_projection tool_call
  ON tool_call.agent_id = result.agent_id
 AND tool_call.id = result.tool_call_id
WHERE tool_call.project_id = $1 AND result.agent_id = $2 AND result.tool_call_id = $3
`, testProjectID, fixture.AgentID, toolCallID).Scan(&resultCount), "count run_command results")
	require.Equal(t, 1, resultCount, "readiness/cancel race created")
}

func TestProcessAcceptAndAgentCancellationResolveAtomically(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "process_accept_cancel_race")
	toolCallID := createToolCallForProcessTest(t, ctx, fixture, "process_accept_cancel_race", "run_command")
	process := fixture.mustStartShellProcess(t, ctx, toolCallID, "sleep 30")

	processLock, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin process lock")
	defer func() { _ = processLock.Rollback(ctx) }()
	_, err = processLock.Exec(
		ctx,
		`SELECT 1 FROM processes
		 WHERE project_id = $1 AND agent_id = $2 AND id = $3
		 FOR UPDATE`,
		testProjectID,
		fixture.AgentID,
		process.ID,
	)
	require.NoError(t, err, "hold process lock")

	type acceptOutcome struct {
		found bool
		err   error
	}
	acceptDone := make(chan acceptOutcome, 1)
	go func() {
		_, found, acceptErr := fixture.Store.Execution().AcceptDaemonProcess(context.Background(),
			executionstore.AcceptDaemonProcessInput{Authority: fixture.authority(), ProcessID: process.ID})
		acceptDone <- acceptOutcome{found: found, err: acceptErr}
	}()
	cancelDone := make(chan error, 1)
	cancelActor := mustOmnaraActorParams(t, fixture.UserID)
	go func() {
		_, cancelErr := fixture.Store.Execution().CancelAgent(context.Background(), executionstore.CancelAgentInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			Actor:     cancelActor,
		})
		cancelDone <- cancelErr
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.Store.pool, "LockDaemonProcessForAccept", 1)
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.Store.pool, "CancelUnresolvedProcessesForAgentTurn", 1)
	require.NoError(t, processLock.Commit(ctx), "release process lock")
	accepted := <-acceptDone
	require.NoError(t, accepted.err, "accept process")
	require.NoError(t, <-cancelDone, "cancel agent")

	current, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process")
	switch current.State {
	case executionstore.ProcessStateFailed:
		require.False(t, accepted.found, "pre-grant cancellation resolved inconsistently: process=%+v", current)
		require.Nil(t, current.ExecutionGrantedAt, "pre-grant cancellation resolved inconsistently: process=%+v", current)
		require.Equal(t, "agent_canceled_before_grant", current.StateReasonCode,
			"pre-grant cancellation resolved inconsistently: process=%+v", current)
	case executionstore.ProcessStateUnknown:
		require.True(t, accepted.found, "post-grant cancellation resolved inconsistently: process=%+v", current)
		require.NotNil(t, current.ExecutionGrantedAt, "post-grant cancellation resolved inconsistently: process=%+v", current)
		require.Equal(t, "agent_canceled_after_grant", current.StateReasonCode,
			"post-grant cancellation resolved inconsistently: process=%+v", current)
	default:
		t.Fatalf("accept/cancel race resolved process to %q", current.State)
	}
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, toolCallID)
	require.NoError(t, err, "get run_command")
	assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "canceled")
}

func TestAcceptedProcessActionCancellationAndDaemonReportResolveAtomically(
	t *testing.T,
) {
	t.Parallel()

	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "cancel_accepted_action_report_race")
	processToolCallID := createToolCallForProcessTest(t, ctx, fixture, "cancel_accepted_action_report_race_process",
		"run_command")
	process := fixture.mustStartShellProcess(t, ctx, processToolCallID, "cat")
	fixture.mustAcceptProcess(t, ctx, process.ID)
	markProcessStartedForTest(t, ctx, fixture, process, fixture.Now.Add(2*time.Second))

	actionToolCallID := createToolCallForProcessTest(t, ctx, fixture, "cancel_accepted_action_report_race_action",
		"write_process")
	action := fixture.mustCreateProcessAction(t, ctx, actionToolCallID, process.ID,
		executionstore.ProcessActionKindWrite, json.RawMessage(`{"data":"hello\n"}`))
	fixture.mustAcceptProcessAction(t, ctx, process.ID, action.ID)

	agentLock, err := fixture.Store.pool.Begin(ctx)
	require.NoError(t, err, "begin agent lock")
	defer func() { _ = agentLock.Rollback(ctx) }()
	_, err = agentLock.Exec(
		ctx,
		`SELECT 1 FROM agents
		 WHERE project_id = $1 AND id = $2
		 FOR UPDATE`,
		testProjectID,
		fixture.AgentID,
	)
	require.NoError(t, err, "hold agent lock")

	cancelDone := make(chan error, 1)
	cancelActor := mustOmnaraActorParams(t, fixture.UserID)
	go func() {
		_, cancelErr := fixture.Store.Execution().CancelAgent(context.Background(), executionstore.CancelAgentInput{
			ProjectID: testProjectID,
			AgentID:   fixture.AgentID,
			Actor:     cancelActor,
		})
		cancelDone <- cancelErr
	}()
	type reportOutcome struct {
		application executionstore.DaemonProcessActionReportApplication
		err         error
	}
	reportDone := make(chan reportOutcome, 1)
	go func() {
		application, reportErr := fixture.Store.Execution().ApplyDaemonProcessAction(
			context.Background(),
			executionstore.CompleteDaemonProcessActionInput{
				Authority: fixture.authority(),
				ProjectID: testProjectID,
				AgentID:   fixture.AgentID,
				ProcessID: process.ID,
				ID:        action.ID,
			},
		)
		reportDone <- reportOutcome{application: application, err: reportErr}
	}()
	integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.Store.pool, "LockAgentInProject", 2)
	require.NoError(t, agentLock.Commit(ctx), "release agent lock")
	require.NoError(t, <-cancelDone, "cancel agent")
	report := <-reportDone

	resolved, found, err := fixture.Store.Execution().GetProcessActionByToolCall(ctx, testProjectID, fixture.AgentID,
		actionToolCallID)
	require.NoError(t, err, "get resolved action found")
	require.True(t, found, "get resolved action found")
	toolCall, err := fixture.Store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, actionToolCallID)
	require.NoError(t, err, "get resolved action tool call")
	switch resolved.State {
	case executionstore.ProcessActionStateApplied:
		require.NoError(t, report.err, "winning daemon report = %+v", report.application)
		require.True(t, report.application.ToolResultCommitted, "winning daemon report = %+v", report.application)
		assertCompletedProcessActionResult(t, fixture.Store, fixture.AgentID, toolCall,
			executionstore.ProcessActionStateApplied)
	case executionstore.ProcessActionStateUnknown:
		require.Equal(t, "agent_canceled_after_grant", resolved.StateReasonCode, "canceled accepted action = %+v", resolved)
		require.NoError(t, report.err, "late daemon report = %+v", report.application)
		require.False(t, report.application.ToolResultCommitted, "late daemon report = %+v", report.application)
		assertCompletedToolCallWithResult(t, fixture.Store, fixture.AgentID, toolCall, "canceled")
	default:
		t.Fatalf("accepted action resolved to %q", resolved.State)
	}
	currentProcess, err := fixture.Store.Execution().GetProcess(ctx, testProjectID, fixture.AgentID, process.ID)
	require.NoError(t, err, "get process after action cancellation race")
	require.Equal(t, executionstore.ProcessStateRunning, currentProcess.State,
		"canceling a process action changed process state: %+v", currentProcess)
	var resultCount, eventCount int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
		SELECT count(*)::int
		FROM tool_call_results result
		JOIN tool_call_read_projection tool_call
		  ON tool_call.agent_id = result.agent_id
		 AND tool_call.id = result.tool_call_id
		WHERE tool_call.project_id = $1 AND result.agent_id = $2 AND result.tool_call_id = $3
	`, testProjectID, fixture.AgentID, actionToolCallID).Scan(&resultCount), "count action tool results")
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `
		SELECT count(*)::int
		FROM agent_events event
		JOIN tool_call_results result
		  ON result.agent_id = event.agent_id
		 AND result.id = event.tool_call_result_id
		JOIN tool_call_read_projection tool_call
		  ON tool_call.agent_id = result.agent_id
		 AND tool_call.id = result.tool_call_id
		WHERE tool_call.project_id = $1
		  AND result.agent_id = $2
		  AND result.tool_call_id = $3
	`, testProjectID, fixture.AgentID, actionToolCallID).Scan(&eventCount), "count action tool result events")
	require.Equal(t, 1, resultCount, "terminal action identities")
	require.Equal(t, 1, eventCount, "terminal action identities")
}
