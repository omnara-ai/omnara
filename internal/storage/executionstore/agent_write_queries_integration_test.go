//go:build integration

package executionstore_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	webhookconfig "github.com/omnara-ai/omnara/internal/eventwebhook/config"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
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
	require.EqualValues(t, 13, trace.Statements.Load())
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
	result := checkToolResultWriteQueries(t, f, id, "model", 16)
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

	// BEGIN, the agent lock, the call read, one statement to complete the call and write its
	// result and content, the webhook enqueue, the record read, and COMMIT. A call that never
	// awaited permission has no interaction to close.
	result := checkToolResultWriteQueries(t, f, call.ID, "program", 7)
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
