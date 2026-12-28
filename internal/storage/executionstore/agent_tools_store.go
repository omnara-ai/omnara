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
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

type AgentToolTarget struct {
	ParentID             uuid.UUID
	Key                  string
	RunningProcessCount  int
	WorkingSubagentCount int
	ProfileID            uuid.UUID
	CreatedAt            time.Time
	ID                   uuid.UUID
	Name                 string
	State                string
	LastActivityAt       time.Time
}

// These are the only caller fields used to authorize agent tools. The
// original policy still comes from the model call that requested the tool.
type agentToolCaller struct {
	ID, ProjectID, ParentAgentID, CurrentConfigID uuid.UUID
	State                                         AgentState
}

func (agent AgentRecord) toolCaller() agentToolCaller {
	return agentToolCaller{
		ID: agent.ID, ProjectID: agent.ProjectID, ParentAgentID: agent.ParentAgentID,
		CurrentConfigID: agent.CurrentConfigID, State: agent.State,
	}
}

func (r *ToolCallReader) agentToolCaller(ctx context.Context) (agentToolCaller, error) {
	if read := r.transaction.claimedRead; read != nil {
		return read.caller, nil
	}
	agent, err := r.Agent(ctx)
	return agent.toolCaller(), err
}

type agentToolAccess struct {
	name             string
	original         agentconfig.RuntimeContract
	originalConfigID uuid.UUID
	currentConfigID  uuid.UUID
	policy           agentconfig.AgentToolPolicy
}

func loadAgentToolAccess(
	ctx context.Context, q *dbsqlc.Queries, caller agentToolCaller, contextID uuid.UUID, name string,
) (*agentToolAccess, error) {
	original, config, err := loadToolRuntimeContract(ctx, q, caller.ProjectID, caller.ID, contextID)
	if err != nil {
		return nil, err
	}
	return &agentToolAccess{name: name, original: original, originalConfigID: config.ID}, nil
}

func (access *agentToolAccess) refresh(ctx context.Context, q *dbsqlc.Queries, caller agentToolCaller) error {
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
	policy, err := agentconfig.ResolveAgentToolPolicy(access.original, current, access.name, caller.ParentAgentID)
	if err != nil {
		return storeerr.InvalidRequest(err)
	}
	access.policy = policy
	access.currentConfigID = caller.CurrentConfigID
	return nil
}

