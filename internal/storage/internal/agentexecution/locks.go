package agentexecution

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type RuntimeAuthority struct {
	AgentID       uuid.UUID
	RuntimeLockID uuid.UUID
}

type MutationPlan struct {
	agents    []lifecyclelock.AgentRef
	authority *RuntimeAuthority
	unit      *Unit
}

func (u *Unit) PlanAgents(
	ctx context.Context, refs []lifecyclelock.AgentRef, authority *RuntimeAuthority,
) (MutationPlan, error) {
	if err := u.active(); err != nil {
		return MutationPlan{}, err
	}
	if err := ctx.Err(); err != nil {
		return MutationPlan{}, err
	}
	return MutationPlan{agents: slices.Clone(refs), authority: authority, unit: u}, nil
}

func (u *Unit) LockAgents(ctx context.Context, plan MutationPlan) error {
	_, err := u.lockAgents(ctx, plan, false)
	return err
}

func (u *Unit) TryLockAgents(ctx context.Context, plan MutationPlan) (bool, error) {
	return u.lockAgents(ctx, plan, true)
}

func (u *Unit) lockAgents(ctx context.Context, plan MutationPlan, skipLocked bool) (bool, error) {
	if err := u.active(); err != nil {
		return false, err
	}
	if plan.unit != u {
		return false, fmt.Errorf("%w: plan belongs to a different unit", ErrLockPlan)
	}
	var expanded []lifecyclelock.AgentRef
	if len(u.handles) == 0 {
		expanded = u.expanded.agents
	}
	refs := mergeAgentRefs(plan.agents, expanded)
	missing := refs[:0]
	for _, ref := range refs {
		if ref.ProjectID == uuid.Nil || ref.AgentID == uuid.Nil {
			return false, fmt.Errorf("%w: invalid agent reference", ErrLockPlan)
		}
		if h := u.handles[ref.AgentID]; h != nil {
			if h.route.ProjectID != ref.ProjectID {
				return false, storeerr.ErrNotFound
			}
			continue
		}
		missing = append(missing, ref)
	}
	for _, ref := range missing {
		if u.runtimeLocked {
			return false, u.expandPlan(missing...)
		}
		_, excluded := u.exclusiveProjects[ref.ProjectID]
		for _, held := range u.handles {
			if held.created || excluded {
				continue
			}
			if lifecyclelock.CompareAgentRefs(ref, held.route.ref()) < 0 {
				return false, u.expandPlan(missing...)
			}
		}
	}
	q := dbsqlc.New(u.DB())
	for _, ref := range missing {
		var err error
		var identity dbsqlc.LockAgentInProjectRow
		if skipLocked {
			var row dbsqlc.TryLockAgentInProjectRow
			row, err = q.TryLockAgentInProject(ctx, dbsqlc.TryLockAgentInProjectParams{
				ProjectID: ref.ProjectID, ID: ref.AgentID,
			})
			identity = dbsqlc.LockAgentInProjectRow(row)
		} else {
			identity, err = q.LockAgentInProject(ctx, dbsqlc.LockAgentInProjectParams{
				ProjectID: ref.ProjectID, ID: ref.AgentID,
			})
		}
		if errors.Is(err, pgx.ErrNoRows) {
			if skipLocked {
				return false, nil
			}
			return false, storeerr.ErrNotFound
		}
		if err != nil {
			return false, err
		}
		if identity.RootAgentID == uuid.Nil {
			return false, fmt.Errorf("%w: invalid agent root", ErrLockPlan)
		}
		route := AgentRoute{ProjectID: ref.ProjectID, AgentID: ref.AgentID, RootAgentID: identity.RootAgentID}
		u.handles[route.AgentID] = &Handle{unit: u, route: route, identity: &identity}
	}
	if owned := plan.authority; owned != nil {
		h := u.handles[owned.AgentID]
		if h == nil || owned.RuntimeLockID == uuid.Nil {
			return false, storeerr.ErrRuntimeLockInactive
		}
		if h.lockedRuntimeID != owned.RuntimeLockID {
			if _, err := q.LockAgentRuntimeLockForOwnedMutation(ctx, dbsqlc.LockAgentRuntimeLockForOwnedMutationParams{
				ProjectID: h.route.ProjectID, AgentID: owned.AgentID, ID: owned.RuntimeLockID,
			}); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return false, storeerr.ErrRuntimeLockInactive
				}
				return false, err
			}
			h.lockedRuntimeID = owned.RuntimeLockID
		}
		u.runtimeLocked = true
	}
	return true, nil
}

