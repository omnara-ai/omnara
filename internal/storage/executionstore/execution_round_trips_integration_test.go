//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/stretchr/testify/require"
)

type roundTripTrace struct {
	mu    sync.Mutex
	trips [][]string
}

func (r *roundTripTrace) TraceQueryStart(
	ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData,
) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.trips = append(r.trips, []string{statementName(data.SQL)})
	return ctx
}

func (*roundTripTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *roundTripTrace) TraceBatchStart(
	ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData,
) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.trips = append(r.trips, nil)
	return ctx
}

func (r *roundTripTrace) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	r.mu.Lock()
	defer r.mu.Unlock()
	last := len(r.trips) - 1
	r.trips[last] = append(r.trips[last], statementName(data.SQL))
}

func (*roundTripTrace) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (r *roundTripTrace) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.trips = nil
}

type transactionCost struct {
	lockedStatements, lockedRoundTrips int
	afterStatements, afterRoundTrips   int
	trips                              [][]string
}

func (r *roundTripTrace) cost(t *testing.T) transactionCost {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	cost := transactionCost{trips: slices.Clone(r.trips)}
	begin := slices.IndexFunc(r.trips, func(trip []string) bool { return len(trip) == 1 && trip[0] == "begin" })
	commit := slices.IndexFunc(r.trips, func(trip []string) bool { return len(trip) == 1 && trip[0] == "commit" })
	require.GreaterOrEqual(t, begin, 0, "traced call has no transaction")
	require.Greater(t, commit, begin, "traced call did not commit")
	for _, trip := range r.trips[begin+1 : commit] {
		cost.lockedStatements += len(trip)
		cost.lockedRoundTrips++
	}
	for _, trip := range r.trips[commit+1:] {
		cost.afterStatements += len(trip)
		cost.afterRoundTrips++
	}
	return cost
}

func statementName(sql string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(sql), "\n")
	if name, ok := strings.CutPrefix(first, "-- name: "); ok {
		name, _, _ = strings.Cut(name, " ")
		return name
	}
	first = strings.ToLower(first)
	if strings.HasPrefix(first, "begin") {
		return "begin"
	}
	return first
}

func tracedExecutionStore(t *testing.T, pool *pgxpool.Pool) (*executionstore.Store, *roundTripTrace) {
	t.Helper()
	trace := &roundTripTrace{}
	config := pool.Config()
	config.ConnConfig.Tracer = trace
	traced, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	return newIntegrationStore(traced).Execution(), trace
}

