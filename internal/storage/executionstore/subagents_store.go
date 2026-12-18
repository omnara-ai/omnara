package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/resourceguard"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

const (
	subagentMessageIdempotencyScope = "subagent_message"

	SubagentStateRunning              = "running"
	SubagentStateIdle                 = "idle"
	SubagentStateWaitingOnInteraction = "waiting_on_interaction"
	SubagentStateArchived             = "archived"
)

type SubagentLaunch struct {
	ParentAgentID uuid.UUID
	Key           string
	MaxInstances  *int
	MaxSubagents  *int
	MaxDepth      int
}

type SubagentStatus struct {
	AgentID           uuid.UUID
	Name              string
	Key               string
	State             string
	LastActivityAt    time.Time
	Archived          bool
	HasOpenQuestion   bool
	HasOpenPermission bool
	AgentActivityWork
}

const MaxAgentActivityIDs = 20

type AgentActivityWork struct {
	OpenQuestionCount          int
	OpenPermissionRequestCount int
	RunningProcesses           AgentActivityIDs
	WorkingSubagents           AgentActivityIDs
}

type AgentActivityIDs struct {
	Count int
	IDs   []uuid.UUID
}

func agentActivityIDs(ids []uuid.UUID) AgentActivityIDs {
	return AgentActivityIDs{Count: len(ids), IDs: ids[:min(len(ids), MaxAgentActivityIDs)]}
}

func agentActivityWork(
	archived bool,
	openQuestions, openPermissions int32,
	processIDs, subagentIDs []uuid.UUID,
) AgentActivityWork {
	if archived {
		return AgentActivityWork{}
	}
	return AgentActivityWork{
		OpenQuestionCount:          int(openQuestions),
		OpenPermissionRequestCount: int(openPermissions),
		RunningProcesses:           agentActivityIDs(processIDs),
		WorkingSubagents:           agentActivityIDs(subagentIDs),
	}
}

func AgentActorParams(orgID uuid.UUID, agent AgentRecord) (*ActorParams, error) {
	tenantID, err := publicid.Encode(publicid.KindOrganization, orgID)
	if err != nil {
		return nil, fmt.Errorf("encode agent actor tenant: %w", err)
	}
	agentPublicID, err := publicid.Encode(publicid.KindAgent, agent.ID)
	if err != nil {
		return nil, fmt.Errorf("encode agent actor principal: %w", err)
	}
	return &ActorParams{
		Provider:         ActorProviderOmnara,
		ProviderTenantID: tenantID,
		ProviderUserID:   agentPublicID,
	}, nil
}

func subagentDisplayName(agent AgentRecord) string {
	if agent.Name != "" {
		return agent.Name
	}
	if agent.SubagentKey != "" {
		return agent.SubagentKey
	}
	return "agent"
}

func lockSubagentParentSourcesTx(ctx context.Context, tx dbsqlc.DBTX, launch SubagentLaunch) error {
	if launch.ParentAgentID == uuid.Nil || launch.Key == "" {
		return errors.New("subagent launch requires a parent agent and key")
	}
	if launch.MaxDepth < 1 || launch.MaxDepth > agentconfig.MaxSubagentDepth {
		return fmt.Errorf("subagent launch max depth must be between 1 and %d", agentconfig.MaxSubagentDepth)
	}
	return lifecyclelock.AgentSourcesShared(ctx, tx, launch.ParentAgentID)
}

func (s *Store) AgentDepth(ctx context.Context, projectID, agentID uuid.UUID) (int, error) {
	if projectID == uuid.Nil || agentID == uuid.Nil {
		return 0, errors.New("project id and agent id are required")
	}
	depth, err := s.q.CountAgentAncestors(
		ctx,
		dbsqlc.CountAgentAncestorsParams{ProjectID: projectID, AgentID: agentID},
	)
	if err != nil {
		return 0, fmt.Errorf("count agent ancestors: %w", err)
	}
	return int(depth), nil
}

