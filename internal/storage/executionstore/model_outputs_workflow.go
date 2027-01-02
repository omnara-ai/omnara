package executionstore

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
)

type ToolCallBindingInput struct {
	ID             uuid.UUID
	ProviderCallID string
	Type           string
	TimeoutSeconds *int
}

type RecordModelOutputAndCompleteContextInput struct {
	RootAgentID        uuid.UUID
	FinishClaim        bool
	ProjectID          uuid.UUID
	AgentID            uuid.UUID
	RuntimeLockID      uuid.UUID
	ModelCallContextID uuid.UUID
	ProviderRequestID  string
	ProviderResponse   modelenvelope.ResponseEnvelope
	ToolCallBindings   []ToolCallBindingInput
}

func executionOutput(
	input RecordModelOutputAndCompleteContextInput,
) agentexecution.AcceptOutputInput {
	tools := make([]agentexecution.ToolProposal, len(input.ToolCallBindings))
	for i, b := range input.ToolCallBindings {
		tools[i] = agentexecution.ToolProposal{ID: b.ID, ProviderCallID: b.ProviderCallID, Type: b.Type}
		if b.TimeoutSeconds != nil {
			tools[i].TimeoutSeconds = new(int32(*b.TimeoutSeconds))
		}
	}
	return agentexecution.AcceptOutputInput{
		FinishClaim:   input.FinishClaim,
		RuntimeLockID: input.RuntimeLockID,
		ContextID:     input.ModelCallContextID,
		RequestID:     input.ProviderRequestID,
		Response:      input.ProviderResponse,
		Tools:         tools,
	}
}

func executionEvent(agentID uuid.UUID, event agentexecution.ExecutionEvent, kind events.Kind) events.Event {
	return events.Event{ID: event.ID, AgentID: agentID, Sequence: event.Sequence, Kind: kind, At: event.Time}
}

func (s *Store) RecordModelOutputAndCompleteContext(
	ctx context.Context,
	input RecordModelOutputAndCompleteContextInput,
) (events.Event, error) {
	prepared := agentexecution.PrepareOutput(executionOutput(input))
	return agentexecution.Retry(ctx,
		"record_model_output_and_complete_context",
		func(ctx context.Context) (events.Event,
			error) {
			unit, h, err := beginStepExecution(ctx, s, input.ProjectID, input.AgentID, input.RootAgentID,
				agentexecution.ParentEffectKind(input.ProviderResponse) != "", input.RuntimeLockID)
			if err != nil {
				return events.Event{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			result, err := h.AcceptOutput(ctx, prepared)
			if err != nil {
				return events.Event{}, err
			}
			if result.Created {
				err = unit.CommitWithReceipt(ctx, "accept model output", func(ctx context.Context) (bool, error) {
					receipt, h, err := beginExecution(ctx, s, input.ProjectID, input.AgentID, false, uuid.Nil)
					if err != nil {
						return false, err
					}
					defer func() { _ = receipt.Rollback(ctx) }()
					stored, found, err := h.ResolveOutput(ctx, prepared)
					return found && stored.Event.ID == result.Event.ID, err
				})
				if err != nil {
					return events.Event{}, err
				}
			}
			return executionEvent(input.AgentID, result.Event, events.KindModelOutput), nil
		})
}
