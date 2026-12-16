package executionstore

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
)

type RecordModelOutputAndCompleteContextInput struct {
	ProjectID          uuid.UUID
	AgentID            uuid.UUID
	RuntimeLockID      uuid.UUID
	ModelCallContextID uuid.UUID
	ProviderRequestID  string
	ProviderResponse   modelenvelope.ResponseEnvelope
}

type ToolCallBindingInput struct {
	ID             uuid.UUID
	ProviderCallID string
	Type           string
	TimeoutSeconds *int
}

type RecordToolCallSourceAndCompleteContextInput struct {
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
	bindings []ToolCallBindingInput,
) agentexecution.AcceptOutputInput {
	tools := make([]agentexecution.ToolProposal, len(bindings))
	for i, b := range bindings {
		tools[i] = agentexecution.ToolProposal{ID: b.ID, ProviderCallID: b.ProviderCallID, Type: b.Type}
		if b.TimeoutSeconds != nil {
			tools[i].TimeoutSeconds = new(int32(*b.TimeoutSeconds))
		}
	}
	return agentexecution.AcceptOutputInput{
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
	return agentexecution.Retry(ctx,
		"record_model_output_and_complete_context",
		func(ctx context.Context) (events.Event,
			error) {
			unit, h, err := beginExecution(ctx, s, input.ProjectID, input.AgentID,
				agentexecution.ParentEffectKind(input.ProviderResponse) != "", input.RuntimeLockID)
			if err != nil {
				return events.Event{}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			result, err := h.AcceptOutput(ctx, executionOutput(input, nil))
			if err != nil {
				return events.Event{}, err
			}
			if err = unit.Commit(ctx, "accept model output"); err != nil {
				return events.Event{}, err
			}
			return executionEvent(input.AgentID, result.Event, events.KindModelOutput), nil
		})
}

func (s *Store) RecordToolCallSourceAndCompleteContext(
	ctx context.Context,
	input RecordToolCallSourceAndCompleteContextInput,
) (events.Event, []ToolCallRecord, error) {
	type executionResult struct {
		event events.Event
		tools []ToolCallRecord
	}
	result,
		err := agentexecution.Retry(ctx,
		"record_tool_call_source_and_complete_context",
		func(ctx context.Context) (executionResult,
			error) {
			unit, h, err := beginExecution(ctx, s, input.ProjectID, input.AgentID,
				agentexecution.ParentEffectKind(input.ProviderResponse) != "", input.RuntimeLockID)
			if err != nil {
				return executionResult{events.Event{}, nil}, err
			}
			defer func() { _ = unit.Rollback(ctx) }()
			result, err := h.AcceptOutput(ctx, executionOutput(RecordModelOutputAndCompleteContextInput{
				ProjectID: input.ProjectID, AgentID: input.AgentID, RuntimeLockID: input.RuntimeLockID,
				ModelCallContextID: input.ModelCallContextID, ProviderRequestID: input.ProviderRequestID,
				ProviderResponse: input.ProviderResponse}, input.ToolCallBindings))
			if err != nil {
				return executionResult{events.Event{}, nil}, err
			}
			records := make([]ToolCallRecord, 0, len(result.Tools))
			for i, call := range result.Tools {
				if result.Created && !result.Proposed[i].Rejected {
					records = append(records, proposedToolCallRecord(input, result, i))
					continue
				}
				record, loadErr := getToolCallTx(ctx, unit.DB(), input.ProjectID, input.AgentID, call.ID)
				if loadErr != nil {
					return executionResult{events.Event{}, nil}, loadErr
				}
				records = append(records, record)
			}
			if err = unit.Commit(ctx, "accept model tool output"); err != nil {
				return executionResult{events.Event{}, nil}, err
			}
			return executionResult{executionEvent(input.AgentID, result.Event, events.KindModelOutput), records}, nil
		})
	return result.event, result.tools, err
}

// proposedToolCallRecord is the record of a tool call the accepted output
// just created and that still awaits authorization.
func proposedToolCallRecord(
	input RecordToolCallSourceAndCompleteContextInput, output agentexecution.AcceptedOutput, i int,
) ToolCallRecord {
	call, proposed := output.Tools[i], output.Proposed[i]
	record := toolCallRecordFromSQLC(
		call.ID, input.ProjectID, input.AgentID, output.Event.TurnID,
		output.Event.ID, input.ModelCallContextID, call.ProviderCallID,
		proposed.Name, proposed.Input, call.Type,
		string(ToolCallStateAwaitingAuthorization), "", nil,
		[]byte("[]"), proposed.CreatedAt, nil,
	)
	record.TimeoutSeconds = call.TimeoutSeconds
	return record
}