func (r *ToolCallReader) agentToolAccess(
	ctx context.Context, name string, caller agentToolCaller,
) (*agentToolAccess, error) {
	tx := r.transaction
	if err := tx.requireRuntime(); err != nil {
		return nil, err
	}
	if read := tx.claimedRead; read != nil && tx.agentAccess == nil {
		if read.call.ID != tx.input.ToolCallID || read.call.Name != name || read.call.Type != toolcatalog.ToolTypeBuiltIn {
			return nil, storeerr.ErrInvalidRequest
		}
		original, err := agentconfig.RuntimeContractFromCompiled(read.config.CompiledDefinition,
			read.config.EffectiveDefinitionHash)
		if err != nil {
			return nil, err
		}
		tx.agentAccess = &agentToolAccess{name: name, original: original, originalConfigID: read.config.ID}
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
	agent, err := loadAgentInProjectTx(ctx, s.pool, projectID, callerID)
	if err != nil {
		return err
	}
	caller := agent.toolCaller()
	access, err := loadAgentToolAccess(ctx, s.q, caller, contextID, name)
	if err != nil {
		return err
	}
	if err := access.refresh(ctx, s.q, caller); err != nil {
		return err
	}
	if _, err := access.loadTarget(ctx, s.pool, caller, targetID); err != nil {
		return err
	}
	if turnID != uuid.Nil {
		return checkAgentToolTurn(ctx, s.q, projectID, targetID, turnID)
	}
	return nil
}

func (access *agentToolAccess) loadTarget(
	ctx context.Context, db dbsqlc.DBTX, caller agentToolCaller, id uuid.UUID,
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
	if !access.policy.Allows(caller.ID, id, target.ParentAgentID, target.AgentProfileID) {
		return AgentRecord{}, agentToolTargetUnavailable()
	}
	if access.name == toolcatalog.ToolNameSendAgentMessage && target.State != AgentStateActive {
		return AgentRecord{}, storeerr.InvalidRequest(errors.New("agent is archived"))
	}
	return target, nil
}

type AgentListPage struct {
	After    listing.KeysetCursor
	Limit    int32
	Relation string
}

func (r *ToolCallReader) ListConfiguredToolAgents(
	ctx context.Context, page AgentListPage,
) ([]AgentToolTarget, error) {
	if page.Limit < 1 || page.Limit > toolcatalog.MaxAgentListPageSize {
		return nil, storeerr.ErrInvalidRequest
	}
	caller, err := r.agentToolCaller(ctx)
	if err != nil {
		return nil, err
	}
	access, err := r.agentToolAccess(ctx, toolcatalog.ToolNameListAgents, caller)
	if err != nil {
		return nil, err
	}
	policy := access.policy
	includeSubagents := page.Relation == "all" || page.Relation == "subagent"
	includePeers := (page.Relation == "all" || page.Relation == "peer") &&
		policy.Original.HasPeers() && policy.Current.HasPeers()
	if !includeSubagents && !includePeers {
		return []AgentToolTarget{}, nil
	}

	var cursorAt *time.Time
	var cursorID *uuid.UUID
	if page.After.Set {
		cursorAt, cursorID = &page.After.CreatedAt, &page.After.ID
	}
	if !includePeers {
		rows, err := r.transaction.q.ListToolSubagents(ctx, dbsqlc.ListToolSubagentsParams{
			ProjectID: caller.ProjectID, CallerAgentID: caller.ID, RowLimit: page.Limit + 1,
			CursorCreatedAt: cursorAt, CursorID: cursorID,
		})
		if err != nil {
			return nil, err
		}
		result := make([]AgentToolTarget, 0, len(rows))
		for _, row := range rows {
			result = append(result, listedAgentTarget(dbsqlc.ListConfiguredToolAgentsRow(row)))
		}
		return result, nil
	}
	rows, err := r.transaction.q.ListConfiguredToolAgents(ctx, dbsqlc.ListConfiguredToolAgentsParams{
		ProjectID: caller.ProjectID, CallerAgentID: caller.ID, RowLimit: page.Limit + 1,
		CursorCreatedAt: cursorAt, CursorID: cursorID, IncludeSubagents: includeSubagents,
		OriginalAll: policy.Original.AllProjectAgents, CurrentAll: policy.Current.AllProjectAgents,
		OriginalAgents: policy.Original.AgentIDs, OriginalProfiles: policy.Original.AgentProfileIDs,
		CurrentAgents: policy.Current.AgentIDs, CurrentProfiles: policy.Current.AgentProfileIDs,
	})
	if err != nil {
		return nil, err
	}
	result := make([]AgentToolTarget, 0, len(rows))
	for _, row := range rows {
		result = append(result, listedAgentTarget(row))
	}
	return result, nil
}

func listedAgentTarget(row dbsqlc.ListConfiguredToolAgentsRow) AgentToolTarget {
	return AgentToolTarget{
		ID: row.ID, Name: row.Name, ProfileID: storeutil.IDFromPtr(row.AgentProfileID),
		ParentID: storeutil.IDFromPtr(row.ParentAgentID), Key: row.SubagentKey, CreatedAt: row.CreatedAt,
		RunningProcessCount: int(row.RunningProcessCount), WorkingSubagentCount: int(row.WorkingSubagentCount),
		State: row.ActivityState, LastActivityAt: row.LastActivityAt}
}

func (r *ToolCallReader) readAgentToolTarget(ctx context.Context, id uuid.UUID) (AgentToolTarget, error) {
	caller, err := r.agentToolCaller(ctx)
	if err != nil {
		return AgentToolTarget{}, err
	}
	access, err := r.agentToolAccess(ctx, toolcatalog.ToolNameReadAgent, caller)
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
	return AgentToolTarget{ID: id, Name: target.Name, CreatedAt: target.CreatedAt, ProfileID: target.AgentProfileID,
		ParentID: target.ParentAgentID, Key: target.SubagentKey,
		RunningProcessCount: activity.RunningProcesses.Count, WorkingSubagentCount: activity.WorkingSubagents.Count,
		State: activity.State, LastActivityAt: activity.LastActivityAt}, nil
}

func agentToolTargetUnavailable() error {
	return storeerr.InvalidRequest(errors.New("agent is unavailable to this tool"))
}

type agentToolReadCommand struct {
	completion ToolCallCompletionInput
	targets    []AgentToolTarget
}

func CompleteAgentToolRead(completion ToolCallCompletionInput, returnedTargets []AgentToolTarget) ToolCallCommand {
	return agentToolReadCommand{completion, returnedTargets}
}

func (cmd agentToolReadCommand) resolve(ctx context.Context, tx *toolCallTransaction) (any, bool, error) {
	return replayableToolCommand(replayCompletion(cmd.completion), nil).resolve(ctx, tx)
}

func (cmd agentToolReadCommand) apply(ctx context.Context, tx *toolCallTransaction) (any, error) {
	if err := tx.lockOrAcceptExisting(ctx); err != nil || tx.disposition != 0 {
		return nil, err
	}
	if err := cmd.check(ctx, &ToolCallReader{transaction: tx}); err != nil {
		return nil, err
	}
	return tx.completeToolCall(ctx, cmd.completion)
}

// PrepareClaimedAgentRead runs the same access check as dispatch. The claim
// already holds the caller lock, and no result is written until the whole
// batch has passed validation. Other commands require normal dispatch.
func (r *ToolCallReader) PrepareClaimedAgentRead(ctx context.Context,
	command ToolCallCommand) (ToolCallCompletionInput, bool, error) {
	cmd, ok := command.(agentToolReadCommand)
	if !ok {
		return ToolCallCompletionInput{}, false, nil
	}
	if err := cmd.check(ctx, r); err != nil {
		return ToolCallCompletionInput{}, false, err
	}
	return cmd.completion, true, nil
}

func (cmd agentToolReadCommand) check(ctx context.Context, reader *ToolCallReader) error {
	tx := reader.transaction
	access := tx.agentAccess
	if access == nil ||
		(access.name != toolcatalog.ToolNameListAgents && access.name != toolcatalog.ToolNameReadAgent) ||
		(access.name == toolcatalog.ToolNameReadAgent && len(cmd.targets) != 1) {
		return storeerr.ErrInvalidRequest
	}
	caller, err := reader.agentToolCaller(ctx)
	if err != nil {
		return err
	}
	if err := access.refresh(ctx, tx.q, caller); err != nil {
		return err
	}
	for _, target := range cmd.targets {
		if !access.policy.Allows(caller.ID, target.ID, target.ParentID, target.ProfileID) {
			return agentToolTargetUnavailable()
		}
	}
	return nil
}

func (r *ToolCallReader) ReadConfiguredAgentTurns(
	ctx context.Context, id uuid.UUID, before int64, limit int32,
) (AgentToolTarget, AgentTurnPage, error) {
	target, err := r.readAgentToolTarget(ctx, id)
	if err != nil {
		return AgentToolTarget{}, AgentTurnPage{}, err
	}
	turns, err := listAgentTurnsForReadTx(
		ctx, r.transaction.q, r.transaction.input.ProjectID, id, before, HistoryPageRequest{Limit: limit},
	)
	return target, turns, err
}

func (r *ToolCallReader) ReadConfiguredAgentTurnEvents(
	ctx context.Context, id, turnID uuid.UUID, before int64, limit int32,
) (AgentToolTarget, AgentEventPage, error) {
	target, err := r.readAgentToolTarget(ctx, id)
	if err != nil {
		return AgentToolTarget{}, AgentEventPage{}, err
	}
	projectID := r.transaction.input.ProjectID
	if err := checkAgentToolTurn(ctx, r.transaction.q, projectID, id, turnID); err != nil {
		return AgentToolTarget{}, AgentEventPage{}, err
	}
	events, err := listTurnEventsForReadTx(
		ctx, r.transaction.q, projectID, id, turnID, before, HistoryPageRequest{Limit: limit},
	)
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

type SendAgentMessageInput struct {
	TargetAgentID uuid.UUID
	Message       string
}

func SendAgentMessageForToolCall(
	input SendAgentMessageInput, completion ToolCallCompletionBuilder[AgentRecord],
) ToolCallCommand {
	return replayableToolCommand(replayAsyncTool, func(ctx context.Context, tx *toolCallTransaction) (any, error) {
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
		identity := caller.toolCaller()
		access, err := reader.agentToolAccess(ctx, toolcatalog.ToolNameSendAgentMessage, identity)
		if err != nil {
			return nil, err
		}
		target, err := access.loadTarget(ctx, tx.tx, identity, input.TargetAgentID)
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
		message := input.Message
		origin := "parent_message"
		if target.ParentAgentID == uuid.Nil {
			origin = "agent_message"
			message = fmt.Sprintf("Message from agent %q (%s). Your final response is not forwarded to this sender. "+
				"To notify them, use send_agent_message with their agent_id if you have access.\n\n%s",
				subagentDisplayName(caller), callerID, message)
		}
		content, raw, err := textInputContentBlocks(message)
		if err != nil {
			return nil, err
		}
		metadata, err := json.Marshal(map[string]any{origin: map[string]string{"agent_id": callerID}})
		if err != nil {
			return nil, err
		}
		_, err = admitAgentContentInputTx(ctx, tx.unit, tx.q, CreateAgentContentInputInput{
			ProjectID: tx.input.ProjectID, AgentID: input.TargetAgentID, Actor: actor,
			ContentBlocks: raw, Metadata: metadata, DeliveryMode: DeliveryModeSteering, CancelOpenInteractions: true,
			IdempotencyScope: subagentMessageIdempotencyScope, IdempotencyKey: "tool_call:" + tx.input.ToolCallID.String(),
			sourceLinkKind: oteltrace.LinkMessageFrom, sourceToolCallID: tx.input.ToolCallID,
		}, content)
		if err != nil {
			return nil, err
		}
		completed, err := completion(target)
		if err != nil {
			return nil, err
		}
		_, err = tx.completeToolCall(ctx, completed)
		return nil, err
	})
}
