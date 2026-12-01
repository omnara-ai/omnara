//go:build integration

package executionstore_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestToolCallNarrowReads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, t.Name())
	id := createTypedToolCallForProcessTest(t, ctx, f, "narrow-read", "lookup_customer", "custom", true)
	for _, state := range []executionstore.ToolCallState{
		executionstore.ToolCallStateReady, executionstore.ToolCallStateCompleted,
	} {
		if state == executionstore.ToolCallStateCompleted {
			_, err := f.Store.Execution().CompleteCustomToolCall(ctx, executionstore.CompleteCustomToolCallInput{
				ProjectID: testProjectID, AgentID: f.AgentID, ID: id,
				Outcome:       executionstore.ToolResultOutcomeSucceeded,
				ContentBlocks: json.RawMessage(`[{"type":"text","text":"customer found"}]`),
			})
			require.NoError(t, err)
		}
		full, err := f.Store.Execution().GetToolCall(ctx, testProjectID, f.AgentID, id)
		require.NoError(t, err)
		summary, err := f.Store.Execution().GetToolCallSummary(ctx, testProjectID, f.AgentID, id)
		require.NoError(t, err)
		require.Equal(t, full.ID, summary.ID)
		require.Equal(t, full.TurnID, summary.TurnID)
		require.Equal(t, full.Input, summary.Input)
		require.Equal(t, full.Outcome, summary.Outcome)
		require.Equal(t, full.CompletedAt, summary.CompletedAt)
		require.Equal(t, state, summary.State)
	}
	for _, scope := range [][3]uuid.UUID{
		{uuid.New(), f.AgentID, id},
		{testProjectID, uuid.New(), id},
		{testProjectID, f.AgentID, uuid.New()},
	} {
		_, err := f.Store.Execution().GetToolCallSummary(ctx, scope[0], scope[1], scope[2])
		require.ErrorIs(t, err, storeerr.ErrNotFound)
	}

	tx := integrationdb.BeginTx(t, ctx, f.Store.pool)
	query := integrationdb.GeneratedQuery(t, "../internal/dbsqlc/tool_calls.sql.go", "GetToolCallSummary")
	var raw []byte
	require.NoError(t, tx.QueryRow(ctx,
		"EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, testProjectID, f.AgentID, id).Scan(&raw))
	plan := integrationdb.ReadPlan(t, raw)
	require.EqualValues(t, 1, plan.Rows)
	plan.Walk(func(node integrationdb.PlanNode) {
		require.NotEqual(t, "content_blocks", node.Relation)
		switch node.Relation {
		case "model_outputs", "model_call_contexts", "agent_configs", "agent_config_definitions":
			require.LessOrEqual(t, node.Rows*node.Loops, float64(1))
		}
	})
}

func TestRecoveryListFilterValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, t.Name())
	id := createTypedToolCallForProcessTest(t, ctx, f, "filters", "lookup_customer", "custom", true)
	want, err := f.Store.Execution().GetToolCallSummary(ctx, testProjectID, f.AgentID, id)
	require.NoError(t, err)
	for _, projectWide := range []bool{false, true} {
		list := func(state executionstore.ToolCallState, kind toolcatalog.Type) (executionstore.ListToolCallsResult, error) {
			if projectWide {
				return f.Store.Execution().ListUnfinishedProjectToolCalls(ctx, executionstore.ListUnfinishedProjectToolCallsInput{
					ProjectID: testProjectID, State: state, Type: kind, Limit: 10,
				})
			}
			return f.Store.Execution().ListToolCalls(ctx, executionstore.ListToolCallsInput{
				ProjectID: testProjectID, AgentIDs: []uuid.UUID{f.AgentID}, State: state, Type: kind, Limit: 10,
			})
		}
		for _, filter := range []struct {
			state executionstore.ToolCallState
			kind  toolcatalog.Type
		}{
			{state: "unknown"}, {kind: "unknown"},
		} {
			_, err := list(filter.state, filter.kind)
			require.Error(t, err)
		}
		for _, state := range []executionstore.ToolCallState{"", executionstore.ToolCallStateReady} {
			page, err := list(state, toolcatalog.ToolTypeCustom)
			require.NoError(t, err)
			require.Equal(t, []executionstore.ToolCallSummary{want}, page.ToolCalls)
		}
		_, err := list(executionstore.ToolCallStateCompleted, "")
		if projectWide {
			require.ErrorContains(t, err, "not unfinished")
		} else {
			require.NoError(t, err)
		}
	}
	for _, state := range []executionstore.AgentInteractionState{
		"", executionstore.AgentInteractionStateOpen, executionstore.AgentInteractionStateResolved,
		executionstore.AgentInteractionStateCanceled, "unknown",
	} {
		_, err := f.Store.Execution().ListAgentInteractions(ctx, executionstore.ListAgentInteractionsInput{
			ProjectID: testProjectID, AgentIDs: []uuid.UUID{f.AgentID}, State: state, Limit: 10,
		})
		if state == "unknown" {
			require.ErrorContains(t, err, "invalid interaction state")
		} else {
			require.NoError(t, err)
		}
	}
	for _, kind := range []executionstore.AgentInteractionKind{
		"", executionstore.AgentInteractionKindQuestion, executionstore.AgentInteractionKindPermission, "unknown",
	} {
		_, err := f.Store.Execution().ListOpenProjectInteractions(ctx, executionstore.ListOpenProjectInteractionsInput{
			ProjectID: testProjectID, InteractionKind: kind, Limit: 10,
		})
		if kind == "unknown" {
			require.ErrorContains(t, err, "invalid interaction kind")
		} else {
			require.NoError(t, err)
		}
	}
}
