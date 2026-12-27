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
	dbsqlc.GetAgentInputRow
	Event ExecutionEvent
}

type InputAdmission struct {
	TurnID       uuid.UUID
	TurnSequence int64
	Inputs       []AdmittedContent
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
		} else if !m.dirty && !m.head.IncompleteTools && m.head.LogicalReadyAt == nil {
			// On a clean head, SelectNext would already have published a
			// deadline for any model work. With no incomplete tools, either
			// input mode makes the agent ready. Publication still checks the lease.
			m.head.LogicalReadyAt = &row.QueuedAt
			m.dirty = true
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

func (h *Handle) resolveInput(
	ctx context.Context, params executiondb.ResolveExecutionInputParams,
) (dbsqlc.GetAgentInputRow, error) {
	row, err := executiondb.New().ResolveExecutionInput(ctx, h.unit.DB(), params)
	if errors.Is(err, pgx.ErrNoRows) {
		return dbsqlc.GetAgentInputRow{}, storeerr.ErrStateTransitionConflict
	}
	return dbsqlc.GetAgentInputRow(row), err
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
		resolved, err := h.resolveInput(ctx, executiondb.ResolveExecutionInputParams{
			AgentID: h.route.AgentID, ID: row.ID, EventID: &event.ID})
		if err != nil {
			return InputAdmission{}, err
		}
		result.Inputs = append(result.Inputs, AdmittedContent{GetAgentInputRow: resolved, Event: event})
	}
	if len(result.Inputs) == 0 {
		return InputAdmission{}, nil
	}
	last := result.Inputs[len(result.Inputs)-1].Event
	result.TurnSequence, err = q.OpenExecutionTurn(ctx, h.unit.DB(), executiondb.OpenExecutionTurnParams{
		AgentID: h.route.AgentID, ID: result.TurnID, EventID: last.ID})
	if err != nil {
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
