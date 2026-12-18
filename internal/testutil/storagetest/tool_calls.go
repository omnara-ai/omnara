package storagetest

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

// RecordToolCallSourceAndCompleteContext records a tool-bearing model output
// and loads the persisted tool call records in response order for tests.
func RecordToolCallSourceAndCompleteContext(
	ctx context.Context,
	store *executionstore.Store,
	input executionstore.RecordToolCallSourceAndCompleteContextInput,
) (events.Event, []executionstore.ToolCallRecord, error) {
	event, err := store.RecordToolCallSourceAndCompleteContext(ctx, input)
	if err != nil {
		return events.Event{}, nil, err
	}
	calls := model.ToolCallsFromEnvelope(input.ProviderResponse)
	records := make([]executionstore.ToolCallRecord, 0, len(calls))
	for _, call := range calls {
		record, found, err := store.GetToolCallByProviderCall(
			ctx, input.ProjectID, input.AgentID, input.ModelCallContextID, call.ID,
		)
		if err != nil {
			return events.Event{}, nil, err
		}
		if !found {
			return events.Event{}, nil, fmt.Errorf("tool call %q not found after recording source", call.ID)
		}
		records = append(records, record)
	}
	return event, records, nil
}

func ListCompletedToolCallsForTurn(
	ctx context.Context,
	store *storage.Store,
	projectID, agentID, turnID uuid.UUID,
) ([]executionstore.ToolCallRecord, error) {
	watermark, err := store.Execution().MaxEventSequence(ctx, projectID, agentID)
	if err != nil {
		return nil, err
	}
	records, err := store.Execution().ListCompletedToolCallsAtWatermark(ctx, projectID, agentID, 0, watermark)
	if err != nil {
		return nil, err
	}
	filtered := make([]executionstore.ToolCallRecord, 0, len(records))
	for _, record := range records {
		if record.TurnID == turnID {
			filtered = append(filtered, record)
		}
	}
	return filtered, nil
}
