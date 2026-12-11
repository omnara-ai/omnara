package agentexecution

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type ReceiveContentInput struct {
	capacityExempt       bool
	SkipIdempotencyCheck bool
	SkipCapacityCheck    bool
	ActorID              uuid.UUID
	IntegrationTargetID  uuid.UUID
	DeliveryMode         string
	IdempotencyScope     string
	IdempotencyKey       string
	Metadata             json.RawMessage
	Content              []Content
	SourceScheduledFor   *time.Time
	SourceLinkKind       string
	SourceToolCallID     uuid.UUID
	SourceModelOutputID  uuid.UUID
	// TraceParent is the normalized W3C traceparent of the request that sent
	// the input.
	TraceParent string
}

type ReceivedContent struct {
	ID uuid.UUID
}

type AdmittedContent struct {
	ActorID             uuid.UUID
	ID                  uuid.UUID
	IntegrationTargetID uuid.UUID
	Event               ExecutionEvent
}

type InputAdmission struct {
	TurnID uuid.UUID
	Inputs []AdmittedContent
}

func (h *Handle) CheckContentCapacity(ctx context.Context, scheduled bool) error {
	if _, err := h.Route(); err != nil {
		return err
	}
	return h.checkContentCapacity(ctx, scheduled)
}

func (h *Handle) checkContentCapacity(ctx context.Context, scheduled bool) error {
	q := executiondb.New()
	if scheduled {
		scheduledCount, err := q.CountScheduledExecutionContent(ctx, h.unit.DB(),
			executiondb.CountScheduledExecutionContentParams{
				AgentID: h.route.AgentID, Capacity: executionpolicy.MaxScheduledAgentContentInputs,
			})
		if err != nil {
			return err
		}
		if scheduledCount >= executionpolicy.MaxScheduledAgentContentInputs {
			return storeerr.ErrAgentScheduledInputsFull
		}
		// Released inputs free their scheduled slot, so bound what they can pile up as pending.
		outstanding := int64(executionpolicy.MaxPendingAgentContentInputs + executionpolicy.MaxScheduledAgentContentInputs)
		pending, err := q.CountPendingExecutionContent(ctx, h.unit.DB(), executiondb.CountPendingExecutionContentParams{
			AgentID: h.route.AgentID, Capacity: outstanding,
		})
		if err != nil {
			return err
		}
		if pending+scheduledCount >= outstanding {
			return storeerr.ErrAgentBacklogFull
		}
		return nil
	}
	pending, err := q.CountPendingExecutionContent(ctx, h.unit.DB(), executiondb.CountPendingExecutionContentParams{
		AgentID: h.route.AgentID, Capacity: executionpolicy.MaxPendingAgentContentInputs,
	})
	if err != nil {
		return err
	}
	if pending >= executionpolicy.MaxPendingAgentContentInputs {
		return storeerr.ErrAgentBacklogFull
	}
	return nil
}

func (h *Handle) ReceiveContent(ctx context.Context, input ReceiveContentInput) (result ReceivedContent, err error) {
	if _, err = h.Route(); err != nil {
		return ReceivedContent{}, err
	}
	defer func() {
		if err != nil {
			h.unit.aborted = true
		}
	}()
	q := executiondb.New()
	if input.IdempotencyKey != "" {
		if input.IdempotencyScope == "" {
			return ReceivedContent{}, errors.New("input idempotency key requires a scope")
		}
		if !input.SkipIdempotencyCheck {
			id, findErr := q.FindExecutionInput(ctx, h.unit.DB(), executiondb.FindExecutionInputParams{
				ProjectID: h.route.ProjectID,
				AgentID:   h.route.AgentID,
				Scope:     input.IdempotencyScope,
				Key:       input.IdempotencyKey,
			})
			if findErr == nil {
				return ReceivedContent{ID: id}, nil
			}
			if !errors.Is(findErr, pgx.ErrNoRows) {
				return ReceivedContent{}, findErr
			}
		}
	}
	if input.DeliveryMode != "queued" && input.DeliveryMode != "steering" {
		return ReceivedContent{}, errors.New("invalid content delivery mode")
	}
	for _, part := range input.Content {
		if part.Kind != "text" && part.Kind != "artifact" && part.Kind != "structured_data" {
			return ReceivedContent{}, errors.New("invalid input content")
		}
	}
	metadata, err := objectJSON(input.Metadata)
	if err != nil {
		return ReceivedContent{}, err
	}
	if !input.SkipCapacityCheck && (input.SourceScheduledFor != nil || !input.capacityExempt) {
		if err = h.checkContentCapacity(ctx, input.SourceScheduledFor != nil); err != nil {
			return ReceivedContent{}, err
		}
	}
	m, err := h.executionMutation(ctx)
	if err != nil {
		return ReceivedContent{}, err
	}
	row, err := q.ReceiveExecutionInput(ctx, h.unit.DB(), executiondb.ReceiveExecutionInputParams{
		ID: uuid.New(), AgentID: h.route.AgentID, ProjectID: h.route.ProjectID, ActorID: storeutil.IDFromNil(input.ActorID),
		TargetID: storeutil.IDFromNil(
			input.IntegrationTargetID,
		), Mode: input.DeliveryMode, Kind: "content", Metadata: metadata,
		Scope: storeutil.TextFromEmpty(input.IdempotencyScope), Key: storeutil.TextFromEmpty(input.IdempotencyKey),
		ScheduledFor:        input.SourceScheduledFor,
		SourceLinkKind:      storeutil.TextFromEmpty(input.SourceLinkKind),
		SourceToolCallID:    storeutil.IDFromNil(input.SourceToolCallID),
		SourceModelOutputID: storeutil.IDFromNil(input.SourceModelOutputID),
		TraceParent:         storeutil.TextFromEmpty(input.TraceParent)})
	if err != nil {
		return ReceivedContent{}, err
	}
	if err = h.writeContent(ctx, "agent_input", row.ID, input.Content); err != nil {
		return ReceivedContent{}, err
	}
	if input.SourceScheduledFor != nil {
		return ReceivedContent{ID: row.ID}, nil
	}
	if m.loaded != nil {
		m.loaded.databaseNow = row.QueuedAt
		if input.DeliveryMode == "steering" {
			m.loaded.View.Inputs.Steering = true
		} else {
			m.loaded.View.Inputs.Queued = true
		}
		if err = m.updated(*m.loaded); err != nil {
			return ReceivedContent{}, err
		}
	} else {
		m.changed()
	}
	return ReceivedContent{ID: row.ID}, nil
}

