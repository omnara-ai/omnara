package executionstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type AgentState string

const (
	AgentStateActive   AgentState = "active"
	AgentStateArchived AgentState = "archived"
)

type insertAgentInput struct {
	ID                         uuid.UUID
	ProjectID                  uuid.UUID
	AgentProfileID             uuid.UUID
	Name                       string
	CurrentConfigID            uuid.UUID
	IdempotencyKey             string
	ParentAgentID              uuid.UUID
	SubagentKey                string
	ArchiveAfterIdleMinutes    *int
	AssistantDefinitionVersion int32
}

type AgentRecord struct {
	OmnaraAssistantDefinitionVersion *int32     `json:"-"`
	ID                               uuid.UUID  `json:"id"`
	OrgID                            uuid.UUID  `json:"org_id"`
	ProjectID                        uuid.UUID  `json:"project_id"`
	AgentProfileID                   uuid.UUID  `json:"agent_profile_id,omitempty"`
	State                            AgentState `json:"state"`
	Name                             string     `json:"name,omitempty"`
	CurrentConfigID                  uuid.UUID  `json:"current_config_id"`
	Model                            AgentModelDisplay
	InteractionTargetID              uuid.UUID `json:"interaction_target_id,omitempty"`
	IntegrationTarget                IntegrationTargetDisplay
	IdempotencyKey                   string     `json:"idempotency_key,omitempty"`
	NextEventSequence                int64      `json:"-"`
	CreatedAt                        time.Time  `json:"created_at"`
	UpdatedAt                        time.Time  `json:"updated_at"`
	ArchivedAt                       *time.Time `json:"archived_at,omitempty"`
	ParentAgentID                    uuid.UUID  `json:"parent_agent_id,omitempty"`
	RootAgentID                      uuid.UUID  `json:"root_agent_id"`
	SubagentKey                      string     `json:"subagent_key,omitempty"`
	Activity                         *AgentActivity
	// SubagentCount is the number of direct subagents, including archived ones,
	// counted up to MaxListedSubagentCount. Only agent list reads set it.
	SubagentCount *int32 `json:"-"`
	Created       bool   `json:"-"`
}

// MaxListedSubagentCount caps AgentRecord.SubagentCount so listing a page stays
// bounded however many subagents an agent spawned; it matches the list queries' LIMIT.
const MaxListedSubagentCount = 100

type AgentActivity struct {
	State          string
	LastActivityAt time.Time
	AgentActivityWork
}

type AgentModelDisplay struct {
	ProviderConfig string `json:"provider_config"`
	Name           string `json:"name"`
}

type IntegrationTargetDisplay struct {
	Provider         integrationdefinition.Provider `json:"provider,omitempty"`
	ProviderTenantID string                         `json:"-"`
	ScopeRef         string                         `json:"scope_ref,omitempty"`
	ScopeKind        string                         `json:"scope_kind,omitempty"`
	DisplayName      string                         `json:"display_name,omitempty"`
}

func insertAdmittedAgentTx(ctx context.Context, unit *agentexecution.Unit,
	input insertAgentInput) (AgentRecord, error) {
	if input.ID == uuid.Nil {
		input.ID = uuid.New()
	}
	_, err := unit.CreateAgent(ctx, agentexecution.CreateAgentInput{ID: input.ID, ProjectID: input.ProjectID,
		ParentID: input.ParentAgentID, ConfigID: input.CurrentConfigID, ProfileID: input.AgentProfileID,
		Name: input.Name, SubagentKey: input.SubagentKey, IdempotencyKey: input.IdempotencyKey,
		ArchiveAfterIdleMinutes:    storeutil.Int32Ptr(input.ArchiveAfterIdleMinutes),
		AssistantDefinitionVersion: input.AssistantDefinitionVersion})
	if err != nil {
		return AgentRecord{}, err
	}
	record, err := loadAgentInProjectTx(ctx, unit.DB(), input.ProjectID, input.ID)
	record.Created = true
	return record, err
}

