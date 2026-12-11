package agentexecution

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution/internal/executiondb"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
)

type Handle struct {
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

func (h *Handle) AgentState(ctx context.Context) (AgentState, error) {
	if _, err := h.Route(); err != nil {
		return "", err
	}
	if h.identity != nil {
		return AgentState(h.identity.State), nil
	}
	if h.created {
		return AgentActive, nil
	}
	identity, err := executiondb.New().ReadExecutionAgentIdentity(
		ctx,
		h.unit.DB(),
		executiondb.ReadExecutionAgentIdentityParams{ProjectID: h.route.ProjectID, ID: h.route.AgentID},
	)
	if err != nil {
		return "", err
	}
	return AgentState(identity.State), nil
}

func (h *Handle) OrgID() uuid.UUID {
	if h == nil || h.identity == nil {
		return uuid.Nil
	}
	return h.identity.OrgID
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