func (h *Handle) ReleaseScheduledContent(ctx context.Context, id uuid.UUID) (bool, error) {
	return executeCommand(ctx, h, func(m *executionMutation) (bool, error) {
		row, err := executiondb.New().ReleaseScheduledExecutionInput(ctx, h.unit.DB(),
			executiondb.ReleaseScheduledExecutionInputParams{AgentID: h.route.AgentID, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if m.loaded == nil {
			m.changed()
			return true, nil
		}
		m.loaded.databaseNow = row.ReleasedAt
		if row.DeliveryMode == "steering" {
			m.loaded.View.Inputs.Steering = true
		} else {
			m.loaded.View.Inputs.Queued = true
		}
		return true, m.updated(*m.loaded)
	})
}

func (h *Handle) admitInputs(
	ctx context.Context,
	m *executionMutation,
	kind AdmissionKind,
) (InputAdmission, error) {
	q := executiondb.New()
	mode := "steering"
	var limit *int64
	if kind == AdmitOneQueued {
		mode = "queued"
		limit = new(int64(1))
	}
	rows, err := q.SelectExecutionAdmission(ctx, h.unit.DB(), executiondb.SelectExecutionAdmissionParams{
		AgentID: h.route.AgentID, Mode: mode, RowLimit: limit,
	})
	if err != nil {
		return InputAdmission{}, err
	}
	result := InputAdmission{TurnID: uuid.New()}
	for _, row := range rows {
		event, err := h.appendEvent(ctx, result.TurnID, "agent_input", row.ID, uuid.Nil, uuid.Nil, true)
		if err != nil {
			return InputAdmission{}, err
		}
		n, err := q.ResolveExecutionInput(ctx, h.unit.DB(), executiondb.ResolveExecutionInputParams{
			AgentID: h.route.AgentID, ID: row.ID, EventID: &event.ID})
		if err != nil {
			return InputAdmission{}, err
		}
		if n != 1 {
			return InputAdmission{}, storeerr.ErrStateTransitionConflict
		}
		result.Inputs = append(
			result.Inputs,
			AdmittedContent{
				ID:                  row.ID,
				ActorID:             storeutil.ValueOrZero(row.ActorID),
				IntegrationTargetID: storeutil.ValueOrZero(row.IntegrationTargetID),
				Event:               event,
			},
		)
	}
	if len(result.Inputs) == 0 {
		return InputAdmission{}, nil
	}
	last := result.Inputs[len(result.Inputs)-1].Event
	if err := q.OpenExecutionTurn(ctx, h.unit.DB(), executiondb.OpenExecutionTurnParams{
		AgentID: h.route.AgentID, ID: result.TurnID, EventID: last.ID}); err != nil {
		return InputAdmission{}, err
	}
	loaded := m.loaded
	h.exportReplacedTurn(m)
	m.openTurn(result.TurnID)
	if loaded == nil {
		return result, nil
	}
	opening, err := q.CaptureExecutionOpening(ctx, h.unit.DB(), executiondb.CaptureExecutionOpeningParams{
		AgentID: h.route.AgentID, ProjectID: h.route.ProjectID, TurnID: result.TurnID,
		Watermark: last.Sequence, StopSequence: m.head.StopSequence,
	})
	if err != nil {
		return InputAdmission{}, err
	}
	if len(opening) == 0 {
		return InputAdmission{}, ErrInvalidState
	}
	first := result.Inputs[0].Event
	turn := &Turn{ID: result.TurnID, FirstOpeningSequence: first.Sequence, LastOpeningSequence: last.Sequence,
		FirstContentSequence: first.Sequence, LatestSemantic: last.EventBoundary,
		InitialOpening: Opening{EventSequence: opening[0].Sequence}, InitialReadyAt: opening[0].CreatedAt}
	for _, row := range opening {
		turn.InitialOpening.InputIDs = append(turn.InitialOpening.InputIDs, row.ID)
	}
	loaded.View = ExecutionView{AgentID: h.route.AgentID, State: loaded.View.State, Turn: turn}
	loaded.View.Inputs = InputAvailability{
		Steering: storeutil.ValueOrZero(rows[0].RemainingSteering), Queued: rows[0].RemainingQueued,
	}
	loaded.databaseNow = last.Time
	if err := m.updated(*loaded); err != nil {
		return InputAdmission{}, err
	}
	return result, nil
}
