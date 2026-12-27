package agentexecution

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
)

type Handle struct {
	claimTools      *claimedToolBatch
	claimBase       *executiondb.LoadExecutionBaseRow
	claimUnleased   bool
	unit            *Unit
	route           AgentRoute
	created         bool
	mutation        *executionMutation
	identity        *dbsqlc.LockAgentInProjectRow
	lockedRuntimeID uuid.UUID
}

func (u *Unit) Agent(route AgentRoute) (*Handle, error) {
	if err := u.active(); err != nil {
		return nil, err
	}
	h, found := u.handles[route.AgentID]
	if !found || h.route != route {
		return nil, u.expandPlan(lifecyclelock.AgentRef{ProjectID: route.ProjectID, AgentID: route.AgentID})
	}
	return h, nil
}

func (h *Handle) Route() (AgentRoute, error) {
	if h.unit == nil || h.unit.handles[h.route.AgentID] != h {
		return AgentRoute{}, ErrUnitClosed
	}
	if err := h.unit.active(); err != nil {
		return AgentRoute{}, err
	}
	return h.route, nil
}

func (u *Unit) Handle(projectID, agentID uuid.UUID) (*Handle, error) {
	if err := u.active(); err != nil {
		return nil, err
	}
	h := u.handles[agentID]
	if h == nil || h.route.ProjectID != projectID {
		return nil, u.expandPlan(lifecyclelock.AgentRef{ProjectID: projectID, AgentID: agentID})
	}
	return h, nil
}

// State reads just the lifecycle state needed to admit work. A newly created
// agent has no lock-time identity, and an earlier command in the same unit may
// have archived an existing agent.
func (h *Handle) State(ctx context.Context) (AgentState, error) {
	route, err := h.Route()
	if err != nil {
		return "", err
	}
	if h.identity != nil && h.mutation == nil {
		return AgentState(h.identity.State), nil
	}
	row, err := executiondb.New().ReadExecutionAgentIdentity(ctx, h.unit.DB(),
		executiondb.ReadExecutionAgentIdentityParams{ProjectID: route.ProjectID, ID: route.AgentID})
	return AgentState(row.State), err
}

func (h *Handle) Identity() (dbsqlc.LockAgentInProjectRow, error) {
	if _, err := h.Route(); err != nil {
		return dbsqlc.LockAgentInProjectRow{}, err
	}
	if h.identity == nil {
		return dbsqlc.LockAgentInProjectRow{}, ErrLockPlan
	}
	return *h.identity, nil
}
