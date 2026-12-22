package agentexecution

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
)

// exportTurn queues the turn's trace for export when the unit commits. It is
// called by the transitions after which nothing more runs in the turn: a model
// output that neither calls tools nor is continued past an output limit, a
// cancellation, and a new turn replacing one that was still pending.
func (h *Handle) exportTurn(turnID uuid.UUID) {
	if turnID == uuid.Nil {
		return
	}
	if h.unit.finishedTurns == nil {
		h.unit.finishedTurns = make(map[uuid.UUID][]uuid.UUID)
	}
	h.unit.finishedTurns[h.route.AgentID] = append(h.unit.finishedTurns[h.route.AgentID], turnID)
}

// exportReplacedTurn exports the current turn when a new turn is about to
// replace it while it is still continuable (for example waiting on tools,
// an output limit, a pending config change, or a retryable model attempt).
func (h *Handle) exportReplacedTurn(m *executionMutation) {
	if m.loaded != nil && m.loaded.Selection.TurnContinuable {
		h.exportTurn(m.head.CurrentTurnID)
	}
}

func (u *Unit) queueOtelExports(ctx context.Context, writes *pipeline) {
	if len(u.finishedTurns) == 0 {
		return
	}
	params := make([]executiondb.EnqueueOtelExportDeliveriesParams, 0, len(u.finishedTurns))
	for agentID, turnIDs := range u.finishedTurns {
		params = append(params, executiondb.EnqueueOtelExportDeliveriesParams{AgentID: agentID, TurnIds: turnIDs})
	}
	queueExec(writes, executiondb.New().EnqueueOtelExportDeliveries(ctx, writes, params),
		"enqueue otel export deliveries")
}
