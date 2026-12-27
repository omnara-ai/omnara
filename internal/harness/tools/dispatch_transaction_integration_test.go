//go:build integration

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

func dispatchTestStructuredResult(raw string) toolResultContent {
	content, err := structuredToolResultContent(json.RawMessage(raw))
	if err != nil {
		panic(err)
	}
	return content
}

func TestTransactionalToolDispatchUsesOneDatabaseConnection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixture(t, ctx, "single-connection-transaction")
	call := fixture.recordToolCall(t, ctx, "call_single_connection_transaction", "list_processes", `{}`,
		fixture.Now.Add(20*time.Second))

	config := fixture.Pool.Config()
	config.MinConns = 0
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err, "open single-connection pool")
	t.Cleanup(pool.Close)

	turn := fixture.turn()
	turn.Tools = map[string]ToolSpec{
		"list_processes": {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)},
	}
	result, err := (Executor{Store: storage.NewStore(pool)}).Dispatch(ctx, turn, call)
	require.NoError(t, err, "dispatch transactional tool with one database connection")
	require.Equal(t, DispatchCompleted, result.Disposition, "transactional list_processes disposition")
}

func TestListMachinesDispatchRejectsInvalidPagination(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newIntegrationToolFixture(t, ctx, "invalid-machine-page")
	call := fixture.recordToolCall(t, ctx, "call_invalid_machine_page", "list_machines", `{"limit":0}`,
		fixture.Now.Add(20*time.Second))
	turn := fixture.turn()
	turn.Tools["list_machines"] = ToolSpec{
		Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow),
	}
	result, err := (Executor{Store: fixture.Store}).Dispatch(ctx, turn, call)
	require.NoError(t, err)
	require.Equal(t, DispatchCompleted, result.Disposition,
		"invalid pagination result = %+v, want completed malformed-input result", result)
	var parts []struct {
		Type  string
		Value map[string]any
	}
	require.NoError(t, json.Unmarshal(result.ContentParts, &parts))
	require.Len(t, parts, 1)
	require.Equal(t, "structured_data", parts[0].Type)
	require.Equal(t, "malformed", parts[0].Value["error_code"])
	record, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID,
		fixture.toolCallID(t, ctx, call.ID))
	require.NoError(t, err)
	if record.State != executionstore.ToolCallStateCompleted ||
		record.Outcome != executionstore.ToolResultOutcomeFailed {
		t.Fatalf("invalid pagination tool call = %+v, want completed failure", record)
	}
}

func TestSpawnAgentDispatchUsesOneDatabaseConnection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "single-connection-spawn",
		toolFixtureOptions{withSubagents: true})
	call := fixture.recordToolCall(t, ctx, "call_single_connection_spawn", "spawn_agent",
		`{"agent":"fork","task":"Investigate the failing build.","name":"worker"}`, fixture.Now.Add(20*time.Second))

	config := fixture.Pool.Config()
	config.MinConns = 0
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err, "open single-connection pool")
	t.Cleanup(pool.Close)

	turn := fixture.turn()
	turn.Tools = map[string]ToolSpec{
		"spawn_agent": {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)},
	}
	result, err := (Executor{Store: storage.NewStore(pool)}).Dispatch(ctx, turn, call)
	require.NoError(t, err, "dispatch spawn_agent with one database connection")
	require.Equal(t, DispatchCompleted, result.Disposition, "transactional spawn_agent disposition")
	subagents, err := fixture.Store.Execution().ListSubagents(ctx, toolsTestProjectID, fixture.Agent.ID)
	require.NoError(t, err, "list subagents")
	if len(subagents) != 1 || subagents[0].Name != "worker" || subagents[0].Key != "fork" {
		t.Fatalf("subagents after spawn = %+v, want one worker spawned from fork", subagents)
	}
}

func TestSpawnAgentDispatchReturnsUnsupportedModelToolFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "unsupported-subagent-model",
		toolFixtureOptions{withSubagents: true})
	configuredModel, err := fixture.Store.Models().GetConfiguredModel(ctx, toolsTestOrgID,
		fixture.AgentConfig.ConfiguredModelID)
	require.NoError(t, err)
	_, err = fixture.Store.Models().PatchConfiguredModel(ctx, modelstore.PatchConfiguredModelInput{
		OrgID: toolsTestOrgID, ModelProviderConfigID: configuredModel.ModelProviderConfigID,
		ID: configuredModel.ID, SupportsTools: new(false),
	})
	require.NoError(t, err)
	call := fixture.recordToolCall(t, ctx, "call_unsupported_subagent_model", "spawn_agent",
		`{"agent":"fork","task":"Investigate the failing build."}`, fixture.Now.Add(20*time.Second))
	turn := fixture.turn()
	turn.Tools["spawn_agent"] = ToolSpec{Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)}
	result, err := (Executor{Store: fixture.Store}).Dispatch(ctx, turn, call)
	require.NoError(t, err)
	require.Equal(t, DispatchCompleted, result.Disposition)
	var parts []struct {
		Type  string
		Value map[string]any
	}
	require.NoError(t, json.Unmarshal(result.ContentParts, &parts))
	require.Len(t, parts, 1)
	require.Equal(t, "structured_data", parts[0].Type)
	require.Equal(t, "spawn_agent_failed", parts[0].Value["error_code"])
	require.Contains(t, string(result.ContentParts), "does not support tools")
	record, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID,
		fixture.toolCallID(t, ctx, call.ID))
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateCompleted, record.State)
	require.Equal(t, executionstore.ToolResultOutcomeFailed, record.Outcome)
	children, err := fixture.Store.Execution().ListSubagents(ctx, toolsTestProjectID, fixture.Agent.ID)
	require.NoError(t, err)
	require.Empty(t, children)
}

