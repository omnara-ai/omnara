package agentexecution

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

// The output and its event have client-assigned IDs. Dependent writes can use
// those IDs in the same batch, but the event boundary is valid only after read.
func (h *Handle) queueOutput(ctx context.Context, batch *pipeline, id uuid.UUID,
	input AcceptOutputInput, replay *json.RawMessage) {
	q := executiondb.New()
	output := q.QueueExecutionOutput(ctx, batch, []executiondb.QueueExecutionOutputParams{{
		ID: id, AgentID: h.route.AgentID, ContextID: input.ContextID, ServedModel: input.Response.ServedProviderModelSlug,
		StopReason: string(input.Response.Normalized.StopReason), Replay: replay,
	}})
	queueRows(batch, output, func(_ int, row executiondb.QueueExecutionOutputRow) error {
		if row.ID != id {
			return ErrInvalidState
		}
		return nil
	})
}

func queueToolCompletion(ctx context.Context, batch *pipeline, params executiondb.CompleteExecutionToolParams) {
	rows := executiondb.New().CompleteExecutionTool(ctx, batch, []executiondb.CompleteExecutionToolParams{params})
	queueRowsOr(batch, rows, storeerr.ErrStateTransitionConflict, func(_ int, id uuid.UUID) error {
		if id != params.ResultID {
			return ErrInvalidState
		}
		return nil
	})
}

func (h *Handle) queueResultEvent(ctx context.Context, batch *pipeline, event *ExecutionEvent,
	parts PreparedContent, params executiondb.QueueExecutionEventParams) {
	params.Parts = parts.data
	params.ID, params.TurnID = event.ID, event.TurnID
	params.ProjectID, params.AgentID = h.route.ProjectID, h.route.AgentID
	appended := executiondb.New().QueueExecutionEvent(ctx, batch, []executiondb.QueueExecutionEventParams{params})
	queueRows(batch, appended, func(_ int, row executiondb.QueueExecutionEventRow) error {
		if row.ID != event.ID || row.BlockCount != parts.count {
			return ErrInvalidState
		}
		event.EventBoundary = EventBoundary{Sequence: row.Sequence, Time: row.CreatedAt}
		h.unit.Notifications().AddAgentEvent(h.route.AgentID, event.Sequence, params.Kind)
		return nil
	})
}

func (h *Handle) queueOutputSuccess(ctx context.Context, batch *pipeline,
	source executiondb.ReadExecutionAttemptRow, evidence ModelEvidence) error {
	args, err := evidenceParams(evidence)
	if err != nil {
		return err
	}
	args.EffectiveCost, args.EffectiveCostKind = h.costColumns(ctx, source, evidence)
	args.AgentID = h.route.AgentID
	args.ID = source.ID
	args.RuntimeID = source.RuntimeLockID
	args.State = "succeeded"
	args.ErrorDetails = json.RawMessage(`{}`)
	writes := executiondb.New().FinishExecutionAttempt(ctx, batch,
		[]executiondb.FinishExecutionAttemptParams{args})
	queueRowsOr(batch, writes, storeerr.ErrRuntimeLockInactive, func(_ int, n int64) error {
		if n != 1 {
			return storeerr.ErrRuntimeLockInactive
		}
		return nil
	})
	return nil
}

func (h *Handle) queueOutputRelease(ctx context.Context, batch *pipeline, id uuid.UUID) error {
	if id == uuid.Nil || h.lockedRuntimeID != id {
		return storeerr.ErrRuntimeLockInactive
	}
	writes := executiondb.New().QueueExecutionRelease(ctx, batch,
		[]executiondb.QueueExecutionReleaseParams{{AgentID: h.route.AgentID, ID: id}})
	queueRowsOr(batch, writes, storeerr.ErrRuntimeLockInactive, func(_ int, released uuid.UUID) error {
		if released != id {
			return storeerr.ErrRuntimeLockInactive
		}
		return nil
	})
	return nil
}
