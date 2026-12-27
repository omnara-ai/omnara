//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestArchiveAgentCancelsCurrentTurnOpenWork(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectDeveloperUser(t, ctx, store, "archive-open-work@example.com", "Archive Open Work")

	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "archive-open-work", "Archive Open Work", `
instruction: Ask before continuing.
model:
  provider_config: openai-prod
  name: gpt-test
tools:
  ask_question: {}
`)
	launch := mustLaunchAgent(t, ctx, store, profile.ID, profile.CurrentConfigID, user.ID, "archive-open-work")
	runtimeLock, err := store.Execution().AcquireAgentRuntimeLock(ctx, testProjectID, launch.Agent.ID,
		testWorkerProcessID, testAgentRuntimeLockLeaseDuration)
	require.NoError(t, err, "acquire runtime lock")
	toolCallIDs := createReadyToolCallsForTest(
		t,
		ctx,
		store,
		launch.Agent.ID,
		user.ID,
		launch.AgentConfig.ID,
		runtimeLock,
		"archive-open-work",
		[]toolCallSpecForTest{{
			Label: "question",
			Name:  "ask_question",
			Input: json.RawMessage(`{"questions":[{"id":"q1","prompt":"Continue?"}]}`),
		}},
	)
	questionToolCallID := toolCallIDs["question"]
	form, err := interactionform.New("Archive question", nil,
		[]interactionform.Question{{Prompt: "Continue?", Options: []interactionform.Option{{Label: "Yes"}}}})
	require.NoError(t, err, "create question form")
	execution, err := store.Execution().ExecuteToolCall(
		ctx,
		executionstore.ExecuteToolCallInput{
			ProjectID:     testProjectID,
			AgentID:       launch.Agent.ID,
			ToolCallID:    questionToolCallID,
			RuntimeLockID: runtimeLock.ID,
		},
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.CreateQuestionForToolCall(
				executionstore.CreateQuestionInteractionInput{Form: form},
			), nil
		},
	)
	require.NoError(t, err, "create open interaction")
	interaction, ok := execution.CommandResult.(executionstore.AgentInteractionRecord)
	require.True(t, ok, "question command returned %T", execution.CommandResult)
	require.Equal(t, executionstore.ToolCallDispositionWaiting, execution.Disposition,
		"question must commit into durable waiting")

	lockTx, err := store.pool.Begin(ctx)
	require.NoError(t, err, "begin archive agent blocker")
	defer func() { _ = lockTx.Rollback(ctx) }()
	var blockingPID int32
	require.NoError(t, lockTx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID), "get archive blocker backend")
	_, err = lockTx.Exec(ctx, `SELECT id FROM agents WHERE project_id = $1 AND id = $2 FOR UPDATE`, testProjectID,
		launch.Agent.ID)
	require.NoError(t, err, "lock archived agent")
	done := make(chan error, 1)
	go func() {
		_, _, archiveErr := store.Execution().ArchiveAgent(context.Background(), testProjectID, launch.Agent.ID,
			userPrincipal(user.ID))
		done <- archiveErr
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, store.pool, "FROM agents", blockingPID)
	var releaseFloor time.Time
	require.NoError(t, lockTx.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&releaseFloor),
		"read archive lock release floor")
	require.NoError(t, lockTx.Commit(ctx), "release archived agent lock")
	require.NoError(t, <-done, "archive agent")
	var archivedAt time.Time
	require.NoError(t, store.pool.QueryRow(ctx, `SELECT archived_at FROM agents WHERE project_id = $1 AND id = $2`,
		testProjectID, launch.Agent.ID).Scan(&archivedAt), "read archived agent timestamp")
	require.False(t, archivedAt.Before(releaseFloor), "archived_at = %s, want at or after lock release floor %s",
		archivedAt, releaseFloor)
	archivedInteraction, found, err := store.Execution().GetAgentInteraction(ctx, testProjectID, launch.Agent.ID,
		interaction.ID)
	require.NoError(t, err, "get archived interaction")
	require.True(t, found, "get archived interaction")
	if archivedInteraction.State != executionstore.AgentInteractionStateCanceled ||
		archivedInteraction.ResolvedAt.IsZero() ||
		archivedInteraction.ResolvedAt.After(archivedAt) {
		t.Fatalf("archived interaction = %+v, want canceled", archivedInteraction)
	}
	toolCall, err := store.Execution().GetToolCall(ctx, testProjectID, launch.Agent.ID, questionToolCallID)
	require.NoError(t, err, "get archived tool execution")
	if toolCall.State != executionstore.ToolCallStateCompleted ||
		toolCall.Outcome != executionstore.ToolResultOutcomeCanceled ||
		toolCall.CompletedAt == nil ||
		toolCall.CompletedAt.After(archivedAt) {
		t.Fatalf("archived tool call = %+v, want canceled completion", toolCall)
	}
	result, found, err := store.Execution().GetToolCallResultAuthorityByToolCall(ctx, testProjectID, launch.Agent.ID,
		questionToolCallID)
	require.NoError(t, err, "get archived tool result")
	require.True(t, found, "archived tool result = %+v", result)
	require.Equal(t, executionstore.ToolResultOutcomeCanceled, result.Outcome, "archived tool result = %+v", result)
	expectedContent := json.RawMessage(
		`[{"type":"structured_data","value":{"reason":"Agent canceled before this tool call completed."}}]`,
	)
	require.True(t, sameJSON(toolCall.ResultContentParts, expectedContent), "archived tool result content = %s, want %s",
		toolCall.ResultContentParts, expectedContent)
	require.Len(t, listTypedToolResultEventsForToolCall(t, ctx, store, launch.Agent.ID,
		questionToolCallID), 1, "archived tool result events")
}

func TestArchiveAgentStopsAdmittedTurnBeforeFirstAttempt(t *testing.T) {
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, "archive_admitted")
	ownedInput(t, ctx, f, executionstore.DeliveryModeQueued, "initial")
	reclaimAgentWork(t, ctx, &f)
	_, _, err := f.Store.Execution().ArchiveAgent(ctx, testProjectID, f.AgentID, userPrincipal(f.UserID))
	require.NoError(t, err)
	var stops int
	require.NoError(t, f.Store.pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_events e JOIN agent_inputs i ON i.id=e.agent_input_id WHERE e.agent_id=$1 AND i.control_type='cancel_current'`,
		f.AgentID).Scan(&stops))
	require.Equal(t, 1, stops)
}
