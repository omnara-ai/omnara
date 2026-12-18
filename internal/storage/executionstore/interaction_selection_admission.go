package executionstore

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
)

func applyAdmissionDestination(
	ctx context.Context,
	unit *agentexecution.Unit,
	projectID, agentID uuid.UUID,
	admission agentexecution.InputAdmission,
) error {
	if len(admission.Inputs) == 0 {
		return nil
	}
	tx := unit.DB()
	inputs := admission.Inputs
	q := dbsqlc.New(tx)
	row, err := admissionSelection(ctx, q, projectID, agentID, admission)
	if err != nil || !row.InteractionAutoSelect {
		return err
	}
	if row.InteractionTargetID == nil {
		hasOrigin := false
		for _, input := range inputs {
			if input.IntegrationTargetID != uuid.Nil {
				hasOrigin = true
				break
			}
		}
		if !hasOrigin {
			return nil
		}
	}
	var actorIDs []uuid.UUID
	seen := map[uuid.UUID]bool{}
	for i := len(inputs) - 1; i >= 0; i-- {
		input := inputs[i]
		if input.IntegrationTargetID != uuid.Nil || input.ActorID == uuid.Nil {
			break
		}
		if !seen[input.ActorID] {
			actorIDs = append(actorIDs, input.ActorID)
			seen[input.ActorID] = true
		}
	}
	preserves := map[uuid.UUID]bool{}
	if len(actorIDs) > 0 {
		actors, err := q.ListActorIdentitiesByIDs(ctx, dbsqlc.ListActorIdentitiesByIDsParams{
			ProjectID: projectID, Ids: actorIDs,
		})
		if err != nil {
			return fmt.Errorf("load admitted input actor identities: %w", err)
		}
		for _, actor := range actors {
			preserves[actor.ID] = internalInputPreservesInteractionSelection(
				ActorProvider(actor.Provider),
				actor.ProviderUserID,
			)
		}
	}
	for i := len(inputs) - 1; i >= 0; i-- {
		input := inputs[i]
		if input.IntegrationTargetID == uuid.Nil && preserves[input.ActorID] {
			continue
		}
		selection, err := interactionSelectionForOrigin(
			ctx, tx, projectID, agentID, row.CurrentConfigID, input.IntegrationTargetID,
		)
		if err != nil || selection == interactionSelectionFromRow(row) {
			return err
		}
		h, err := unit.Handle(projectID, agentID)
		if err != nil {
			return err
		}
		_, err = h.SetInteractionTarget(
			ctx,
			selection.IntegrationTargetID,
			selection.HandlerKey,
			selection.AutoSelect,
		)
		return err
	}
	return nil
}

// admissionSelection is the agent's interaction selection as of the
// admission, read from the database only when the admission did not carry it.
func admissionSelection(
	ctx context.Context, q *dbsqlc.Queries, projectID, agentID uuid.UUID, admission agentexecution.InputAdmission,
) (dbsqlc.GetInteractionSelectionRow, error) {
	if selection := admission.Selection; selection != nil {
		return dbsqlc.GetInteractionSelectionRow{
			CurrentConfigID:       selection.ConfigID,
			InteractionTargetID:   selection.IntegrationTargetID,
			HandlerKey:            selection.HandlerKey,
			InteractionAutoSelect: selection.AutoSelect,
		}, nil
	}
	return q.GetInteractionSelection(ctx, dbsqlc.GetInteractionSelectionParams{ProjectID: projectID, AgentID: agentID})
}

func internalInputPreservesInteractionSelection(provider ActorProvider, userID string) bool {
	if provider != ActorProviderOmnara {
		return false
	}
	if userID == agentexecution.ProcessNotificationActorUserID {
		return true
	}
	if _, err := publicid.Decode(publicid.KindAgent, userID); err == nil {
		return true
	}
	_, err := publicid.Decode(publicid.KindCronTrigger, userID)
	return err == nil
}