func lockParentMachineBindingsForSharingTx(
	ctx context.Context,
	tx dbsqlc.DBTX,
	qtx *dbsqlc.Queries,
	orgID, projectID, parentAgentID uuid.UUID,
) ([]dbsqlc.ListParentMachineBindingsForSharingRow, error) {
	sharedBindings, err := qtx.ListParentMachineBindingsForSharing(
		ctx,
		dbsqlc.ListParentMachineBindingsForSharingParams{ProjectID: projectID, AgentID: parentAgentID},
	)
	if err != nil {
		return nil, fmt.Errorf("list parent machine bindings: %w", err)
	}
	machineRefs := make([]lifecyclelock.MachineRef, 0, len(sharedBindings))
	for _, row := range sharedBindings {
		machineRefs = append(machineRefs, lifecyclelock.MachineRef{OrgID: orgID, MachineID: row.MachineID})
	}
	if err := lifecyclelock.Machines(ctx, tx, machineRefs); err != nil {
		return nil, err
	}
	revalidated, err := qtx.ListParentMachineBindingsForSharing(
		ctx,
		dbsqlc.ListParentMachineBindingsForSharingParams{
			ProjectID: projectID, AgentID: parentAgentID,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("revalidate parent machine bindings: %w", err)
	}
	if !slices.EqualFunc(
		sharedBindings,
		revalidated,
		func(a, b dbsqlc.ListParentMachineBindingsForSharingRow) bool {
			return a.MachineID == b.MachineID && a.ProjectMachineGrantID == b.ProjectMachineGrantID
		},
	) {
		return nil, fmt.Errorf(
			"parent machine bindings changed during launch: %w",
			storeutil.ErrRetryTransaction,
		)
	}
	return revalidated, nil
}

func admitSubagentLaunchTx(
	ctx context.Context,
	unit *agentexecution.Unit,
	qtx *dbsqlc.Queries,
	plan agentexecution.MutationPlan,
	projectID uuid.UUID,
	launch SubagentLaunch,
) error {
	tx := unit.DB()
	if err := unit.LockAgents(ctx, plan); err != nil {
		return err
	}

	parent, err := loadAgentInProjectTx(ctx, tx, projectID, launch.ParentAgentID)
	if err != nil {
		return err
	}
	if parent.State != AgentStateActive {
		return fmt.Errorf("parent agent is archived: %w", storeerr.ErrStateTransitionConflict)
	}
	depth, err := qtx.CountAgentAncestors(ctx, dbsqlc.CountAgentAncestorsParams{
		ProjectID: projectID,
		AgentID:   launch.ParentAgentID,
	})
	if err != nil {
		return fmt.Errorf("count subagent ancestors: %w", err)
	}
	if int(depth)+1 > launch.MaxDepth {
		return storeerr.InvalidRequest(
			fmt.Errorf("subagent depth limit of %d reached", launch.MaxDepth),
		)
	}
	siblings, err := qtx.CountActiveChildAgentsForLaunch(ctx, dbsqlc.CountActiveChildAgentsForLaunchParams{
		SubagentKey:   launch.Key,
		ProjectID:     projectID,
		ParentAgentID: &launch.ParentAgentID,
	})
	if err != nil {
		return fmt.Errorf("count active subagents: %w", err)
	}
	if launch.MaxInstances != nil && int(siblings.SameKey) >= *launch.MaxInstances {
		return resourceguard.LimitExceeded(
			fmt.Sprintf("active subagents for key %q", launch.Key),
			int64(*launch.MaxInstances),
		)
	}
	if launch.MaxSubagents != nil && int(siblings.Total) >= *launch.MaxSubagents {
		return resourceguard.LimitExceeded("active subagents", int64(*launch.MaxSubagents))
	}
	return nil
}

func shareParentMachineBindingsTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID, childAgentID uuid.UUID,
	rows []dbsqlc.ListParentMachineBindingsForSharingRow,
) ([]AgentMachineBindingRecord, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	bindings := make([]AgentMachineBindingRecord, 0, len(rows))
	for _, row := range rows {
		binding, err := insertAgentMachineBindingTx(ctx, qtx, insertAgentMachineBindingInput{
			ProjectID:             projectID,
			AgentID:               childAgentID,
			ProjectMachineGrantID: row.ProjectMachineGrantID,
			BindingKind:           MachineBindingKindExplicit,
			Description:           row.Description,
			Cwd:                   row.Cwd,
			EnvOverlay:            row.EnvOverlay,
			SecretEnvOverlay:      row.SecretEnvOverlay,
			Metadata:              json.RawMessage(`{"shared_from_parent":"true"}`),
		})
		if err != nil {
			return nil, err
		}
		bindings = append(bindings, binding)
	}
	return bindings, nil
}

