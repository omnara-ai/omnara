package agentexecution

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type ToolRef struct {
	ID            uuid.UUID
	RuntimeLockID uuid.UUID
}
type ToolOwner struct {
	InteractionID uuid.UUID
	ProcessID     uuid.UUID
	ActionID      uuid.UUID
}
type ToolCompletion struct {
	Prepared               *PreparedContent
	Authorize              bool
	FenceConflictingReplay bool
	ToolRef
	Outcome string
	Content []Content
}
type CompletedTool struct {
	Projection dbsqlc.GetToolCallRow
	ID         uuid.UUID
	ResultID   uuid.UUID
	Event      ExecutionEvent
	Changed    bool
	TimedOut   bool
}

func (h *Handle) tool(ctx context.Context, id uuid.UUID) (executiondb.ReadExecutionToolRow, error) {
	if h.claimTools != nil {
		if row, ok := h.claimTools.rows[id]; ok {
			delete(h.claimTools.rows, id)
			return row, nil
		}
	}
	return executiondb.New().
		ReadExecutionTool(ctx, h.unit.DB(), executiondb.ReadExecutionToolParams{AgentID: h.route.AgentID, ID: id})
}

func (h *Handle) transitionTool(
	ctx context.Context,
	m *executionMutation,
	row executiondb.ReadExecutionToolRow,
	state string,
	owner, fence uuid.UUID,
) error {
	n, err := executiondb.New().
		TransitionExecutionTool(ctx, h.unit.DB(), executiondb.TransitionExecutionToolParams{
			AgentID: h.route.AgentID, ID: row.ID, PreviousState: row.State, PreviousRuntimeID: row.RuntimeLockID,
			NextState: state, NextRuntimeID: storeutil.IDFromNil(owner), FenceID: storeutil.IDFromNil(fence)})
	if err != nil {
		return err
	}
	if n != 1 {
		return storeerr.ErrStateTransitionConflict
	}
	runnable := func(state string) bool {
		return state == "awaiting_authorization" || state == "ready" && (row.Type == "built_in" || row.Type == "mcp")
	}
	if (row.State == "completed") != (state == "completed") || runnable(row.State) != runnable(state) {
		m.changedTools()
	}
	return nil
}

func (h *Handle) AuthorizeTool(ctx context.Context, ref ToolRef) (bool, error) {
	return executeCommand(ctx, h, func(m *executionMutation) (bool, error) {
		if err := h.FenceRuntime(ctx, ref.RuntimeLockID); err != nil {
			return false, err
		}
		row, err := h.tool(ctx, ref.ID)
		if err != nil {
			return false, err
		}
		if row.State == "ready" {
			return false, nil
		}
		if row.State != "awaiting_authorization" {
			return false, storeerr.ErrStateTransitionConflict
		}
		if err = h.readyTool(ctx, m, row, ref.RuntimeLockID, nil); err != nil {
			return false, err
		}
		return true, nil
	})
}

const customToolSentResult = "Sent. This tool does not wait for a result."

func customToolTimedOutResult(seconds int32) string {
	if seconds == 1 {
		return "No result was submitted within 1 second."
	}
	return fmt.Sprintf("No result was submitted within %d seconds.", seconds)
}

func (h *Handle) readyTool(
	ctx context.Context,
	m *executionMutation,
	row executiondb.ReadExecutionToolRow,
	fence uuid.UUID,
	interaction *notifications.AgentInteractionUpdate,
) error {
	if err := h.transitionTool(ctx, m, row, "ready", uuid.Nil, fence); err != nil {
		return err
	}
	h.readyToolUpdate(row, interaction)
	if row.Type != "custom" || row.TimeoutSeconds == nil || *row.TimeoutSeconds != 0 {
		return nil
	}
	row.State = "ready"
	_, err := h.completeTool(ctx, m, row, "succeeded", []Content{{Kind: "text", Text: customToolSentResult}}, fence, nil)
	return err
}

func (h *Handle) readyToolUpdate(
	row executiondb.ReadExecutionToolRow,
	interaction *notifications.AgentInteractionUpdate,
) {
	if row.Type == "custom" {
		h.unit.Notifications().AddReadyCustomToolCallUpdate(h.route.AgentID, row.ID, uuid.Nil, row.Name, row.Input,
			interaction)
		return
	}
	h.unit.Notifications().AddToolCallUpdate(h.route.AgentID, row.ID, "ready", interaction)
}

