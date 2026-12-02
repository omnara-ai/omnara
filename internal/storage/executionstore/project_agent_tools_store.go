package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/oteltrace"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

type AgentToolTarget struct {
	ProfileID      uuid.UUID
	CreatedAt      time.Time
	ID             uuid.UUID
	Name           string
	State          string
	LastActivityAt time.Time
}

type agentToolAccess struct {
	name             string
	original         agentconfig.RuntimeContract
	originalConfigID uuid.UUID
	currentConfigID  uuid.UUID
	policy           agentconfig.AgentToolPolicy
	readTargets      []AgentToolTarget
}

func loadAgentToolAccess(
	ctx context.Context, q *dbsqlc.Queries, caller AgentRecord, contextID uuid.UUID, name string,
) (*agentToolAccess, error) {
	original, config, err := loadToolRuntimeContract(ctx, q, caller.ProjectID, caller.ID, contextID)
	if err != nil {
		return nil, err
	}
	return &agentToolAccess{name: name, original: original, originalConfigID: config.ID}, nil
}

func (access *agentToolAccess) refresh(ctx context.Context, q *dbsqlc.Queries, caller AgentRecord) error {
	if caller.State != AgentStateActive {
		return storeerr.ErrStateTransitionConflict
	}
	if access.currentConfigID == caller.CurrentConfigID {
		return nil
	}
	current := access.original
	if caller.CurrentConfigID != access.originalConfigID {
		config, err := loadAgentConfigTx(ctx, q, caller.ProjectID, caller.CurrentConfigID)
		if err != nil {
			return err
		}
		current, err = agentconfig.RuntimeContractFromCompiled(config.CompiledDefinition, config.EffectiveDefinitionHash)
		if err != nil {
			return err
		}
	}
	policy, err := agentconfig.ResolveAgentToolPolicy(access.original, current, access.name)
	if err != nil {
		return storeerr.InvalidRequest(err)
	}
	access.policy = policy
	access.currentConfigID = caller.CurrentConfigID
	return nil
}

func (r *ToolCallReader) agentToolAccess(
	ctx context.Context, name string, caller AgentRecord,
) (*agentToolAccess, error) {
	tx := r.transaction
	if err := tx.requireRuntime(); err != nil {
		return nil, err
	}
	if tx.agentAccess == nil {
		call, err := r.GetToolCall(ctx)
		if err != nil {
			return nil, err
		}
		if call.Name != name || call.Type != toolcatalog.ToolTypeBuiltIn {
			return nil, storeerr.ErrInvalidRequest
		}
		tx.agentAccess, err = loadAgentToolAccess(ctx, tx.q, caller, call.ModelCallContextID, name)
		if err != nil {
			return nil, err
		}
	}
	access := tx.agentAccess
	if access.name != name {
		return nil, storeerr.ErrInvalidRequest
	}
	return access, access.refresh(ctx, tx.q, caller)
}

func (s *Store) CheckAgentToolTarget(
	ctx context.Context, projectID, callerID, contextID uuid.UUID, name string, targetID, turnID uuid.UUID,
) error {
	caller, err := loadAgentInProjectTx(ctx, s.pool, projectID, callerID)
	if err != nil {
		return err
	}
	access, err := loadAgentToolAccess(ctx, s.q, caller, contextID, name)
	if err != nil {
		return err
	}
	if err := access.refresh(ctx, s.q, caller); err != nil {
		return err
	}
	target, err := access.loadTarget(ctx, s.pool, caller, targetID)
	if err != nil {
		return err
	}
	if turnID != uuid.Nil {
		return checkAgentToolTurn(ctx, s.q, projectID, targetID, turnID)
	}
	if name == toolcatalog.ToolNameMessageAgent && target.State == AgentStateArchived {
		return storeerr.InvalidRequest(errors.New("agent is archived"))
	}
	return nil
}

func (access *agentToolAccess) loadTarget(
	ctx context.Context, db dbsqlc.DBTX, caller AgentRecord, id uuid.UUID,
) (AgentRecord, error) {
	if id == caller.ID {
		return AgentRecord{}, agentToolTargetUnavailable()
	}
	target, err := loadAgentInProjectTx(ctx, db, caller.ProjectID, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentRecord{}, agentToolTargetUnavailable()
	}
	if err != nil {
		return AgentRecord{}, err
	}
	if target.ParentAgentID != uuid.Nil || !access.policy.Allows(id, target.AgentProfileID) {
		return AgentRecord{}, agentToolTargetUnavailable()
	}
	return target, nil
}

