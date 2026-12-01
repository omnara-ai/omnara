package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/oteltrace"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

type AgentToolTarget struct {
	ID             uuid.UUID
	Name           string
	State          string
	LastActivityAt time.Time
}

func (r *ToolCallReader) agentToolTargets(ctx context.Context, name string) ([]uuid.UUID, error) {
	call, err := r.GetToolCall(ctx)
	if err != nil {
		return nil, err
	}
	if call.Name != name {
		return nil, storeerr.ErrInvalidRequest
	}
	original, config, err := r.RuntimeContract(ctx, call.ModelCallContextID)
	if err != nil {
		return nil, err
	}
	agent, err := r.Agent(ctx)
	if err != nil {
		return nil, err
	}
	if agent.State != AgentStateActive {
		return nil, storeerr.ErrStateTransitionConflict
	}
	current := original
	if config.ID != agent.CurrentConfigID {
		currentConfig, err := r.GetAgentConfig(ctx, agent.CurrentConfigID)
		if err != nil {
			return nil, err
		}
		current, err = agentconfig.RuntimeContractFromCompiled(
			currentConfig.CompiledDefinition, currentConfig.EffectiveDefinitionHash,
		)
		if err != nil {
			return nil, err
		}
	}
	ids, err := agentconfig.AgentToolTargets(original, current, name)
	if err != nil {
		return nil, storeerr.InvalidRequest(err)
	}
	return slices.DeleteFunc(ids, func(id uuid.UUID) bool { return id == agent.ID }), nil
}

func (r *ToolCallReader) ListConfiguredToolAgents(ctx context.Context) ([]AgentToolTarget, error) {
	ids, err := r.agentToolTargets(ctx, toolcatalog.ToolNameListProjectAgents)
	if err != nil {
		return nil, err
	}
	return r.configuredToolAgents(ctx, ids)
}

func (r *ToolCallReader) configuredToolAgents(ctx context.Context, ids []uuid.UUID) ([]AgentToolTarget, error) {
	rows, err := r.transaction.q.ListConfiguredToolAgents(ctx, dbsqlc.ListConfiguredToolAgentsParams{
		ProjectID: r.transaction.input.ProjectID, AgentIds: ids, CallerAgentID: r.transaction.input.AgentID,
	})
	if err != nil {
		return nil, err
	}
	result := make([]AgentToolTarget, 0, len(rows))
	for _, row := range rows {
		result = append(result, AgentToolTarget{ID: row.ID, Name: row.Name,
			State: row.ActivityState, LastActivityAt: row.LastActivityAt})
	}
	return result, nil
}

func (r *ToolCallReader) resolveAgentToolTarget(
	ctx context.Context, name string, id uuid.UUID,
) (AgentToolTarget, error) {
	ids, err := r.agentToolTargets(ctx, name)
	if err != nil {
		return AgentToolTarget{}, err
	}
	if !slices.Contains(ids, id) {
		return AgentToolTarget{}, agentToolTargetUnavailable()
	}
	targets, err := r.configuredToolAgents(ctx, []uuid.UUID{id})
	if err != nil {
		return AgentToolTarget{}, err
	}
	if len(targets) != 1 {
		return AgentToolTarget{}, agentToolTargetUnavailable()
	}
	return targets[0], nil
}

func agentToolTargetUnavailable() error {
	return storeerr.InvalidRequest(errors.New("agent is unavailable to this tool"))
}

func CompleteAgentToolRead(
	name string, targetIDs []uuid.UUID, completion ToolCallCompletionInput,
) ToolCallCommand {
	return toolCallCommandFunc(func(ctx context.Context, tx *toolCallTransaction) (any, error) {
		if name != toolcatalog.ToolNameListProjectAgents && name != toolcatalog.ToolNameReadAgentEvents {
			return nil, storeerr.ErrInvalidRequest
		}
		if err := tx.lockOrAcceptExisting(ctx); err != nil {
			return nil, err
		}
		if tx.disposition != 0 {
			return nil, nil
		}
		reader := &ToolCallReader{transaction: tx}
		ids, err := reader.agentToolTargets(ctx, name)
		if err != nil {
			return nil, err
		}
		for _, id := range targetIDs {
			if !slices.Contains(ids, id) {
				return nil, agentToolTargetUnavailable()
			}
		}
		return tx.completeToolCall(ctx, completion)
	})
}

func (r *ToolCallReader) ReadConfiguredAgentTurns(
	ctx context.Context, id uuid.UUID, before int64, limit int32,
) (AgentToolTarget, []AgentTurnReadRecord, error) {
	target, err := r.resolveAgentToolTarget(ctx, toolcatalog.ToolNameReadAgentEvents, id)
	if err != nil {
		return AgentToolTarget{}, nil, err
	}
	turns, err := listAgentTurnsForReadTx(ctx, r.transaction.q, r.transaction.input.ProjectID, id, before, limit)
	return target, turns, err
}

func (r *ToolCallReader) ReadConfiguredAgentTurnEvents(
	ctx context.Context, id, turnID uuid.UUID, before int64, limit int32,
) (AgentToolTarget, []AgentEventReadRecord, error) {
	target, err := r.resolveAgentToolTarget(ctx, toolcatalog.ToolNameReadAgentEvents, id)
	if err != nil {
		return AgentToolTarget{}, nil, err
	}
	projectID := r.transaction.input.ProjectID
	owned, err := r.transaction.q.AgentTurnExistsInProject(ctx, dbsqlc.AgentTurnExistsInProjectParams{
		ProjectID: projectID, AgentID: id, ID: turnID,
	})
	if err != nil {
		return AgentToolTarget{}, nil, err
	}
	if !owned {
		return AgentToolTarget{}, nil, storeerr.InvalidRequest(errors.New("turn_id does not belong to this agent"))
	}
	events, err := listTurnEventsForReadTx(ctx, r.transaction.q, projectID, id, turnID, before, limit)
	return target, events, err
}

type MessageAgentInput struct {
	TargetAgentID uuid.UUID
	Message       string
}

func MessageAgentForToolCall(
	input MessageAgentInput, completion ToolCallCompletionBuilder[AgentInputRecord],
) ToolCallCommand {
	return toolCallCommandFunc(func(ctx context.Context, tx *toolCallTransaction) (any, error) {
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
		target, err := reader.resolveAgentToolTarget(ctx, toolcatalog.ToolNameMessageAgent, input.TargetAgentID)
		if err != nil {
			return nil, err
		}
		if target.State == SubagentStateArchived {
			return nil, storeerr.InvalidRequest(errors.New("agent is archived"))
		}
		caller, err := reader.Agent(ctx)
		if err != nil {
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
