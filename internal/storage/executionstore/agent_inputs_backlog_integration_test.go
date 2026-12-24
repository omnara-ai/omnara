//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

const backlogRankStride int64 = 1024

func TestQueuedBacklogMutationsRemainAvailableAfterCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	now := time.Date(2026, 5, 18, 17, 0, 0, 0, time.UTC)
	var agentID uuid.UUID
	user := mustCreateProjectOperatorUser(t, ctx, store, "backlog-mutation@example.com", "Backlog Mutation")

	agentID = mustCreateAgent(t, ctx, store)
	queuedInput, _, _, err := store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        agentID,
			Actor:          mustOmnaraActorParams(t, user.ID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"queued"}]`),
			IdempotencyKey: "idem-stopped-backlog-queued",
		},
	)
	require.NoError(t, err, "create queued input")
	steeringInput, _, _, err := store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        agentID,
			Actor:          mustOmnaraActorParams(t, user.ID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"steering"}]`),
			DeliveryMode:   executionstore.DeliveryModeSteering,
			IdempotencyKey: "idem-stopped-backlog-steering",
		},
	)
	require.NoError(t, err, "create steering input")
	_, err = pool.Exec(ctx, `UPDATE agent_inputs SET metadata = '{"mutated":true}'::jsonb WHERE id = $1`, queuedInput.ID)
	assertPgErrorMessage(t, err, "25006", "agent_input intent and identity are immutable")
	_, err = pool.Exec(ctx, `DELETE FROM agent_inputs WHERE id = $1`, queuedInput.ID)
	assertPgErrorMessage(t, err, "25006", "agent_inputs are immutable")
	_, err = pool.Exec(ctx, `
UPDATE agent_inputs
SET state = 'canceled',
    canceled_at = $2,
    delivery_mode = 'steering',
    input_rank = input_rank + 1
WHERE id = $1
`, queuedInput.ID, now.Add(time.Second))
	assertPgErrorMessage(t, err, "25006", "agent_input delivery may change only while content remains received")
	beforeCancelEventsPage, err := store.Execution().ListAgentEventsForRead(
		ctx, testProjectID, agentID, 0, executionstore.HistoryPageRequest{Limit: 100},
	)
	require.NoError(t, err, "list events before no-op cancel")
	beforeCancelEvents := beforeCancelEventsPage.Events
	cancelResult, err := store.Execution().CancelAgent(ctx, executionstore.CancelAgentInput{
		ProjectID: testProjectID,
		AgentID:   agentID,
		Actor:     mustOmnaraActorParams(t, user.ID),
	})
	require.NoError(t, err, "cancel agent")
	require.Equal(t, uuid.Nil, cancelResult.Event.ID, "idle cancel should be a no-op event=%+v", cancelResult.Event)
	require.False(t, cancelResult.RuntimeCancelRequested, "idle cancel should be a no-op event=%+v", cancelResult.Event)
	require.False(t, cancelResult.Affected, "idle cancel should be a no-op event=%+v", cancelResult.Event)
	afterCancelEventsPage, err := store.Execution().ListAgentEventsForRead(
		ctx, testProjectID, agentID, 0, executionstore.HistoryPageRequest{Limit: 100},
	)
	require.NoError(t, err, "list events after no-op cancel")
	afterCancelEvents := afterCancelEventsPage.Events
	require.Equal(t, len(beforeCancelEvents), len(afterCancelEvents), "idle cancel appended events: before")
	var queuedState, steeringState string
	require.NoError(t, pool.QueryRow(ctx, `SELECT state FROM agent_inputs WHERE id = $1`, queuedInput.ID).
		Scan(&queuedState), "load queued input state after no-op cancel")
	require.NoError(t, pool.QueryRow(ctx, `SELECT state FROM agent_inputs WHERE id = $1`, steeringInput.ID).
		Scan(&steeringState), "load steering input state after no-op cancel")
	require.Equal(t, "received", queuedState, "idle cancel changed input states")
	require.Equal(t, "received", steeringState, "idle cancel changed input states")

	require.NoError(t, store.Execution().MoveQueuedBacklogInput(ctx, executionstore.MoveQueuedBacklogInputInput{
		ProjectID: testProjectID,
		AgentID:   agentID,
		InputID:   queuedInput.ID,
		Position:  executionstore.MoveQueuedBacklogInputToFront,
	}), "move queued input after cancel")
	require.NoError(t, store.Execution().PromoteQueuedInputToSteering(
		ctx,
		executionstore.PromoteQueuedInputToSteeringInput{
			ProjectID: testProjectID,
			AgentID:   agentID,
			InputID:   queuedInput.ID,
		},
	), "promote queued input after cancel")
	require.NoError(t, store.Execution().DemoteSteeringInputToQueued(
		ctx,
		executionstore.DemoteSteeringInputToQueuedInput{
			ProjectID: testProjectID,
			AgentID:   agentID,
			InputID:   steeringInput.ID,
		},
	), "demote steering input after cancel")
}

