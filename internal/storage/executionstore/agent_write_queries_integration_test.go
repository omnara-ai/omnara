//go:build integration

package executionstore_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	webhookconfig "github.com/omnara-ai/omnara/internal/eventwebhook/config"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func traceAgentWrites(t *testing.T, pool *pgxpool.Pool) (*executionstore.Store, *integrationdb.QueryTrace) {
	t.Helper()
	config := pool.Config()
	trace := &integrationdb.QueryTrace{}
	config.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	return newIntegrationStore(traced).Execution(), trace
}

func TestClaimAndPrepareModelQueries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, t.Name())
	first := ownedInput(t, ctx, f, executionstore.DeliveryModeSteering, "first")
	second := ownedInput(t, ctx, f, executionstore.DeliveryModeSteering, "second")
	require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, f.AgentID, f.Lock.ID))
	store, trace := traceAgentWrites(t, f.Store.pool)
	calls := make(map[string]int)
	trace.OnQuery = func(sql string) {
		if fields := strings.Fields(sql); len(fields) > 2 && fields[1] == "name:" {
			calls[fields[2]]++
		}
	}
	work, found, err := store.IntegrationClaimUnprepared(ctx, testClaimNextAgentWorkInput())
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, testOrgID, work.OrgID)
	require.Equal(t, 2, calls["ResolveExecutionInput"])
	require.Equal(t, 1, calls["EnqueueMatchingEventWebhooks"])
	for _, name := range []string{"GetAgentInProject", "GetAgentRuntimeLockForRelease", "GetAgentTurn", "GetAgentInput"} {
		require.Zero(t, calls[name], name)
	}
	runtime, err := f.Store.q.GetAgentRuntimeLockForRelease(ctx, dbsqlc.GetAgentRuntimeLockForReleaseParams{
		ProjectID: testProjectID, AgentID: f.AgentID, ID: work.RuntimeLock.ID,
	})
	require.NoError(t, err)
	require.Equal(t, executionstore.AgentRuntimeLockRecord(runtime), work.RuntimeLock)
	admitted := work.Model.AdmittedInputTurn
	turnsPage, err := f.Store.Execution().ListAgentTurnsForRead(
		ctx, testProjectID, f.AgentID, 0, executionstore.HistoryPageRequest{Limit: 1},
	)
	require.NoError(t, err)
	require.Len(t, turnsPage.Turns, 1)
	require.Equal(t, turnsPage.Turns[0].AgentTurnRecord, admitted.Turn)
	require.Len(t, admitted.Events, 2)
	require.Len(t, admitted.Inputs, 2)
	for i, want := range []executionstore.AgentInputRecord{first, second} {
		event := admitted.Events[i]
		want.State = "resolved"
		want.AdmittedEventID = event.ID
		want.AdmittedAt = &event.At
		want.ResolvedAt = &event.At
		require.Equal(t, want, admitted.Inputs[i])
	}
	prepare := executionstore.PrepareNormalModelCallInput{
		ProjectID: testProjectID, AgentID: f.AgentID, RuntimeLockID: work.RuntimeLock.ID,
		OpeningInputIDs: work.Model.InputIDs,
	}
	clear(calls)
	prepared, err := store.PrepareNormalModelCall(ctx, prepare)
	require.NoError(t, err)
	require.True(t, prepared.Claim.Claimed)
	require.Equal(t, 1, calls["FenceModelPreparation"])
	require.Equal(t, 1, calls["CreateExecutionAttempt"])
	require.Zero(t, calls["GetModelCallContext"])
	require.Zero(t, calls["GetAgentConfig"])
	require.True(t, prepared.Snapshot.NoCheckpoints(f.AgentID))
	require.True(t, prepared.Snapshot.NoToolResults(f.AgentID))
	require.False(t, prepared.Snapshot.NoCheckpoints(uuid.New()))
	require.False(t, prepared.Snapshot.NoToolResults(uuid.New()))
	later := prepared.Snapshot
	later.InputEventSequence++
	require.False(t, later.NoCheckpoints(f.AgentID))
	require.False(t, later.NoToolResults(f.AgentID))

	clear(calls)
	replay, err := store.PrepareNormalModelCall(ctx, prepare)
	require.NoError(t, err)
	require.False(t, replay.Claim.Claimed)
	require.Equal(t, 1, calls["FenceModelPreparation"])
	require.Equal(t, 1, calls["GetModelCallContext"])
	require.Equal(t, 1, calls["GetAgentConfig"])
	require.Equal(t, prepared.Claim.Context, replay.Claim.Context)
	require.Equal(t, prepared.Snapshot.AgentConfig, replay.Snapshot.AgentConfig)
	require.Equal(t, prepared.Snapshot.InputEventSequence, replay.Snapshot.InputEventSequence)
}