func TestClaimNextAgentWorkRoundTrips(t *testing.T) {
	t.Parallel()
	claim := func(t *testing.T, store *executionstore.Store, trace *roundTripTrace, f *processDaemonFixture) (
		executionstore.ClaimedAgentWork, transactionCost,
	) {
		t.Helper()
		require.NoError(t, store.ReleaseAgentRuntimeLock(t.Context(), testProjectID, f.AgentID, f.Lock.ID))
		trace.reset()
		work, found, err := store.ClaimNextAgentWork(t.Context(), testClaimNextAgentWorkInput())
		require.NoError(t, err)
		require.True(t, found)
		f.Lock = work.RuntimeLock
		cost := trace.cost(t)
		for i, trip := range cost.trips {
			t.Logf("round trip %d: %s", i, strings.Join(trip, ", "))
		}
		return work, cost
	}
	t.Run("queued_input", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f := newProcessDaemonFixture(t, ctx, "claim_round_trips_input")
		store, trace := tracedExecutionStore(t, f.Store.pool)
		ownedInput(t, ctx, f, executionstore.DeliveryModeQueued, "unanswered")
		work, cost := claim(t, store, trace, &f)
		require.Equal(t, executionstore.AgentWorkModel, work.Kind)
		require.Len(t, work.Model.AdmittedInputTurn.Inputs, 1)
		t.Logf("queued input claim after unanswered turn: locked statements=%d round trips=%d",
			cost.lockedStatements, cost.lockedRoundTrips)
		require.Equal(t, 11, cost.lockedStatements)
		require.Equal(t, 6, cost.lockedRoundTrips)

		answerTurnForTest(t, ctx, f, work)
		ownedInput(t, ctx, f, executionstore.DeliveryModeQueued, "queued")
		work, cost = claim(t, store, trace, &f)
		require.Equal(t, executionstore.AgentWorkModel, work.Kind)
		require.Len(t, work.Model.AdmittedInputTurn.Inputs, 1)
		require.Equal(t, []uuid.UUID{work.Model.AdmittedInputTurn.Inputs[0].ID}, work.Model.InputIDs)
		t.Logf("queued input claim after answered turn: locked statements=%d round trips=%d",
			cost.lockedStatements, cost.lockedRoundTrips)
		require.Equal(t, 12, cost.lockedStatements)
		require.Equal(t, 6, cost.lockedRoundTrips)
		require.Zero(t, cost.afterStatements)

		agent, err := store.GetAgentInProject(ctx, testProjectID, f.AgentID)
		require.NoError(t, err)
		require.Equal(t, agent.OrgID, work.OrgID)
		var lock executionstore.AgentRuntimeLockRecord
		require.NoError(t, f.Store.pool.QueryRow(ctx, `SELECT id,agent_id,worker_process_id,started_at,renewed_at,
lease_expires_at,cancel_requested_at FROM agent_runtime_locks WHERE agent_id=$1`, f.AgentID).Scan(&lock.ID,
			&lock.AgentID, &lock.WorkerProcessID, &lock.StartedAt, &lock.RenewedAt, &lock.LeaseExpiresAt,
			&lock.CancelRequestedAt))
		require.Equal(t, lock, work.RuntimeLock)
		turn := work.Model.AdmittedInputTurn
		admitted := turn.Inputs[0]
		var state string
		var event uuid.UUID
		var resolvedAt time.Time
		require.NoError(t, f.Store.pool.QueryRow(ctx, `SELECT state,admitted_event_id,resolved_at FROM agent_inputs
WHERE agent_id=$1 AND id=$2`, f.AgentID, admitted.ID).Scan(&state, &event, &resolvedAt))
		require.Equal(t, "resolved", admitted.State)
		require.Equal(t, state, admitted.State)
		require.Equal(t, event, turn.Events[0].ID)
		require.Equal(t, resolvedAt, *admitted.ResolvedAt)
		var sequence int64
		var latest, semantic uuid.UUID
		require.NoError(t, f.Store.pool.QueryRow(ctx, `SELECT turn_sequence,latest_event_id,latest_semantic_event_id
FROM agent_turns WHERE agent_id=$1 AND id=$2`, f.AgentID, turn.Turn.ID).Scan(&sequence, &latest, &semantic))
		require.Equal(t, sequence, turn.Turn.TurnSequence)
		require.Equal(t, latest, turn.Turn.LatestEventID)
		require.Equal(t, semantic, turn.Turn.LatestSemanticEventID)
		require.Zero(t, countAgentWakeups(t, ctx, f.Store, f.AgentID))
	})
	t.Run("tool", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		f := newProcessDaemonFixture(t, ctx, "claim_round_trips_tool")
		toolID := createToolCallForProcessTest(t, ctx, f, "claim_round_trips_tool", "read_process")
		store, trace := tracedExecutionStore(t, f.Store.pool)
		for range 2 {
			work, cost := claim(t, store, trace, &f)
			require.Equal(t, executionstore.AgentWorkTool, work.Kind)
			require.NotNil(t, work.Tool.Prepared)
			require.NotNil(t, work.Tool.Prepared.FirstCall)
			require.Equal(t, toolID, work.Tool.Prepared.FirstCall.ID)
			t.Logf("tool claim: locked statements=%d round trips=%d, after commit statements=%d round trips=%d",
				cost.lockedStatements, cost.lockedRoundTrips, cost.afterStatements, cost.afterRoundTrips)
			require.Equal(t, 6, cost.lockedStatements)
			require.Equal(t, 5, cost.lockedRoundTrips)
			require.Equal(t, 4, cost.afterStatements)
			require.Zero(t, countAgentWakeups(t, ctx, f.Store, f.AgentID))
		}
	})
}