func (h *Handle) RunTool(ctx context.Context, ref ToolRef) (bool, error) {
	return executeCommand(ctx, h, func(m *executionMutation) (bool, error) {
		if err := h.FenceRuntime(ctx, ref.RuntimeLockID); err != nil {
			return false, err
		}
		row, err := h.tool(ctx, ref.ID)
		if err != nil {
			return false, err
		}
		if row.State == "running" {
			return false, storeerr.ErrToolCallInProgress
		}
		if row.State != "ready" || row.Type == "custom" {
			return false, storeerr.ErrStateTransitionConflict
		}
		if err = h.transitionTool(ctx, m, row, "running", ref.RuntimeLockID, ref.RuntimeLockID); err != nil {
			return false, err
		}
		h.unit.Notifications().AddToolCallUpdate(h.route.AgentID, row.ID, "running", nil)
		return true, nil
	})
}

func (h *Handle) RequeueTool(ctx context.Context, ref ToolRef) (bool, error) {
	return executeCommand(ctx, h, func(m *executionMutation) (bool, error) {
		if err := h.FenceRuntime(ctx, ref.RuntimeLockID); err != nil {
			return false, err
		}
		row, err := h.tool(ctx, ref.ID)
		if err != nil {
			return false, err
		}
		if row.State == "ready" {
			return false, nil
		}
		if row.State != "running" || storeutil.ValueOrZero(row.RuntimeLockID) != ref.RuntimeLockID {
			return false, storeerr.ErrStateTransitionConflict
		}
		if err = h.transitionTool(ctx, m, row, "ready", uuid.Nil, ref.RuntimeLockID); err != nil {
			return false, err
		}
		h.unit.Notifications().AddToolCallUpdate(h.route.AgentID, row.ID, "ready", nil)
		return true, nil
	})
}

func (h *Handle) WaitForTool(ctx context.Context, ref ToolRef, owner ToolOwner) (bool, error) {
	return executeCommand(ctx, h, func(m *executionMutation) (bool, error) {
		owners := 0
		for _, id := range []uuid.UUID{owner.InteractionID, owner.ProcessID, owner.ActionID} {
			if id != uuid.Nil {
				owners++
			}
		}
		if owners != 1 {
			return false, storeerr.ErrInvalidToolCallDisposition
		}

		if err := h.FenceRuntime(ctx, ref.RuntimeLockID); err != nil {
			return false, err
		}
		row, err := h.tool(ctx, ref.ID)
		if err != nil {
			return false, err
		}
		durable, err := executiondb.New().
			ExecutionToolOwner(ctx, h.unit.DB(), executiondb.ExecutionToolOwnerParams{
				AgentID: h.route.AgentID, ToolID: row.ID, InteractionID: storeutil.IDFromNil(owner.InteractionID),
				ProcessID: storeutil.IDFromNil(owner.ProcessID), ActionID: storeutil.IDFromNil(owner.ActionID)})
		if err != nil {
			return false, err
		}
		if row.Type != "built_in" || !durable.Question && !durable.Process && !durable.Action {
			return false, storeerr.ErrInvalidToolCallDisposition
		}
		if row.State == "waiting" {
			return false, nil
		}
		if row.State != "ready" || row.Type != "built_in" {
			return false, storeerr.ErrStateTransitionConflict
		}
		if err = h.transitionTool(ctx, m, row, "waiting", uuid.Nil, ref.RuntimeLockID); err != nil {
			return false, err
		}
		h.unit.Notifications().AddToolCallUpdate(h.route.AgentID, row.ID, "waiting", nil)
		return true, nil
	})
}

