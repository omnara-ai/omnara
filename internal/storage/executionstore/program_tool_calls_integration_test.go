//go:build integration

package executionstore_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/oteltrace"
	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/omnara-ai/omnara/internal/toolpermission"
	"github.com/stretchr/testify/require"
)

// startProgramToolCommand runs a run_command call whose command may call tools.
func startProgramToolCommand(
	t *testing.T, fixture processDaemonFixture,
) (parent uuid.UUID, process executionstore.ProcessRecord, config executionstore.AgentConfigRecord) {
	t.Helper()
	ctx := t.Context()
	store, execution := fixture.Store, fixture.Store.Execution()
	config = storagefixture.SeedAgentConfig(t, ctx, store.Models(), execution, testOrgID, testProjectID,
		testAgentConfigYAML()+"code_mode:\n  enabled: true\n")
	_, err := store.pool.Exec(ctx, `UPDATE agents SET current_config_id=$1 WHERE id=$2`, config.ID, fixture.AgentID)
	require.NoError(t, err)
	parent = createToolCallForProcessTest(t, ctx, fixture, "program_parent", "run_command")
	process, err = startProcessForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ToolCallID: parent, RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessInput{ExecutionSpec: processcmd.ForShell("sleep 60", "sh", ""),
		AgentMachineBindingID: fixture.BindingID, Cwd: "/work"})
	require.NoError(t, err)
	return parent, process, config
}