func (r *ToolCallReader) ListConfiguredToolAgents(
	ctx context.Context, after listing.KeysetCursor, limit int32,
) ([]AgentToolTarget, error) {
	if limit < 1 || limit > toolcatalog.MaxAgentListPageSize+1 {
		return nil, storeerr.ErrInvalidRequest
	}
	caller, err := r.Agent(ctx)
	if err != nil {
		return nil, err
	}
	access, err := r.agentToolAccess(ctx, toolcatalog.ToolNameListProjectAgents, caller)
	if err != nil {
		return nil, err
	}
	policy := access.policy
	params := dbsqlc.ListConfiguredToolAgentsParams{
		ProjectID: caller.ProjectID, CallerAgentID: caller.ID, RowLimit: limit,
		OriginalAgents: policy.Original.AgentIDs, OriginalProfiles: policy.Original.ProfileIDs,
		CurrentAgents: policy.Current.AgentIDs, CurrentProfiles: policy.Current.ProfileIDs,
	}
	if after.Set {
		params.CursorCreatedAt = &after.CreatedAt
		params.CursorID = &after.ID
	}
	rows, err := r.transaction.q.ListConfiguredToolAgents(ctx, params)
	if err != nil {
		return nil, err
	}
	result := make([]AgentToolTarget, 0, len(rows))
	for _, row := range rows {
		var profileID uuid.UUID
		if row.AgentProfileID != nil {
			profileID = *row.AgentProfileID
		}
		result = append(result, AgentToolTarget{ID: row.ID, Name: row.Name, ProfileID: profileID, CreatedAt: row.CreatedAt,
			State: row.ActivityState, LastActivityAt: row.LastActivityAt})
	}
	access.readTargets = append(access.readTargets, result...)
	return result, nil
}

func (r *ToolCallReader) readAgentToolTarget(ctx context.Context, id uuid.UUID) (AgentToolTarget, error) {
	caller, err := r.Agent(ctx)
	if err != nil {
		return AgentToolTarget{}, err
	}
	access, err := r.agentToolAccess(ctx, toolcatalog.ToolNameReadAgentEvents, caller)
	if err != nil {
		return AgentToolTarget{}, err
	}
	target, err := access.loadTarget(ctx, r.transaction.tx, caller, id)
	if err != nil {
		return AgentToolTarget{}, err
	}
	activity, err := getAgentActivity(ctx, r.transaction.q, caller.ProjectID, id)
	if err != nil {
		return AgentToolTarget{}, err
	}
	summary := AgentToolTarget{ID: id, Name: target.Name, CreatedAt: target.CreatedAt, ProfileID: target.AgentProfileID,
		State: activity.State, LastActivityAt: activity.LastActivityAt}
	access.readTargets = append(access.readTargets, summary)
	return summary, nil
}

func agentToolTargetUnavailable() error {
	return storeerr.InvalidRequest(errors.New("agent is unavailable to this tool"))
}

func CompleteAgentToolRead(
	completion ToolCallCompletionInput,
) ToolCallCommand {
	return toolCallCommandFunc(func(ctx context.Context, tx *toolCallTransaction) (any, error) {
		access := tx.agentAccess
		if access == nil ||
			(access.name != toolcatalog.ToolNameListProjectAgents && access.name != toolcatalog.ToolNameReadAgentEvents) {
			return nil, storeerr.ErrInvalidRequest
		}
		if err := tx.lockOrAcceptExisting(ctx); err != nil {
			return nil, err
		}
		if tx.disposition != 0 {
			return nil, nil
		}
		reader := &ToolCallReader{transaction: tx}
		caller, err := reader.Agent(ctx)
		if err != nil {
			return nil, err
		}
		if err := access.refresh(ctx, tx.q, caller); err != nil {
			return nil, err
		}
		for _, target := range access.readTargets {
			if !access.policy.Allows(target.ID, target.ProfileID) {
				return nil, agentToolTargetUnavailable()
			}
		}
		return tx.completeToolCall(ctx, completion)
	})
}

func (r *ToolCallReader) ReadConfiguredAgentTurns(
	ctx context.Context, id uuid.UUID, before int64, limit int32,
) (AgentToolTarget, []AgentTurnReadRecord, error) {
	target, err := r.readAgentToolTarget(ctx, id)
	if err != nil {
		return AgentToolTarget{}, nil, err
	}
	turns, err := listAgentTurnsForReadTx(ctx, r.transaction.q, r.transaction.input.ProjectID, id, before, limit)
	return target, turns, err
}