func TestCancelQueuedBacklogInputReconcilesWakeupAndResetsEmptyQueueRank(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectOperatorUser(t, ctx, store, "backlog-cancel@example.com", "Backlog Cancel")
	agentID := mustCreateAgent(t, ctx, store)
	createQueued := func(label string) executionstore.AgentInputRecord {
		input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        agentID,
			Actor:          mustOmnaraActorParams(t, user.ID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"` + label + `"}]`),
			IdempotencyKey: "idem-backlog-cancel-" + label,
		})
		require.NoError(t, err, "create %s input", label)
		return input
	}
	first := createQueued("first")
	second := createQueued("second")
	if first.InputRank != backlogRankStride || second.InputRank != 2*backlogRankStride {
		t.Fatalf("initial ranks = (%d, %d), want (%d, %d)", first.InputRank, second.InputRank, backlogRankStride,
			2*backlogRankStride)
	}
	require.NoError(t, store.Execution().CancelQueuedBacklogInput(ctx, executionstore.CancelQueuedBacklogInputInput{
		ProjectID: testProjectID,
		AgentID:   agentID,
		InputID:   first.ID,
	}), "cancel first input")
	require.Equal(t, 1, countAgentWakeups(t, ctx, store, agentID), "wakeup count with one queued input")
	require.NoError(t, store.Execution().CancelQueuedBacklogInput(ctx, executionstore.CancelQueuedBacklogInputInput{
		ProjectID: testProjectID,
		AgentID:   agentID,
		InputID:   second.ID,
	}), "cancel second input")
	require.Equal(t, 0, countAgentWakeups(t, ctx, store, agentID), "wakeup count with empty queue")

	third := createQueued("third")
	require.Equal(t, backlogRankStride, third.InputRank, "rank after queue emptied")
}

func TestListQueuedBacklogInputsPaginatesSteeringBeforeQueueOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectOperatorUser(t, ctx, store, "backlog-pagination@example.com", "Backlog Pagination")
	agentID := mustCreateAgent(t, ctx, store)
	createInput := func(label string, mode executionstore.AgentInputDeliveryMode) executionstore.AgentInputRecord {
		input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        agentID,
			Actor:          mustOmnaraActorParams(t, user.ID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"` + label + `"}]`),
			DeliveryMode:   mode,
			IdempotencyKey: "idem-backlog-page-" + label,
		})
		require.NoError(t, err, "create %s input", label)
		return input
	}

	first := createInput("first", executionstore.DeliveryModeQueued)
	second := createInput("second", executionstore.DeliveryModeQueued)
	third := createInput("third", executionstore.DeliveryModeQueued)
	move := func(inputID uuid.UUID, position executionstore.MoveQueuedBacklogInputPosition, anchorID uuid.UUID) {
		t.Helper()
		require.NoError(t, store.Execution().MoveQueuedBacklogInput(ctx, executionstore.MoveQueuedBacklogInputInput{
			ProjectID:     testProjectID,
			AgentID:       agentID,
			InputID:       inputID,
			Position:      position,
			AnchorInputID: anchorID,
		}), "move input %s %s", inputID, position)
	}
	assertOrder := func(want ...uuid.UUID) {
		t.Helper()
		got, err := store.Execution().ListQueuedBacklogInputs(ctx, executionstore.ListQueuedBacklogInputsInput{
			ProjectID: testProjectID,
			AgentID:   agentID,
			Limit:     len(want),
		})
		require.NoError(t, err, "list reordered backlog")
		require.Equal(t, len(want), len(got.Inputs), "reordered backlog length")
		for i, input := range got.Inputs {
			require.Equal(t, want[i], input.ID, "reordered backlog position %d", i)
		}
	}
	move(third.ID, executionstore.MoveQueuedBacklogInputBefore, second.ID)
	require.Equal(t, backlogRankStride, loadAgentInputRank(t, ctx, pool, first.ID), "unmoved first input rank")
	wantMidpoint := 3 * backlogRankStride / 2
	require.Equal(t, wantMidpoint, loadAgentInputRank(t, ctx, pool, third.ID), "moved third input rank")
	if secondRank := loadAgentInputRank(t, ctx, pool, second.ID); secondRank != 2*backlogRankStride {
		t.Fatalf("unmoved second input rank = %d, want %d", secondRank, 2*backlogRankStride)
	}

	firstSteering := createInput("first-steering", executionstore.DeliveryModeSteering)
	secondSteering := createInput("second-steering", executionstore.DeliveryModeSteering)
	page1, err := store.Execution().ListQueuedBacklogInputs(ctx,
		executionstore.ListQueuedBacklogInputsInput{ProjectID: testProjectID, AgentID: agentID, Limit: 3})
	require.NoError(t, err, "list first page")
	require.True(t, page1.HasMore, "first page HasMore = false, want true")
	require.Equal(t, 3, len(page1.Inputs), "first page length")
	require.Equal(t, firstSteering.ID, page1.Inputs[0].ID, "first page ids = %v", page1.Inputs)
	require.Equal(t, secondSteering.ID, page1.Inputs[1].ID, "first page ids = %v", page1.Inputs)
	require.Equal(t, first.ID, page1.Inputs[2].ID, "first page ids = %v", page1.Inputs)

	last := page1.Inputs[len(page1.Inputs)-1]
	page2, err := store.Execution().ListQueuedBacklogInputs(ctx, executionstore.ListQueuedBacklogInputsInput{
		ProjectID: testProjectID,
		AgentID:   agentID,
		Limit:     2,
		After: executionstore.AgentInputQueueCursor{
			Set:          true,
			DeliveryMode: last.DeliveryMode,
			InputRank:    last.InputRank,
			QueuedAt:     last.QueuedAt,
			ID:           last.ID,
		},
	})
	require.NoError(t, err, "list second page")
	require.False(t, page2.HasMore, "second page HasMore = true, want false")
	require.Equal(t, 2, len(page2.Inputs), "second page length")
	require.Equal(t, third.ID, page2.Inputs[0].ID, "second page ids = %v", page2.Inputs)
	require.Equal(t, second.ID, page2.Inputs[1].ID, "second page ids = %v", page2.Inputs)

	move(second.ID, executionstore.MoveQueuedBacklogInputToFront, uuid.Nil)
	assertOrder(firstSteering.ID, secondSteering.ID, second.ID, first.ID, third.ID)
	move(second.ID, executionstore.MoveQueuedBacklogInputToBack, uuid.Nil)
	assertOrder(firstSteering.ID, secondSteering.ID, first.ID, third.ID, second.ID)
	move(first.ID, executionstore.MoveQueuedBacklogInputAfter, second.ID)
	assertOrder(firstSteering.ID, secondSteering.ID, third.ID, second.ID, first.ID)
}

