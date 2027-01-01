package agentexecution

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type ActivateConfigInput struct {
	ConfigID                   uuid.UUID
	ActorID                    uuid.UUID
	IdempotencyKey             string
	Metadata                   json.RawMessage
	AssistantDefinitionVersion int32
}

func optionalDefinitionVersion(n int32) *int32 {
	if n == 0 {
		return nil
	}
	return &n
}

type ActivatedConfig struct {
	InputID uuid.UUID
	Event   ExecutionEvent
}

func (h *Handle) captureOpening(ctx context.Context, turn uuid.UUID, watermark, stop int64) (Opening, error) {
	p := newPipeline(h.unit.DB())
	opening := h.queueOpening(ctx, p, turn, &watermark, stop)
	if err := p.send(ctx); err != nil {
		return Opening{}, err
	}
	return *opening, nil
}

// queueOpening reads the opening at watermark, or at the latest event when watermark is nil.
func (h *Handle) queueOpening(
	ctx context.Context, p *pipeline, turn uuid.UUID, watermark *int64, stop int64,
) *Opening {
	opening := &Opening{}
	queueLists(p, executiondb.New().CaptureExecutionOpening(ctx, p, []executiondb.CaptureExecutionOpeningParams{{
		ProjectID: h.route.ProjectID, AgentID: h.route.AgentID, TurnID: turn,
		Watermark: watermark, StopSequence: stop}}),
		func(_ int, rows []executiondb.CaptureExecutionOpeningRow) error {
			opening.InputIDs = make([]uuid.UUID, 0, len(rows))
			for i, row := range rows {
				opening.InputIDs = append(opening.InputIDs, row.ID)
				if i == 0 {
					opening.EventSequence = row.Sequence
				}
			}
			return nil
		})
	return opening
}

func (h *Handle) ActivateConfig(ctx context.Context, input ActivateConfigInput) (ActivatedConfig, error) {
	return executeCommand(ctx, h, func(m *executionMutation) (ActivatedConfig, error) {
		if input.ConfigID == uuid.Nil {
			return ActivatedConfig{}, errors.New("config is required")
		}
		metadata, err := objectJSON(input.Metadata)
		if err != nil {
			return ActivatedConfig{}, err
		}
		q := executiondb.New()
		snapshot, err := h.LoadExecution(ctx)
		if err != nil {
			return ActivatedConfig{}, err
		}
		row, err := q.ReceiveExecutionInput(ctx, h.unit.DB(), executiondb.ReceiveExecutionInputParams{
			ID: uuid.New(), AgentID: h.route.AgentID, ProjectID: h.route.ProjectID, Kind: "config_change", Mode: "immediate",
			ConfigID: &input.ConfigID, ActorID: storeutil.IDFromNil(input.ActorID),
			Scope: storeutil.TextFromEmpty("agent_config_change"),
			Key:   storeutil.TextFromEmpty(input.IdempotencyKey), Metadata: metadata})
		if err != nil {
			return ActivatedConfig{}, err
		}
		turn := m.head.CurrentTurnID
		newTurn := !snapshot.Selection.TurnContinuable || turn == uuid.Nil
		if newTurn {
			turn = uuid.New()
		}
		event, err := h.appendEvent(ctx, turn, "agent_input", row.ID, uuid.Nil, uuid.Nil, newTurn)
		if err != nil {
			return ActivatedConfig{}, err
		}
		opening, err := h.captureOpening(ctx, turn, event.Sequence, m.head.StopSequence)
		if err != nil {
			return ActivatedConfig{}, err
		}
		resolve := newPipeline(h.unit.DB())
		h.queueResolveInput(ctx, resolve, row.ID, event.ID, opening)
		if err = resolve.send(ctx); err != nil {
			return ActivatedConfig{}, err
		}
		n, err := q.ActivateExecutionConfig(ctx, h.unit.DB(), executiondb.ActivateExecutionConfigParams{
			AgentID: h.route.AgentID, ProjectID: h.route.ProjectID, ConfigID: input.ConfigID,
			AssistantDefinitionVersion: optionalDefinitionVersion(input.AssistantDefinitionVersion)})
		if err != nil {
			return ActivatedConfig{}, err
		}
		if n != 1 {
			return ActivatedConfig{}, storeerr.ErrStateTransitionConflict
		}
		if newTurn {
			open := newPipeline(h.unit.DB())
			h.queueOpenTurn(ctx, open, turn, event.ID)
			if err = open.send(ctx); err != nil {
				return ActivatedConfig{}, err
			}
			h.exportReplacedTurn(m)
			m.openTurn(turn)
		} else {
			if err = h.advanceTurn(ctx, event, true); err != nil {
				return ActivatedConfig{}, err
			}
			if snapshot.View.Turn.FirstContentSequence > 0 && event.Sequence > m.head.MaxNormalInputSequence {
				m.head.PendingConfigInputID = row.ID
			}
		}
		m.changed()
		return ActivatedConfig{InputID: row.ID, Event: event}, nil
	})
}
