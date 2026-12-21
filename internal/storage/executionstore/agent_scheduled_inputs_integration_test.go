//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

type scheduledInputFixture struct {
	t       *testing.T
	pool    *pgxpool.Pool
	store   *Store
	userID  uuid.UUID
	agentID uuid.UUID
}

func newScheduledInputFixture(t *testing.T, email string) scheduledInputFixture {
	t.Helper()
	ctx := context.Background()
	pool, store := newSeededIntegrationStore(t, ctx)
	user := mustCreateProjectOperatorUser(t, ctx, store, email, "Scheduled Inputs")
	return scheduledInputFixture{
		t: t, pool: pool, store: store, userID: user.ID, agentID: mustCreateAgent(t, ctx, store),
	}
}

func (f scheduledInputFixture) create(
	label string,
	mode executionstore.AgentInputDeliveryMode,
	scheduledFor *time.Time,
) (executionstore.AgentInputRecord, error) {
	f.t.Helper()
	input, _, _, err := f.store.Execution().CreateAgentContentInput(f.t.Context(),
		executionstore.CreateAgentContentInputInput{
			ProjectID:          testProjectID,
			AgentID:            f.agentID,
			Actor:              mustOmnaraActorParams(f.t, f.userID),
			ContentBlocks:      json.RawMessage(`[{"type":"text","text":"` + label + `"}]`),
			DeliveryMode:       mode,
			IdempotencyKey:     "idem-scheduled-" + label,
			SourceScheduledFor: scheduledFor,
		})
	return input, err
}

func (f scheduledInputFixture) mustCreate(
	label string,
	mode executionstore.AgentInputDeliveryMode,
	scheduledFor *time.Time,
) executionstore.AgentInputRecord {
	f.t.Helper()
	input, err := f.create(label, mode, scheduledFor)
	if err != nil {
		f.t.Fatalf("create %s input: %v", label, err)
	}
	return input
}

func (f scheduledInputFixture) state(inputID uuid.UUID) string {
	f.t.Helper()
	var state string
	err := f.pool.QueryRow(f.t.Context(), `SELECT state FROM agent_inputs WHERE id = $1`, inputID).Scan(&state)
	if err != nil {
		f.t.Fatalf("load input state: %v", err)
	}
	return state
}

func (f scheduledInputFixture) wakeups() int {
	f.t.Helper()
	var count int
	if err := f.pool.QueryRow(f.t.Context(),
		`SELECT count(*)::integer FROM agent_wakeups WHERE agent_id = $1`, f.agentID).Scan(&count); err != nil {
		f.t.Fatalf("count wakeups: %v", err)
	}
	return count
}

func (f scheduledInputFixture) list(
	limit int,
	after executionstore.AgentInputQueueCursor,
) executionstore.ListQueuedBacklogInputsResult {
	f.t.Helper()
	page, err := f.store.Execution().ListQueuedBacklogInputs(f.t.Context(), executionstore.ListQueuedBacklogInputsInput{
		ProjectID: testProjectID, AgentID: f.agentID, Limit: limit, After: after,
	})
	if err != nil {
		f.t.Fatalf("list backlog: %v", err)
	}
	return page
}

