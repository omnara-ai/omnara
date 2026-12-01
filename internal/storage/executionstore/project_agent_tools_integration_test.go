//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestProjectAgentsMessageEachOtherConcurrently(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f := newProcessDaemonFixture(t, ctx, "project-agent-peer-locks")
	ids := []uuid.UUID{
		uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		uuid.MustParse("ffffffff-ffff-ffff-ffff-ffffffffffff"),
	}
	inputs := make([]executionstore.ExecuteToolCallInput, 2)
	for i, id := range ids {
		targetID, err := publicid.Encode(publicid.KindAgent, ids[1-i])
		require.NoError(t, err)
		source := "instruction: Coordinate agents.\nmodel: {provider_config: openai-prod, name: gpt-test}\n" +
			fmt.Sprintf("tools: {message_agent: {config: {agent_ids: [%s]}}}\n", targetID)
		config := mustCreateAgentConfigFromYAML(t, ctx, f.Store, source)
		unit, err := f.Store.Execution().IntegrationBeginUnit(ctx)
		require.NoError(t, err)
		_, err = unit.CreateAgent(ctx, agentexecution.CreateAgentInput{
			ID: id, ProjectID: testProjectID, ConfigID: config.ID, Name: fmt.Sprintf("Peer %d", i),
		})
		require.NoError(t, err)
		require.NoError(t, unit.Commit(ctx, "create peer"))
		lock, err := f.Store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, id, testWorkerProcessID, time.Minute)
		require.NoError(t, err)
		calls := createReadyToolCallsForTest(t, ctx, f.Store, id, f.UserID, config.ID, lock, fmt.Sprint(i),
			[]toolCallSpecForTest{{Label: "send", Name: "message_agent",
				Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Hello"}`, targetID))}})
		inputs[i] = executionstore.ExecuteToolCallInput{
			ProjectID: testProjectID, AgentID: id, ToolCallID: calls["send"], RuntimeLockID: lock.ID,
		}
	}
	blocker := integrationdb.BeginTx(t, ctx, f.Store.pool)
	_, err := blocker.Exec(ctx, `SELECT id FROM agents WHERE id=$1 FOR UPDATE`, ids[0])
	require.NoError(t, err)
	run := func(i int) error {
		_, err := f.Store.Execution().IntegrationExecuteToolCallOnce(ctx, inputs[i],
			executionstore.MessageAgentForToolCall(executionstore.MessageAgentInput{TargetAgentID: ids[1-i], Message: "Hello"},
				func(executionstore.AgentInputRecord) (executionstore.ToolCallCompletionInput, error) {
					return executionstore.ToolCallCompletionInput{
						Outcome:            executionstore.ToolResultOutcomeSucceeded,
						ResultContentParts: json.RawMessage(`[{"type":"text","text":"Sent"}]`),
					}, nil
				}))
		return err
	}
	first := integrationdb.RunAsyncError(func() error { return run(0) })
	second := integrationdb.RunAsyncError(func() error { return run(1) })
	integrationdb.WaitForNamedLockWaiters(t, ctx, f.Store.pool, "LockAgentInProject", 2)
	_, err = blocker.Exec(ctx, `SELECT id FROM agents WHERE id=$1 FOR UPDATE NOWAIT`, ids[1])
	require.NoError(t, err)
	require.NoError(t, blocker.Commit(ctx))
	require.NoError(t, integrationdb.Await(t, first, "first peer message"))
	require.NoError(t, integrationdb.Await(t, second, "second peer message"))
	require.NoError(t, run(0))
	var count int
	require.NoError(t,
		f.Store.pool.QueryRow(ctx, `SELECT count(*) FROM agent_inputs WHERE idempotency_scope='agent_message'`).Scan(&count),
	)
	require.Equal(t, 2, count)
}

func TestProjectAgentPeerTraceLinks(t *testing.T) {
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, "peer-trace")
	targetID := uuid.New()
	targetPublicID, err := publicid.Encode(publicid.KindAgent, targetID)
	require.NoError(t, err)
	config := mustCreateAgentConfigFromYAML(t, ctx, f.Store,
		"instruction: Coordinate agents.\nmodel: {provider_config: openai-prod, name: gpt-test}\n"+
			"tools: {message_agent: {config: {agent_ids: ["+targetPublicID+"]}}}")
	senderID := uuid.New()
	unit, err := f.Store.Execution().IntegrationBeginUnit(ctx)
	require.NoError(t, err)
	for _, id := range []uuid.UUID{senderID, targetID} {
		_, err = unit.CreateAgent(ctx, agentexecution.CreateAgentInput{
			ID: id, ProjectID: testProjectID, ConfigID: config.ID, Name: "Peer",
		})
		require.NoError(t, err)
	}
	require.NoError(t, unit.Commit(ctx, "create peers"))
	senderLock, err := f.Store.Execution().AcquireAgentRuntimeLock(
		ctx, testProjectID, senderID, testWorkerProcessID, time.Minute,
	)
	require.NoError(t, err)
	callID := createReadyToolCallsForTest(t, ctx, f.Store, senderID, f.UserID, config.ID, senderLock, "trace",
		[]toolCallSpecForTest{{Label: "send", Name: "message_agent",
			Input: json.RawMessage(fmt.Sprintf(`{"agent_id":%q,"message":"Hello"}`, targetPublicID)),
		}})["send"]
	_, err = f.Store.Execution().IntegrationExecuteToolCallOnce(ctx, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID, AgentID: senderID, RuntimeLockID: senderLock.ID, ToolCallID: callID,
	},
		executionstore.MessageAgentForToolCall(executionstore.MessageAgentInput{TargetAgentID: targetID, Message: "Hello"},
			func(executionstore.AgentInputRecord) (executionstore.ToolCallCompletionInput, error) {
				return executionstore.ToolCallCompletionInput{Outcome: executionstore.ToolResultOutcomeSucceeded,
					ResultContentParts: json.RawMessage(`[{"type":"text","text":"sent"}]`)}, nil
			}))
	require.NoError(t, err)
	targetLock, err := f.Store.Execution().AcquireAgentRuntimeLock(
		ctx, testProjectID, targetID, testWorkerProcessID, time.Minute,
	)
	require.NoError(t, err)
	admitted, found := admitNextAgentInputAndOpenTurnForTest(t, ctx, f.Store, testProjectID, targetID, targetLock.ID)
	require.True(t, found)
	record, err := f.Store.Execution().GetToolCall(ctx, testProjectID, senderID, callID)
	require.NoError(t, err)
	sender, err := f.Store.Execution().LoadTurnTrace(ctx, testProjectID, senderID, record.TurnID)
	require.NoError(t, err)
	require.Len(t, sender.ToolCalls, 1)
	require.Len(t, sender.ToolCalls[0].Links, 1)
	require.Equal(t, "message_to", sender.ToolCalls[0].Links[0].Kind)
	require.Equal(t, admitted.Turn.ID, sender.ToolCalls[0].Links[0].TurnID)
	recipient, err := f.Store.Execution().LoadTurnTrace(ctx, testProjectID, targetID, admitted.Turn.ID)
	require.NoError(t, err)
	require.Len(t, recipient.Links, 1)
	require.Equal(t, "message_from", recipient.Links[0].Kind)
	require.Equal(t, callID, recipient.Links[0].ToolCallID)
}