func (h *Handle) CompleteTool(ctx context.Context, input ToolCompletion) (CompletedTool, error) {
	return executeCommand(ctx, h, func(m *executionMutation) (CompletedTool, error) {
		row, err := h.tool(ctx, input.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return CompletedTool{}, storeerr.ErrNotFound
		}
		if err != nil {
			return CompletedTool{}, err
		}
		// A full claimed batch holds the agent lock and created this runtime
		// in the same transaction. CompleteExecutionTool fences every write
		// against cancellation and the database clock, including later tools.
		claimed := h.claimTools != nil && input.RuntimeLockID != uuid.Nil && h.lockedRuntimeID == input.RuntimeLockID
		if !claimed && row.State != "completed" {
			if err := h.FenceRuntime(ctx, input.RuntimeLockID); err != nil {
				return CompletedTool{}, err
			}
		}
		switch {
		case input.Authorize && row.State == "awaiting_authorization" && row.Type != "custom":
			// Authorization and completion commit together. Publish both updates,
			// but transition the locked row directly from its original state.
			h.unit.Notifications().AddToolCallUpdate(h.route.AgentID, row.ID, "ready", nil)
		case row.State == "completed",
			row.State == "ready" && row.Type != "custom",
			row.State == "running" && storeutil.ValueOrZero(row.RuntimeLockID) == input.RuntimeLockID,
			row.State == "awaiting_authorization" && !input.Authorize && input.Outcome != "succeeded",
			row.State == "awaiting_permission" && input.Outcome != "succeeded":
		default:
			return CompletedTool{}, storeerr.ErrStateTransitionConflict
		}
		completed, err := h.completeTool(ctx, m, row, input.Outcome, input.Content, input.RuntimeLockID, nil, input.Prepared)
		// A lease can expire before the write, even with the row locked.
		// Only a matching replay may succeed after the runtime has gone.
		if errors.Is(err, storeerr.ErrStateTransitionConflict) ||
			input.FenceConflictingReplay && errors.Is(err, storeerr.ErrIdempotencyConflict) {
			if fenceErr := h.FenceRuntime(ctx, input.RuntimeLockID); fenceErr != nil {
				if errors.Is(fenceErr, storeerr.ErrRuntimeLockInactive) {
					return CompletedTool{}, fenceErr
				}
				return CompletedTool{}, errors.Join(err, fenceErr)
			}
		}
		return completed, err
	})
}

func (h *Handle) CompleteCustomTool(
	ctx context.Context,
	id uuid.UUID,
	outcome string,
	content []Content,
) (result CompletedTool, err error) {
	if _, err := h.Route(); err != nil {
		return CompletedTool{}, err
	}
	defer h.unit.abortOnCommandError(&err)
	row, err := h.tool(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return CompletedTool{}, storeerr.ErrNotFound
	}
	if err != nil {
		return CompletedTool{}, err
	}
	if row.Type == "custom" && row.State == "completed" {
		return CompletedTool{}, storeerr.ErrToolCallCompleted
	}
	return executeCommand(ctx, h, func(m *executionMutation) (CompletedTool, error) {
		if row.Type != "custom" || row.State != "ready" || (outcome != "succeeded" && outcome != "failed") {
			return CompletedTool{}, storeerr.ErrStateTransitionConflict
		}
		if customToolTimedOut(row) {
			completed, err := h.timeOutCustomTool(ctx, m, row)
			completed.TimedOut = true
			return completed, err
		}
		return h.completeTool(ctx, m, row, outcome, content, uuid.Nil, nil)
	})
}

func (h *Handle) ExpireCustomTool(ctx context.Context, id uuid.UUID) (bool, error) {
	return executeCommand(ctx, h, func(m *executionMutation) (bool, error) {
		row, err := h.tool(ctx, id)
		if err != nil {
			return false, err
		}
		if row.Type != "custom" || row.State != "ready" || !customToolTimedOut(row) {
			return false, nil
		}
		_, err = h.timeOutCustomTool(ctx, m, row)
		return err == nil, err
	})
}

func customToolTimedOut(row executiondb.ReadExecutionToolRow) bool {
	return row.Expired && row.TimeoutSeconds != nil
}

func (h *Handle) timeOutCustomTool(
	ctx context.Context,
	m *executionMutation,
	row executiondb.ReadExecutionToolRow,
) (CompletedTool, error) {
	return h.completeTool(ctx, m, row, "failed",
		[]Content{{Kind: "text", Text: customToolTimedOutResult(*row.TimeoutSeconds)}}, uuid.Nil, nil)
}

