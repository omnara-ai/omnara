package agentexecution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
)

type webhookDelivery struct {
	AgentID           uuid.UUID                             `json:"agent_id"`
	EventType         string                                `json:"event_type"`
	EventSequence     int64                                 `json:"event_sequence,omitempty"`
	ToolCallID        uuid.UUID                             `json:"tool_call_id,omitzero"`
	ToolState         string                                `json:"tool_state,omitempty"`
	InteractionUpdate *notifications.AgentInteractionUpdate `json:"interaction_update,omitempty"`
}

func (u *Unit) queueWebhooks(ctx context.Context, writes *pipeline) error {
	pending := u.notifications
	if pending == nil || (len(pending.AgentEvents()) == 0 && len(pending.ToolCallUpdates()) == 0) {
		return nil
	}
	var deliveries []webhookDelivery
	for agentID, events := range pending.AgentEvents() {
		for _, event := range events {
			deliveries = append(deliveries, webhookDelivery{
				AgentID:   agentID,
				EventType: event.Kind, EventSequence: event.Sequence,
			})
		}
	}
	for _, update := range pending.ToolCallUpdates() {
		deliveries = append(deliveries, webhookDelivery{
			AgentID:   update.AgentID,
			EventType: "tool_call_update", ToolCallID: update.ToolCallID,
			ToolState: update.State, InteractionUpdate: update.InteractionUpdate,
		})
	}
	data, err := json.Marshal(deliveries)
	if err != nil {
		return fmt.Errorf("encode webhook deliveries: %w", err)
	}
	results := executiondb.New().EnqueueMatchingEventWebhooks(ctx, writes,
		[]executiondb.EnqueueMatchingEventWebhooksParams{{Deliveries: data}})
	writes.readers = append(writes.readers, func() error {
		var inserted int64
		var err error
		results.QueryRow(func(_ int, count int64, rowErr error) { inserted, err = count, rowErr })
		if err = errors.Join(err, results.Close()); err != nil {
			return fmt.Errorf("enqueue event webhook delivery: %w", err)
		}
		if inserted > 0 {
			pending.AddEventWebhookDeliveries()
		}
		return nil
	})
	return nil
}