func TestStopProcessDispatchPreservesTerminalResults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		mode            string
		processState    string
		wantOutcome     string
		wantResultKey   string
		wantResultValue string
	}{
		{
			name:            "already stopped",
			mode:            "terminate",
			processState:    "exited",
			wantOutcome:     "succeeded",
			wantResultKey:   "state_reason_code",
			wantResultValue: "already_stopped",
		},
		{
			name:            "unknown state",
			mode:            "interrupt",
			processState:    "unknown",
			wantOutcome:     "failed",
			wantResultKey:   "error_code",
			wantResultValue: "process_state_unknown",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx := context.Background()
			fixture := newIntegrationToolFixture(t, ctx, "stop-process-"+test.processState)
			binding := createExecutableBinding(t, ctx, fixture.Store, fixture.User.ID, "stop-"+test.processState,
				fixture.Now.Add(10*time.Second))
			var agentMachineBindingID uuid.UUID
			require.NoError(t, fixture.Pool.QueryRow(
				ctx,
				`INSERT INTO agent_machine_bindings(
				   org_id, project_id, agent_id, machine_id,
				   binding_kind, state, created_at, updated_at
				 )
				 VALUES ($1, $2, $3, $4, 'explicit', 'attached', $5, $5)
				 RETURNING id`,
				toolsTestOrgID,
				toolsTestProjectID,
				fixture.Agent.ID,
				binding.MachineID,
				fixture.Now.Add(11*time.Second),
			).Scan(&agentMachineBindingID), "attach process machine")

			processID := toolsTestID("stop-process-" + test.processState)
			processHandle, err := encodeProcessID(processID)
			require.NoError(t, err, "encode process id")
			runCall := model.ToolCall{
				ID:    "call_run_" + test.processState,
				Name:  "run_command",
				Input: json.RawMessage(`{"command":"true"}`),
			}
			stopCall := model.ToolCall{
				ID:    "call_stop_" + test.processState,
				Name:  "stop_process",
				Input: json.RawMessage(`{"process_id":"` + processHandle + `","mode":"` + test.mode + `"}`),
			}
			fixture.recordToolCalls(t, ctx, []model.ToolCall{runCall, stopCall}, fixture.Now.Add(12*time.Second))

			runToolCallID := fixture.toolCallID(t, ctx, runCall.ID)
			var processLastActivityAtBefore time.Time
			if test.processState == "exited" {
				require.NoError(t, fixture.Pool.QueryRow(
					ctx,
					`INSERT INTO processes(
					   id, org_id, project_id, agent_id, tool_call_id, runtime_lock_id,
					   agent_machine_binding_id, machine_id, execution_granted_at,
					   execution_spec, cwd,
					   state, source_started_at, source_ended_at, state_changed_at,
					   exit_code, created_at, updated_at
					 )
						 VALUES (
						   $1, $2, $3, $4, $5, $6, $7, $8, $9,
						   '{"kind":"shell","shell":{"command":"true","shell_selector":"sh","io_mode":"pipe"}}', '/',
						   'exited', $9, $10, $10, 0, $9, $10
						 )
						 RETURNING last_activity_at`,
					processID,
					toolsTestOrgID,
					toolsTestProjectID,
					fixture.Agent.ID,
					runToolCallID,
					fixture.Lock.ID,
					agentMachineBindingID,
					binding.MachineID,
					fixture.Now.Add(13*time.Second),
					fixture.Now.Add(14*time.Second),
				).Scan(&processLastActivityAtBefore), "seed exited process")
			} else {
				_, err := fixture.Pool.Exec(
					ctx,
					`INSERT INTO processes(
					   id, org_id, project_id, agent_id, tool_call_id, runtime_lock_id,
					   agent_machine_binding_id, machine_id, execution_granted_at,
					   execution_spec, cwd,
					   state, state_reason_code, state_changed_at, created_at, updated_at
					 )
					 VALUES (
					   $1, $2, $3, $4, $5, $6, $7, $8, $9,
					   '{"kind":"shell","shell":{"command":"true","shell_selector":"sh","io_mode":"pipe"}}', '/',
					   'unknown', 'daemon_lost', $9, $9, $9
					 )`,
					processID,
					toolsTestOrgID,
					toolsTestProjectID,
					fixture.Agent.ID,
					runToolCallID,
					fixture.Lock.ID,
					agentMachineBindingID,
					binding.MachineID,
					fixture.Now.Add(13*time.Second),
				)
				require.NoError(t, err, "seed unknown process")
			}

			turn := fixture.turn()
			turn.Tools["stop_process"] = ToolSpec{
				Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow),
			}
			result, err := (Executor{Store: fixture.Store}).Dispatch(ctx, turn, stopCall)
			require.NoError(t, err, "dispatch stop_process")
			require.Equal(t, DispatchCompleted, result.Disposition, "stop_process disposition")
			body := toolResultMapFromTestParts(t, result.ContentParts)
			if body[test.wantResultKey] != test.wantResultValue {
				t.Fatalf("stop_process result = %s", result.ContentParts)
			}
			assertDispatchTestToolOutcome(t, ctx, fixture, stopCall.ID, test.wantOutcome)
			var actionCount int
			require.NoError(t, fixture.Pool.QueryRow(ctx,
				`SELECT count(*) FROM process_actions WHERE tool_call_id = $1`,
				fixture.toolCallID(t, ctx, stopCall.ID)).Scan(&actionCount), "count stop actions")
			require.Equal(t, 0, actionCount, "stop actions")
			if test.processState == "exited" {
				var processLastActivityAtAfter time.Time
				require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT last_activity_at FROM processes WHERE id = $1`,
					processID).Scan(&processLastActivityAtAfter), "load stopped process activity")
				require.True(t, processLastActivityAtAfter.After(processLastActivityAtBefore),
					"stopped process activity = %s, want after %s", processLastActivityAtAfter, processLastActivityAtBefore)
			}
		})
	}
}

func TestToolHandlerPhaseOrdering(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixture(t, ctx, "typed-phase-ordering")
	backgroundRunner, err := NewBackgroundExecutionRunner(ctx, nil, 1, nil)
	require.NoError(t, err, "new background runner")
	defer backgroundRunner.Shutdown()
	executor := Executor{Store: fixture.Store, BackgroundRunner: backgroundRunner}
	turn := fixture.turn()

	calls := []model.ToolCall{
		{ID: "call_async_phase", Name: "list_processes", Input: json.RawMessage(`{}`)},
		{ID: "call_combined_phases", Name: "list_processes", Input: json.RawMessage(`{}`)},
	}
	fixture.recordToolCalls(t, ctx, calls, fixture.Now.Add(21*time.Second))

	asyncOnly := calls[0]
	asyncOnlyID := fixture.toolCallID(t, ctx, asyncOnly.ID)
	dispatchTestAsyncHandler(t, ctx, executor, turn, asyncOnly, asyncOnlyID, toolHandler{Async: func(
		ctx context.Context,
		call asyncToolContext,
	) (asyncPhaseResult, error) {
		if call.ToolCallID != asyncOnlyID {
			return nil, errors.New("async handler received the wrong tool call")
		}
		var committed bool
		if err := fixture.Pool.QueryRow(
			ctx,
			`SELECT state = 'running' AND runtime_lock_id = $2
				 FROM tool_calls
				 WHERE id = $1`,
			call.ToolCallID,
			call.Turn.RuntimeLockID,
		).Scan(&committed); err != nil {
			return nil, err
		}
		if !committed {
			return nil, errors.New("async handler started before its claim committed")
		}
		return completeAsynchronously(dispatchTestStructuredResult(`{"value":"async"}`)), nil
	}})
	assertDispatchTestToolState(t, ctx, fixture, asyncOnly.ID, "completed", false)

	combined := calls[1]
	backgroundStarted := make(chan struct{})
	dispatchTestAsyncHandler(t, ctx, executor, turn, combined, fixture.toolCallID(t, ctx, combined.ID), toolHandler{
		Transactional: func(
			_ context.Context,
			_ transactionalToolContext,
		) (transactionalPhaseResult, error) {
			return continueAsync(), nil
		},
		Async: func(
			ctx context.Context,
			call asyncToolContext,
		) (asyncPhaseResult, error) {
			var running bool
			if err := fixture.Pool.QueryRow(ctx,
				`SELECT state = 'running' AND runtime_lock_id = $2 FROM tool_calls WHERE id = $1`, call.ToolCallID,
				call.Turn.RuntimeLockID).Scan(&running); err != nil {
				return nil, err
			}
			if !running {
				return nil, errors.New("transactional phase was not committed before async execution")
			}
			return completeAsynchronously(dispatchTestStructuredResult(`{"value":"combined"}`)), nil
		},
		Background: func(
			ctx context.Context,
			call backgroundToolContext,
		) error {
			var released bool
			if err := fixture.Pool.QueryRow(
				ctx,
				`SELECT state = 'completed' AND runtime_lock_id IS NULL
					 FROM tool_calls
					 WHERE id = $1`,
				call.ToolCallID,
			).Scan(&released); err != nil {
				return err
			}
			if !released {
				return errors.New("background started before durable handoff committed")
			}
			if call.Turn.RuntimeLockID == uuid.Nil {
				return errors.New("background lost dispatch context")
			}
			close(backgroundStarted)
			return nil
		},
	})
	select {
	case <-backgroundStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("background phase did not start after async completion")
	}
	assertDispatchTestToolState(t, ctx, fixture, combined.ID, "completed", false)
	assertDispatchTestResultCount(t, ctx, fixture, combined.ID, 1)
}

func TestCompletedAsyncAdmitsBackgroundBeforeReleasingCapacity(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fixture := newIntegrationToolFixture(t, ctx, "completed-async-background")
	admissionStarted := make(chan struct{})
	admit := make(chan struct{})
	runner := backgroundRunnerFunc(func(string, func(context.Context) error) bool {
		close(admissionStarted)
		select {
		case <-admit:
			return true
		case <-ctx.Done():
			return false
		}
	})
	call := fixture.recordToolCall(t, ctx, "call_completed_async_background", "list_processes", `{}`,
		fixture.Now.Add(20*time.Second))
	scope := NewAsyncExecutionScope(NewAsyncExecutionLimiter(1))
	result, err := (Executor{Store: fixture.Store, BackgroundRunner: runner}).dispatchToolHandler(
		WithAsyncExecutionScope(ctx, scope),
		fixture.turn(),
		call,
		executionstore.ToolCallRecord{ID: fixture.toolCallID(t, ctx, call.ID)},
		toolHandler{
			Async: func(
				context.Context,
				asyncToolContext,
			) (asyncPhaseResult, error) {
				return completeAsynchronously(dispatchTestStructuredResult(`{"value":"async"}`)), nil
			},
			Background: func(
				context.Context,
				backgroundToolContext,
			) error {
				return nil
			},
		},
	)
	require.NoError(t, err, "start async dispatch")
	_, ok := result.(toolDispatchAwaiting)
	require.True(t, ok, "async dispatch result = %T, want awaiting", result)
	scope.Seal()

	select {
	case <-admissionStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("completed async phase did not attempt background admission")
	}
	assertDispatchTestToolState(t, ctx, fixture, call.ID, "completed", false)
	select {
	case <-scope.Done():
		t.Fatal("async capacity was released while background admission was blocked")
	default:
	}

	close(admit)
	select {
	case <-scope.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("async capacity was not released after background admission")
	}
	require.NoError(t, scope.Err(), "async completion")
}

func TestTransactionalCompletionSkipsAsync(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixture(t, ctx, "transactional-completion")
	call := fixture.recordToolCall(t, ctx, "call_transactional_completion", "list_processes", `{}`,
		fixture.Now.Add(20*time.Second))
	asyncStarted := make(chan struct{}, 1)
	result, err := (Executor{Store: fixture.Store}).dispatchToolHandler(
		ctx,
		fixture.turn(),
		call,
		executionstore.ToolCallRecord{ID: fixture.toolCallID(t, ctx, call.ID)},
		toolHandler{
			Transactional: func(
				context.Context,
				transactionalToolContext,
			) (transactionalPhaseResult, error) {
				return completeInTransaction(dispatchTestStructuredResult(`{"value":"transactional"}`)), nil
			},
			Async: func(
				context.Context,
				asyncToolContext,
			) (asyncPhaseResult, error) {
				asyncStarted <- struct{}{}
				return completeAsynchronously(newToolResultContent()), nil
			},
		},
	)
	require.NoError(t, err, "dispatch")
	_, ok := result.(toolDispatchCompleted)
	require.True(t, ok, "dispatch result = %T, want completed", result)
	select {
	case <-asyncStarted:
		t.Fatal("async handler started after transactional completion")
	default:
	}
	assertDispatchTestToolState(t, ctx, fixture, call.ID, "completed", false)
	assertDispatchTestInteractionCount(t, ctx, fixture, call.ID, 0)
	assertDispatchTestResultCount(t, ctx, fixture, call.ID, 1)
}

func TestTransactionalFailureRollsBackAndSkipsLaterPhases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixture(t, ctx, "transactional-failure")
	call := fixture.recordToolCall(t, ctx, "call_transactional_failure", "list_processes", `{}`,
		fixture.Now.Add(20*time.Second))
	phaseErr := errors.New("transactional phase rejected")
	asyncStarted := make(chan struct{}, 1)
	backgroundStarted := make(chan struct{}, 1)
	backgroundRunner := backgroundRunnerFunc(func(
		_ string,
		task func(context.Context) error,
	) bool {
		_ = task(ctx)
		return true
	})
	result, err := (Executor{Store: fixture.Store, BackgroundRunner: backgroundRunner}).dispatchToolHandler(
		ctx,
		fixture.turn(),
		call,
		executionstore.ToolCallRecord{ID: fixture.toolCallID(t, ctx, call.ID)},
		toolHandler{
			Transactional: func(
				context.Context,
				transactionalToolContext,
			) (transactionalPhaseResult, error) {
				return failInTransaction(dispatchTestStructuredResult(`{"code":"rejected"}`), phaseErr), nil
			},
			Async: func(
				context.Context,
				asyncToolContext,
			) (asyncPhaseResult, error) {
				asyncStarted <- struct{}{}
				return completeAsynchronously(newToolResultContent()), nil
			},
			Background: func(
				context.Context,
				backgroundToolContext,
			) error {
				backgroundStarted <- struct{}{}
				return nil
			},
		},
	)
	require.NoError(t, err, "dispatch failed result")
	failed, ok := result.(toolDispatchFailed)
	require.True(t, ok, "dispatch result = %#v, want rolled-back failure", result)
	require.ErrorIs(t, failed.cause, phaseErr, "dispatch result = %#v, want rolled-back failure", result)
	failedContent, err := failed.content.contentParts()
	require.NoError(t, err, "marshal rolled-back failure")
	require.Equal(t, `[{"type":"structured_data","value":{"code":"rejected"}}]`, string(failedContent),
		"rolled-back failure content = %s", failedContent)
	select {
	case <-asyncStarted:
		t.Fatal("async handler started after transactional failure")
	default:
	}
	select {
	case <-backgroundStarted:
		t.Fatal("background handler started after transactional failure")
	default:
	}
	assertDispatchTestToolState(t, ctx, fixture, call.ID, "ready", false)
	assertDispatchTestInteractionCount(t, ctx, fixture, call.ID, 0)
	assertDispatchTestResultCount(t, ctx, fixture, call.ID, 0)
}

func TestTransactionalPanicRollsBackAndReleasesReservedAsyncCapacity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixture(t, ctx, "transactional-panic")
	call := fixture.recordToolCall(t, ctx, "call_transactional_panic", "list_processes", `{}`,
		fixture.Now.Add(20*time.Second))
	scope := NewAsyncExecutionScope(NewAsyncExecutionLimiter(1))
	scopedCtx := WithAsyncExecutionScope(ctx, scope)
	result, err := (Executor{Store: fixture.Store}).dispatchToolHandler(
		scopedCtx,
		fixture.turn(),
		call,
		executionstore.ToolCallRecord{ID: fixture.toolCallID(t, ctx, call.ID)},
		toolHandler{
			Transactional: func(
				context.Context,
				transactionalToolContext,
			) (transactionalPhaseResult, error) {
				panic("transaction exploded")
			},
			Async: func(
				context.Context,
				asyncToolContext,
			) (asyncPhaseResult, error) {
				return completeAsynchronously(newToolResultContent()), nil
			},
		},
	)
	require.NoError(t, err, "dispatch transactional panic")
	failed, ok := result.(toolDispatchFailed)
	if !ok || failed.cause == nil ||
		failed.cause.Error() != `transactional tool "list_processes" panicked: transaction exploded` {
		t.Fatalf("dispatch result = %#v, want transactional panic failure", result)
	}
	require.False(t, scope.Started(), "transactional panic started the async phase")
	assertDispatchTestToolState(t, ctx, fixture, call.ID, "ready", false)
	assertDispatchTestInteractionCount(t, ctx, fixture, call.ID, 0)
	assertDispatchTestResultCount(t, ctx, fixture, call.ID, 0)

	reserveCtx, cancelReserve := context.WithTimeout(scopedCtx, time.Second)
	defer cancelReserve()
	reservation, err := ReserveAsyncExecution(reserveCtx)
	require.NoError(t, err, "reserve async capacity after transactional panic")
	reservation.Done(nil)
	scope.Seal()
	select {
	case <-scope.Done():
	case <-time.After(time.Second):
		t.Fatal("transactional panic leaked its async capacity reservation")
	}
}

func TestRuntimeToolCanBeRequeuedBeforeAsyncWorkBegins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixture(t, ctx, "runtime-tool-requeue")
	call := fixture.recordToolCall(t, ctx, "call_runtime_tool_requeue", "list_processes", `{}`,
		fixture.Now.Add(20*time.Second))
	toolCallID := fixture.toolCallID(t, ctx, call.ID)
	execution, err := fixture.Store.Execution().ExecuteToolCall(
		ctx,
		executionstore.ExecuteToolCallInput{
			ProjectID:     toolsTestProjectID,
			AgentID:       fixture.Agent.ID,
			ToolCallID:    toolCallID,
			RuntimeLockID: fixture.Lock.ID,
		},
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.StartToolCallAsync(), nil
		},
	)
	require.NoError(t, err, "start runtime tool call")
	require.Equal(t, executionstore.ToolCallDispositionRunning, execution.Disposition,
		"start execution = %+v, want newly running", execution)
	require.True(t, execution.Applied, "start execution = %+v, want newly running", execution)
	handlerCalled := false
	executor := Executor{Store: fixture.Store}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	asyncCall := asyncToolContext{
		Executor:   executor,
		Turn:       fixture.turn(),
		Call:       call,
		ToolCallID: toolCallID,
	}
	err = executor.executeAsyncTool(canceledCtx, asyncCall, toolHandler{Async: func(
		context.Context,
		asyncToolContext,
	) (asyncPhaseResult, error) {
		handlerCalled = true
		return completeAsynchronously(dispatchTestStructuredResult(`{"value":"async"}`)), nil
	}})
	require.ErrorIs(t, err, context.Canceled, "async preflight error = %v, want canceled context", err)
	require.False(t, handlerCalled, "async handler ran after its runtime preflight failed")
	assertDispatchTestToolState(t, ctx, fixture, call.ID, "ready", false)
	require.NoError(t, executor.requeueAsyncTool(ctx, asyncCall), "repeat async requeue")
	assertDispatchTestToolState(t, ctx, fixture, call.ID, "ready", false)
}

func TestAsyncSuccessRemainsAuthoritativeWhenExecutionContextEnds(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	fixture := newIntegrationToolFixture(t, ctx, "async-success-at-cancellation")
	call := fixture.recordToolCall(t, ctx, "call_async_success_at_cancellation", "list_processes", `{}`,
		fixture.Now.Add(20*time.Second))
	started := make(chan struct{})
	finish := make(chan struct{})
	scope := NewAsyncExecutionScope(nil)
	result, err := (Executor{Store: fixture.Store}).dispatchToolHandler(
		WithAsyncExecutionScope(ctx, scope),
		fixture.turn(),
		call,
		executionstore.ToolCallRecord{ID: fixture.toolCallID(t, ctx, call.ID)},
		toolHandler{Async: func(
			context.Context,
			asyncToolContext,
		) (asyncPhaseResult, error) {
			close(started)
			<-finish
			return completeAsynchronously(dispatchTestStructuredResult(`{"value":"committed"}`)), nil
		}},
	)
	require.NoError(t, err, "start async dispatch")
	_, ok := result.(toolDispatchAwaiting)
	require.True(t, ok, "initial result = %T, want awaiting", result)
	<-started
	cancel()
	close(finish)
	scope.Seal()
	select {
	case <-scope.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("async completion did not finish")
	}
	require.NoError(t, scope.Err(), "persist async completion")
	assertDispatchTestToolState(t, context.Background(), fixture, call.ID, "completed", false)
}

func TestDurableQuestionSkipsAsyncFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixture(t, ctx, "async-failure-interaction")
	backgroundStarted := make(chan struct{}, 1)
	backgroundRunner := backgroundRunnerFunc(func(
		_ string,
		task func(context.Context) error,
	) bool {
		_ = task(ctx)
		return true
	})
	call := fixture.recordToolCall(t, ctx, "call_async_failure_interaction", "list_processes", `{}`,
		fixture.Now.Add(20*time.Second))
	dispatchTestAsyncHandler(
		t,
		ctx,
		Executor{Store: fixture.Store, BackgroundRunner: backgroundRunner},
		fixture.turn(),
		call,
		fixture.toolCallID(t, ctx, call.ID),
		toolHandler{
			Transactional: func(
				_ context.Context,
				call transactionalToolContext,
			) (transactionalPhaseResult, error) {
				return createDispatchTestInteraction(call)
			},
			Async: func(
				context.Context,
				asyncToolContext,
			) (asyncPhaseResult, error) {
				t.Error("a durably waiting question must not enter the async phase")
				return failAsynchronously(dispatchTestStructuredResult(`{"code":"delivery_failed"}`),
					errors.New("delivery failed")), nil
			},
			Background: func(
				context.Context,
				backgroundToolContext,
			) error {
				backgroundStarted <- struct{}{}
				return nil
			},
		},
	)
	assertDispatchTestToolState(t, ctx, fixture, call.ID, "waiting", false)
	assertDispatchTestResultCount(t, ctx, fixture, call.ID, 0)
	interaction, found, err := fixture.Store.Execution().GetAgentInteractionByToolCallKind(ctx, toolsTestProjectID,
		fixture.Agent.ID, fixture.toolCallID(t, ctx, call.ID), "question")
	require.NoError(t, err, "list interactions after async failure")
	require.True(t, found, "durable question = %+v", interaction)
	require.Equal(t, executionstore.AgentInteractionStateOpen, interaction.State, "durable question = %+v", interaction)
	select {
	case <-backgroundStarted:
	default:
		t.Fatal("background phase did not start after durable wait committed")
	}
}

func TestAsyncFileFailureCodes(t *testing.T) {
	t.Parallel()
	digest := "sha256:" + strings.Repeat("a", 64)
	conflict := &storeerr.FileContentConflictError{CurrentDigest: digest}
	for _, test := range []struct {
		code  string
		cause error
	}{
		{"file_read_only", storeerr.Tag(storeerr.ErrFileReadOnly, storeerr.ErrConflict)},
		{"expected_digest_required", storeerr.Tag(storeerr.ErrExpectedDigestRequired, conflict)},
		{"file_content_conflict", conflict},
		{"not_a_file", storeerr.InvalidRequest(storeerr.ErrNotAFile)},
		{"operation_unavailable", errFileToolUnavailable},
		{"outcome_unknown", context.Canceled},
	} {
		t.Run(test.code, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			fixture := newIntegrationToolFixture(t, ctx, test.code)
			call := fixture.recordToolCall(t, ctx, "call_file_failure", "storage_read",
				`{"path":"/memory/notes/file.txt"}`, fixture.Now.Add(20*time.Second))
			callID := fixture.toolCallID(t, ctx, call.ID)
			executionCtx, cancelExecution := context.WithCancel(ctx)
			defer cancelExecution()
			dispatchTestAsyncHandler(t, executionCtx, Executor{Store: fixture.Store}, fixture.turn(), call, callID, toolHandler{
				Async: func(context.Context, asyncToolContext) (asyncPhaseResult, error) {
					if errors.Is(test.cause, context.Canceled) {
						cancelExecution()
					}
					return nil, test.cause
				},
			})
			record, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, callID)
			require.NoError(t, err)
			require.Equal(t, executionstore.ToolResultOutcomeFailed, record.Outcome)
			var parts []struct {
				Value map[string]string `json:"value"`
			}
			require.NoError(t, json.Unmarshal(record.ResultContentParts, &parts))
			require.Len(t, parts, 1)
			require.Equal(t, test.code, parts[0].Value["error_code"])
			require.NotContains(t, parts[0].Value, "current_digest")
		})
	}
}

func TestAsyncPanicFailsOnlyItsToolAndReleasesCapacity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixture(t, ctx, "async-panic")
	call := fixture.recordToolCall(t, ctx, "call_async_panic", "list_processes", `{}`, fixture.Now.Add(20*time.Second))
	scope := NewAsyncExecutionScope(NewAsyncExecutionLimiter(1))
	result, err := (Executor{Store: fixture.Store}).dispatchToolHandler(
		WithAsyncExecutionScope(ctx, scope),
		fixture.turn(),
		call,
		executionstore.ToolCallRecord{ID: fixture.toolCallID(t, ctx, call.ID)},
		toolHandler{Async: func(
			context.Context,
			asyncToolContext,
		) (asyncPhaseResult, error) {
			panic("provider exploded")
		}},
	)
	require.NoError(t, err, "start async dispatch")
	_, ok := result.(toolDispatchAwaiting)
	require.True(t, ok, "dispatch result = %T, want awaiting", result)
	scope.Seal()
	select {
	case <-scope.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("async panic leaked its capacity reservation")
	}
	require.NoError(t, scope.Err(), "record panic result")
	assertDispatchTestToolState(t, ctx, fixture, call.ID, "completed", false)
	assertDispatchTestToolOutcome(t, ctx, fixture, call.ID, "failed")
	assertDispatchTestResultCount(t, ctx, fixture, call.ID, 1)
}

func createDispatchTestInteraction(
	call transactionalToolContext,
) (transactionalPhaseResult, error) {
	value, err := interactionform.New("Question", nil,
		[]interactionform.Question{{Prompt: "Continue?", Options: []interactionform.Option{{Label: "Yes"}}}})
	if err != nil {
		return nil, err
	}
	return executeInTransaction(
		executionstore.CreateQuestionForToolCall(executionstore.CreateQuestionInteractionInput{Form: value}),
		nil,
	), nil
}

func dispatchTestAsyncHandler(
	t *testing.T,
	ctx context.Context,
	executor Executor,
	turn Turn,
	call model.ToolCall,
	toolCallID uuid.UUID,
	handler toolHandler,
) {
	t.Helper()
	scope := NewAsyncExecutionScope(nil)
	result, err := executor.dispatchToolHandler(
		WithAsyncExecutionScope(ctx, scope),
		turn,
		call,
		executionstore.ToolCallRecord{ID: toolCallID},
		handler,
	)
	if err != nil {
		t.Fatalf("start async dispatch: %v", err)
	}
	if _, ok := result.(toolDispatchAwaiting); !ok {
		t.Fatalf("async dispatch result = %T, want awaiting", result)
	}
	scope.Seal()
	select {
	case <-scope.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("async dispatch did not finish")
	}
	require.NoError(t, scope.Err(), "async dispatch")
}

func assertDispatchTestToolState(
	t *testing.T,
	ctx context.Context,
	fixture integrationToolFixture,
	providerCallID, wantState string,
	wantRuntimeOwnership bool,
) {
	t.Helper()
	toolCallID := fixture.toolCallID(t, ctx, providerCallID)
	var state string
	var ownsRuntime bool
	require.NoError(t, fixture.Pool.QueryRow(
		ctx,
		`SELECT state, coalesce(runtime_lock_id = $2, false)
		 FROM tool_calls
		 WHERE id = $1`,
		toolCallID,
		fixture.Lock.ID,
	).Scan(&state, &ownsRuntime), "load tool call state")
	require.Equal(t, wantState, state, "tool call state")
	require.Equal(t, wantRuntimeOwnership, ownsRuntime, "tool call state")
}

func assertDispatchTestInteractionCount(
	t *testing.T,
	ctx context.Context,
	fixture integrationToolFixture,
	providerCallID string,
	want int,
) {
	t.Helper()
	var count int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT count(*) FROM agent_interactions WHERE tool_call_id = $1`,
		fixture.toolCallID(t, ctx, providerCallID)).Scan(&count), "count dispatch test interactions")
	require.Equal(t, want, count, "dispatch test interactions")
}

