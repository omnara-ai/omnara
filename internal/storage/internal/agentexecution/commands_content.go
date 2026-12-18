package agentexecution

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/dbsafe"
	"github.com/omnara-ai/omnara/internal/jsoncanonical"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type Content struct {
	Ordinal    int32
	Kind       string
	Text       string
	Data       json.RawMessage
	ArtifactID uuid.UUID
	ToolID     uuid.UUID
	Exclude    bool
	Metadata   json.RawMessage
}

type ExecutionEvent struct {
	ID     uuid.UUID
	TurnID uuid.UUID
	EventBoundary
}

func ValidateObjectJSON(data json.RawMessage) error {
	_, err := objectJSON(data)
	return err
}

func objectJSON(data json.RawMessage) (json.RawMessage, error) {
	if len(data) == 0 {
		return json.RawMessage(`{}`), nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		return nil, err
	}
	if object == nil {
		return nil, errors.New("JSON object is required")
	}
	return json.Marshal(object)
}

func equalJSON(a, b json.RawMessage) bool {
	return jsoncanonical.Equal(a, b)
}

func optionalSequence(n int64) *int64 {
	if n == 0 {
		return nil
	}
	return &n
}

func (h *Handle) appendEvent(
	ctx context.Context,
	turn uuid.UUID,
	kind string,
	input, output, checkpoint uuid.UUID,
	opening bool,
) (ExecutionEvent, error) {
	p := newPipeline(h.unit.DB())
	event := h.queueEvent(ctx, p, turn, kind, input, output, checkpoint, opening)
	err := p.send(ctx)
	return *event, err
}

// queueEvent queues an event append. The returned event's ID and TurnID are
// set immediately; its boundary is set once the pipeline is sent.
func (h *Handle) queueEvent(
	ctx context.Context,
	p *pipeline,
	turn uuid.UUID,
	kind string,
	input, output, checkpoint uuid.UUID,
	opening bool,
) *ExecutionEvent {
	args := executiondb.AppendExecutionEventParams{ID: uuid.New(),
		AgentID:   h.route.AgentID,
		ProjectID: h.route.ProjectID,
		TurnID:    storeutil.IDFromNil(turn),
		Kind:      kind,
		InputID: storeutil.IDFromNil(
			input,
		), OutputID: storeutil.IDFromNil(output), CheckpointID: storeutil.IDFromNil(checkpoint), Opening: opening}
	if input != uuid.Nil {
		args.IdempotencyKey = storeutil.TextFromEmpty("agent_input:" + input.String())
	}
	event := &ExecutionEvent{ID: args.ID, TurnID: turn}
	queueRows(p, executiondb.New().AppendExecutionEvent(ctx, p, []executiondb.AppendExecutionEventParams{args}),
		func(_ int, row executiondb.AppendExecutionEventRow) error {
			if row.ID != event.ID {
				return ErrInvalidState
			}
			h.unit.Notifications().AddAgentEvent(h.route.AgentID, row.Sequence, kind)
			event.EventBoundary = EventBoundary{Sequence: row.Sequence, Time: row.CreatedAt}
			return nil
		})
	return event
}

func (h *Handle) writeContent(ctx context.Context, kind string, id uuid.UUID, parts []Content) error {
	p := newPipeline(h.unit.DB())
	if err := h.queueContent(ctx, p, kind, id, parts); err != nil {
		return err
	}
	return p.send(ctx)
}