func subagentStatusFromSQLC(row dbsqlc.ListChildAgentsRow) SubagentStatus {
	status := SubagentStatus{
		AgentID:           row.ID,
		Name:              row.Name,
		Key:               row.SubagentKey,
		LastActivityAt:    row.LastActivityAt,
		State:             row.ActivityState,
		Archived:          row.State == string(AgentStateArchived),
		HasOpenQuestion:   row.OpenQuestionCount > 0,
		HasOpenPermission: row.OpenPermissionCount > 0,
	}
	status.AgentActivityWork = agentActivityWork(
		status.Archived,
		row.OpenQuestionCount,
		row.OpenPermissionCount,
		row.BackgroundProcessIds,
		row.WorkingSubagentIds,
	)
	return status
}

func listChildAgentsTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID, parentAgentID uuid.UUID,
	includeArchived bool,
) ([]SubagentStatus, error) {
	rows, err := qtx.ListChildAgents(ctx, dbsqlc.ListChildAgentsParams{
		ProjectID:       projectID,
		ParentAgentID:   &parentAgentID,
		IncludeArchived: includeArchived,
	})
	if err != nil {
		return nil, fmt.Errorf("list subagents: %w", err)
	}
	out := make([]SubagentStatus, 0, len(rows))
	for _, row := range rows {
		out = append(out, subagentStatusFromSQLC(row))
	}
	return out, nil
}

func (r *ToolCallReader) ResolveSubagent(ctx context.Context, agentPublicID string) (SubagentStatus, error) {
	return resolveSubagentTx(
		ctx, r.transaction.q, r.transaction.input.ProjectID, r.transaction.input.AgentID, agentPublicID,
	)
}

func resolveSubagentTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID, parentAgentID uuid.UUID,
	agentPublicID string,
) (SubagentStatus, error) {
	agentID, err := publicid.Decode(publicid.KindAgent, strings.TrimSpace(agentPublicID))
	if err != nil {
		return SubagentStatus{}, storeerr.InvalidRequest(fmt.Errorf("agent_id: %w", err))
	}
	children, err := listChildAgentsTx(ctx, qtx, projectID, parentAgentID, true)
	if err != nil {
		return SubagentStatus{}, err
	}
	for _, child := range children {
		if child.AgentID == agentID {
			return child, nil
		}
	}
	return SubagentStatus{}, storeerr.InvalidRequest(
		fmt.Errorf("no subagent matches agent_id %q", agentPublicID),
	)
}

func textInputContentBlocks(text string) ([]CreateContentBlockInput, json.RawMessage, error) {
	contentBlocks := []CreateContentBlockInput{{
		Ordinal:     0,
		BlockKind:   ContentBlockKindText,
		TextContent: text,
	}}
	contentBlocksJSON, err := marshalAgentInputContentBlocks(contentBlocks)
	if err != nil {
		return nil, nil, err
	}
	return contentBlocks, contentBlocksJSON, nil
}

type ListAgentInteractionsInput struct {
	ProjectID uuid.UUID
	AgentIDs  []uuid.UUID
	State     AgentInteractionState
	Limit     int
	After     listing.KeysetCursor
}

type AgentTreeInteraction struct {
	AgentInteractionRecord
	AgentName   string
	SubagentKey string
}

type ListAgentInteractionsResult struct {
	Interactions []AgentTreeInteraction
	HasMore      bool
}

func (s *Store) ListAgentInteractions(
	ctx context.Context,
	input ListAgentInteractionsInput,
) (ListAgentInteractionsResult, error) {
	if input.State != "" && !input.State.Valid() {
		return ListAgentInteractionsResult{}, fmt.Errorf("invalid interaction state %q", input.State)
	}
	if input.ProjectID == uuid.Nil || len(input.AgentIDs) == 0 {
		return ListAgentInteractionsResult{}, errors.New("project and at least one agent are required")
	}
	if input.Limit <= 0 {
		return ListAgentInteractionsResult{}, errors.New("limit must be positive")
	}
	params := dbsqlc.ListAgentInteractionsForAgentsParams{
		ProjectID: input.ProjectID,
		AgentIds:  input.AgentIDs,
		State:     string(input.State),
		RowLimit:  int64(input.Limit) + 1,
	}
	if input.After.Set {
		createdAt := input.After.CreatedAt
		id := input.After.ID
		params.CursorCreatedAt = &createdAt
		params.CursorID = &id
	}
	if len(input.AgentIDs) == 1 {
		rows, err := s.q.ListAgentInteractionsForAgent(ctx, dbsqlc.ListAgentInteractionsForAgentParams{
			ProjectID:       params.ProjectID,
			AgentID:         input.AgentIDs[0],
			State:           params.State,
			CursorCreatedAt: params.CursorCreatedAt,
			CursorID:        params.CursorID,
			RowLimit:        params.RowLimit,
		})
		if err != nil {
			return ListAgentInteractionsResult{}, fmt.Errorf("list agent interactions: %w", err)
		}
		converted := make([]dbsqlc.ListAgentInteractionsForAgentsRow, 0, len(rows))
		for _, row := range rows {
			converted = append(converted, dbsqlc.ListAgentInteractionsForAgentsRow(row))
		}
		return agentTreeInteractionsPage(converted, input.Limit), nil
	}
	rows, err := s.q.ListAgentInteractionsForAgents(ctx, params)
	if err != nil {
		return ListAgentInteractionsResult{}, fmt.Errorf("list agent interactions: %w", err)
	}
	return agentTreeInteractionsPage(rows, input.Limit), nil
}