func (u *Unit) LockAgentRefs(ctx context.Context, refs []lifecyclelock.AgentRef, authority *RuntimeAuthority) error {
	plan, err := u.PlanAgents(ctx, refs, authority)
	if err != nil {
		return err
	}
	return u.LockAgents(ctx, plan)
}

func (u *Unit) LockProjectDeletion(ctx context.Context, orgID, projectID uuid.UUID) error {
	if len(u.handles) != 0 {
		return ErrLockPlan
	}
	if err := lifecyclelock.OrganizationShared(ctx, u.DB(), orgID); err != nil {
		return err
	}
	if err := lifecyclelock.ProjectExclusive(ctx, u.DB(), projectID); err != nil {
		return err
	}
	u.exclusiveProjects[projectID] = struct{}{}
	return nil
}

func (u *Unit) LockOrganizationDeletion(ctx context.Context, orgID uuid.UUID) error {
	if len(u.handles) != 0 {
		return ErrLockPlan
	}
	if err := lifecyclelock.OrganizationExclusive(ctx, u.DB(), orgID); err != nil {
		return err
	}
	ids, err := dbsqlc.New(u.DB()).ListActiveProjectIDsForOrganization(ctx,
		dbsqlc.ListActiveProjectIDsForOrganizationParams{OrgID: orgID})
	if err != nil {
		return err
	}
	for _, id := range ids {
		u.exclusiveProjects[id] = struct{}{}
	}
	return nil
}

func (u *Unit) ClaimAgent(ctx context.Context) (AgentRoute, error) {
	if len(u.handles) != 0 {
		return AgentRoute{}, ErrLockPlan
	}
	if u.expanded.claimed != uuid.Nil {
		if err := u.LockAgentRefs(ctx, u.expanded.agents, nil); err != nil {
			return AgentRoute{}, err
		}
		if _, err := dbsqlc.New(u.DB()).LockClaimableAgentWakeup(ctx,
			dbsqlc.LockClaimableAgentWakeupParams{AgentID: u.expanded.claimed}); err != nil {
			return AgentRoute{}, err
		}
		u.claimedAgent = u.expanded.claimed
		return u.handles[u.claimedAgent].route, nil
	}
	wakeup, err := dbsqlc.New(u.DB()).ClaimNextAgentWakeup(ctx)
	if err != nil {
		return AgentRoute{}, err
	}
	route := AgentRoute{ProjectID: wakeup.ProjectID,
		AgentID: wakeup.AgentID, RootAgentID: wakeup.RootAgentID}
	if u.handles[route.AgentID] == nil {
		u.handles[route.AgentID] = &Handle{unit: u, route: route, identity: &dbsqlc.LockAgentInProjectRow{
			ID: route.AgentID, OrgID: wakeup.OrgID, State: wakeup.State,
		}}
	}
	h := u.handles[route.AgentID]
	h.claimUnleased = true
	h.claimBase = &executiondb.LoadExecutionBaseRow{
		AgentID: route.AgentID, RootAgentID: route.RootAgentID, State: wakeup.State, DatabaseNow: wakeup.DatabaseNow,
		CurrentTurnID: wakeup.CurrentTurnID, StopSequence: wakeup.StopSequence,
		MaxNormalInputSequence: wakeup.MaxNormalInputSequence, MaxContextInputSequence: wakeup.MaxContextInputSequence,
		NormalContextID: wakeup.NormalContextID, CompactionContextID: wakeup.CompactionContextID,
		PendingToolOutputID: wakeup.PendingToolOutputID, PendingOutputLimitID: wakeup.PendingOutputLimitID,
		PendingConfigInputID: wakeup.PendingConfigInputID, PendingCheckpointID: wakeup.PendingCheckpointID,
		IncompleteTools: wakeup.IncompleteTools, LogicalReadyAt: wakeup.LogicalReadyAt, HeadExists: wakeup.HeadExists,
	}
	h.claimBoundary = &executiondb.ExecutionPreparationBoundaryRow{
		CurrentConfigID: wakeup.CurrentConfigID, Watermark: wakeup.Watermark, Started: wakeup.Started,
		DatabaseNow: wakeup.DatabaseNow,
	}
	u.claimedAgent = route.AgentID
	return route, nil
}

func (u *Unit) CreatedAgent(projectID, agentID, parentID uuid.UUID) error {
	if err := u.active(); err != nil {
		return err
	}
	if projectID == uuid.Nil || agentID == uuid.Nil || u.handles[agentID] != nil {
		return ErrLockPlan
	}
	rootID := agentID
	if parentID != uuid.Nil {
		parent := u.handles[parentID]
		if parent == nil || parent.route.ProjectID != projectID {
			return ErrLockPlan
		}
		rootID = parent.route.RootAgentID
	}
	route := AgentRoute{ProjectID: projectID, AgentID: agentID, RootAgentID: rootID}
	u.handles[agentID] = &Handle{unit: u, route: route, created: true}
	return nil
}