func TestAgentInputWriteQueries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, seed := newSeededIntegrationStore(t, ctx)
	id := mustCreateAgent(t, ctx, seed)
	user := createIntegrationProjectAdmin(t, ctx, seed, "writes@example.com")
	actor := mustOrgAPIKeyActorParams(t, ctx, seed, user.ID, "input-key")
	store, trace := traceAgentWrites(t, pool)
	write := func(key string, wantCreated bool) executionstore.AgentInputRecord {
		t.Helper()
		trace.Statements.Store(0)
		record, _, created, err := store.CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID: testProjectID, AgentID: id, Actor: actor, IdempotencyKey: key,
			ContentBlocks: json.RawMessage(`[{"type":"text","text":"hello"}]`),
			Metadata:      json.RawMessage(`{"source":"test"}`),
		})
		require.NoError(t, err)
		require.Equal(t, wantCreated, created)
		return record
	}
	actor.Metadata = resourcemeta.Metadata{"source": "test", "extra": "kept"}
	first := write("first", true)
	require.EqualValues(t, 12, trace.Statements.Load())
	actor.ProviderTenantID = "  " + actor.ProviderTenantID + "  "
	actor.Metadata = resourcemeta.Metadata{"source": "test"}
	next := write("next", true)
	require.Equal(t, first.ActorID, next.ActorID)
	require.EqualValues(t, 12, trace.Statements.Load())
	require.Equal(t, next, write("next", false))
	require.EqualValues(t, 3, trace.Statements.Load())

	keyID, err := publicid.Decode(publicid.KindOrgAPIKey, actor.ProviderUserID)
	require.NoError(t, err)
	_, err = seed.Identity().UpdateOrgAPIKey(ctx, identitystore.UpdateOrgAPIKeyInput{
		OrgID: testOrgID, KeyID: keyID, Name: "renamed-key",
	})
	require.NoError(t, err)
	renamed := write("renamed", true)
	require.Equal(t, first.ActorID, renamed.ActorID)
	require.EqualValues(t, 12, trace.Statements.Load())
	actor.Metadata = resourcemeta.Metadata{"source": "updated"}
	updated := write("updated", true)
	require.Equal(t, first.ActorID, updated.ActorID)
	require.EqualValues(t, 13, trace.Statements.Load())
	current, err := store.GetActor(ctx, testProjectID, updated.ActorID)
	require.NoError(t, err)
	require.Equal(t, "Org API Key", current.DisplayName)
	require.JSONEq(t, `{"source":"updated","extra":"kept"}`, string(current.Metadata))

	actor.ProviderTenantID = "bad\x00tenant"
	_, _, _, err = store.CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID, AgentID: id, Actor: actor, IdempotencyKey: "invalid-tenant",
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"hello"}]`),
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidActorRequest)
}

func TestToolResultWriteQueries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, t.Name())
	id := createTypedToolCallForProcessTest(t, ctx, f, "result", "lookup_customer", "custom", true)
	createAgentEventWebhook(t, f, []string{"tool_result", "tool_call_update"})
	_, err := f.Store.Execution().CreateEventWebhook(ctx, executionstore.CreateEventWebhookInput{
		ProjectID: testProjectID, Scope: executionstore.EventWebhookScope{Type: executionstore.EventWebhookScopeProject},
		Settings: webhookconfig.Settings{URL: "https://example.com/other", EventTypes: []string{"tool_result"}},
	})
	require.NoError(t, err)
	result := checkToolResultWriteQueries(t, f, id, "model", 13)
	require.NotZero(t, result.Event.ToolCallResultID)
	var deliveries int
	require.NoError(t, f.Store.pool.QueryRow(ctx,
		"SELECT count(*) FROM event_webhook_deliveries WHERE agent_id=$1", f.AgentID).Scan(&deliveries))
	require.Equal(t, 3, deliveries)
}

func TestProgramToolResultWriteQueries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, t.Name())
	_, process, _ := startProgramToolCommand(t, f)
	f.mustAcceptProcess(t, ctx, process.ID)
	f.mustMarkProcessStarted(t, ctx, process.ID, f.Now.Add(time.Second))
	execution := f.Store.Execution()
	call, err := execution.CreateProgramToolCall(ctx, executionstore.CreateProgramToolCallInput{
		ProjectID: testProjectID, AgentID: f.AgentID, ProcessID: process.ID, Key: programKey("result"),
		Name: "lookup_customer", Type: "custom", Input: json.RawMessage(`{}`),
	})
	require.NoError(t, err)
	ref := executionstore.ProgramToolCallRef{ProjectID: testProjectID, AgentID: f.AgentID,
		ProcessID: process.ID, ToolCallID: call.ID, ClaimID: uuid.New()}
	_, found, err := execution.ClaimProgramToolCall(ctx, ref, time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	_, err = execution.AuthorizeProgramToolCall(ctx, ref, time.Minute)
	require.NoError(t, err)

	result := checkToolResultWriteQueries(t, f, call.ID, "program", 10)
	require.Zero(t, result.Event)
}

func checkToolResultWriteQueries(
	t *testing.T, f processDaemonFixture, id uuid.UUID, caller string, wantStatements int64,
) executionstore.CompleteCustomToolCallResult {
	t.Helper()
	ctx := t.Context()
	store, trace := traceAgentWrites(t, f.Store.pool)
	status, err := store.GetToolCallStatus(ctx, testProjectID, f.AgentID, id)
	require.NoError(t, err)
	require.Equal(t, caller, status.Caller)
	require.EqualValues(t, 1, trace.Statements.Swap(0))
	input := executionstore.CompleteCustomToolCallInput{
		ProjectID: testProjectID, AgentID: f.AgentID, ID: id, Caller: status.Caller,
		Outcome:       executionstore.ToolResultOutcomeSucceeded,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"found"}]`),
	}
	result, err := store.CompleteCustomToolCall(ctx, input)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateCompleted, result.ToolCall.State)
	require.Equal(t, wantStatements, trace.Statements.Swap(0))

	_, err = store.CompleteCustomToolCall(ctx, input)
	require.ErrorIs(t, err, storeerr.ErrToolCallCompleted)
	require.EqualValues(t, 4, trace.Statements.Load())
	return result
}
