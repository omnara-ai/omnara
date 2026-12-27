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
	databaseTools bool,
) (ClaimedAgentWork, error) {
	result := ClaimedAgentWork{ProjectID: projectID, AgentID: agentID}
	if work.Selection.Work == agentexecution.WorkNone {
		return result, nil
	}
	q := dbsqlc.New(unit.DB())
	h, err := unit.Handle(projectID, agentID)
	if err != nil {
		return result, err
	}
	identity, err := h.Identity()
	if err != nil {
		return result, err
	}
	result.OrgID = identity.OrgID
	route, err := h.Route()
	if err != nil {
		return result, err
	}
	result.RootAgentID = route.RootAgentID
	result.RuntimeLock = AgentRuntimeLockRecord(work.Runtime)
	if selected := work.Selection.Tool; selected != nil {
		result.Kind = AgentWorkTool
		result.Tool = ClaimedToolWork{TurnID: selected.TurnID, ModelCallContextID: selected.SourceContextID,
			ModelOutputID: selected.OutputID, SourceEventID: selected.SourceEventID}
		known, loadErr := h.ClaimedToolContext(selected.SourceContextID)
		if loadErr != nil {
			return result, loadErr
		}
		result.Tool.Prepared, err = prepareToolWorkTx(ctx, q, projectID, agentID, result.Tool, databaseTools, known)
		return result, err
	}
	result.Kind = AgentWorkModel
	result.Model = shapeModelDecision(work.Selection.Model)
	result.Model.AdmittedInputTurn = shapeAdmission(projectID, agentID, work.Admission)

	return result, nil
}

func shapeModelDecision(selected *agentexecution.ModelDecision) ClaimedModelWork {
	model := ClaimedModelWork{Kind: ModelWorkKind(selected.Kind), TurnID: selected.TurnID,
		InputIDs: selected.Opening.InputIDs, OpeningEventSequence: selected.Opening.EventSequence}
	if selected.Kind == agentexecution.ModelResume {
		model.ModelCallContextID = selected.SourceContextID
	}
	if selected.Kind == agentexecution.ModelContinue {
		model.SourceModelCallContextID = selected.SourceContextID
		model.SourceModelOutputID = selected.SourceOutputID
	}
	return model
}

func shapePreparedModel(
	ctx context.Context,
	unit *agentexecution.Unit,
	projectID, agentID uuid.UUID,
	prepared agentexecution.PreparedModel,
) (PreparedNormalModelCall, error) {
	q := dbsqlc.New(unit.DB())
	var record ModelCallContextRecord
	var err error
	if prepared.Record != nil {
		record = modelCallContextRecordFromSQLC(*prepared.Record)
	} else {
		record, err = loadModelCallContextByID(ctx, q, projectID, agentID, prepared.Context.ID)
		if err != nil {
			return PreparedNormalModelCall{}, err
		}
	}
	var config dbsqlc.GetAgentConfigRow
	if prepared.Config != nil && prepared.Config.ID == record.AgentConfigID && prepared.Config.ProjectID == projectID {
		config = *prepared.Config
	} else {
		config, err = q.GetAgentConfig(ctx, dbsqlc.GetAgentConfigParams{ProjectID: projectID, ID: record.AgentConfigID})
		if err != nil {
			return PreparedNormalModelCall{}, err
		}
	}
	return PreparedNormalModelCall{
		Claim: ModelCallClaim{Context: record, Created: prepared.Created, Claimed: prepared.Claimed},
		Snapshot: AgentConfigSnapshotRecord{
			AgentConfig:        agentConfigRecordFromSQLC(config),
			InputEventSequence: record.InputEventSequence,
		},
	}, nil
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