func assertDispatchTestToolOutcome(
	t *testing.T,
	ctx context.Context,
	fixture integrationToolFixture,
	providerCallID, wantOutcome string,
) {
	t.Helper()
	var outcome string
	require.NoError(t, fixture.Pool.QueryRow(
		ctx,
		`SELECT result.outcome
		 FROM tool_call_results result
		 WHERE result.tool_call_id = $1`,
		fixture.toolCallID(t, ctx, providerCallID),
	).Scan(&outcome), "load tool call outcome")
	require.Equal(t, wantOutcome, outcome, "tool call outcome")
}

func assertDispatchTestResultCount(
	t *testing.T,
	ctx context.Context,
	fixture integrationToolFixture,
	providerCallID string,
	want int,
) {
	t.Helper()
	var count int
	require.NoError(t, fixture.Pool.QueryRow(
		ctx,
		`SELECT count(*)
		 FROM tool_call_results result
		 JOIN tool_call_read_projection call
		   ON call.agent_id = result.agent_id
		  AND call.id = result.tool_call_id
		 WHERE call.project_id = $1 AND result.agent_id = $2 AND result.tool_call_id = $3`,
		toolsTestProjectID,
		fixture.Agent.ID,
		fixture.toolCallID(t, ctx, providerCallID),
	).Scan(&count), "count dispatch test results")
	require.Equal(t, want, count, "dispatch test results")
}