func TestProgramToolCallsStore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newProcessDaemonFixture(t, ctx, "program-tool-calls")
	store, execution := fixture.Store, fixture.Store.Execution()
	parent, process, config := startProgramToolCommand(t, fixture)
	offerFlag := func() bool {
		t.Helper()
		offers, err := execution.ListDaemonProcessOffers(ctx, executionstore.DaemonWorkInput{
			Authority: fixture.authority(), Limit: 32})
		require.NoError(t, err)
		require.Len(t, offers, 1)
		return offers[0].ProgrammaticToolCalls
	}
	require.True(t, offerFlag())
	_, found, err := acceptDaemonProcessForTest(ctx, store, testOrgID, fixture.MachineID, fixture.RuntimeID, process.ID)
	require.NoError(t, err)
	require.True(t, found)
	_, err = execution.MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ID: process.ID, Authority: fixture.authority(),
		SourceStartedAt: fixture.Now.Add(time.Second)})
	require.NoError(t, err)

	scope, found, err := execution.GetDaemonProgramToolScope(ctx, testOrgID, fixture.MachineID, process.ID)
	require.NoError(t, err)
	require.True(t, found)
	parentRecord, err := execution.GetToolCall(ctx, testProjectID, fixture.AgentID, parent)
	require.NoError(t, err)
	require.Equal(t, "model", parentRecord.Caller)
	require.Equal(t, executionstore.ProgramToolScope{ProjectID: testProjectID, AgentID: fixture.AgentID,
		ProcessID: process.ID, AgentConfigID: config.ID, CodeModeEnabled: true}, scope)

	create := func(key string) executionstore.ProgramToolCallRecord {
		t.Helper()
		record, err := execution.CreateProgramToolCall(ctx, executionstore.CreateProgramToolCallInput{
			ProjectID: testProjectID, AgentID: fixture.AgentID, ProcessID: process.ID, Key: programKey(key),
			Name: "storage_read", Type: "built_in", Input: json.RawMessage(`{"path":"notes.md"}`)})
		require.NoError(t, err)
		return record
	}
	claim := func(phase executionstore.ProgramToolCallPhase, id uuid.UUID) executionstore.ProgramToolCallRef {
		t.Helper()
		ref := executionstore.ProgramToolCallRef{ProjectID: testProjectID, AgentID: fixture.AgentID,
			ProcessID: process.ID, ToolCallID: id, ClaimID: uuid.New()}
		claimed, found, err := execution.ClaimProgramToolCall(ctx, ref, time.Minute)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, phase, claimed.Phase)
		require.Equal(t, ref, claimed.Ref())
		ref.ClaimID = uuid.New()
		_, found, err = execution.ClaimProgramToolCall(ctx, ref, time.Minute)
		require.NoError(t, err)
		require.False(t, found)
		return claimed.Ref()
	}
	authorized := func(id uuid.UUID) executionstore.ProgramToolCallRef {
		t.Helper()
		ref := claim(executionstore.ProgramToolCallPhaseAuthorize, id)
		authorized, err := execution.AuthorizeProgramToolCall(ctx, ref, time.Minute)
		require.NoError(t, err)
		require.Equal(t, executionstore.ToolCallStateReady, authorized.State,
			"an authorized call stays ready under its claim until it starts")
		require.True(t, authorized.Applied)
		again, err := execution.AuthorizeProgramToolCall(ctx, ref, time.Minute)
		require.NoError(t, err)
		require.False(t, again.Applied, "authorizing again finds the call ready")
		ready, found, err := execution.GetProgramToolCall(ctx, testProjectID, fixture.AgentID, process.ID, id)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, executionstore.ToolCallStateReady, ready.State)
		return ref
	}

	first := create("first")
	require.True(t, first.Created)
	require.Equal(t, "program", first.Caller)
	require.Equal(t, parent, first.ParentToolCallID)
	require.Equal(t, parentRecord.TurnID, first.TurnID)
	replay := create("first")
	require.False(t, replay.Created)
	require.Equal(t, first.ID, replay.ID)
	_, err = execution.CreateProgramToolCall(ctx, executionstore.CreateProgramToolCallInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ProcessID: process.ID, Key: programKey("first"),
		Name: "storage_list", Type: "built_in", Input: json.RawMessage(`{}`)})
	require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict)

	ref := authorized(first.ID)
	_, err = execution.ExecuteProgramToolCall(ctx, ref,
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.StartProcessForToolCall(executionstore.CreateProcessInput{}), nil
		})
	require.ErrorIs(t, err, storeerr.ErrInvalidToolCallDisposition)
	started, err := execution.ExecuteProgramToolCall(ctx, ref,
		func(reader *executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			call, err := reader.GetToolCall(ctx)
			require.NoError(t, err)
			require.Equal(t, "program", call.Caller)
			return executionstore.StartToolCallAsync(), nil
		})
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallDispositionRunning, started.Disposition)
	require.True(t, started.Applied)
	err = execution.RenewProgramToolCallClaim(ctx, ref, time.Minute)
	require.NoError(t, err)
	completed, err := execution.CompleteProgramToolCall(ctx, executionstore.CompleteProgramToolCallInput{
		ProgramToolCallRef: ref, Outcome: executionstore.ToolResultOutcomeSucceeded,
		ResultContentParts: json.RawMessage(`[{"type":"structured_data","value":{"ok":true}}]`)})
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateCompleted, completed.State)
	require.True(t, completed.Applied)
	completedAgain, err := execution.CompleteProgramToolCall(ctx, executionstore.CompleteProgramToolCallInput{
		ProgramToolCallRef: ref, Outcome: executionstore.ToolResultOutcomeSucceeded,
		ResultContentParts: json.RawMessage(`[{"type":"structured_data","value":{"ok":true}}]`)})
	require.NoError(t, err)
	require.False(t, completedAgain.Applied, "completing again finds the result saved")
	got, found, err := execution.GetProgramToolCall(ctx, testProjectID, fixture.AgentID, process.ID, first.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, executionstore.ToolResultOutcomeSucceeded, got.Outcome)
	require.JSONEq(t, `[{"type":"structured_data","value":{"ok":true}}]`, string(got.ResultContentParts))
	_, found, err = execution.GetProgramToolCall(ctx, testProjectID, fixture.AgentID, uuid.New(), first.ID)
	require.NoError(t, err)
	require.False(t, found)
	_, found, err = execution.GetProgramToolCall(ctx, testProjectID, fixture.AgentID, process.ID, parent)
	require.NoError(t, err)
	require.False(t, found, "the run_command call itself is not a program call")

	second := create("second")
	ref = authorized(second.ID)
	executed, err := execution.ExecuteProgramToolCall(ctx, ref,
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.CompleteToolCallInExecution(executionstore.ToolCallCompletionInput{
				Outcome:            executionstore.ToolResultOutcomeSucceeded,
				ResultContentParts: json.RawMessage(`[{"type":"text","text":"done"}]`)}), nil
		})
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallDispositionCompleted, executed.Disposition)
	require.Equal(t, "program", executed.Completed.Caller)

	third := create("third")
	// A server interrupted before authorizing a call hands it back still awaiting authorization,
	// and another can claim it at once.
	ref = claim(executionstore.ProgramToolCallPhaseAuthorize, third.ID)
	publisher := &recordingPostCommitPublisher{}
	recorded := newIntegrationStore(store.pool, storage.WithPostCommitPublisher(publisher))
	require.NoError(t, recorded.Execution().ReleaseProgramToolCallClaim(ctx, ref))
	for _, intent := range publisher.intents {
		update, ok := intent.(notifications.ToolCallUpdatedCommitted)
		require.False(t, ok && update.ToolCallID == third.ID,
			"a call released before authorization is not announced %q", update.State)
	}
	released, err := execution.GetToolCall(ctx, testProjectID, fixture.AgentID, third.ID)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateAwaitingAuthorization, released.State)
	require.ErrorIs(t, execution.ReleaseProgramToolCallClaim(ctx, ref), storeerr.ErrProgramToolCallClaimLost)
	ref = claim(executionstore.ProgramToolCallPhaseAuthorize, third.ID)
	request, err := toolpermission.ParseRequest(permissionRequestForStorageTest(t, "storage_read"))
	require.NoError(t, err)
	interaction, err := execution.OpenProgramPermissionInteraction(ctx, ref, request)
	require.NoError(t, err)
	require.Equal(t, third.ID, interaction.ToolCallID)
	require.True(t, interaction.Created)
	reopened, err := execution.OpenProgramPermissionInteraction(ctx, ref, request)
	require.NoError(t, err)
	require.Equal(t, interaction.ID, reopened.ID)
	require.False(t, reopened.Created, "asking again finds the request open")
	var inputs int
	countInputs := func() int {
		t.Helper()
		require.NoError(t, store.pool.QueryRow(ctx, `SELECT count(*) FROM agent_inputs WHERE agent_id=$1`,
			fixture.AgentID).Scan(&inputs))
		return inputs
	}
	before := countInputs()
	resolve := executionstore.ResolveAgentInteractionInput{ProjectID: testProjectID, AgentID: fixture.AgentID,
		ID: interaction.ID, Actor: mustOmnaraActorParams(t, fixture.UserID),
		Resolution: interactionform.Resolution{Answers: []interactionform.Answer{
			{OptionIndices: []int{toolpermission.AllowOptionIndex}}}}}
	for range 2 {
		resolved, err := execution.ResolveAgentInteraction(ctx, resolve)
		require.NoError(t, err)
		require.Equal(t, executionstore.AgentInteractionStateResolved, resolved.State)
		require.Equal(t, uuid.Nil, resolved.ResolvedByInputID)
	}
	require.Equal(t, before, countInputs())
	ready, err := execution.GetToolCall(ctx, testProjectID, fixture.AgentID, third.ID)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateReady, ready.State)
	approved := claim(executionstore.ProgramToolCallPhaseExecute, third.ID)
	require.Equal(t, third.ID, approved.ToolCallID)

	listed, err := execution.ListCompletedToolCallsAtWatermark(ctx, testProjectID, fixture.AgentID, 0, 1_000_000_000_000)
	require.NoError(t, err)
	for _, call := range listed {
		require.Equal(t, "model", call.Caller)
	}
	all, err := execution.ListToolCalls(ctx, executionstore.ListToolCallsInput{ProjectID: testProjectID,
		AgentIDs: []uuid.UUID{fixture.AgentID}, Limit: 50})
	require.NoError(t, err)
	callers := map[uuid.UUID]string{}
	for _, call := range all.ToolCalls {
		callers[call.ID] = call.Caller
	}
	require.Equal(t, "program", callers[third.ID])
	require.Equal(t, "model", callers[parent])
	programs, err := execution.ListToolCalls(ctx, executionstore.ListToolCallsInput{ProjectID: testProjectID,
		AgentIDs: []uuid.UUID{fixture.AgentID}, ParentToolCallID: parent, Limit: 50})
	require.NoError(t, err)
	require.NotEmpty(t, programs.ToolCalls)
	for _, call := range programs.ToolCalls {
		require.Equal(t, "program", call.Caller)
		require.Equal(t, parent, call.ParentToolCallID)
	}

	_, err = store.pool.Exec(ctx, `UPDATE processes SET state='exited',source_ended_at=statement_timestamp(),
 exit_code=0 WHERE id=$1`, process.ID)
	require.NoError(t, err)
	_, err = execution.CreateProgramToolCall(ctx, executionstore.CreateProgramToolCallInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ProcessID: process.ID, Key: programKey("late"),
		Name: "storage_read", Type: "built_in", Input: json.RawMessage(`{}`)})
	require.ErrorIs(t, err, storeerr.ErrProcessTerminal)
	_, err = store.pool.Exec(ctx, `UPDATE tool_calls SET program_claim_expires_at=statement_timestamp()
 WHERE id=$1`, third.ID)
	require.NoError(t, err)
	reaped, err := execution.ReapProgramToolCalls(ctx, 10)
	require.NoError(t, err)
	require.Zero(t, reaped, "a claimed call that never started is claimed again, not ended")
	approved = claim(executionstore.ProgramToolCallPhaseExecute, third.ID)
	started, err = execution.ExecuteProgramToolCall(ctx, approved,
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.StartToolCallAsync(), nil
		})
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallDispositionRunning, started.Disposition)
	_, err = store.pool.Exec(ctx, `UPDATE tool_calls SET program_claim_expires_at=statement_timestamp()
 WHERE id=$1`, third.ID)
	require.NoError(t, err)
	reaped, err = execution.ReapProgramToolCalls(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, 1, reaped)
	ended, err := execution.GetToolCall(ctx, testProjectID, fixture.AgentID, third.ID)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolResultOutcomeFailed, ended.Outcome)
	require.Contains(t, string(ended.ResultContentParts), "outcome_unknown")
	reaped, err = execution.ReapProgramToolCalls(ctx, 10)
	require.NoError(t, err)
	require.Zero(t, reaped)
}