func TestScheduledAgentInputIsHeldUntilReleased(t *testing.T) {
	t.Parallel()
	f := newScheduledInputFixture(t, "scheduled-release@example.com")
	future := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	past := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)

	later := f.mustCreate("later", executionstore.DeliveryModeQueued, &future)
	require.Equal(t, executionstore.AgentInputStateScheduled, later.State, "scheduled input state")
	require.NotNil(t, later.ScheduledFor, "scheduled_for want %v", future)
	require.True(t, later.ScheduledFor.Equal(future), "scheduled_for want %v", future)
	require.Equal(t, 0, f.wakeups(), "wakeups after scheduling")
	replay, err := f.create("later", executionstore.DeliveryModeQueued, &future)
	if err != nil || replay.ID != later.ID || replay.ScheduledFor == nil || !replay.ScheduledFor.Equal(future) {
		t.Fatalf("idempotent replay = %+v, %v; want input %s", replay, err, later.ID)
	}

	due := f.mustCreate("due", executionstore.DeliveryModeQueued, &past)
	result, err := f.store.Execution().ReleaseDueScheduledAgentInputs(f.t.Context(), 100)
	require.NoError(t, err, "release due inputs")
	require.Equal(t, 1, result.Due, "release result = %+v, want one due and released", result)
	require.Equal(t, 1, result.Released, "release result = %+v, want one due and released", result)
	require.Equal(t, "received", f.state(due.ID), "due input state")
	require.Equal(t, "scheduled", f.state(later.ID), "future input state")
	require.Equal(t, 1, f.wakeups(), "wakeups after release")
	again, err := f.store.Execution().ReleaseDueScheduledAgentInputs(f.t.Context(), 100)
	if err != nil || again.Due != 0 || again.Released != 0 {
		t.Fatalf("second release = %+v, %v; want nothing due", again, err)
	}

	page := f.list(10, executionstore.AgentInputQueueCursor{})
	if len(page.Inputs) != 2 || page.Inputs[0].ID != due.ID || page.Inputs[1].ID != later.ID {
		t.Fatalf("backlog = %+v, want released input then scheduled input", page.Inputs)
	}
	require.NotNil(t, page.Inputs[0].ScheduledFor, "released scheduled_for want %v", past)
	require.True(t, page.Inputs[0].ScheduledFor.Equal(past), "released scheduled_for want %v", past)
}

func TestReleaseDueScheduledAgentInputsWalksEveryPage(t *testing.T) {
	t.Parallel()
	f := newScheduledInputFixture(t, "scheduled-pages@example.com")
	var ids []uuid.UUID
	for index, label := range []string{"first", "second", "third"} {
		due := time.Now().Add(-time.Duration(3-index) * time.Minute)
		ids = append(ids, f.mustCreate(label, executionstore.DeliveryModeQueued, &due).ID)
	}

	result, err := f.store.Execution().ReleaseDueScheduledAgentInputs(f.t.Context(), 2)
	require.NoError(t, err, "release due inputs")
	require.Equal(t, 3, result.Due, "release result = %+v, want three due and released", result)
	require.Equal(t, 3, result.Released, "release result = %+v, want three due and released", result)
	for _, id := range ids {
		require.Equal(t, "received", f.state(id), "input %s", id)
	}
}

func TestReleaseDueScheduledAgentInputsSkipsLockedAgent(t *testing.T) {
	t.Parallel()
	f := newScheduledInputFixture(t, "scheduled-locked@example.com")
	past := time.Now().Add(-time.Minute)
	due := f.mustCreate("due", executionstore.DeliveryModeQueued, &past)

	tx, err := f.pool.Begin(f.t.Context())
	require.NoError(t, err, "begin lock holder")
	_, err = tx.Exec(f.t.Context(), `SELECT 1 FROM agents WHERE id = $1 FOR UPDATE`, f.agentID)
	require.NoError(t, err, "lock agent")
	ctx, cancel := context.WithTimeout(f.t.Context(), 10*time.Second)
	defer cancel()
	result, err := f.store.Execution().ReleaseDueScheduledAgentInputs(ctx, 100)
	if err != nil || result.Due != 1 || result.Released != 0 {
		t.Fatalf("release with agent locked = %+v, %v; want one due, none released, no error", result, err)
	}
	require.NoError(t, tx.Rollback(f.t.Context()), "release agent lock")

	result, err = f.store.Execution().ReleaseDueScheduledAgentInputs(f.t.Context(), 100)
	require.NoError(t, err, "release after unlock = %+v", result)
	require.Equal(t, 1, result.Released, "release after unlock = %+v", result)
	require.Equal(t, "received", f.state(due.ID), "due input state")
}

