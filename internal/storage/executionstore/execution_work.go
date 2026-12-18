package executionstore

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
)

// shapeClaimedWork describes claimed work from what the claim returned. Tool
// work is prepared after the claim commits.
func shapeClaimedWork(projectID, agentID uuid.UUID, work agentexecution.ClaimedWork) ClaimedAgentWork {
	result := ClaimedAgentWork{ProjectID: projectID, AgentID: agentID}
	if work.Selection.Work == agentexecution.WorkNone {
		return result
	}
	result.OrgID = work.OrgID
	result.RuntimeLock = AgentRuntimeLockRecord(work.Runtime)
	if selected := work.Selection.Tool; selected != nil {
		result.Kind = AgentWorkTool
		result.Tool = ClaimedToolWork{TurnID: selected.TurnID, ModelCallContextID: selected.SourceContextID,
			ModelOutputID: selected.OutputID, SourceEventID: selected.SourceEventID}
		return result
	}
	selected := work.Selection.Model
	result.Kind = AgentWorkModel
	result.Model = ClaimedModelWork{Kind: ModelWorkKind(selected.Kind), TurnID: selected.TurnID,
		InputIDs: selected.Opening.InputIDs, OpeningEventSequence: selected.Opening.EventSequence}
	if selected.Kind == agentexecution.ModelResume {
		result.Model.ModelCallContextID = selected.SourceContextID
	}
	if selected.Kind == agentexecution.ModelContinue {
		result.Model.SourceModelCallContextID = selected.SourceContextID
		result.Model.SourceModelOutputID = selected.SourceOutputID
	}
	if work.Admission.TurnID != uuid.Nil {
		result.Model.AdmittedInputTurn = shapeAdmission(projectID, agentID, work.Admission)
	}
	return result
}

func shapePreparedModel(
	ctx context.Context,
	unit *agentexecution.Unit,
	projectID, agentID uuid.UUID,
	prepared agentexecution.PreparedModel,
) (PreparedNormalModelCall, error) {
	claim, err := executionClaim(ctx, unit, projectID, agentID, prepared)
	if err != nil {
		return PreparedNormalModelCall{}, err
	}
	config := prepared.Config
	if config == nil {
		row, err := dbsqlc.New(unit.DB()).GetAgentConfig(ctx, dbsqlc.GetAgentConfigParams{
			ProjectID: projectID, ID: claim.Context.AgentConfigID,
		})
		if err != nil {
			return PreparedNormalModelCall{}, err
		}
		config = &row
	}
	snapshot := AgentConfigSnapshotRecord{
		AgentConfig:        agentConfigRecordFromSQLC(*config),
		InputEventSequence: claim.Context.InputEventSequence,
	}
	if prepared.NoCheckpoints || prepared.NoToolResults {
		snapshot.historyAgentID = agentID
		if prepared.NoCheckpoints {
			snapshot.noCheckpointsThrough = claim.Context.InputEventSequence
		}
		if prepared.NoToolResults {
			snapshot.noToolResultsThrough = claim.Context.InputEventSequence
		}
	}
	return PreparedNormalModelCall{Claim: claim, Snapshot: snapshot}, nil
}

func shapeAdmission(
	projectID, agentID uuid.UUID,
	admission agentexecution.InputAdmission,
) AdmittedAgentInputTurn {
	var result AdmittedAgentInputTurn
	if len(admission.Inputs) == 0 {
		return result
	}
	last := admission.Inputs[len(admission.Inputs)-1].Event.ID
	result.Turn = AgentTurnRecord{
		ID:                    admission.TurnID,
		ProjectID:             projectID,
		AgentID:               agentID,
		TurnSequence:          admission.TurnSequence,
		LatestEventID:         last,
		LatestSemanticEventID: last,
	}
	for _, admitted := range admission.Inputs {
		result.Inputs = append(result.Inputs, agentInputRecordFromGetSQLC(admitted.Input))
		result.Events = append(
			result.Events,
			events.Event{
				ID:             admitted.Event.ID,
				AgentID:        agentID,
				Sequence:       admitted.Event.Sequence,
				Kind:           events.KindAgentInput,
				At:             admitted.Event.Time,
				IdempotencyKey: "agent_input:" + admitted.ID.String(),
			},
		)
	}
	return result
}