type ListOpenProjectInteractionsInput struct {
	ProjectID       uuid.UUID
	AgentProfileID  *uuid.UUID
	InteractionKind AgentInteractionKind
	Limit           int
	After           listing.KeysetCursor
}

func (s *Store) ListOpenProjectInteractions(
	ctx context.Context,
	input ListOpenProjectInteractionsInput,
) (ListAgentInteractionsResult, error) {
	if input.ProjectID == uuid.Nil {
		return ListAgentInteractionsResult{}, errors.New("project is required")
	}
	if input.Limit <= 0 {
		return ListAgentInteractionsResult{}, errors.New("limit must be positive")
	}
	if input.InteractionKind != "" && !input.InteractionKind.Valid() {
		return ListAgentInteractionsResult{}, fmt.Errorf("invalid interaction kind %q", input.InteractionKind)
	}
	params := dbsqlc.ListOpenAgentInteractionsForProjectParams{
		ProjectID:       input.ProjectID,
		AgentProfileID:  input.AgentProfileID,
		InteractionKind: string(input.InteractionKind),
		RowLimit:        int64(input.Limit) + 1,
	}
	if input.After.Set {
		createdAt := input.After.CreatedAt
		id := input.After.ID
		params.CursorCreatedAt = &createdAt
		params.CursorID = &id
	}
	rows, err := s.q.ListOpenAgentInteractionsForProject(ctx, params)
	if err != nil {
		return ListAgentInteractionsResult{}, fmt.Errorf("list open project interactions: %w", err)
	}
	converted := make([]dbsqlc.ListAgentInteractionsForAgentsRow, 0, len(rows))
	for _, row := range rows {
		converted = append(converted, dbsqlc.ListAgentInteractionsForAgentsRow(row))
	}
	return agentTreeInteractionsPage(converted, input.Limit), nil
}

func agentTreeInteractionsPage(
	rows []dbsqlc.ListAgentInteractionsForAgentsRow,
	limit int,
) ListAgentInteractionsResult {
	result := ListAgentInteractionsResult{}
	if len(rows) > limit {
		result.HasMore = true
		rows = rows[:limit]
	}
	result.Interactions = make([]AgentTreeInteraction, 0, len(rows))
	for _, row := range rows {
		result.Interactions = append(result.Interactions, AgentTreeInteraction{
			AgentInteractionRecord: agentInteractionRecordFromSQLC(dbsqlc.AgentInteractionReadProjection{
				ID:                  row.ID,
				ProjectID:           row.ProjectID,
				AgentID:             row.AgentID,
				TurnID:              row.TurnID,
				ModelCallContextID:  row.ModelCallContextID,
				ToolCallID:          row.ToolCallID,
				ProviderCallID:      row.ProviderCallID,
				InteractionKind:     row.InteractionKind,
				State:               row.State,
				Request:             row.Request,
				Resolution:          row.Resolution,
				ResolvedByInputID:   row.ResolvedByInputID,
				ResolvedByActorID:   row.ResolvedByActorID,
				CreatedAt:           row.CreatedAt,
				ResolvedAt:          row.ResolvedAt,
				Destination:         row.Destination,
				PresentationReceipt: row.PresentationReceipt,
			}),
			AgentName:   row.AgentName,
			SubagentKey: row.SubagentKey,
		})
	}
	return result
}