func TestScheduledAgentInputWindowAppliesOnlyToNewInputs(t *testing.T) {
	t.Parallel()
	f := newScheduledInputFixture(t, "scheduled-window@example.com")
	create := func(label string, scheduledFor time.Time) (executionstore.AgentInputRecord, error) {
		input, _, _, err := f.store.Execution().CreateAgentContentInput(f.t.Context(),
			executionstore.CreateAgentContentInputInput{
				ProjectID:          testProjectID,
				AgentID:            f.agentID,
				Actor:              mustOmnaraActorParams(f.t, f.userID),
				ContentBlocks:      json.RawMessage(`[{"type":"text","text":"` + label + `"}]`),
				DeliveryMode:       executionstore.DeliveryModeQueued,
				IdempotencyKey:     "idem-window-" + label,
				SourceScheduledFor: &scheduledFor,
				MaxScheduledDelay:  time.Hour,
			})
		return input, err
	}

	_, err := create("past", time.Now().Add(-time.Minute))
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "past schedule error = %v, want invalid request", err)
	_, err = create("far", time.Now().Add(2*time.Hour))
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "far schedule error = %v, want invalid request", err)
	soon := time.Now().Add(time.Second)
	created, err := create("soon", soon)
	require.NoError(t, err, "create soon input")
	_, err = f.pool.Exec(f.t.Context(),
		`SELECT pg_sleep(greatest(0, extract(epoch FROM $1::timestamptz - clock_timestamp())) + 0.05)`, soon)
	require.NoError(t, err, "wait for the scheduled time to pass")
	replay, err := create("soon", soon)
	require.NoError(t, err, "replay after scheduled time = %+v", replay)
	require.Equal(t, created.ID, replay.ID, "replay after scheduled time = %+v", replay)
}

func TestScheduledAgentInputsListAfterWaitingInputsByDueTime(t *testing.T) {
	t.Parallel()
	f := newScheduledInputFixture(t, "scheduled-list@example.com")
	soon := time.Now().Add(time.Hour)
	later := time.Now().Add(2 * time.Hour)

	scheduledLater := f.mustCreate("scheduled-later", executionstore.DeliveryModeSteering, &later)
	scheduledSoon := f.mustCreate("scheduled-soon", executionstore.DeliveryModeQueued, &soon)
	queued := f.mustCreate("queued", executionstore.DeliveryModeQueued, nil)
	steering := f.mustCreate("steering", executionstore.DeliveryModeSteering, nil)
	require.Equal(t, backlogRankStride, loadAgentInputRank(t, f.t.Context(), f.pool, queued.ID), "queued rank")

	want := []uuid.UUID{steering.ID, queued.ID, scheduledSoon.ID, scheduledLater.ID}
	var got []uuid.UUID
	var cursor executionstore.AgentInputQueueCursor
	for range want {
		page := f.list(1, cursor)
		require.Len(t, page.Inputs, 1, "page length (after %v)", got)
		last := page.Inputs[0]
		got = append(got, last.ID)
		cursor = executionstore.AgentInputQueueCursor{
			Set: true, DeliveryMode: last.DeliveryMode, InputRank: last.InputRank, QueuedAt: last.QueuedAt, ID: last.ID,
		}
		if last.State == executionstore.AgentInputStateScheduled {
			cursor.ScheduledFor = last.ScheduledFor
		}
		require.Equal(t, len(got) < len(want), page.HasMore, "HasMore after %d of %d inputs", len(got), len(want))
	}
	for i := range want {
		require.Equal(t, want[i], got[i], "paginated order = %v, want %v", got, want)
	}
}