func (h *Handle) completeTool(
	ctx context.Context,
	m *executionMutation,
	row executiondb.ReadExecutionToolRow,
	outcome string,
	content []Content,
	fence uuid.UUID,
	interaction *notifications.AgentInteractionUpdate,
	prepared ...*PreparedContent,
) (CompletedTool, error) {
	switch outcome {
	case "succeeded", "failed", "denied", "canceled":
	default:
		return CompletedTool{}, errors.New("invalid tool outcome")
	}
	for _, part := range content {
		if part.Kind != "text" && part.Kind != "structured_data" && part.Kind != "artifact" {
			return CompletedTool{}, errors.New("invalid tool result content")
		}
	}
	if row.State == "completed" {
		if storeutil.ValueOrZero(row.Outcome) != outcome || row.ResultID == nil || row.ResultEventID == nil {
			return CompletedTool{}, storeerr.ErrIdempotencyConflict
		}
		return CompletedTool{
			ID:       row.ID,
			ResultID: *row.ResultID,
			Event: ExecutionEvent{ID: *row.ResultEventID, TurnID: row.TurnID,
				EventBoundary: EventBoundary{
					Sequence: storeutil.ValueOrZero(row.ResultSequence),
					Time:     storeutil.ValueOrZero(row.CompletedAt),
				}},
		}, nil
	}
	id, err := uuid.NewV7()
	if err != nil {
		return CompletedTool{}, err
	}
	var blocks PreparedContent
	if len(prepared) > 0 && prepared[0] != nil {
		blocks = *prepared[0]
	} else {
		blocks, err = PrepareContent("tool_call_result", content)
	}
	if err != nil {
		return CompletedTool{}, err
	}
	batch := newPipeline(h.unit.DB())
	queueToolCompletion(ctx, batch, executiondb.CompleteExecutionToolParams{
		AgentID: h.route.AgentID, ToolID: row.ID, PreviousState: row.State, PreviousRuntimeID: row.RuntimeLockID,
		FenceID: storeutil.IDFromNil(fence), ResultID: id, Outcome: outcome,
	})
	admitted := ExecutionEvent{ID: uuid.New(), TurnID: row.TurnID}
	h.queueResultEvent(ctx, batch, &admitted, blocks, executiondb.QueueExecutionEventParams{
		Kind: "tool_result", ResultID: &id,
		IdempotencyKey: storeutil.TextFromEmpty("tool-call-result-authority:" + row.ID.String()),
	})
	if h.claimTools == nil || len(h.claimTools.rows) == 0 {
		h.queueAdvanceTurn(ctx, batch, admitted, false)
		if h.claimTools != nil {
			// Fence the successor only after the last result has its event.
			// Keep the observation scoped to this batch, under the agent lock.
			h.claimTools.boundary = h.queueModelFence(ctx, batch, fence)
		}
	}
	var closed []executiondb.CloseExecutionToolInteractionsRow
	h.queueCloseToolInteractions(ctx, batch, row.ID, &closed)
	if err := batch.send(ctx); err != nil {
		// A missed fence also leaves the following event without a payload.
		// Report the ownership conflict that caused the batch to fail.
		if errors.Is(err, storeerr.ErrStateTransitionConflict) {
			return CompletedTool{}, storeerr.ErrStateTransitionConflict
		}
		return CompletedTool{}, err
	}
	m.changedTools()
	for _, i := range closed {
		interaction = &notifications.AgentInteractionUpdate{
			ID:              i.ID,
			InteractionKind: i.InteractionKind,
			State:           i.State,
		}
	}
	// A claimed batch updates the loaded selection in place. Other paths
	// can reuse the tool row when a later command needs a fresh snapshot.
	if h.claimTools == nil && row.ModelOutputID == m.head.PendingToolOutputID {
		m.knownContexts = []executiondb.LoadExecutionContextsRow{{ID: row.ContextID, AgentID: row.AgentID,
			TurnID: row.TurnID, OperationKind: row.OperationKind, AttemptNumber: row.AttemptNumber,
			InputEventSequence: row.InputEventSequence, SourceEventSequenceEnd: row.SourceEventSequenceEnd,
			State: row.ContextState, RecoveryKind: row.RecoveryKind, RetryAt: row.RetryAt,
			OpeningInputIds: row.OpeningInputIds, OpeningEventSequence: row.OpeningEventSequence,
			OutputID: &row.ModelOutputID, OutputStopReason: &row.StopReason, OutputEventID: &row.SourceEventID,
			OutputSequence: &row.SourceSequence, OutputCreatedAt: &row.OutputCreatedAt}}
	}
	if h.claimTools != nil {
		h.claimTools.completed = append(h.claimTools.completed, CompletedTool{ID: row.ID, ResultID: id,
			Event: admitted, Changed: true})
	}
	h.unit.Notifications().AddToolCallUpdate(h.route.AgentID, row.ID, "completed", interaction)
	return CompletedTool{ID: row.ID, ResultID: id, Event: admitted, Changed: true,
		Projection: dbsqlc.GetToolCallRow{
			ID: row.ID, ProjectID: h.route.ProjectID, AgentID: h.route.AgentID, TurnID: row.TurnID,
			SourceEventID: row.SourceEventID, ModelCallContextID: row.ContextID, ProviderCallID: row.ProviderCallID,
			Name: row.Name, Caller: "model", TimeoutSeconds: row.TimeoutSeconds,
			Input: row.Input, Type: row.Type, CreatedAt: row.CreatedAt, State: "completed", Outcome: outcome,
			CompletedAt: &admitted.Time},
	}, nil
}