func LaunchSubagentForToolCall(
	input LaunchAgentInput,
	completion ToolCallCompletionBuilder[LaunchAgentResult],
) ToolCallCommand {
	return toolCallCommandFunc(func(ctx context.Context, tx *toolCallTransaction) (any, error) {
		if completion == nil {
			return nil, errors.New("subagent launch completion builder is required")
		}
		input, err := validateLaunchAgentInput(input)
		if err != nil {
			return nil, err
		}
		if input.Subagent == nil || input.Subagent.ParentAgentID != tx.input.AgentID {
			return nil, errors.New("subagent launch must name the calling agent as parent")
		}
		input.spawnSourceToolCallID = tx.input.ToolCallID
		result, err := tx.store.launchAgentTx(ctx, tx.unit, tx.q, input)
		if err != nil {
			return nil, err
		}
		if err := tx.lockForMutation(ctx); err != nil {
			return nil, err
		}
		toolCompletion, err := completion(result)
		if err != nil {
			return nil, err
		}
		if _, err := tx.completeToolCall(ctx, toolCompletion); err != nil {
			return nil, err
		}
		return result, nil
	})
}

type StopSubagentInput struct {
	TargetAgentID uuid.UUID
	Archive       bool
}

func StopSubagentForToolCall(
	input StopSubagentInput,
	completion ToolCallCompletionInput,
) ToolCallCommand {
	return toolCallCommandFunc(func(ctx context.Context, tx *toolCallTransaction) (any, error) {
		if err := enterActiveAgentProjectTx(ctx, tx.tx, tx.q, tx.input.ProjectID); err != nil {
			return nil, err
		}
		child, err := loadAgentInProjectTx(ctx, tx.tx, tx.input.ProjectID, input.TargetAgentID)
		if err != nil {
			return nil, err
		}
		if child.ParentAgentID != tx.input.AgentID {
			return nil, storeerr.InvalidRequest(errors.New("target agent is not a subagent of this agent"))
		}
		var machines []MachineRecord
		if input.Archive {
			machines, err = archiveAgentTreeTx(
				ctx,
				tx.unit,
				tx.q,
				child.ProjectID,
				child.ID,
				nil,
			)
			if err != nil {
				return nil, err
			}
		} else if err := tx.cancelSubagent(ctx, child); err != nil {
			return nil, err
		}
		if err := tx.lockForMutation(ctx); err != nil {
			return nil, err
		}
		if _, err := tx.completeToolCall(ctx, completion); err != nil {
			return nil, err
		}
		return machines, nil
	})
}

func (t *toolCallTransaction) cancelSubagent(ctx context.Context, child AgentRecord) error {
	if err := t.requireRuntime(); err != nil {
		return err
	}
	if child.State != AgentStateActive {
		return storeerr.InvalidRequest(errors.New("subagent is archived"))
	}
	if err := t.unit.LockAgentRefs(ctx, []lifecyclelock.AgentRef{
		{ProjectID: child.ProjectID, AgentID: child.ID},
		{ProjectID: t.input.ProjectID, AgentID: t.input.AgentID},
	},
		&agentexecution.RuntimeAuthority{AgentID: t.input.AgentID,
			RuntimeLockID: t.input.RuntimeLockID}); err != nil {
		return err
	}
	parent, err := loadAgentInProjectTx(ctx, t.tx, t.input.ProjectID, t.input.AgentID)
	if err != nil {
		return err
	}
	actor, err := AgentActorParams(parent.OrgID, parent)
	if err != nil {
		return err
	}
	actorID, err := resolveActorTx(ctx, t.q, child.ProjectID, actor)
	if err != nil {
		return err
	}
	h, err := t.unit.Handle(child.ProjectID, child.ID)
	if err != nil {
		return err
	}
	_, err = h.Cancel(ctx, agentexecution.CancelInput{ActorID: actorID, Reason: cancelReasonAgentCanceled,
		Message: "The model call was canceled by the parent agent."})
	return err
}

type idleArchiveCandidate struct {
	ProjectID uuid.UUID
	ID        uuid.UUID
}

func (s *Store) ArchiveIdleAgents(ctx context.Context, limit int) ([]MachineRecord, int, bool, error) {
	return s.archiveIdleAgents(ctx, nil, limit)
}