func answerTurnForTest(
	t *testing.T, ctx context.Context, f processDaemonFixture, work executionstore.ClaimedAgentWork,
) {
	t.Helper()
	claimed := ownedModelClaim(t, ctx, f, work)
	slug := modelProviderSlugForContext(t, ctx, f.Store, testProjectID, f.AgentID, claimed.Context.ID)
	_, err := f.Store.Execution().RecordModelOutputAndCompleteContext(ctx,
		executionstore.RecordModelOutputAndCompleteContextInput{
			ProjectID: testProjectID, AgentID: f.AgentID, RuntimeLockID: f.Lock.ID,
			ModelCallContextID: claimed.Context.ID,
			ProviderResponse: modelenvelope.ResponseEnvelope{
				RequestedProviderModelSlug: slug, ServedProviderModelSlug: slug,
				APIFormat: modelprotocol.APIFormatOpenAIResponses, APIVariant: modelprotocol.APIVariantDefault,
				Normalized: modelenvelope.ResponseNormalized{
					ID:         "resp_" + claimed.Context.ID.String(),
					Content:    []modelenvelope.ResponsePart{{Type: "text", Text: "done"}},
					StopReason: modelenvelope.StopReasonEndTurn,
					Usage:      modeltest.UncachedUsage(1, 1),
				},
			},
		})
	require.NoError(t, err)
}

func TestClaimNextAgentWorkReleasesRuntimeWhenToolPreparationFails(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, "claim_tool_preparation_failure")
	createToolCallForProcessTest(t, ctx, f, "claim_tool_preparation_failure", "read_process")
	require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, f.AgentID, f.Lock.ID))
	config := f.Store.pool.Config()
	config.ConnConfig.Tracer = &hookStatementTracer{
		name: "GetModelOutputByModelContext",
		onHit: func(stmtCtx context.Context) context.Context {
			canceled, cancel := context.WithCancel(stmtCtx)
			cancel()
			return canceled
		},
	}
	failing, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(failing.Close)
	store := newIntegrationStore(failing).Execution()
	_, found, err := store.ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, found)
	var locks int
	require.NoError(t, f.Store.pool.QueryRow(ctx,
		`SELECT count(*) FROM agent_runtime_locks WHERE agent_id=$1`, f.AgentID).Scan(&locks))
	require.Zero(t, locks)
	require.Equal(t, 1, countAgentWakeups(t, ctx, f.Store, f.AgentID))
}

func TestClaimNextAgentWorkToolPrepDeferralGuardsAgainstChangedWork(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"unchanged_defers", "steering_arrived_no_defer", "lock_replaced_no_defer"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f := newProcessDaemonFixture(t, ctx, "claim_tool_defer_"+scenario)
			createToolCallForProcessTest(t, ctx, f, "claim_tool_defer_"+scenario, "read_process")
			require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(ctx, testProjectID, f.AgentID, f.Lock.ID))
			actor := mustOmnaraActorParams(t, f.UserID)
			var once sync.Once
			hidden := false
			restore := func() {
				if hidden {
					hidden = false
					_, _ = f.Store.pool.Exec(context.Background(),
						`ALTER TABLE model_outputs_hidden RENAME TO model_outputs`)
				}
			}
			t.Cleanup(restore)
			config := f.Store.pool.Config()
			config.ConnConfig.Tracer = &hookStatementTracer{
				name: "GetModelOutputByModelContext",
				onHit: func(stmtCtx context.Context) context.Context {
					once.Do(func() {
						switch scenario {
						case "steering_arrived_no_defer":
							_, err := f.Store.Execution().CancelAgent(ctx,
								executionstore.CancelAgentInput{
									ProjectID: testProjectID, AgentID: f.AgentID, Actor: actor,
								})
							require.NoError(t, err)
							_, _, _, err = f.Store.Execution().CreateAgentContentInput(ctx,
								executionstore.CreateAgentContentInputInput{
									ProjectID: testProjectID, AgentID: f.AgentID, Actor: actor,
									ContentBlocks: json.RawMessage(`[{"type":"text","text":"new steering"}]`),
									DeliveryMode:  executionstore.DeliveryModeSteering,
								})
							require.NoError(t, err)
						case "lock_replaced_no_defer":
							var runtimeID uuid.UUID
							require.NoError(t, f.Store.pool.QueryRow(ctx,
								`SELECT id FROM agent_runtime_locks WHERE agent_id=$1`, f.AgentID).Scan(&runtimeID))
							require.NoError(t, f.Store.Execution().ReleaseAgentRuntimeLock(
								ctx, testProjectID, f.AgentID, runtimeID))
						}
						_, err := f.Store.pool.Exec(ctx,
							`ALTER TABLE model_outputs RENAME TO model_outputs_hidden`)
						require.NoError(t, err)
						hidden = true
					})
					return stmtCtx
				},
				onEnd: restore,
			}
			failing, err := pgxpool.NewWithConfig(ctx, config)
			require.NoError(t, err)
			t.Cleanup(failing.Close)
			store := newIntegrationStore(failing).Execution()
			_, found, err := store.ClaimNextAgentWork(ctx, testClaimNextAgentWorkInput())
			require.False(t, found)
			var deferred *executionstore.ClaimDeferredError
			var due bool
			require.NoError(t, f.Store.pool.QueryRow(ctx,
				`SELECT ready_at <= statement_timestamp() FROM agent_wakeups WHERE agent_id=$1`,
				f.AgentID).Scan(&due))
			if scenario == "unchanged_defers" {
				require.ErrorAs(t, err, &deferred)
				require.False(t, due, "unchanged failing tool work should be deferred")
			} else {
				require.False(t, errors.As(err, &deferred), "changed work or lost lock must not defer: %v", err)
				require.True(t, due, "replacement work must remain immediately claimable")
			}
		})
	}
}