type ToolDispatch uint8

const (
	ToolDispatchReady ToolDispatch = iota + 1
	ToolDispatchWaiting
	ToolDispatchCompleted
)

func (h *Handle) DispatchTool(ctx context.Context, ref ToolRef, acceptExisting, authorize bool) (ToolDispatch, error) {
	state, stateErr := executiondb.New().ReadExecutionToolDispatch(
		ctx, h.unit.DB(), executiondb.ReadExecutionToolDispatchParams{AgentID: h.route.AgentID, ID: ref.ID},
	)
	if stateErr != nil && !errors.Is(stateErr, pgx.ErrNoRows) {
		return 0, stateErr
	}
	if acceptExisting && state == "completed" {
		return ToolDispatchCompleted, nil
	}
	if acceptExisting && state == "waiting" {
		return ToolDispatchWaiting, nil
	}
	if authorize && state == "awaiting_authorization" {
		if _, err := h.AuthorizeTool(ctx, ref); err != nil {
			return 0, err
		}
		state = "ready"
	}
	if err := h.unit.LockAgentRefs(ctx,
		[]lifecyclelock.AgentRef{{ProjectID: h.route.ProjectID, AgentID: h.route.AgentID}},
		&RuntimeAuthority{AgentID: h.route.AgentID, RuntimeLockID: ref.RuntimeLockID},
	); err != nil {
		return 0, err
	}
	if stateErr != nil {
		return 0, stateErr
	}
	switch state {
	case "ready":
		return ToolDispatchReady, nil
	case "running":
		return 0, storeerr.ErrToolCallInProgress
	}
	return 0, storeerr.ErrIdempotencyConflict
}

func (h *Handle) FinishToolBatch(ctx context.Context, runtimeID, outputID uuid.UUID) (bool, bool, error) {
	type result struct{ finished, transferred bool }
	r, err := executeCommand(ctx, h, func(m *executionMutation) (result, error) {
		if err := h.FenceRuntime(ctx, runtimeID); err != nil {
			return result{}, err
		}
		ownership, err := executiondb.New().ExecutionToolBatchOwnership(
			ctx, h.unit.DB(), executiondb.ExecutionToolBatchOwnershipParams{
				AgentID: h.route.AgentID, OutputID: &outputID,
			},
		)
		if err != nil {
			return result{}, err
		}
		if !ownership.Present || ownership.Retained || ownership.ModelStarted {
			return result{}, nil
		}
		if m.head.PendingToolOutputID != outputID {
			return result{}, storeerr.ErrStateTransitionConflict
		}
		if err := h.finishRuntime(ctx, m, runtimeID); err != nil {
			return result{}, err
		}
		return result{true, ownership.Transferred}, nil
	})
	return r.finished, r.transferred, err
}

func (h *Handle) ResolveToolBatch(ctx context.Context, runtimeID, outputID uuid.UUID) (bool, bool, error) {
	q := executiondb.New()
	ownership, err := q.ExecutionToolBatchOwnership(ctx, h.unit.DB(), executiondb.ExecutionToolBatchOwnershipParams{
		AgentID: h.route.AgentID, OutputID: &outputID,
	})
	if err != nil || !ownership.Present || ownership.Retained {
		return false, false, err
	}
	// A successor model may already own this lease. A replay must never
	// release it. Otherwise cancellation can finish the last tool and still
	// leave the original worker responsible for cleanup.
	if !ownership.ModelStarted {
		_, err := q.ReadExecutionRuntime(ctx, h.unit.DB(), executiondb.ReadExecutionRuntimeParams{
			AgentID: h.route.AgentID, ID: &runtimeID,
		})
		if !errors.Is(err, pgx.ErrNoRows) {
			return false, false, err
		}
	}
	return true, ownership.Transferred, nil
}

func (h *Handle) queueCloseToolInteractions(ctx context.Context, batch *pipeline, toolID uuid.UUID,
	closed *[]executiondb.CloseExecutionToolInteractionsRow) {
	interactions := executiondb.New().CloseExecutionToolInteractions(ctx, batch,
		[]executiondb.CloseExecutionToolInteractionsParams{{
			AgentID: h.route.AgentID, ToolID: toolID,
		}})

	queueLists(batch, interactions, func(_ int, rows []executiondb.CloseExecutionToolInteractionsRow) error {
		*closed = rows
		return nil
	})
}