func loadAgentInProjectTx(ctx context.Context, tx dbsqlc.DBTX, projectID, id uuid.UUID) (AgentRecord, error) {
	row, err := dbsqlc.New(tx).
		GetAgentInProject(ctx, dbsqlc.GetAgentInProjectParams{ProjectID: projectID, ID: id})
	if err != nil {
		return AgentRecord{}, fmt.Errorf("load agent in project: %w", err)
	}
	return agentRecordFromProjectSQLC(row), nil
}

func (s *Store) GetAgentInProject(ctx context.Context, projectID, id uuid.UUID) (AgentRecord, error) {
	if projectID == uuid.Nil || id == uuid.Nil {
		return AgentRecord{}, errors.New("project id and agent id are required")
	}
	row, err := s.q.GetAgentInProject(
		ctx,
		dbsqlc.GetAgentInProjectParams{ProjectID: projectID, ID: id},
	)
	if err != nil {
		return AgentRecord{}, fmt.Errorf("load agent in project: %w", err)
	}
	return agentRecordFromProjectSQLC(row), nil
}

type ListAgentsForProjectsInput struct {
	ProjectIDs []uuid.UUID
	Filters    AgentListFilters
	List       listing.Options
	Limit      int
}

type AgentListFilters struct {
	AgentProfileID   *uuid.UUID
	ParentAgentID    *uuid.UUID
	IncludeSubagents bool
	IncludeArchived  bool
	ActivityState    string
}

type ListAgentsForProjectsResult struct {
	Agents  []AgentRecord
	HasMore bool
	Next    listing.Cursor
}

// ListAgentsForProjects returns one keyset page of agents across the given projects.
func (s *Store) ListAgentsForProjects(
	ctx context.Context,
	input ListAgentsForProjectsInput,
) (ListAgentsForProjectsResult, error) {
	if input.Limit <= 0 {
		return ListAgentsForProjectsResult{}, errors.New("limit must be positive")
	}
	if len(input.ProjectIDs) == 0 {
		return ListAgentsForProjectsResult{}, nil
	}
	input.List = listing.Normalize(input.List)
	if !listing.SortAllowed(
		input.List.SortField,
		"name", "created_at", "updated_at", "last_activity_at", "state",
	) {
		return ListAgentsForProjectsResult{}, errors.New("unsupported agent list sort")
	}
	if input.List.SortField == "created_at" && input.List.SortDesc {
		return s.listAgentsForProjectsByCreatedAtDesc(ctx, input)
	}
	params := dbsqlc.ListAgentsForProjectsParams{
		ProjectIds: input.ProjectIDs, RowLimit: int64(input.Limit) + 1,
		NamePattern: input.List.NamePattern, SortField: input.List.SortField,
		SortDesc: input.List.SortDesc, CursorSet: input.List.After.Set,
		CursorKey:        input.List.After.Key,
		CursorID:         input.List.After.ID,
		AgentProfileID:   input.Filters.AgentProfileID,
		ParentAgentID:    input.Filters.ParentAgentID,
		IncludeSubagents: input.Filters.IncludeSubagents,
		IncludeArchived:  input.Filters.IncludeArchived,
		ActivityState:    input.Filters.ActivityState,
	}
	rows, err := s.q.ListAgentsForProjects(ctx, params)
	if err != nil {
		return ListAgentsForProjectsResult{}, fmt.Errorf("list agents: %w", err)
	}
	result := ListAgentsForProjectsResult{}
	if len(rows) > input.Limit {
		result.HasMore = true
		rows = rows[:input.Limit]
	}
	if result.HasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		result.Next = listing.Cursor{Set: true, Key: last.SortKey, ID: last.ID}
	}
	result.Agents = make([]AgentRecord, 0, len(rows))
	for _, row := range rows {
		agent := agentRecordFromListForProjectsSQLC(row)
		subagentCount := row.SubagentCount
		agent.SubagentCount = &subagentCount
		activity := agentActivityFromColumns(
			row.State, row.ActivityState, row.LastActivityAt,
			row.OpenQuestionCount, row.OpenPermissionCount,
			row.BackgroundProcessIds, row.WorkingSubagentIds,
		)
		agent.Activity = &activity
		result.Agents = append(result.Agents, agent)
	}
	return result, nil
}

