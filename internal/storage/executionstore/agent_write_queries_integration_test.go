//go:build integration

package executionstore_test

import (
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	webhookconfig "github.com/omnara-ai/omnara/internal/eventwebhook/config"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

func traceAgentWrites(t *testing.T, pool *pgxpool.Pool) (*executionstore.Store, map[string]int) {
	t.Helper()
	config := pool.Config()
	queries := make(map[string]int)
	config.ConnConfig.Tracer = &integrationdb.QueryTrace{OnQuery: func(sql string) {
		queries[wideevent.DBQueryName(sql)]++
	}}
	traced, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	return newIntegrationStore(traced).Execution(), queries
}

func TestAgentInputWriteQueries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, seed := newSeededIntegrationStore(t, ctx)
	id := mustCreateAgent(t, ctx, seed)
	user := createIntegrationProjectAdmin(t, ctx, seed, "writes@example.com")
	actor := mustOrgAPIKeyActorParams(t, ctx, seed, user.ID, "input-key")
	store, queries := traceAgentWrites(t, pool)
	write := func(key string, wantCreated bool) executionstore.AgentInputRecord {
		t.Helper()
		clear(queries)
		record, _, created, err := store.CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID: testProjectID, AgentID: id, Actor: actor, IdempotencyKey: key,
			ContentBlocks: json.RawMessage(`[{"type":"text","text":"hello"}]`),
			Metadata:      json.RawMessage(`{"source":"test"}`),
		})
		require.NoError(t, err)
		require.Equal(t, wantCreated, created)
		return record
	}
	first := write("first", true)
	next := write("next", true)
	require.Equal(t, first.ActorID, next.ActorID)
	require.Equal(t, 1, queries["LockAgentInProject"])
	require.Equal(t, 1, queries["GetAgentInputByIdempotency"])
	require.Equal(t, 1, queries["GetOrgAPIKeyActor"])
	require.Equal(t, 1, queries["ReceiveExecutionInput"])
	for _, name := range []string{"LoadExecutionScope", "FindExecutionInput", "GetAgentInput",
		"GetProjectByID", "GetOrgAPIKey", "GetActorByIdentity", "UpsertActorIdentity"} {
		require.Zero(t, queries[name], "%s in %v", name, queries)
	}
	// The insert must return exactly the same record as a later database read.
	require.Equal(t, next, write("next", false))
	require.Zero(t, queries["LockAgentInProject"])

	keyID, err := publicid.Decode(publicid.KindOrgAPIKey, actor.ProviderUserID)
	require.NoError(t, err)
	_, err = seed.Identity().UpdateOrgAPIKey(ctx, identitystore.UpdateOrgAPIKeyInput{
		OrgID: testOrgID, KeyID: keyID, Name: "renamed-key",
	})
	require.NoError(t, err)
	renamed := write("renamed", true)
	require.Equal(t, first.ActorID, renamed.ActorID)
	current, err := store.GetActor(ctx, testProjectID, renamed.ActorID)
	require.NoError(t, err)
	require.Equal(t, "renamed-key", current.DisplayName)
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
	store, queries := traceAgentWrites(t, f.Store.pool)
	input := executionstore.CompleteCustomToolCallInput{
		ProjectID: testProjectID, AgentID: f.AgentID, ID: id, Outcome: executionstore.ToolResultOutcomeSucceeded,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"found"}]`),
	}
	result, err := store.CompleteCustomToolCall(ctx, input)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolCallStateCompleted, result.ToolCall.State)
	require.Equal(t, 1, queries["ReadExecutionTool"])
	require.Equal(t, 1, queries["GetToolCall"])
	require.Equal(t, 1, queries["EnqueueMatchingEventWebhooks"])
	require.Zero(t, queries["LoadExecutionScope"])
	var deliveries int
	require.NoError(t, f.Store.pool.QueryRow(ctx,
		"SELECT count(*) FROM event_webhook_deliveries WHERE agent_id=$1", f.AgentID).Scan(&deliveries))
	require.Equal(t, 3, deliveries)

	clear(queries)
	_, err = store.CompleteCustomToolCall(ctx, input)
	require.ErrorIs(t, err, storeerr.ErrToolCallCompleted)
	require.Equal(t, 1, queries["ReadExecutionTool"])
	require.Zero(t, queries["LoadExecutionBase"])
	require.Zero(t, queries["GetToolCall"])
	require.Zero(t, queries["EnqueueMatchingEventWebhooks"])
}
