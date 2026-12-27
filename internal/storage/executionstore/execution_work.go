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
	if work.Admission.TurnID != uuid.Nil {
		result.Model.AdmittedInputTurn, err = shapeAdmission(ctx, q, projectID, agentID, work.Admission)
		if err != nil {
			return result, err
		}
	}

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

func shapeAdmission(
	ctx context.Context,
	q *dbsqlc.Queries,
	projectID, agentID uuid.UUID,
	admission agentexecution.InputAdmission,
) (AdmittedAgentInputTurn, error) {
	var result AdmittedAgentInputTurn
	if len(admission.Inputs) == 0 {
		return result, nil
	}
	turn, err := q.GetAgentTurn(
		ctx,
		dbsqlc.GetAgentTurnParams{ProjectID: projectID, AgentID: agentID, ID: admission.TurnID},
	)
	if err != nil {
		return result, err
	}
	result.Turn = AgentTurnRecord{
		ID:                    turn.ID,
		ProjectID:             projectID,
		AgentID:               agentID,
		TurnSequence:          turn.TurnSequence,
		LatestEventID:         turn.LatestEventID,
		LatestSemanticEventID: turn.LatestSemanticEventID,
	}
	for _, admitted := range admission.Inputs {
		row, err := q.GetAgentInput(
			ctx,
			dbsqlc.GetAgentInputParams{ProjectID: projectID, AgentID: agentID, ID: admitted.ID},
		)
		if err != nil {
			return result, err
		}
		result.Inputs = append(result.Inputs, agentInputRecordFromGetSQLC(row))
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
	return result, nil
}