type hookStatementTracer struct {
	name  string
	onHit func(context.Context) context.Context
	onEnd func()
}

type hookStatementKey struct{}

func (h *hookStatementTracer) TraceQueryStart(
	ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData,
) context.Context {
	if statementName(data.SQL) == h.name {
		return context.WithValue(h.onHit(ctx), hookStatementKey{}, true)
	}
	return ctx
}

func (h *hookStatementTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if h.onEnd != nil && ctx.Value(hookStatementKey{}) != nil {
		h.onEnd()
	}
}

func TestPublishContextCheckpointRoundTrips(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, admitted, _ := newMultiInputContinuationSeedFixture(t, ctx, "checkpoint_round_trips")
	webhook := createAgentEventWebhook(t, fixture, []string{"context_checkpoint"})
	frontier := admitted.Events[len(admitted.Events)-1].Sequence
	claim := claimSentCompactionForRangeTest(t, ctx, fixture, 1, frontier, frontier, fixture.Now.Add(4*time.Second))
	store, trace := tracedExecutionStore(t, fixture.Store.pool)
	input := executionstore.PublishContextCheckpointInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID,
		RuntimeLockID: fixture.Lock.ID, ModelCallContextID: claim.Context.ID,
		Summary:                 "checkpoint round trips",
		APIFormat:               modelprotocol.APIFormatOpenAIResponses,
		APIVariant:              modelprotocol.APIVariantDefault,
		ProviderRequestID:       "req_checkpoint_round_trips",
		ProviderResponseID:      "resp_checkpoint_round_trips",
		ProviderReportedCostUSD: "0.0000025",
		Usage:                   modeltest.UncachedUsage(11, 7),
	}
	trace.reset()
	record, err := store.PublishContextCheckpoint(ctx, input)
	require.NoError(t, err)
	cost := trace.cost(t)
	for i, trip := range cost.trips {
		t.Logf("round trip %d: %s", i, strings.Join(trip, ", "))
	}
	t.Logf("checkpoint publication: locked statements=%d round trips=%d", cost.lockedStatements, cost.lockedRoundTrips)
	require.Equal(t, 14, cost.lockedStatements)
	require.Equal(t, 8, cost.lockedRoundTrips)

	stored, found, err := store.GetContextCheckpoint(ctx, testProjectID, fixture.AgentID, record.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, stored, record)
	var deliveries int
	require.NoError(t, fixture.Store.pool.QueryRow(ctx, `SELECT count(*) FROM event_webhook_deliveries
WHERE webhook_id=$1 AND agent_id=$2 AND event_sequence=$3`, webhook.ID, fixture.AgentID,
		record.CheckpointEventSequence).Scan(&deliveries))
	require.Equal(t, 1, deliveries)

	_, err = store.PublishContextCheckpoint(ctx, input)
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict)
}