func (s *Store) archiveIdleAgents(
	ctx context.Context,
	asOf *time.Time,
	limit int,
) ([]MachineRecord, int, bool, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.q.ListIdleAgentsForArchive(
		ctx, dbsqlc.ListIdleAgentsForArchiveParams{AsOf: asOf, RowLimit: int32(limit)},
	)
	if err != nil {
		return nil, 0, false, fmt.Errorf("list idle agents: %w", err)
	}
	candidates := make([]idleArchiveCandidate, 0, len(rows))
	for _, row := range rows {
		candidates = append(candidates, idleArchiveCandidate{ProjectID: row.ProjectID, ID: row.ID})
	}
	machines, archived, err := s.archiveIdleCandidates(ctx, candidates, asOf)
	return machines, archived, len(rows) >= limit, err
}

var errIdleArchiveNoLongerEligible = errors.New("agent is no longer idle")

func (s *Store) archiveIdleCandidates(
	ctx context.Context,
	candidates []idleArchiveCandidate,
	asOf *time.Time,
) ([]MachineRecord, int, error) {
	var machines []MachineRecord
	archived := 0
	for _, candidate := range candidates {
		released, err := agentexecution.Retry(
			ctx,
			"archive_idle_agent",
			func(ctx context.Context) ([]MachineRecord, error) {
				return s.archiveIdleCandidateOnce(ctx, candidate, asOf)
			},
		)
		if err != nil {
			if errors.Is(err, storeerr.ErrNotFound) || errors.Is(err, errIdleArchiveNoLongerEligible) {
				continue
			}
			return machines, archived, err
		}
		machines = append(machines, released...)
		archived++
	}
	return machines, archived, nil
}

func (s *Store) archiveIdleCandidateOnce(
	ctx context.Context,
	candidate idleArchiveCandidate,
	asOf *time.Time,
) ([]MachineRecord, error) {
	unit, err := s.cell.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unit.Rollback(ctx) }()
	tx := unit.DB()

	qtx := dbsqlc.New(tx)
	if err := enterActiveAgentProjectTx(ctx, tx, qtx, candidate.ProjectID); err != nil {
		return nil, err
	}
	locked, err := lockAgentTreeTx(ctx, unit, qtx, candidate.ProjectID, candidate.ID)
	if err != nil {
		return nil, err
	}
	idle, err := qtx.AgentIdleForArchive(ctx, dbsqlc.AgentIdleForArchiveParams{
		ProjectID: candidate.ProjectID,
		AgentID:   candidate.ID,
		AsOf:      asOf,
	})
	if err != nil {
		return nil, fmt.Errorf("recheck idle agent for archive: %w", err)
	}
	if !idle {
		return nil, errIdleArchiveNoLongerEligible
	}
	released, err := archiveLockedAgentTreeTx(ctx, unit, qtx, locked, nil)
	if err != nil {
		return nil, err
	}
	if err := unit.Commit(ctx, "archive idle agent"); err != nil {
		return nil, err
	}
	return released, nil
}

func (s *Store) ListSubagents(
	ctx context.Context,
	projectID, parentAgentID uuid.UUID,
) ([]SubagentStatus, error) {
	if projectID == uuid.Nil || parentAgentID == uuid.Nil {
		return nil, errors.New("project and parent agent are required")
	}
	return listChildAgentsTx(ctx, s.q, projectID, parentAgentID, true)
}

type AgentDescendant struct {
	ID             uuid.UUID
	AgentProfileID uuid.UUID
	ParentAgentID  uuid.UUID
	RootAgentID    uuid.UUID
}

func (s *Store) ListAgentDescendantIDs(ctx context.Context, projectID, agentID uuid.UUID) ([]uuid.UUID, error) {
	descendants, err := s.ListAgentDescendants(ctx, projectID, agentID)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(descendants))
	for _, agent := range descendants {
		ids = append(ids, agent.ID)
	}
	return ids, nil
}

func (s *Store) ListAgentDescendants(
	ctx context.Context,
	projectID, agentID uuid.UUID,
) ([]AgentDescendant, error) {
	if projectID == uuid.Nil || agentID == uuid.Nil {
		return nil, errors.New("project and agent are required")
	}
	rows, err := s.q.ListAgentDescendants(
		ctx, dbsqlc.ListAgentDescendantsParams{ProjectID: projectID, AgentID: &agentID},
	)
	if err != nil {
		return nil, fmt.Errorf("list agent descendants: %w", err)
	}
	out := make([]AgentDescendant, 0, len(rows))
	for _, row := range rows {
		out = append(out, AgentDescendant{
			ID: row.ID, AgentProfileID: storeutil.IDFromPtr(row.AgentProfileID),
			ParentAgentID: storeutil.IDFromPtr(row.ParentAgentID), RootAgentID: row.RootAgentID,
		})
	}
	return out, nil
}

