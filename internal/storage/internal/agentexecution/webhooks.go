package agentexecution

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/notifications"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
)

// Only send delivery references to PostgreSQL, never the tool input or event body.
type webhookDelivery struct {
	AgentID           uuid.UUID                             `json:"agent_id"`
	EventType         string                                `json:"event_type"`
	EventSequence     int64                                 `json:"event_sequence,omitempty"`
	ToolCallID        uuid.UUID                             `json:"tool_call_id,omitzero"`
	ToolState         string                                `json:"tool_state,omitempty"`
	InteractionUpdate *notifications.AgentInteractionUpdate `json:"interaction_update,omitempty"`
}

func (u *Unit) enqueueWebhooks(ctx context.Context) error {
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
	if err := dbsqlc.New(u.DB()).EnqueueMatchingEventWebhooks(ctx, dbsqlc.EnqueueMatchingEventWebhooksParams{
		Deliveries: data,
	}); err != nil {
		return fmt.Errorf("enqueue event webhook delivery: %w", err)
	}
	return nil
}