func (s *Store) GetAgentActivity(ctx context.Context, projectID, agentID uuid.UUID) (AgentActivity, error) {
	return getAgentActivity(ctx, s.q, projectID, agentID)
}

func getAgentActivity(ctx context.Context, q *dbsqlc.Queries, projectID, agentID uuid.UUID) (AgentActivity, error) {
	rows, err := q.ListAgentActivityForAgents(
		ctx,
		dbsqlc.ListAgentActivityForAgentsParams{
			ProjectIds: []uuid.UUID{projectID},
			AgentIds:   []uuid.UUID{agentID},
		},
	)
	if err != nil {
		return AgentActivity{}, fmt.Errorf("get agent activity: %w", err)
	}
	if len(rows) == 0 {
		return AgentActivity{}, storeerr.ErrNotFound
	}
	return agentActivityFromRow(rows[0]), nil
}

func (s *Store) ListAgentTreeStates(
	ctx context.Context, projectIDs, agentIDs []uuid.UUID,
) (map[uuid.UUID]string, error) {
	rows, err := s.q.ListAgentTreeStates(ctx, dbsqlc.ListAgentTreeStatesParams{ProjectIds: projectIDs, AgentIds: agentIDs})
	if err != nil {
		return nil, fmt.Errorf("list agent tree states: %w", err)
	}
	states := make(map[uuid.UUID]string, len(rows))
	for _, row := range rows {
		states[row.ID] = agentTreeState(row.Archived, row.Waiting, row.Working)
	}
	return states, nil
}

// agentTreeState folds a subtree's flags into one state. A tree counts as running
// while any descendant or background process works, so it cannot reuse the
// per-agent agent_activity_state SQL function.
func agentTreeState(archived, waiting, working bool) string {
	switch {
	case archived:
		return SubagentStateArchived
	case waiting:
		return SubagentStateWaitingOnInteraction
	case working:
		return SubagentStateRunning
	default:
		return SubagentStateIdle
	}
}

func agentActivityFromRow(row dbsqlc.ListAgentActivityForAgentsRow) AgentActivity {
	return agentActivityFromColumns(
		row.State, row.ActivityState, row.LastActivityAt,
		row.OpenQuestionCount, row.OpenPermissionCount,
		row.BackgroundProcessIds, row.WorkingSubagentIds,
	)
}

func agentActivityFromColumns(
	agentState, activityState string,
	lastActivityAt time.Time,
	openQuestions, openPermissions int32,
	processIDs, subagentIDs []uuid.UUID,
) AgentActivity {
	return AgentActivity{
		State:          activityState,
		LastActivityAt: lastActivityAt,
		AgentActivityWork: agentActivityWork(
			agentState == string(AgentStateArchived),
			openQuestions,
			openPermissions,
			processIDs,
			subagentIDs,
		),
	}
}

func (s *Store) listAgentsForProjectsByCreatedAtDesc(
	ctx context.Context,
	input ListAgentsForProjectsInput,
) (ListAgentsForProjectsResult, error) {
	var cursorCreatedAt time.Time
	if input.List.After.Set {
		var err error
		cursorCreatedAt, err = listing.ParseTimestampKey(input.List.After.Key)
		if err != nil {
			return ListAgentsForProjectsResult{}, fmt.Errorf("parse created_at cursor: %w", err)
		}
	}
	rows, err := s.q.ListAgentsForProjectsByCreatedAtDesc(
		ctx,
		dbsqlc.ListAgentsForProjectsByCreatedAtDescParams{
			ProjectIds:       input.ProjectIDs,
			NamePattern:      input.List.NamePattern,
			AgentProfileID:   input.Filters.AgentProfileID,
			ParentAgentID:    input.Filters.ParentAgentID,
			IncludeSubagents: input.Filters.IncludeSubagents,
			IncludeArchived:  input.Filters.IncludeArchived,
			ActivityState:    input.Filters.ActivityState,
			CursorSet:        input.List.After.Set,
			CursorCreatedAt:  cursorCreatedAt,
			CursorID:         input.List.After.ID,
			RowLimit:         int64(input.Limit) + 1,
		},
	)
	if err != nil {
		return ListAgentsForProjectsResult{}, fmt.Errorf("list agents by created_at descending: %w", err)
	}
	result := ListAgentsForProjectsResult{}
	if len(rows) > input.Limit {
		result.HasMore = true
		rows = rows[:input.Limit]
	}
	if result.HasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		result.Next = listing.Cursor{
			Set: true,
			Key: listing.TimestampKey(last.CreatedAt),
			ID:  last.ID,
		}
	}
	result.Agents = make([]AgentRecord, 0, len(rows))
	for _, row := range rows {
		agent := agentRecordFromListForProjectsByCreatedAtDescSQLC(row)
		subagentCount := row.SubagentCount
		agent.SubagentCount = &subagentCount
		activity := agentActivityFromColumns(
			row.State, row.ActivityState, row.LastActivityAt,
			row.OpenQuestionCount, row.OpenPermissionCount,
			row.BackgroundProcessIds, row.WorkingSubagentIds,
		)
		agent.Activity = &activity
		result.Agents = append(result.Agents, agent)
	}
	return result, nil
}

