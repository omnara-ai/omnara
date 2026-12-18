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
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type ReceiveContentInput struct {
	capacityExempt      bool
	ActorID             uuid.UUID
	IntegrationTargetID uuid.UUID
	DeliveryMode        string
	Metadata            json.RawMessage
	Content             []Content
	SourceScheduledFor  *time.Time
	SourceLinkKind      string
	SourceToolCallID    uuid.UUID
	SourceModelOutputID uuid.UUID
	// TraceParent is the normalized W3C traceparent of the request that sent
	// the input.
	TraceParent string
}

type ReceivedContent struct {
	dbsqlc.GetAgentInputRow
	Replayed bool
}

type AdmittedContent struct {
	ActorID             uuid.UUID
	ID                  uuid.UUID
	IntegrationTargetID uuid.UUID
	Event               ExecutionEvent
	// Input is the input as resolved by its admission.
	Input dbsqlc.GetAgentInputRow
}

// InteractionSelection is an agent's interaction selection.
type InteractionSelection struct {
	ConfigID            uuid.UUID
	IntegrationTargetID *uuid.UUID
	HandlerKey          string
	AutoSelect          bool
}

type InputAdmission struct {
	TurnID       uuid.UUID
	TurnSequence int64
	Inputs       []AdmittedContent
	// Selection is the agent's interaction selection when the inputs were
	// admitted, or nil when the unit does not know it.
	Selection *InteractionSelection
}

func (h *Handle) ReceiveContent(
	ctx context.Context, scope, key string, input ReceiveContentInput,
) (ReceivedContent, error) {
	return h.ReceiveContentOnce(ctx, scope, key, func() (ReceiveContentInput, error) { return input, nil })
}