func TestFileToolsApprovalDispatch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		memory bool
	}{
		{name: "storage_upload"},
		{name: "storage_download"},
		{name: "storage_upload", memory: true},
		{name: "storage_download", memory: true},
	} {
		namespace := "/artifacts"
		if tc.memory {
			namespace = "/memory"
		}
		t.Run(tc.name+namespace, func(t *testing.T) {
			t.Parallel()

			name := tc.name
			ctx := context.Background()
			fixture := newIntegrationToolFixtureWithOptions(t, ctx, "file-approval-"+name,
				toolFixtureOptions{withMemory: tc.memory})
			machine := createExecutableBinding(t, ctx, fixture.Store, fixture.User.ID, name, fixture.Now.Add(time.Second))
			var bindingID uuid.UUID
			err := fixture.Pool.QueryRow(ctx, `
				INSERT INTO agent_machine_bindings(
					org_id, project_id, agent_id, machine_id, binding_kind, state, created_at, updated_at)
				VALUES ($1, $2, $3, $4, 'explicit', 'attached', $5, $5)
				RETURNING id`,
				toolsTestOrgID, toolsTestProjectID, fixture.Agent.ID, machine.MachineID, fixture.Now,
			).Scan(&bindingID)
			require.NoError(t, err)
			artifactID, err := publicid.Encode(publicid.KindArtifact, uuid.New())
			require.NoError(t, err)
			machineID, err := publicid.Encode(publicid.KindMachine, machine.MachineID)
			require.NoError(t, err)
			serverPath := "/artifacts"
			if name == "storage_download" {
				serverPath += "/" + artifactID
			}
			if tc.memory {
				serverPath = "/memory/engineering/report.pdf"
			}
			inputFields := map[string]string{"path": serverPath, "machine_id": machineID}
			source, destination := "report.pdf", serverPath
			if name == "storage_upload" {
				inputFields["source"] = "report.pdf"
			} else {
				inputFields["destination"] = "report.pdf"
				source, destination = serverPath, "report.pdf"
			}
			if tc.memory {
				delete(inputFields, "machine_id")
			}
			fields := map[string]any{}
			for key, value := range inputFields {
				fields[key] = value
			}
			if tc.memory && name == "storage_upload" {
				fields["force"] = true
			}
			input, err := json.Marshal(fields)
			require.NoError(t, err)
			call := fixture.recordPendingToolCall(t, ctx, "call_file", name, string(input), fixture.Now.Add(20*time.Second))
			turn := fixture.turn()
			turn.Tools = map[string]ToolSpec{name: {Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAsk)}}
			wakes := 0
			executor := Executor{
				Store: fixture.Store,
				BackgroundRunner: backgroundRunnerFunc(func(string,
					func(context.Context) error) bool {
					wakes++
					return true
				}),
			}
			require.NoError(t, executor.PrepareToolCallPermission(ctx, turn, call))
			callID := fixture.toolCallID(t, ctx, call.ID)
			if _, found, err := fixture.Store.Execution().GetProcessByToolCall(ctx, toolsTestProjectID,
				fixture.Agent.ID, callID); err != nil || found {
				t.Fatalf("process existed before approval: found=%v err=%v", found, err)
			}
			interaction := integrationToolInteraction(t, ctx, fixture, callID, "permission")
			request, err := toolpermission.ParseRequest(interaction.Request)
			require.NoError(t, err)
			wantAuth, err := fileTransferAuthorizationInput(bindingID, input)
			require.NoError(t, err)
			require.Equal(t, string(wantAuth), string(request.Authorization.Input), "authorization = %s, want %s",
				request.Authorization.Input, wantAuth)
			wantContext := []interactionform.ContextItem{
				{Label: "Source", Value: source},
				{Label: "Destination", Value: destination},
				{Label: "Machine", Value: machineID},
			}
			require.True(t, slices.Equal(request.Form.Context, wantContext), "approval context = %+v, want %+v",
				request.Form.Context, wantContext)
			approveToolPermissionForTest(t, ctx, fixture.Store.Execution(), interaction, fixture.User.ID)
			wakes = 0
			result, err := executor.Dispatch(ctx, turn, call)
			require.NoError(t, err)
			require.Equal(t, DispatchDeferred, result.Disposition, "dispatch=%+v", result)
			require.Equal(t, 1, wakes, "dispatch=%+v", result)
			process, found, err := fixture.Store.Execution().GetProcessByToolCall(ctx, toolsTestProjectID,
				fixture.Agent.ID, callID)
			require.NoError(t, err, "load process found")
			require.True(t, found, "load process found")
			direction, timeout := processcmd.FileTransferUpload, fileUploadProcessTimeoutSeconds
			if name == "storage_download" {
				direction, timeout = processcmd.FileTransferDownload, fileDownloadProcessTimeoutSeconds
			}
			transfer := process.ExecutionSpec.FileTransfer
			if process.AgentMachineBindingID != bindingID || process.ExecutionSpec.Shell != nil ||
				process.TimeoutSeconds != timeout || transfer == nil ||
				transfer.Direction != direction || transfer.LocalPath != "report.pdf" {
				t.Fatalf("process = %+v", process)
			}
			record, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, callID)
			require.NoError(t, err)
			require.NotEmpty(t, string(record.Input), "lost VFS input: %s", record.Input)
			require.Contains(t, string(record.Input), serverPath, "lost VFS input: %s", record.Input)
			if tc.memory {
				target := transfer.Target.Memory
				require.NotNil(t, target, "memory target")
				require.Equal(t, "report.pdf", target.Path, "memory target")
				require.Equal(t, target.Force, name == "storage_upload", "force was not saved: %+v", target)
				require.Nil(t, target.ExpectedDigest, "force was not saved: %+v", target)
				_, err := fixture.Pool.Exec(ctx,
					`UPDATE memory_stores SET deleted_at = statement_timestamp() WHERE id = $1`, target.StoreID)
				require.NoError(t, err)
				_, err = fixture.Pool.Exec(ctx,
					`INSERT INTO memory_stores(project_id, name)
SELECT project_id, name FROM memory_stores WHERE id = $1`, target.StoreID)
				require.NoError(t, err)
				execution, err := fixture.Store.Execution().ExecuteToolCall(ctx, executionstore.ExecuteToolCallInput{
					ProjectID: toolsTestProjectID, AgentID: fixture.Agent.ID, ToolCallID: callID, RuntimeLockID: fixture.Lock.ID,
				}, func(reader *executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
					prepared, err := fileTransferProcessInput(ctx, reader, direction, "report.pdf", serverPath,
						target.Force, false)
					if err != nil {
						return nil, err
					}
					prepared.AgentMachineBindingID = bindingID
					return executionstore.StartProcessForToolCall(prepared), nil
				})
				require.NoError(t, err)
				replay, ok := execution.CommandResult.(executionstore.ProcessRecord)
				if !ok || replay.ID != process.ID || replay.ExecutionSpec.FileTransfer.Target.Memory.StoreID != target.StoreID {
					t.Fatalf("replay changed the saved memory target: %+v", execution)
				}
			}
		})
	}
}