func (r *ToolCallReader) ReadConfiguredAgentTurnEvents(
	ctx context.Context, id, turnID uuid.UUID, before int64, limit int32,
) (AgentToolTarget, []AgentEventReadRecord, error) {
	target, err := r.readAgentToolTarget(ctx, id)
	if err != nil {
		return AgentToolTarget{}, nil, err
	}
	projectID := r.transaction.input.ProjectID
	if err := checkAgentToolTurn(ctx, r.transaction.q, projectID, id, turnID); err != nil {
		return AgentToolTarget{}, nil, err
	}
	events, err := listTurnEventsForReadTx(ctx, r.transaction.q, projectID, id, turnID, before, limit)
	return target, events, err
}

func checkAgentToolTurn(ctx context.Context, q *dbsqlc.Queries, projectID, id, turnID uuid.UUID) error {
	owned, err := q.AgentTurnExistsInProject(ctx, dbsqlc.AgentTurnExistsInProjectParams{
		ProjectID: projectID, AgentID: id, ID: turnID,
	})
	if err != nil {
		return err
	}
	if !owned {
		return storeerr.InvalidRequest(errors.New("turn_id does not belong to this agent"))
	}
	return nil
}

type MessageAgentInput struct {
	TargetAgentID uuid.UUID
	Message       string
}

func MessageAgentForToolCall(
	input MessageAgentInput, completion ToolCallCompletionBuilder[AgentInputRecord],
) ToolCallCommand {
	return toolCallCommandFunc(func(ctx context.Context, tx *toolCallTransaction) (any, error) {
		if err := tx.requireRuntime(); err != nil {
			return nil, err
		}
		if completion == nil {
			return nil, errors.New("message completion builder is required")
		}
		if input.TargetAgentID == tx.input.AgentID {
			return nil, agentToolTargetUnavailable()
		}
		reader := &ToolCallReader{transaction: tx}
		if err := tx.unit.LockAgentRefs(ctx, []lifecyclelock.AgentRef{
			{ProjectID: tx.input.ProjectID, AgentID: tx.input.AgentID},
			{ProjectID: tx.input.ProjectID, AgentID: input.TargetAgentID},
		}, &agentexecution.RuntimeAuthority{AgentID: tx.input.AgentID, RuntimeLockID: tx.input.RuntimeLockID}); err != nil {
			if errors.Is(err, storeerr.ErrNotFound) {
				return nil, agentToolTargetUnavailable()
			}
			return nil, err
		}
		if err := tx.lockOrAcceptExisting(ctx); err != nil {
			return nil, err
		}
		if tx.disposition != 0 {
			return nil, nil
		}
		caller, err := reader.Agent(ctx)
		if err != nil {
			return nil, err
		}
		access, err := reader.agentToolAccess(ctx, toolcatalog.ToolNameMessageAgent, caller)
		if err != nil {
			return nil, err
		}
		if _, err := access.loadTarget(ctx, tx.tx, caller, input.TargetAgentID); err != nil {
			return nil, err
		}
		actor, err := AgentActorParams(caller.OrgID, caller)
		if err != nil {
			return nil, err
		}
		callerID, err := publicid.Encode(publicid.KindAgent, caller.ID)
		if err != nil {
			return nil, err
		}
		content, raw, err := textInputContentBlocks(fmt.Sprintf(
			"Message from agent %q (%s):\n\n%s", subagentDisplayName(caller), callerID, input.Message,
		))
		if err != nil {
			return nil, err
		}
		metadata, err := json.Marshal(map[string]any{"agent_message": map[string]string{"agent_id": callerID}})
		if err != nil {
			return nil, err
		}
		result, err := admitAgentContentInputTx(ctx, tx.unit, tx.q, CreateAgentContentInputInput{
			ProjectID: tx.input.ProjectID, AgentID: input.TargetAgentID, Actor: actor,
			ContentBlocks: raw, Metadata: metadata, DeliveryMode: DeliveryModeQueued,
			IdempotencyScope: "agent_message", IdempotencyKey: "tool_call:" + tx.input.ToolCallID.String(),
			sourceLinkKind: oteltrace.LinkMessageFrom, sourceToolCallID: tx.input.ToolCallID,
		}, content)
		if err != nil {
			return nil, err
		}
		completed, err := completion(result.agentInput)
		if err != nil {
			return nil, err
		}
		_, err = tx.completeToolCall(ctx, completed)
		return result.agentInput, err
	})
}