type SubagentTreeNode struct {
	ID             uuid.UUID
	ProjectID      uuid.UUID
	AgentProfileID uuid.UUID
	ParentAgentID  uuid.UUID
	SubagentKey    string
	Name           string
	State          AgentState
	Activity       AgentActivity
	HasSubagents   bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
	ArchivedAt     *time.Time
	sortAt         time.Time
}

type SubagentCursor struct {
	SortAt    time.Time
	ID        uuid.UUID
	ExcludeID uuid.UUID
}

type SubagentBranch struct {
	ParentAgentID uuid.UUID
	Next          *SubagentCursor
}

type AgentSubagentTree struct {
	RootAgentID uuid.UUID
	Agents      []SubagentTreeNode
	Branches    []SubagentBranch
}

func (s *Store) ListAgentSubagentTree(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	limit int,
) (AgentSubagentTree, error) {
	if projectID == uuid.Nil || agentID == uuid.Nil || limit <= 0 {
		return AgentSubagentTree{}, errors.New("project, agent, and positive limit are required")
	}
	rows, err := s.q.ListAgentSubagentLineage(ctx, dbsqlc.ListAgentSubagentLineageParams{
		ProjectID: projectID,
		AgentID:   agentID,
	})
	if err != nil {
		return AgentSubagentTree{}, fmt.Errorf("list agent subagent lineage: %w", err)
	}
	if len(rows) == 0 {
		return AgentSubagentTree{}, storeerr.ErrNotFound
	}
	lineage := make([]SubagentTreeNode, 0, len(rows))
	lineageIDs := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		lineageIDs = append(lineageIDs, row.ID)
		lineage = append(lineage, subagentTreeNode(dbsqlc.ListAgentSubagentChildrenRow{
			ID: row.ID, ProjectID: row.ProjectID, AgentProfileID: row.AgentProfileID,
			ParentAgentID: row.ParentAgentID, SubagentKey: row.SubagentKey, Name: row.Name,
			State: row.State, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
			ArchivedAt:    row.ArchivedAt,
			ActivityState: row.ActivityState, LastActivityAt: row.LastActivityAt,
			OpenQuestionCount: row.OpenQuestionCount, OpenPermissionCount: row.OpenPermissionCount,
			BackgroundProcessIds: row.BackgroundProcessIds, WorkingSubagentIds: row.WorkingSubagentIds,
		}))
	}
	pathChildByParent := make(map[uuid.UUID]uuid.UUID, max(len(lineage)-1, 0))
	for index := range len(lineage) - 1 {
		pathChildByParent[lineage[index].ID] = lineage[index+1].ID
	}
	pages, branches, err := s.listSubagentPages(ctx, projectID, lineageIDs, nil, pathChildByParent, limit)
	if err != nil {
		return AgentSubagentTree{}, err
	}
	for index := range lineage {
		lineage[index].HasSubagents = len(pages[lineage[index].ID]) > 0 || index+1 < len(lineage)
	}
	tree := AgentSubagentTree{RootAgentID: lineage[0].ID, Branches: branches}
	emitted := make(map[uuid.UUID]bool, len(lineage)+len(branches)*limit)
	emit := func(node SubagentTreeNode) {
		if !emitted[node.ID] {
			emitted[node.ID] = true
			tree.Agents = append(tree.Agents, node)
		}
	}
	emit(lineage[0])
	for index, parent := range lineage {
		for _, child := range pages[parent.ID] {
			emit(child)
		}
		if index+1 < len(lineage) {
			emit(lineage[index+1])
		}
	}
	return tree, nil
}

