package executionstore

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
)

func shapeClaimedWork(
	ctx context.Context,
	unit *agentexecution.Unit,
	projectID, agentID uuid.UUID,
	work agentexecution.ClaimedWork,
) (ClaimedAgentWork, error) {
	result := ClaimedAgentWork{ProjectID: projectID, AgentID: agentID}
	if work.Selection.Work == agentexecution.WorkNone {
		return result, nil
	}
	result.OrgID = work.OrgID
	result.RuntimeLock = agentRuntimeLockRecordFromSQLC(work.RuntimeLock)
	if selected := work.Selection.Tool; selected != nil {
		result.Kind = AgentWorkTool
		result.Tool = ClaimedToolWork{TurnID: selected.TurnID, ModelCallContextID: selected.SourceContextID,
			ModelOutputID: selected.OutputID, SourceEventID: selected.SourceEventID}
		var err error
		result.Tool.Prepared, err = prepareToolWorkTx(ctx, dbsqlc.New(unit.DB()), projectID, agentID, result.Tool)
		return result, err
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
	result.Model.AdmittedInputTurn = shapeAdmission(projectID, agentID, work.Admission)
	return result, nil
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
	if prepared.NoCheckpointsOrToolResults {
		snapshot.historyAgentID = agentID
		snapshot.noCheckpointsOrToolResultsThrough = claim.Context.InputEventSequence
	}
	return PreparedNormalModelCall{Claim: claim, Snapshot: snapshot}, nil
}

func shapeAdmission(projectID, agentID uuid.UUID, admission agentexecution.InputAdmission) AdmittedAgentInputTurn {
	var result AdmittedAgentInputTurn
	if len(admission.Inputs) == 0 {
		return result
	}
	last := admission.Inputs[len(admission.Inputs)-1].Event
	result.Turn = AgentTurnRecord{
		ID:                    admission.TurnID,
		ProjectID:             projectID,
		AgentID:               agentID,
		TurnSequence:          admission.TurnSequence,
		LatestEventID:         last.ID,
		LatestSemanticEventID: last.ID,
	}
	result.Inputs = make([]AgentInputRecord, 0, len(admission.Inputs))
	result.Events = make([]events.Event, 0, len(admission.Inputs))
	for _, admitted := range admission.Inputs {
		result.Inputs = append(result.Inputs, agentInputRecordFromGetSQLC(admitted.GetAgentInputRow))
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