func TestScheduledAgentInputCancelAndBacklogChanges(t *testing.T) {
	t.Parallel()
	f := newScheduledInputFixture(t, "scheduled-cancel@example.com")
	future := time.Now().Add(time.Hour)
	scheduled := f.mustCreate("scheduled", executionstore.DeliveryModeQueued, &future)
	queued := f.mustCreate("queued", executionstore.DeliveryModeQueued, nil)

	err := f.store.Execution().MoveQueuedBacklogInput(f.t.Context(), executionstore.MoveQueuedBacklogInputInput{
		ProjectID: testProjectID, AgentID: f.agentID, InputID: scheduled.ID,
		Position: executionstore.MoveQueuedBacklogInputBefore, AnchorInputID: queued.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict,
		"move scheduled input error = %v, want state transition conflict", err)
	err = f.store.Execution().PromoteQueuedInputToSteering(f.t.Context(), executionstore.PromoteQueuedInputToSteeringInput{
		ProjectID: testProjectID, AgentID: f.agentID, InputID: scheduled.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict,
		"promote scheduled input error = %v, want state transition conflict", err)
	_, err = f.pool.Exec(f.t.Context(),
		`UPDATE agent_inputs SET scheduled_for = scheduled_for + interval '1 hour' WHERE id = $1`, scheduled.ID)
	assertPgErrorMessage(t, err, "25006", "agent_input intent and identity are immutable")

	if err := f.store.Execution().CancelQueuedBacklogInput(f.t.Context(), executionstore.CancelQueuedBacklogInputInput{
		ProjectID: testProjectID, AgentID: f.agentID, InputID: scheduled.ID,
	}); err != nil {
		t.Fatalf("cancel scheduled input: %v", err)
	}
	require.Equal(t, "canceled", f.state(scheduled.ID), "canceled scheduled input state")
	page := f.list(10, executionstore.AgentInputQueueCursor{})
	require.Len(t, page.Inputs, 1, "backlog after cancel")
	require.Equal(t, queued.ID, page.Inputs[0].ID, "backlog after cancel")

	_, err = f.create("steering-cancel", executionstore.DeliveryModeSteering, &future)
	require.NoError(t, err, "create scheduled steering input")
	_, _, _, err = f.store.Execution().CreateAgentContentInput(f.t.Context(), executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID, AgentID: f.agentID, Actor: mustOmnaraActorParams(t, f.userID),
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"x"}]`), DeliveryMode: executionstore.DeliveryModeSteering,
		CancelOpenInteractions: true, SourceScheduledFor: &future,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest,
		"scheduled cancel_open_interactions error = %v, want invalid request", err)
}

func TestReleasedScheduledAgentInputsCannotGrowTheBacklogWithoutBound(t *testing.T) {
	t.Parallel()
	f := newScheduledInputFixture(t, "scheduled-outstanding@example.com")
	past := time.Now().Add(-time.Minute)
	outstanding := executionpolicy.MaxPendingAgentContentInputs + executionpolicy.MaxScheduledAgentContentInputs
	for created := 0; created < outstanding; created += executionpolicy.MaxScheduledAgentContentInputs {
		for range executionpolicy.MaxScheduledAgentContentInputs {
			f.mustCreate("outstanding-"+uuid.NewString(), executionstore.DeliveryModeQueued, &past)
		}
		result, err := f.store.Execution().ReleaseDueScheduledAgentInputs(f.t.Context(), 100)
		if err != nil || result.Released != executionpolicy.MaxScheduledAgentContentInputs {
			t.Fatalf("release after %d created = %+v, %v; want a full batch released", created, result, err)
		}
	}
	_, err := f.create("outstanding-overflow", executionstore.DeliveryModeQueued, &past)
	require.ErrorIs(t, err, storeerr.ErrAgentBacklogFull,
		"scheduled input with a full released backlog error = %v, want backlog full", err)
}

func TestScheduledAgentInputsHaveTheirOwnCapacityAndArchiveCancelsThem(t *testing.T) {
	t.Parallel()
	f := newScheduledInputFixture(t, "scheduled-capacity@example.com")
	future := time.Now().Add(time.Hour)
	var first executionstore.AgentInputRecord
	for i := range executionpolicy.MaxScheduledAgentContentInputs {
		input := f.mustCreate("capacity-"+uuid.NewString(), executionstore.DeliveryModeQueued, &future)
		if i == 0 {
			first = input
		}
	}
	if _, err := f.create("still-accepted", executionstore.DeliveryModeQueued, nil); err != nil {
		t.Fatalf("queued input with scheduled inputs at capacity: %v", err)
	}
	_, err := f.create("overflow-scheduled", executionstore.DeliveryModeQueued, &future)
	require.ErrorIs(t, err, storeerr.ErrAgentScheduledInputsFull,
		"scheduled input over capacity error = %v, want scheduled inputs full", err)

	_, _, err = f.store.Execution().ArchiveAgent(f.t.Context(), testProjectID, f.agentID, userPrincipal(f.userID))
	require.NoError(t, err, "archive agent")
	require.Equal(t, "canceled", f.state(first.ID), "scheduled input state after archive")
	var remaining int
	require.NoError(t, f.pool.QueryRow(f.t.Context(),
		`SELECT count(*)::integer FROM agent_inputs WHERE agent_id = $1 AND state = 'scheduled'`, f.agentID,
	).Scan(&remaining), "count scheduled inputs")
	require.Equal(t, 0, remaining, "scheduled inputs after archive")
}