func TestMoveQueuedBacklogInputRejectsMissingAnchor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectOperatorUser(t, ctx, store, "backlog-rebalance@example.com", "Backlog Rebalance")
	agentID := mustCreateAgent(t, ctx, store)
	createQueued := func(label string) executionstore.AgentInputRecord {
		input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        agentID,
			Actor:          mustOmnaraActorParams(t, user.ID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"` + label + `"}]`),
			IdempotencyKey: "idem-backlog-rebalance-" + label,
		})
		require.NoError(t, err, "create %s input", label)
		return input
	}
	first := createQueued("first")
	second := createQueued("second")
	third := createQueued("third")
	_, err := pool.Exec(ctx, `
UPDATE agent_inputs
SET input_rank = CASE id WHEN $1 THEN 1 WHEN $2 THEN 2 ELSE input_rank END
WHERE project_id = $3
  AND agent_id = $4
  AND id IN ($1, $2)
`, first.ID, second.ID, testProjectID, agentID)
	require.NoError(t, err, "exhaust rank gap")
	require.ErrorIs(t, store.Execution().MoveQueuedBacklogInput(ctx, executionstore.MoveQueuedBacklogInputInput{
		ProjectID:     testProjectID,
		AgentID:       agentID,
		InputID:       third.ID,
		Position:      executionstore.MoveQueuedBacklogInputBefore,
		AnchorInputID: testID("missing-backlog-anchor"),
	}), storeerr.ErrStateTransitionConflict, "move before missing anchor error")
	if firstRank, secondRank := loadAgentInputRank(t, ctx, pool, first.ID),
		loadAgentInputRank(t, ctx, pool, second.ID); firstRank != 1 || secondRank != 2 {
		t.Fatalf("invalid move changed exhausted ranks to (%d, %d)", firstRank, secondRank)
	}

}

func TestConcurrentQueuedBacklogMovesSerializePerAgent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectOperatorUser(t, ctx, store, "backlog-concurrent-moves@example.com",
		"Backlog Concurrent Moves")
	agentID := mustCreateAgent(t, ctx, store)
	createQueued := func(label string) executionstore.AgentInputRecord {
		input, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        agentID,
			Actor:          mustOmnaraActorParams(t, user.ID),
			ContentBlocks:  json.RawMessage(`[{"type":"text","text":"` + label + `"}]`),
			IdempotencyKey: "idem-backlog-concurrent-" + label,
		})
		require.NoError(t, err, "create %s input", label)
		return input
	}

	first := createQueued("first")
	second := createQueued("second")
	third := createQueued("third")
	fourth := createQueued("fourth")
	_, err := pool.Exec(ctx, `
