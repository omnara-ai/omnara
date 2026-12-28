package agentexecution

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

// The output and its event have client-assigned IDs. Dependent writes can use
// those IDs in the same batch, but the event boundary is valid only after read.
func (h *Handle) queueOutput(ctx context.Context, batch *factsBatch, id uuid.UUID,
	input AcceptOutputInput, replay *json.RawMessage) {
	q := executiondb.New()
	output := q.QueueExecutionOutput(ctx, batch, []executiondb.QueueExecutionOutputParams{{
		ID: id, AgentID: h.route.AgentID, ContextID: input.ContextID, ServedModel: input.Response.ServedProviderModelSlug,
		StopReason: string(input.Response.Normalized.StopReason), Replay: replay,
	}})
	batch.readers = append(batch.readers, func() {
		output.QueryRow(func(_ int, row executiondb.QueueExecutionOutputRow, err error) {
			if err == nil && row.ID != id {
				err = ErrInvalidState
			}
			batch.err = errors.Join(batch.err, err)
		})
		batch.err = errors.Join(batch.err, output.Close())
	})
}

func queueToolCompletion(ctx context.Context, batch *factsBatch, params executiondb.CompleteExecutionToolParams) {
	rows := executiondb.New().CompleteExecutionTool(ctx, batch, []executiondb.CompleteExecutionToolParams{params})
	batch.readers = append(batch.readers, func() {
		rows.QueryRow(func(_ int, id uuid.UUID, err error) {
			if errors.Is(err, pgx.ErrNoRows) {
				err = storeerr.ErrStateTransitionConflict
			} else if err == nil && id != params.ResultID {
				err = ErrInvalidState
			}
			batch.err = errors.Join(batch.err, err)
		})
		batch.err = errors.Join(batch.err, rows.Close())
	})
}

func (h *Handle) queueResultEvent(ctx context.Context, batch *factsBatch, event *ExecutionEvent,
	parts PreparedContent, params executiondb.QueueExecutionEventParams) {
	params.Parts = parts.data
	params.ID, params.TurnID = event.ID, event.TurnID
	params.ProjectID, params.AgentID = h.route.ProjectID, h.route.AgentID
	appended := executiondb.New().QueueExecutionEvent(ctx, batch, []executiondb.QueueExecutionEventParams{params})
	batch.readers = append(batch.readers, func() {
		appended.QueryRow(func(_ int, row executiondb.QueueExecutionEventRow, err error) {
			if err == nil && (row.ID != event.ID || row.BlockCount != parts.count) {
				err = ErrInvalidState
			}
			event.EventBoundary = EventBoundary{Sequence: row.Sequence, Time: row.CreatedAt}
			batch.err = errors.Join(batch.err, err)
		})
		batch.err = errors.Join(batch.err, appended.Close())
		if batch.err == nil {
			h.unit.Notifications().AddAgentEvent(h.route.AgentID, event.Sequence, params.Kind)
		}
	})
}

func (h *Handle) queueOutputSuccess(ctx context.Context, batch *factsBatch,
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
	batch.readers = append(batch.readers, func() {
		writes.QueryRow(func(_ int, n int64, err error) {
			if errors.Is(err, pgx.ErrNoRows) || err == nil && n != 1 {
				err = storeerr.ErrRuntimeLockInactive
			}
			batch.err = errors.Join(batch.err, err)
		})
		batch.err = errors.Join(batch.err, writes.Close())
	})
	return nil
}

func (h *Handle) queueOutputRelease(ctx context.Context, batch *factsBatch, id uuid.UUID) error {
	if id == uuid.Nil || h.lockedRuntimeID != id {
		return storeerr.ErrRuntimeLockInactive
	}
	writes := executiondb.New().QueueExecutionRelease(ctx, batch,
		[]executiondb.QueueExecutionReleaseParams{{AgentID: h.route.AgentID, ID: id}})
	batch.readers = append(batch.readers, func() {
		writes.QueryRow(func(_ int, released uuid.UUID, err error) {
			if errors.Is(err, pgx.ErrNoRows) || err == nil && released != id {
				err = storeerr.ErrRuntimeLockInactive
			}
			batch.err = errors.Join(batch.err, err)
		})
		batch.err = errors.Join(batch.err, writes.Close())
	})
	return nil
}