type ListRecentAgentsForProjectsInput struct {
	ProjectIDs []uuid.UUID
	Limit      int
}

// ListRecentAgentsForProjects returns the most recently updated active agents
// across the given projects, newest first.
func (s *Store) ListRecentAgentsForProjects(
	ctx context.Context,
	input ListRecentAgentsForProjectsInput,
) ([]AgentRecord, error) {
	if input.Limit <= 0 {
		return nil, errors.New("limit must be positive")
	}
	if len(input.ProjectIDs) == 0 {
		return []AgentRecord{}, nil
	}
	rows, err := s.q.ListRecentAgentsForProjects(ctx, dbsqlc.ListRecentAgentsForProjectsParams{
		ProjectIds: input.ProjectIDs,
		RowLimit:   int64(input.Limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list recent agents: %w", err)
	}
	records := make([]AgentRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, agentRecordFromListRecentForProjectsSQLC(row))
	}
	return records, nil
}

func (s *Store) ArchiveAgent(
	ctx context.Context,
	projectID uuid.UUID,
	agentID uuid.UUID,
	archivedBy identitystore.PrincipalRecord,
) (AgentRecord, []MachineRecord, error) {
	if projectID == uuid.Nil || agentID == uuid.Nil {
		return AgentRecord{}, nil, errors.New("project id and agent id are required")
	}
	if archivedBy.ID == uuid.Nil {
		return AgentRecord{}, nil, errors.New("archiving principal is required")
	}
	if err := validateProjectPrincipalActionTx(
		ctx,
		dbsqlc.New(s.pool),
		projectID,
		archivedBy,
		identitystore.AgentActionOperate,
	); err != nil {
		return AgentRecord{}, nil, err
	}
	project, err := loadProjectTx(ctx, s.q, projectID)
	if err != nil {
		return AgentRecord{}, nil, err
	}
	actor, err := OmnaraActorParams(project.OrgID, archivedBy)
	if err != nil {
		return AgentRecord{}, nil, err
	}
	type archiveAgentResult struct {
		agent    AgentRecord
		machines []MachineRecord
	}
	result, err := agentexecution.Retry(ctx,
		"archive_agent",
		func(ctx context.Context) (archiveAgentResult, error) {
			agent, machines, archiveErr := s.archiveAgentOnce(ctx, projectID, agentID, actor)
			return archiveAgentResult{agent: agent, machines: machines}, archiveErr
		})
	return result.agent, result.machines, err
}

func (s *Store) archiveAgentOnce(
	ctx context.Context,
	projectID, agentID uuid.UUID,
	actor *ActorParams,
) (AgentRecord, []MachineRecord, error) {
	unit, err := s.cell.Begin(ctx)
	if err != nil {
		return AgentRecord{}, nil, err
	}
	defer func() { _ = unit.Rollback(ctx) }()
	tx := unit.DB()

	qtx := dbsqlc.New(tx)
	if err := enterActiveAgentProjectTx(ctx, tx, qtx, projectID); err != nil {
		return AgentRecord{}, nil, err
	}
	machines, err := archiveAgentTreeTx(ctx, unit, qtx, projectID, agentID, actor)
	if err != nil {
		return AgentRecord{}, nil, err
	}
	agent, err := loadAgentInProjectTx(ctx, tx, projectID, agentID)
	if err != nil {
		return AgentRecord{}, nil, err
	}
	if err := unit.Commit(ctx, fmt.Sprintf("archive agent %s", agentID.String())); err != nil {
		return AgentRecord{}, nil, err
	}
	return agent, machines, nil
}

func archiveAgentTx(
	ctx context.Context,
	unit *agentexecution.Unit,
	qtx *dbsqlc.Queries,
	projectID, agentID uuid.UUID,
	actor *ActorParams,
) ([]MachineRecord, error) {
	actorID, err := resolveActorTx(ctx, qtx, projectID, actor)
	if err != nil {
		return nil, err
	}
	h, err := unit.Handle(projectID, agentID)
	if err != nil {
		return nil, err
	}
	if _, err = h.Archive(ctx, actorID); err != nil {
		return nil, err
	}
	machineRows, err := qtx.MarkArchivedAgentPoolMachinesDeleting(
		ctx,
		dbsqlc.MarkArchivedAgentPoolMachinesDeletingParams{
			ProjectID:              projectID,
			AgentID:                agentID,
			LifecycleReasonCode:    storeutil.TextFromEmpty("agent_archived_cleanup"),
			LifecycleReasonMessage: "cleaning up machine after agent archived",
		},
	)
	if err != nil {
		return nil, fmt.Errorf("mark archived agent pool machines deleting: %w", err)
	}
	releaseParams := dbsqlc.ReleaseExplicitAgentMachineBindingsForAgentParams{
		ProjectID: projectID,
		AgentID:   agentID,
	}
	if err := qtx.ReleaseExplicitAgentMachineBindingsForAgent(ctx, releaseParams); err != nil {
		return nil, fmt.Errorf("release archived agent explicit machine bindings: %w", err)
	}
	machines := make([]MachineRecord, 0, len(machineRows))
	for _, row := range machineRows {
		machines = append(machines, machineRecordFromMarkArchivedAgentPoolMachinesDeletingSQLC(row))
	}
	return machines, nil
}

func listActiveAgentTreeTx(
	ctx context.Context,
	qtx *dbsqlc.Queries,
	projectID, rootID uuid.UUID,
) ([]uuid.UUID, error) {
	tree := []uuid.UUID{rootID}
	for index := 0; index < len(tree); index++ {
		parentID := tree[index]
		childIDs, err := qtx.ListActiveChildAgentIDs(ctx, dbsqlc.ListActiveChildAgentIDsParams{
			ProjectID:     projectID,
			ParentAgentID: &parentID,
		})
		if err != nil {
			return nil, fmt.Errorf("list subagents for archive: %w", err)
		}
		tree = append(tree, childIDs...)
	}
	return tree, nil
}

func sameAgentIDSet(left, right []uuid.UUID) bool {
	if len(left) != len(right) {
		return false
	}
	seen := make(map[uuid.UUID]struct{}, len(left))
	for _, id := range left {
		seen[id] = struct{}{}
	}
	for _, id := range right {
		if _, ok := seen[id]; !ok {
			return false
		}
	}
	return true
}

func lockAgentTreeForArchiveTx(
	ctx context.Context,
	unit *agentexecution.Unit,
	qtx *dbsqlc.Queries,
	root AgentRecord,
	tree []uuid.UUID,
) error {
	tx := unit.DB()
	if err := lifecyclelock.AgentSources(ctx, tx, tree...); err != nil {
		return err
	}
	var machineRefs []lifecyclelock.MachineRef
	for _, agentID := range tree {
		machineIDs, err := qtx.ListAttachedAgentPoolMachineIDsForLifecycle(
			ctx,
			dbsqlc.ListAttachedAgentPoolMachineIDsForLifecycleParams{
				ProjectID: root.ProjectID,
				AgentID:   agentID,
			},
		)
		if err != nil {
			return fmt.Errorf("list archived agent pool machines: %w", err)
		}
		for _, machineID := range machineIDs {
			machineRefs = append(
				machineRefs,
				lifecyclelock.MachineRef{OrgID: root.OrgID, MachineID: machineID},
			)
		}
	}
	if err := lifecyclelock.Machines(ctx, tx, machineRefs); err != nil {
		return err
	}
	agentRefs := make([]lifecyclelock.AgentRef, 0, len(tree)+1)
	for _, agentID := range tree {
		agentRefs = append(agentRefs, lifecyclelock.AgentRef{ProjectID: root.ProjectID, AgentID: agentID})
	}
	if root.ParentAgentID != uuid.Nil {
		agentRefs = append(
			agentRefs,
			lifecyclelock.AgentRef{ProjectID: root.ProjectID, AgentID: root.ParentAgentID},
		)
	}
	if err := unit.LockAgentRefs(ctx, agentRefs, nil); err != nil {
		return err
	}
	lockedTree, err := listActiveAgentTreeTx(ctx, qtx, root.ProjectID, root.ID)
	if err != nil {
		return err
	}
	if !sameAgentIDSet(tree, lockedTree) {
		return fmt.Errorf("subagent tree changed during archive: %w", storeutil.ErrRetryTransaction)
	}
	return nil
}

type lockedAgentTree struct {
	root AgentRecord
	ids  []uuid.UUID
}

// enterActiveAgentProjectTx takes the organization and project lifecycle
// gates before an agent tree is locked, so archival and stop paths order
// against project and organization deletion the same way ArchiveAgent does.
func enterActiveAgentProjectTx(
	ctx context.Context,
	tx dbsqlc.DBTX,
	qtx *dbsqlc.Queries,
	projectID uuid.UUID,
) error {
	project, err := loadProjectTx(ctx, qtx, projectID)
	if err != nil {
		return err
	}
	return lifecyclelock.EnterActiveProject(ctx, tx, project.OrgID, project.ID)
}

func lockAgentTreeTx(
	ctx context.Context,
	unit *agentexecution.Unit,
	qtx *dbsqlc.Queries,
	projectID, agentID uuid.UUID,
) (lockedAgentTree, error) {
	tx := unit.DB()
	root, err := loadAgentInProjectTx(ctx, tx, projectID, agentID)
	if err != nil {
		return lockedAgentTree{}, err
	}
	tree, err := listActiveAgentTreeTx(ctx, qtx, projectID, agentID)
	if err != nil {
		return lockedAgentTree{}, err
	}
	if err := lockAgentTreeForArchiveTx(ctx, unit, qtx, root, tree); err != nil {
		return lockedAgentTree{}, err
	}
	root, err = loadAgentInProjectTx(ctx, tx, projectID, agentID)
	if err != nil {
		return lockedAgentTree{}, err
	}
	return lockedAgentTree{root: root, ids: tree}, nil
}

func archiveLockedAgentTreeTx(
	ctx context.Context,
	unit *agentexecution.Unit,
	qtx *dbsqlc.Queries,
	locked lockedAgentTree,
	actor *ActorParams,
) ([]MachineRecord, error) {
	var machines []MachineRecord
	for index := len(locked.ids) - 1; index >= 0; index-- {
		released, err := archiveAgentTx(
			ctx,
			unit,
			qtx,
			locked.root.ProjectID,
			locked.ids[index],
			actor,
		)
		if err != nil {
			return nil, err
		}
		machines = append(machines, released...)
	}
	return machines, nil
}

func archiveAgentTreeTx(
	ctx context.Context,
	unit *agentexecution.Unit,
	qtx *dbsqlc.Queries,
	projectID, agentID uuid.UUID,
	actor *ActorParams,
) ([]MachineRecord, error) {

	locked, err := lockAgentTreeTx(ctx, unit, qtx, projectID, agentID)
	if err != nil {
		return nil, err
	}
	return archiveLockedAgentTreeTx(ctx, unit, qtx, locked, actor)
}