UPDATE agent_inputs
SET input_rank = CASE id WHEN $1 THEN 1 WHEN $2 THEN 2 ELSE input_rank END
WHERE project_id = $3
  AND agent_id = $4
  AND id IN ($1, $2)
`, first.ID, second.ID, testProjectID, agentID)
	require.NoError(t, err, "exhaust rank gap")

	blockingTx, err := pool.Begin(ctx)
	require.NoError(t, err, "begin blocking transaction")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	_, err = store.q.WithTx(blockingTx).LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: agentID})
	require.NoError(t, err, "lock agent before concurrent moves")

	moveResults := make(chan error, 2)
	moveBeforeSecond := func(inputID uuid.UUID) {
		moveResults <- store.Execution().MoveQueuedBacklogInput(
			context.Background(),
			executionstore.MoveQueuedBacklogInputInput{
				ProjectID:     testProjectID,
				AgentID:       agentID,
				InputID:       inputID,
				Position:      executionstore.MoveQueuedBacklogInputBefore,
				AnchorInputID: second.ID,
			},
		)
	}
	go moveBeforeSecond(third.ID)
	go moveBeforeSecond(fourth.ID)
	integrationdb.WaitForLockWaiters(t, ctx, pool, "FROM agents", 2)

	require.NoError(t, blockingTx.Commit(ctx), "release agent lock")
	for range 2 {
		select {
		case err := <-moveResults:
			require.NoError(t, err, "concurrent backlog move")
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for concurrent backlog moves")
		}
	}

	backlog, err := store.Execution().ListQueuedBacklogInputs(ctx,
		executionstore.ListQueuedBacklogInputsInput{ProjectID: testProjectID, AgentID: agentID, Limit: 4})
	require.NoError(t, err, "list backlog after concurrent moves")
	require.Equal(t, 4, len(backlog.Inputs), "backlog length")
	if backlog.Inputs[0].ID != first.ID || backlog.Inputs[3].ID != second.ID {
		t.Fatalf("concurrent move order = %v, want first input first and second input last", backlog.Inputs)
	}
	middleIsSerialOrder :=
		(backlog.Inputs[1].ID == third.ID && backlog.Inputs[2].ID == fourth.ID) ||
			(backlog.Inputs[1].ID == fourth.ID && backlog.Inputs[2].ID == third.ID)
	require.True(t, middleIsSerialOrder, "concurrent move order = %v, want one of the two valid serial orders",
		backlog.Inputs)
	for i := 1; i < len(backlog.Inputs); i++ {
		require.Less(t, backlog.Inputs[i-1].InputRank, backlog.Inputs[i].InputRank,
			"backlog ranks are not strictly increasing: %v", backlog.Inputs)
	}
}

func loadAgentInputRank(t *testing.T, ctx context.Context, pool *pgxpool.Pool, inputID uuid.UUID) int64 {
	t.Helper()
	var rank int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT input_rank FROM agent_inputs WHERE id = $1`, inputID).Scan(&rank),
		"load agent input rank")
	return rank
}