func (s *Store) ListAgentSubagentBranch(
	ctx context.Context,
	projectID, rootAgentID, parentAgentID uuid.UUID,
	after *SubagentCursor,
	limit int,
) (AgentSubagentTree, error) {
	if projectID == uuid.Nil || rootAgentID == uuid.Nil || parentAgentID == uuid.Nil || limit <= 0 {
		return AgentSubagentTree{}, errors.New("project, root agent, parent agent, and positive limit are required")
	}
	inTree, err := s.q.AgentInSubagentTree(ctx, dbsqlc.AgentInSubagentTreeParams{
		ProjectID:   projectID,
		RootAgentID: rootAgentID,
		AgentID:     parentAgentID,
	})
	if err != nil {
		return AgentSubagentTree{}, fmt.Errorf("check subagent tree parent: %w", err)
	}
	if !inTree {
		return AgentSubagentTree{}, storeerr.ErrNotFound
	}
	pages, branches, err := s.listSubagentPages(ctx, projectID, []uuid.UUID{parentAgentID}, after, nil, limit)
	if err != nil {
		return AgentSubagentTree{}, err
	}
	return AgentSubagentTree{RootAgentID: rootAgentID, Agents: pages[parentAgentID], Branches: branches}, nil
}

func (s *Store) listSubagentPages(
	ctx context.Context,
	projectID uuid.UUID,
	parentIDs []uuid.UUID,
	after *SubagentCursor,
	pathChildByParent map[uuid.UUID]uuid.UUID,
	limit int,
) (map[uuid.UUID][]SubagentTreeNode, []SubagentBranch, error) {
	rowLimit := int64(limit) + 1
	if len(pathChildByParent) > 0 {
		rowLimit = int64(limit) + 2
	}
	params := dbsqlc.ListAgentSubagentChildrenParams{
		ParentAgentIds: parentIDs,
		ProjectID:      projectID,
		RowLimit:       rowLimit,
	}
	if after != nil {
		params.BeforeSortAt = &after.SortAt
		params.BeforeID = &after.ID
		if after.ExcludeID != uuid.Nil {
			excludeID := after.ExcludeID
			params.ExcludeID = &excludeID
		}
	}
	rows, err := s.q.ListAgentSubagentChildren(ctx, params)
	if err != nil {
		return nil, nil, fmt.Errorf("list subagent children: %w", err)
	}
	pages := make(map[uuid.UUID][]SubagentTreeNode, len(parentIDs))
	overflow := make(map[uuid.UUID][]uuid.UUID, len(parentIDs))
	for _, row := range rows {
		parentID := row.BranchParentAgentID
		page := pages[parentID]
		if len(page) == limit {
			overflow[parentID] = append(overflow[parentID], row.ID)
			continue
		}
		node := subagentTreeNode(row)
		node.sortAt = row.SortAt
		pages[parentID] = append(page, node)
	}
	branches := make([]SubagentBranch, 0, len(parentIDs))
	for _, parentID := range parentIDs {
		page := pages[parentID]
		extra := overflow[parentID]
		var nextCursor *SubagentCursor
		if len(extra) > 0 && len(page) > 0 {
			last := page[len(page)-1]
			pathChildID := pathChildByParent[parentID]
			pathChildInPage := pathChildID == uuid.Nil || slices.ContainsFunc(page, func(node SubagentTreeNode) bool {
				return node.ID == pathChildID
			})
			if pathChildInPage {
				cursor := SubagentCursor{SortAt: last.sortAt, ID: last.ID}
				if after != nil {
					cursor.ExcludeID = after.ExcludeID
				}
				nextCursor = &cursor
			} else if slices.ContainsFunc(extra, func(id uuid.UUID) bool { return id != pathChildID }) {
				nextCursor = &SubagentCursor{SortAt: last.sortAt, ID: last.ID, ExcludeID: pathChildID}
			}
		}
		branches = append(branches, SubagentBranch{ParentAgentID: parentID, Next: nextCursor})
	}
	return pages, branches, nil
}

func subagentTreeNode(row dbsqlc.ListAgentSubagentChildrenRow) SubagentTreeNode {
	return SubagentTreeNode{
		ID:             row.ID,
		ProjectID:      row.ProjectID,
		AgentProfileID: storeutil.IDFromPtr(row.AgentProfileID),
		ParentAgentID:  storeutil.IDFromPtr(row.ParentAgentID),
		SubagentKey:    row.SubagentKey,
		Name:           row.Name,
		State:          AgentState(row.State),
		Activity: agentActivityFromColumns(
			row.State, row.ActivityState, row.LastActivityAt,
			row.OpenQuestionCount, row.OpenPermissionCount,
			row.BackgroundProcessIds, row.WorkingSubagentIds,
		),
		HasSubagents: row.HasSubagents,
		CreatedAt:    row.CreatedAt,
		UpdatedAt:    row.UpdatedAt,
		ArchivedAt:   row.ArchivedAt,
	}
}