// queueContent validates parts and queues their content block inserts.
func (h *Handle) queueContent(ctx context.Context, p *pipeline, kind string, id uuid.UUID, parts []Content) error {
	if len(parts) == 0 {
		return nil
	}
	rows := make([]executiondb.InsertExecutionContentParams, 0, len(parts))
	for n, part := range parts {
		ordinal := int32(n)
		if kind == "model_output" {
			ordinal = part.Ordinal
		}
		if err := dbsafe.Text(part.Text); err != nil {
			return err
		}
		metadata, err := objectJSON(part.Metadata)
		if err != nil {
			return err
		}
		if err := dbsafe.JSONStrings(metadata); err != nil {
			return err
		}
		args := executiondb.InsertExecutionContentParams{AgentID: h.route.AgentID,
			ProjectID:  h.route.ProjectID,
			OwnerKind:  kind,
			Ordinal:    ordinal,
			Kind:       part.Kind,
			ArtifactID: storeutil.IDFromNil(part.ArtifactID),
			ToolID:     storeutil.IDFromNil(part.ToolID),
			Exclude:    part.Exclude,
			Metadata:   metadata}
		switch kind {
		case "agent_input":
			args.InputID = &id
		case "model_output":
			args.OutputID = &id
		case "tool_call_result":
			args.ResultID = &id
		}
		if part.Kind == "text" || part.Kind == "reasoning" || part.Kind == "error" {
			args.Text = &part.Text
		}
		if len(part.Data) > 0 {
			if !json.Valid(part.Data) {
				return errors.New("invalid structured content")
			}
			if err := dbsafe.JSONStrings(part.Data); err != nil {
				return err
			}
			args.Data = &part.Data
		}
		rows = append(rows, args)
	}
	queueExec(p, executiondb.New().InsertExecutionContent(ctx, p, rows), "")
	return nil
}

func (h *Handle) advanceTurn(ctx context.Context, event ExecutionEvent, semantic bool) error {
	p := newPipeline(h.unit.DB())
	h.queueAdvanceTurn(ctx, p, event, semantic)
	return p.send(ctx)
}

// queueAdvanceTurn queues moving the event's turn to the event. Only the
// event's ID and TurnID are read, so a queued event may be passed.
func (h *Handle) queueAdvanceTurn(ctx context.Context, p *pipeline, event ExecutionEvent, semantic bool) {
	queueRowsOr(p, executiondb.New().AdvanceExecutionTurn(ctx, p, []executiondb.AdvanceExecutionTurnParams{{
		AgentID: h.route.AgentID, TurnID: event.TurnID, EventID: event.ID, Semantic: semantic}}),
		ErrInvalidState, func(int, uuid.UUID) error { return nil })
}

// queueResolveInput queues resolving a received input as admitted by event.
// The returned row is set once the pipeline is sent.
func (h *Handle) queueResolveInput(
	ctx context.Context, p *pipeline, id, event uuid.UUID, opening Opening,
) *executiondb.ResolveExecutionInputRow {
	resolved := new(executiondb.ResolveExecutionInputRow)
	queueRowsOr(p, executiondb.New().ResolveExecutionInput(ctx, p, []executiondb.ResolveExecutionInputParams{{
		AgentID: h.route.AgentID, ID: id, EventID: &event,
		OpeningIds: opening.InputIDs, OpeningSequence: optionalSequence(opening.EventSequence)}}),
		storeerr.ErrStateTransitionConflict, func(_ int, row executiondb.ResolveExecutionInputRow) error {
			*resolved = row
			return nil
		})
	return resolved
}

// queueOpenTurn queues inserting a turn opened by event. The returned row is
// populated with the turn sequence and current interaction selection once the
// pipeline is sent.
func (h *Handle) queueOpenTurn(
	ctx context.Context, p *pipeline, turn, event uuid.UUID,
) *executiondb.OpenExecutionTurnRow {
	return queueRow(p, executiondb.New().OpenExecutionTurn(ctx, p, []executiondb.OpenExecutionTurnParams{{
		AgentID: h.route.AgentID, ID: turn, EventID: event}}))
}

func (m *executionMutation) openTurn(id uuid.UUID) {
	m.head.CurrentTurnID = id
	m.head.NormalContextID = uuid.Nil
	m.head.CompactionContextID = uuid.Nil
	m.head.PendingToolOutputID = uuid.Nil
	m.head.PendingOutputLimitID = uuid.Nil
	m.head.PendingConfigInputID = uuid.Nil
	m.head.PendingCheckpointID = uuid.Nil
	m.changed()
}