func TestCreateAgentContentInputOrdersQueueTimeAfterAgentLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectOperatorUser(t, ctx, store, "backlog-lock-order@example.com", "Backlog Lock Order")

	agentID := mustCreateAgent(t, ctx, store)
	actor := mustOmnaraActorParams(t, user.ID)

	waitingTx, err := store.Execution().IntegrationBeginUnit(ctx)
	require.NoError(t, err, "begin waiting input transaction")
	defer func() { _ = waitingTx.Rollback(ctx) }()
	blockingTx, err := store.Execution().IntegrationBeginUnit(ctx)
	require.NoError(t, err, "begin blocking input transaction")
	defer func() { _ = blockingTx.Rollback(ctx) }()
	blockingQueries := dbsqlc.New(blockingTx.DB())
	_, err = blockingQueries.LockAgentInProject(ctx,
		dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: agentID})
	require.NoError(t, err, "lock agent for first input")
	var blockingPID int32
	require.NoError(t, blockingTx.DB().QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blockingPID),
		"get blocking input backend")

	type createResult struct {
		input executionstore.AgentInputRecord
		err   error
	}
	secondContent := json.RawMessage(`[{"type":"text","text":"second"}]`)
	secondBlocks, err := executionstore.IntegrationParseAgentInputContentBlocks(secondContent)
	require.NoError(t, err, "parse second input content")
	waitingResult := make(chan createResult, 1)
	go func() {
		result, err := executionstore.IntegrationCreateAgentContentInputTx(
			context.Background(),
			waitingTx,
			dbsqlc.New(waitingTx.DB()),
			executionstore.CreateAgentContentInputInput{
				ProjectID:      testProjectID,
				AgentID:        agentID,
				Actor:          actor,
				ContentBlocks:  secondContent,
				IdempotencyKey: "backlog-lock-order-second",
			},
			secondBlocks,
		)
		if err == nil {
			err = waitingTx.Commit(context.Background(), "second input")
		}
		waitingResult <- createResult{input: result.AgentInput, err: err}
	}()
	integrationdb.WaitForLockWaitBlockedBy(t, ctx, pool, "FROM agents", blockingPID)

	firstContent := json.RawMessage(`[{"type":"text","text":"first"}]`)
	firstBlocks, err := executionstore.IntegrationParseAgentInputContentBlocks(firstContent)
	require.NoError(t, err, "parse first input content")
	first, err := executionstore.IntegrationCreateAgentContentInputTx(
		ctx,
		blockingTx,
		blockingQueries,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      testProjectID,
			AgentID:        agentID,
			Actor:          actor,
			ContentBlocks:  firstContent,
			IdempotencyKey: "backlog-lock-order-first",
		},
		firstBlocks,
	)
	require.NoError(t, err, "create first input")
	var releaseFloor time.Time
	require.NoError(t, blockingTx.DB().QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&releaseFloor),
		"read input lock release floor")
	require.NoError(t, blockingTx.Commit(ctx, "first input"), "commit first input")

	second := <-waitingResult
	require.NoError(t, second.err, "create second input after lock wait")
	require.Equal(t, int64(1024), first.AgentInput.InputRank, "input ranks")
	require.Equal(t, int64(2048), second.input.InputRank, "input ranks")
	require.False(t, second.input.QueuedAt.Before(first.AgentInput.QueuedAt),
		"queue times = first %s second %s release %s", first.AgentInput.QueuedAt, second.input.QueuedAt, releaseFloor)
	require.False(t, second.input.QueuedAt.Before(releaseFloor), "queue times = first %s second %s release %s",
		first.AgentInput.QueuedAt, second.input.QueuedAt, releaseFloor)
}
