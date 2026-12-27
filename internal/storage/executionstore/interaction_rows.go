package executionstore

import (
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
)

func agentInteractionRecordFromSQLC(row dbsqlc.AgentInteractionReadProjection) AgentInteractionRecord {
	return AgentInteractionRecord{
		ID:                  row.ID,
		ProjectID:           row.ProjectID,
		AgentID:             row.AgentID,
		TurnID:              row.TurnID,
		ModelCallContextID:  row.ModelCallContextID,
		ToolCallID:          row.ToolCallID,
		ProviderCallID:      row.ProviderCallID,
		InteractionKind:     AgentInteractionKind(row.InteractionKind),
		State:               AgentInteractionState(row.State),
		Request:             row.Request,
		Resolution:          row.Resolution,
		Destination:         rawMessageFromSQLCPtr(row.Destination),
		PresentationReceipt: rawMessageFromSQLCPtr(row.PresentationReceipt),
		ResolvedByInputID:   storeutil.IDFromPtr(row.ResolvedByInputID),
		ResolvedByActorID:   storeutil.IDFromPtr(row.ResolvedByActorID),
		CreatedAt:           row.CreatedAt,
		ResolvedAt:          storeutil.TimeOrZero(row.ResolvedAt),
	}
}