func (u *Unit) PlanAgentFamily(
	ctx context.Context, projectID, agentID uuid.UUID, authority *RuntimeAuthority,
) (MutationPlan, error) {
	if err := u.active(); err != nil {
		return MutationPlan{}, err
	}
	parent, err := executiondb.New().LoadExecutionFamily(ctx, u.DB(), executiondb.LoadExecutionFamilyParams{
		ProjectID: projectID, ID: agentID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return MutationPlan{}, storeerr.ErrNotFound
	}
	if err != nil {
		return MutationPlan{}, err
	}
	refs := []lifecyclelock.AgentRef{{ProjectID: projectID, AgentID: agentID}}
	if parent != nil {
		refs = append(refs, lifecyclelock.AgentRef{ProjectID: projectID, AgentID: *parent})
	}
	return MutationPlan{unit: u, agents: refs, authority: authority}, nil
}

func (u *Unit) PlanSubagentLaunch(ctx context.Context, projectID, parentID uuid.UUID) (MutationPlan, error) {
	if err := u.active(); err != nil {
		return MutationPlan{}, err
	}
	var root uuid.UUID
	if h := u.handles[parentID]; h != nil && h.route.ProjectID == projectID {
		root = h.route.RootAgentID
	} else {
		var err error
		root, err = executiondb.New().LoadExecutionScope(ctx, u.DB(), executiondb.LoadExecutionScopeParams{
			ProjectID: projectID, ID: parentID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return MutationPlan{}, storeerr.ErrNotFound
		}
		if err != nil {
			return MutationPlan{}, err
		}
	}
	return u.PlanAgents(ctx, []lifecyclelock.AgentRef{
		{ProjectID: projectID, AgentID: parentID},
		{ProjectID: projectID, AgentID: root},
	}, nil)
}

func (u *Unit) PlanKnownAgents(routes []AgentRoute) MutationPlan {
	refs := make([]lifecyclelock.AgentRef, 0, len(routes))
	for _, r := range routes {
		refs = append(refs, r.ref())
	}
	return MutationPlan{unit: u, agents: refs}
}

func (u *Unit) ReuseAgentRoute(route AgentRoute) {
	if u.knownRoutes == nil {
		u.knownRoutes = make(map[uuid.UUID]AgentRoute)
	}
	u.knownRoutes[route.AgentID] = route
}

func (u *Unit) LockStepAgent(ctx context.Context, route AgentRoute, runtimeID uuid.UUID) (*Handle, error) {
	if len(u.expanded.agents) > 0 || len(u.handles) > 0 {
		if err := u.LockAgents(ctx, u.PlanKnownAgents([]AgentRoute{route})); err != nil {
			return nil, err
		}
		return u.Agent(route)
	}
	if err := u.active(); err != nil {
		return nil, err
	}
	row, err := executiondb.New().LockStepExecution(ctx, u.DB(), executiondb.LockStepExecutionParams{
		ProjectID: route.ProjectID, AgentID: route.AgentID, RuntimeID: runtimeID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, storeerr.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if row.RootAgentID != route.RootAgentID {
		return nil, ErrLockPlan
	}
	base := executiondb.LoadExecutionBaseRow{
		AgentID: row.AgentID, RootAgentID: row.RootAgentID, State: row.State, DatabaseNow: row.DatabaseNow,
		CurrentTurnID: row.CurrentTurnID, StopSequence: row.StopSequence,
		MaxNormalInputSequence: row.MaxNormalInputSequence, MaxContextInputSequence: row.MaxContextInputSequence,
		NormalContextID: row.NormalContextID, CompactionContextID: row.CompactionContextID,
		PendingToolOutputID: row.PendingToolOutputID, PendingOutputLimitID: row.PendingOutputLimitID,
		PendingConfigInputID: row.PendingConfigInputID, PendingCheckpointID: row.PendingCheckpointID,
		IncompleteTools: row.IncompleteTools, LogicalReadyAt: row.LogicalReadyAt, HeadExists: row.HeadExists,
	}
	h := &Handle{unit: u, route: route, claimBase: &base,
		identity: &dbsqlc.LockAgentInProjectRow{ID: row.AgentID, OrgID: row.OrgID, State: row.State}}
	if row.RuntimeID != nil {
		h.lockedRuntimeID = *row.RuntimeID
		u.runtimeLocked = true
	}
	u.handles[route.AgentID] = h
	return h, nil
}
