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
	Prepared            *PreparedContent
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
	Input               dbsqlc.GetAgentInputRow
}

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
	Selection    *InteractionSelection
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
		var prepared PreparedContent
		if input.Prepared != nil {
			prepared = *input.Prepared
		} else {
			prepared, err = PrepareContent("agent_input", input.Content)
		}
		if err != nil {
			return ReceivedContent{}, err
		}
		if err = h.writePreparedContent(ctx, "agent_input", row.ID, prepared); err != nil {
			return ReceivedContent{}, err
		}
		if input.SourceScheduledFor != nil {
			return ReceivedContent{GetAgentInputRow: dbsqlc.GetAgentInputRow(row)}, nil
		}
		if err := m.receivedContent(input.DeliveryMode, row.QueuedAt); err != nil {
			return ReceivedContent{}, err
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
		if err := m.receivedContent(row.DeliveryMode, row.ReleasedAt); err != nil {
			return false, err
		}
		return true, nil
	})
}

// receivedContent is shared by immediate delivery and release of a scheduled
// input. Both run under the agent lock. Neither admits an input into a turn.
func (m *executionMutation) receivedContent(mode string, now time.Time) error {
	if m.loaded != nil {
		m.loaded.databaseNow = now
		if mode == "steering" {
			m.loaded.View.Inputs.Steering = true
		} else {
			m.loaded.View.Inputs.Queued = true
		}
		return m.updated(*m.loaded)
	}
	// A ready head may represent queued work or an earlier model deadline.
	// After a failed claim those have different requeue times. Resolve that
	// ambiguity through SelectNext rather than reviving an old queue position.
	ready := m.head.LogicalReadyAt
	if m.dirty || (mode == "queued" && !m.head.IncompleteTools && ready != nil && !ready.After(now)) {
		m.changed()
		return nil
	}
	// Incomplete tools stay runnable or blocked. Otherwise steering wakes
	// immediately, while a queued input respects a future model deadline.
	if m.head.IncompleteTools {
		if ready != nil {
			m.head.LogicalReadyAt = &now
		}
	} else if mode == "steering" || ready == nil {
		m.head.LogicalReadyAt = &now
	}
	m.dirty = true
	return nil
}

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
	writes := newPipeline(h.unit.DB())
	events := make([]*ExecutionEvent, len(rows))
	resolved := make([]*executiondb.ResolveExecutionInputRow, len(rows))
	for i, row := range rows {
		events[i] = h.queueEvent(ctx, writes, result.TurnID, "agent_input", row.ID, uuid.Nil, uuid.Nil, true)
		resolved[i] = h.queueResolveInput(ctx, writes, row.ID, events[i].ID, Opening{})
	}
	opened := h.queueOpenTurn(ctx, writes, result.TurnID, events[len(events)-1].ID)
	var opening []executiondb.CaptureExecutionOpeningRow
	if m.loaded != nil {
		// Queue opening capture in the same round trip; passing nil watermark
		// reads agents.next_event_sequence - 1 after the queued event appends.
		queueLists(writes, q.CaptureExecutionOpening(ctx, writes, []executiondb.CaptureExecutionOpeningParams{{
			AgentID: h.route.AgentID, ProjectID: h.route.ProjectID, TurnID: result.TurnID,
			StopSequence: m.head.StopSequence,
		}}), func(_ int, got []executiondb.CaptureExecutionOpeningRow) error {
			opening = got
			return nil
		})
	}
	if also != nil {
		also(writes)
	}
	if err := writes.send(ctx); err != nil {
		return InputAdmission{}, err
	}
	result.TurnSequence = opened.TurnSequence
	result.Selection = &InteractionSelection{
		ConfigID:            opened.CurrentConfigID,
		IntegrationTargetID: opened.InteractionTargetID,
		HandlerKey:          opened.HandlerKey,
		AutoSelect:          opened.InteractionAutoSelect,
	}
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
	if len(opening) == 0 {
		return InputAdmission{}, ErrInvalidState
	}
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