func TestFileToolsUnavailableMemoryStoreFailsDispatch(t *testing.T) {
	t.Parallel()
	for _, tool := range []struct{ name, localField string }{
		{"storage_upload", "source"},
		{"storage_download", "destination"},
	} {
		for _, scenario := range []string{"missing", "unattached", "deleted"} {
			t.Run(tool.name+"/"+scenario, func(t *testing.T) {
				t.Parallel()

				ctx := t.Context()
				fixture := newIntegrationToolFixtureWithOptions(t, ctx, "file-unavailable",
					toolFixtureOptions{withMemory: true})
				machine := createExecutableBinding(t, ctx, fixture.Store, fixture.User.ID, tool.name, fixture.Now)
				_, err := fixture.Pool.Exec(ctx, `
					INSERT INTO agent_machine_bindings(
						org_id, project_id, agent_id, machine_id, binding_kind, state, created_at, updated_at)
					VALUES ($1, $2, $3, $4, 'explicit', 'attached', $5, $5)`,
					toolsTestOrgID, toolsTestProjectID, fixture.Agent.ID, machine.MachineID, fixture.Now,
				)
				require.NoError(t, err)
				storeName := scenario
				switch scenario {
				case "unattached":
					_, err := fixture.Pool.Exec(ctx,
						`INSERT INTO memory_stores(project_id, name) VALUES ($1, 'unattached')`, toolsTestProjectID)
					require.NoError(t, err)
				case "deleted":
					storeName = "engineering"
					_, err := fixture.Pool.Exec(ctx,
						`UPDATE memory_stores SET deleted_at = statement_timestamp() WHERE project_id = $1`, toolsTestProjectID)
					require.NoError(t, err)
				}
				input, err := json.Marshal(map[string]string{
					"path": "/memory/" + storeName + "/report.pdf", tool.localField: "report.pdf",
				})
				require.NoError(t, err)
				call := fixture.recordToolCall(t, ctx, "call_file", tool.name, string(input), fixture.Now.Add(20*time.Second))
				turn := fixture.turn()
				turn.Tools[tool.name] = ToolSpec{Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)}
				executor := Executor{Store: fixture.Store}
				result, err := executor.Dispatch(ctx, turn, call)
				require.NoError(t, err)
				require.Equal(t, DispatchCompleted, result.Disposition)
				body := toolResultMapFromTestParts(t, result.ContentParts)
				require.Equal(t, "memory store is unavailable: not found", body["error"])
				assertDispatchTestToolState(t, ctx, fixture, call.ID, "completed", false)
				assertDispatchTestToolOutcome(t, ctx, fixture, call.ID, "failed")
				_, found, err := fixture.Store.Execution().GetProcessByToolCall(ctx, toolsTestProjectID,
					fixture.Agent.ID, fixture.toolCallID(t, ctx, call.ID))
				require.NoError(t, err)
				require.False(t, found)
				replayed, err := executor.Dispatch(ctx, turn, call)
				require.NoError(t, err)
				require.Equal(t, DispatchCompleted, replayed.Disposition)
				require.JSONEq(t, string(result.ContentParts), string(replayed.ContentParts))
				assertDispatchTestResultCount(t, ctx, fixture, call.ID, 1)
			})
		}
	}
}

func TestRemovedArtifactToolsFailDispatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newIntegrationToolFixture(t, ctx, "removed-upload_artifact")
	call := fixture.recordToolCall(t, ctx, "call_removed", "upload_artifact", `{}`, fixture.Now.Add(20*time.Second))
	turn := fixture.turn()
	turn.Tools["upload_artifact"] = ToolSpec{
		Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow),
	}
	result, err := (Executor{Store: fixture.Store}).Dispatch(ctx, turn, call)
	require.NoError(t, err)
	require.Equal(t, DispatchCompleted, result.Disposition, "removed tool result=%+v", result)
	require.Contains(t, string(result.ContentParts), "unsupported", "removed tool result=%+v", result)
}

func TestSendAgentMessageFullBacklogCompletesTool(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newIntegrationToolFixtureWithOptions(t, ctx, "full-child", toolFixtureOptions{withSubagents: true})
	child, err := f.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: toolsTestProjectID, AgentConfigID: f.AgentConfig.ID, LaunchedBy: toolsTestUserPrincipal(f.User.ID),
		Subagent: &executionstore.SubagentLaunch{ParentAgentID: f.Agent.ID, Key: "fork", MaxDepth: 4},
	})
	require.NoError(t, err)
	for range 50 {
		_, _, _, err = f.Store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID: toolsTestProjectID, AgentID: child.Agent.ID,
			ContentBlocks: []byte(`[{"type":"text","text":"pending"}]`),
		})
		require.NoError(t, err)
	}
	childID, err := publicid.Encode(publicid.KindAgent, child.Agent.ID)
	require.NoError(t, err)
	call := f.recordToolCall(t, ctx, "send_full", "send_agent_message",
		`{"agent_id":"`+childID+`","message":"new"}`, f.Now.Add(20*time.Second))
	turn := f.turn()
	turn.Tools["send_agent_message"] = ToolSpec{
		Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow),
	}
	result, err := (Executor{Store: f.Store}).Dispatch(ctx, turn, call)
	require.NoError(t, err)
	require.Equal(t, DispatchCompleted, result.Disposition)
	require.Contains(t, string(result.ContentParts), storeerr.AgentBacklogFullCode)
	var content []struct {
		Value struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		} `json:"value"`
	}
	require.NoError(t, json.Unmarshal(result.ContentParts, &content))
	require.Len(t, content, 1)
	require.Equal(t, storeerr.ErrAgentBacklogFull.Error(), content[0].Value.Error)
	require.Empty(t, content[0].Value.Message)
	record, err := f.Store.Execution().GetToolCall(ctx, toolsTestProjectID, f.Agent.ID, f.toolCallID(t, ctx, call.ID))
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateCompleted, record.State)
	require.Equal(t, executionstore.ToolResultOutcomeFailed, record.Outcome)
	var pending int
	require.NoError(t, f.Pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_inputs WHERE agent_id=$1 AND state='received' AND input_kind='content'`,
		child.Agent.ID).Scan(&pending))
	require.Equal(t, 50, pending)
	require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(ctx, toolsTestProjectID, f.Agent.ID, f.Lock.ID))
	var next executionstore.ClaimedAgentWork
	for range 2 {
		var found bool
		next, found, err = f.Store.Execution().ClaimNextAgentWork(ctx, executionstore.ClaimNextAgentWorkInput{
			WorkerProcessID: uuid.New(), LeaseDuration: 90 * time.Second,
		})
		require.NoError(t, err)
		require.True(t, found)
		if next.AgentID == f.Agent.ID {
			break
		}
	}
	require.Equal(t, f.Agent.ID, next.AgentID)
	require.Equal(t, executionstore.AgentWorkModel, next.Kind)
}

func TestSpawnAgentQuotaErrorMessage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithOptions(t, ctx, "spawn-quota", toolFixtureOptions{withSubagents: true})
	_, err := fixture.Pool.Exec(ctx, `INSERT INTO org_resource_limit_overrides(org_id,max_active_agents_per_project)
 VALUES($1,1)`, toolsTestOrgID)
	require.NoError(t, err)
	call := fixture.recordToolCall(t, ctx, "call_spawn_quota", "spawn_agent",
		`{"agent":"fork","task":"Investigate the build."}`, fixture.Now.Add(20*time.Second))
	turn := fixture.turn()
	turn.Tools["spawn_agent"] = ToolSpec{Permission: toolpermission.DefaultSelection(toolpermission.ModeAlwaysAllow)}
	result, err := (Executor{Store: fixture.Store}).Dispatch(ctx, turn, call)
	require.NoError(t, err)
	require.Equal(t, DispatchCompleted, result.Disposition)
	var parts []struct {
		Type  string
		Value map[string]any
	}
	require.NoError(t, json.Unmarshal(result.ContentParts, &parts))
	require.Len(t, parts, 1)
	require.Equal(t, "spawn_agent_failed", parts[0].Value["error_code"])
	require.Equal(t, "active agents limit of 1 reached: resource conflict", parts[0].Value["error"])
	children, err := fixture.Store.Execution().ListSubagents(ctx, toolsTestProjectID, fixture.Agent.ID)
	require.NoError(t, err)
	require.Empty(t, children)
}