func (h *Handle) ReceiveContentOnce(
	ctx context.Context, scope, key string, prepare func() (ReceiveContentInput, error),
) (result ReceivedContent, err error) {
	route, err := h.Route()
	if err != nil {
		return ReceivedContent{}, err
	}
	defer h.unit.abortOnCommandError(&err)
	if key != "" {
		if scope == "" {
			return ReceivedContent{}, errors.New("input idempotency key requires a scope")
		}
		existing, err := dbsqlc.New(h.unit.DB()).GetAgentInputByIdempotency(ctx, dbsqlc.GetAgentInputByIdempotencyParams{
			ProjectID: route.ProjectID, AgentID: route.AgentID, IdempotencyScope: scope, InputIdempotencyKey: key,
		})
		if err == nil {
			return ReceivedContent{GetAgentInputRow: dbsqlc.GetAgentInputRow(existing), Replayed: true}, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return ReceivedContent{}, err
		}
	}
	input, err := prepare()
	if err != nil {
		return ReceivedContent{}, err
	}
	return executeCommand(ctx, h, func(m *executionMutation) (ReceivedContent, error) {
		q := executiondb.New()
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
		if input.SourceScheduledFor != nil {
			scheduled, err := q.CountScheduledExecutionContent(ctx, h.unit.DB(),
				executiondb.CountScheduledExecutionContentParams{
					AgentID: h.route.AgentID, Capacity: executionpolicy.MaxScheduledAgentContentInputs,
				})
			if err != nil {
				return ReceivedContent{}, err
			}
			if scheduled >= executionpolicy.MaxScheduledAgentContentInputs {
				return ReceivedContent{}, storeerr.ErrAgentScheduledInputsFull
			}
			// Released inputs free their scheduled slot, so bound what they can pile up as pending.
			outstanding := int64(executionpolicy.MaxPendingAgentContentInputs + executionpolicy.MaxScheduledAgentContentInputs)
			pending, err := q.CountPendingExecutionContent(ctx, h.unit.DB(), executiondb.CountPendingExecutionContentParams{
				AgentID: h.route.AgentID, Capacity: outstanding,
			})
			if err != nil {
				return ReceivedContent{}, err
			}
			if pending+scheduled >= outstanding {
				return ReceivedContent{}, storeerr.ErrAgentBacklogFull
			}
		} else if !input.capacityExempt {
			pending, err := q.CountPendingExecutionContent(ctx, h.unit.DB(), executiondb.CountPendingExecutionContentParams{
				AgentID: h.route.AgentID, Capacity: executionpolicy.MaxPendingAgentContentInputs,
			})
			if err != nil {
				return ReceivedContent{}, err
			}
			if pending >= executionpolicy.MaxPendingAgentContentInputs {
				return ReceivedContent{}, storeerr.ErrAgentBacklogFull
			}
		}
		row, err := q.ReceiveExecutionInput(ctx, h.unit.DB(), executiondb.ReceiveExecutionInputParams{
			ID: uuid.New(), AgentID: h.route.AgentID, ProjectID: h.route.ProjectID, ActorID: storeutil.IDFromNil(input.ActorID),
			TargetID: storeutil.IDFromNil(
				input.IntegrationTargetID,
			), Mode: input.DeliveryMode, Kind: "content", Metadata: metadata,
			Scope: storeutil.TextFromEmpty(scope), Key: storeutil.TextFromEmpty(key),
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
			return ReceivedContent{GetAgentInputRow: dbsqlc.GetAgentInputRow(row)}, nil
		}
		if m.loaded != nil {
			m.loaded.databaseNow = row.QueuedAt
			if input.DeliveryMode == "steering" {
				m.loaded.View.Inputs.Steering = true
			} else {
				m.loaded.View.Inputs.Queued = true
			}
			if err := m.updated(*m.loaded); err != nil {
				return ReceivedContent{}, err
			}
		} else {
			m.changed()
		}
		return ReceivedContent{GetAgentInputRow: dbsqlc.GetAgentInputRow(row)}, nil
	})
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

// admitInputs admits the selected inputs into a new turn. The writes are sent
// in one round trip together with whatever also queues, which runs only when
// there are inputs to admit.
func (h *Handle) admitInputs(
	ctx context.Context,
	m *executionMutation,
	kind AdmissionKind,
	also func(*pipeline),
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
	if len(rows) == 0 {
		return InputAdmission{}, nil
	}
	result := InputAdmission{TurnID: uuid.New()}
	if m.selection != nil {
		selection := *m.selection
		result.Selection = &selection
	}
	writes := newPipeline(h.unit.DB())
	events := make([]*ExecutionEvent, len(rows))
	resolved := make([]*executiondb.ResolveExecutionInputRow, len(rows))
	for i, row := range rows {
		events[i] = h.queueEvent(ctx, writes, result.TurnID, "agent_input", row.ID, uuid.Nil, uuid.Nil, true)
		resolved[i] = h.queueResolveInput(ctx, writes, row.ID, events[i].ID, Opening{})
	}
	sequence := h.queueOpenTurn(ctx, writes, result.TurnID, events[len(events)-1].ID)
	if also != nil {
		also(writes)
	}
	if err := writes.send(ctx); err != nil {
		return InputAdmission{}, err
	}
	result.TurnSequence = *sequence
	for i, row := range rows {
		result.Inputs = append(result.Inputs, AdmittedContent{
			ID:                  row.ID,
			ActorID:             storeutil.ValueOrZero(resolved[i].ActorID),
			IntegrationTargetID: storeutil.ValueOrZero(resolved[i].IntegrationTargetID),
			Event:               *events[i],
			Input:               dbsqlc.GetAgentInputRow(*resolved[i]),
		})
	}
	first, last := result.Inputs[0].Event, result.Inputs[len(result.Inputs)-1].Event
	loaded := m.loaded
	h.exportReplacedTurn(m)
	m.openTurn(result.TurnID)
	if loaded == nil {
		return result, nil
	}
	turn := &Turn{ID: result.TurnID, FirstOpeningSequence: first.Sequence, LastOpeningSequence: last.Sequence,
		FirstContentSequence: first.Sequence, LatestSemantic: last.EventBoundary,
		InitialOpening: Opening{EventSequence: first.Sequence}, InitialReadyAt: first.Time}
	if priorOpeningsAnswered(loaded.View) {
		for _, input := range result.Inputs {
			turn.InitialOpening.InputIDs = append(turn.InitialOpening.InputIDs, input.ID)
		}
	} else {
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
		turn.InitialOpening.EventSequence, turn.InitialReadyAt = opening[0].Sequence, opening[0].CreatedAt
		for _, row := range opening {
			turn.InitialOpening.InputIDs = append(turn.InitialOpening.InputIDs, row.ID)
		}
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

// priorOpeningsAnswered reports whether every opening input admitted before
// a new admission is already answered by a model output or cut off by a
// stop. The newly admitted inputs then open the new turn on their own, which
// is what CaptureExecutionOpening would find. Every opening event of earlier
// turns precedes the current turn's openings.
func priorOpeningsAnswered(view ExecutionView) bool {
	turn := view.Turn
	if turn == nil {
		return true
	}
	if turn.LastOpeningSequence <= 0 {
		return false
	}
	if view.StopSequence > turn.LastOpeningSequence {
		return true
	}
	// A succeeded or terminally failed normal call always published a model
	// output after its input watermark.
	c := view.NormalContext
	return c != nil && (c.State == ContextSucceeded || c.State == ContextFailed && c.Recovery == RecoveryNone) &&
		c.InputEventSequence >= turn.LastOpeningSequence
}