func programKey(label string) string { return uuid.NewSHA1(uuid.NameSpaceOID, []byte(label)).String() }

func TestTurnTraceNestsProgramToolCallsUnderTheirCommand(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newProcessDaemonFixture(t, ctx, "program-tool-call-trace")
	store, execution := fixture.Store, fixture.Store.Execution()
	parent, process, _ := startProgramToolCommand(t, fixture)
	_, found, err := acceptDaemonProcessForTest(ctx, store, testOrgID, fixture.MachineID, fixture.RuntimeID, process.ID)
	require.NoError(t, err)
	require.True(t, found)
	_, err = execution.MarkProcessStarted(ctx, executionstore.MarkProcessStartedInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ID: process.ID, Authority: fixture.authority(),
		SourceStartedAt: fixture.Now.Add(time.Second)})
	require.NoError(t, err)
	call, err := execution.CreateProgramToolCall(ctx, executionstore.CreateProgramToolCallInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ProcessID: process.ID, Key: programKey("spawn"),
		Name: "storage_read", Type: "built_in", Input: json.RawMessage(`{"path":"notes.md"}`)})
	require.NoError(t, err)
	ref := executionstore.ProgramToolCallRef{ProjectID: testProjectID, AgentID: fixture.AgentID,
		ProcessID: process.ID, ToolCallID: call.ID, ClaimID: uuid.New()}
	_, found, err = execution.ClaimProgramToolCall(ctx, ref, time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	_, err = execution.AuthorizeProgramToolCall(ctx, ref, time.Minute)
	require.NoError(t, err)
	result := `[{"type":"text","text":"` + strings.Repeat("done with every file. ", 24) + `"},` +
		`{"type":"text","text":"second"}]`
	_, err = execution.CompleteProgramToolCall(ctx, executionstore.CompleteProgramToolCallInput{
		ProgramToolCallRef: ref, Outcome: executionstore.ToolResultOutcomeSucceeded,
		ResultContentParts: json.RawMessage(result)})
	require.NoError(t, err)
	exitCode := 0
	_, err = execution.CompleteProcess(ctx, executionstore.CompleteProcessInput{ProjectID: testProjectID,
		AgentID: fixture.AgentID, ID: process.ID, RuntimeLockID: fixture.Lock.ID,
		State: executionstore.ProcessStateExited, ExitCode: &exitCode, SourceEndedAt: fixture.Now.Add(2 * time.Second)})
	require.NoError(t, err)

	parentRecord, err := execution.GetToolCall(ctx, testProjectID, fixture.AgentID, parent)
	require.NoError(t, err)
	turn, err := execution.LoadTurnTrace(ctx, testProjectID, fixture.AgentID, parentRecord.TurnID)
	require.NoError(t, err)
	traced := map[uuid.UUID]oteltrace.ToolCall{}
	for _, toolCall := range turn.ToolCalls {
		traced[toolCall.ID] = toolCall
	}
	require.Contains(t, traced, parent)
	require.Equal(t, uuid.Nil, traced[parent].ParentToolCallID)
	require.Contains(t, traced, call.ID, "calls made by commands are traced in their run_command call's turn")
	programCall := traced[call.ID]
	require.Equal(t, parent, programCall.ParentToolCallID)
	require.Equal(t, "storage_read", programCall.Name)
	require.Equal(t, "succeeded", programCall.Outcome)
	require.JSONEq(t, `{"path":"notes.md"}`, string(programCall.Input))
	require.JSONEq(t, result, string(programCall.ResultContentBlocks))
	require.False(t, turn.ContentTruncated)

	// An export sees the turn as it was queued, leaving out command calls that finished later.
	exported, err := execution.LoadTurnTraceForExport(ctx, executionstore.OtelExportDelivery{
		AgentID: fixture.AgentID, TurnID: parentRecord.TurnID, CreatedAt: call.CreatedAt.Add(-time.Second)})
	require.NoError(t, err)
	require.Len(t, exported.ToolCalls, len(turn.ToolCalls)-1)
	for _, toolCall := range exported.ToolCalls {
		require.NotEqual(t, call.ID, toolCall.ID)
	}
	exported, err = execution.LoadTurnTraceForExport(ctx, executionstore.OtelExportDelivery{
		AgentID: fixture.AgentID, TurnID: parentRecord.TurnID, CreatedAt: time.Now().Add(time.Minute)})
	require.NoError(t, err)
	require.Len(t, exported.ToolCalls, len(turn.ToolCalls))

	// A result is measured as the JSON it returns: one exactly at the per-value limit is whole,
	// one over it is clipped to within it, and the row says so; one past the cumulative budget
	// builds none of it.
	row := func(rows []dbsqlc.ListTurnTraceToolCallsRow, id uuid.UUID) dbsqlc.ListTurnTraceToolCallsRow {
		for _, candidate := range rows {
			if candidate.ID == id {
				return candidate
			}
		}
		t.Fatalf("call %s not traced", id)
		return dbsqlc.ListTurnTraceToolCallsRow{}
	}
	encoded := len(programCall.ResultContentBlocks)
	params := dbsqlc.ListTurnTraceToolCallsParams{AgentID: fixture.AgentID, TurnID: parentRecord.TurnID,
		RowLimit: 10, MaxValueBytes: int32(encoded), MaxValueChars: 1024, MaxTotalBytes: 1024 * 1024}
	rows, err := dbsqlc.New(store.pool).ListTurnTraceToolCalls(ctx, params)
	require.NoError(t, err)
	whole := row(rows, call.ID)
	require.False(t, whole.ResultTruncated)
	require.JSONEq(t, result, string(whole.ResultContentBlocks))
	params.MaxValueBytes = 512
	rows, err = dbsqlc.New(store.pool).ListTurnTraceToolCalls(ctx, params)
	require.NoError(t, err)
	clipped := row(rows, call.ID)
	require.True(t, clipped.ResultTruncated)
	// Each of the two blocks gets half the limit: (256 - 84) / 6 = 28 characters.
	require.JSONEq(t, `[{"type":"text","text":"done with every file. done w"},{"type":"text","text":"second"}]`,
		string(clipped.ResultContentBlocks))
	require.LessOrEqual(t, len(clipped.ResultContentBlocks), 512)
	require.False(t, row(rows, parent).ResultTruncated, "a model call's result comes from its event")
	params.MaxValueBytes, params.MaxTotalBytes = 1024, 8
	rows, err = dbsqlc.New(store.pool).ListTurnTraceToolCalls(ctx, params)
	require.NoError(t, err)
	overBudget := row(rows, call.ID)
	require.True(t, overBudget.ResultTruncated)
	require.JSONEq(t, `[]`, string(overBudget.ResultContentBlocks))

	// A turn started by a call a command made links to its run_command call's span, which every
	// export of the parent turn has, even one that leaves out the call itself.
	other := newProcessDaemonFixtureInStore(
		t, ctx, store, fixture.UserID, "program-tool-call-trace-child", time.Now().UTC())
	input, _, _, err := other.Store.Execution().CreateAgentContentInput(ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID: testProjectID, AgentID: other.AgentID, Actor: mustOmnaraActorParams(t, other.UserID),
			ContentBlocks: json.RawMessage(`[{"type":"text","text":"hello"}]`), IdempotencyKey: "program-spawned",
			DeliveryMode: executionstore.DeliveryModeSteering,
		})
	require.NoError(t, err)
	_, err = store.pool.Exec(ctx, `UPDATE agent_inputs SET source_link_kind='spawned_by',source_tool_call_id=$2
 WHERE id=$1`, input.ID, call.ID)
	require.NoError(t, err)
	_, found = admitNextAgentInputAndOpenTurnForTest(t, ctx, store, testProjectID, other.AgentID, other.Lock.ID)
	require.True(t, found)
	var childTurn uuid.UUID
	require.NoError(t, store.pool.QueryRow(ctx, `
		SELECT id FROM agent_turns WHERE agent_id = $1 ORDER BY turn_sequence DESC LIMIT 1`,
		other.AgentID).Scan(&childTurn))
	child, err := execution.LoadTurnTrace(ctx, testProjectID, other.AgentID, childTurn)
	require.NoError(t, err)
	require.Len(t, child.Links, 1)
	require.Equal(t, parent, child.Links[0].ToolCallID, "the link names a span the parent trace has")
	require.Equal(t, parentRecord.TurnID, child.Links[0].TurnID)
}
