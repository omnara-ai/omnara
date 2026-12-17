package httpapi

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
)

type machineDaemonScope struct {
	OrgID         uuid.UUID
	MachineID     uuid.UUID
	DaemonTokenID uuid.UUID
}

func (s *Server) orgScope(
	ctx context.Context,
	orgIDRaw string,
	action string,
) (identitystore.OrgRecord, *apierror.ResponseError) {
	if s.store == nil {
		err := apierror.FromCode(openapi.ErrorCodeServiceUnavailable, "store unavailable")
		return identitystore.OrgRecord{}, &err
	}
	orgID, err := publicid.Decode(publicid.KindOrganization, orgIDRaw)
	if err != nil {
		err := apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
		return identitystore.OrgRecord{}, &err
	}
	principal, ok := principalFromContext(ctx)
	if !ok || !identitystore.IsAccountPrincipal(principal) {
		err := apierror.FromCode(openapi.ErrorCodeForbidden, "forbidden")
		return identitystore.OrgRecord{}, &err
	}
	authInput := identitystore.AuthorizeOrgInput{
		Principal: principal,
		OrgID:     orgID,
		Action:    action,
	}
	allowed, err := s.store.Identity().AuthorizeOrg(ctx, authInput)
	if err != nil {
		err := authorizationAPIError(ctx, err)
		return identitystore.OrgRecord{}, &err
	}
	if !allowed {
		visible := false
		if action != identitystore.OrgActionRead {
			visible, err = s.store.Identity().AuthorizeOrg(ctx, identitystore.AuthorizeOrgInput{
				Principal: principal,
				OrgID:     orgID,
				Action:    identitystore.OrgActionRead,
			})
			if err != nil {
				err := authorizationAPIError(ctx, err)
				return identitystore.OrgRecord{}, &err
			}
		}
		if visible {
			logent.OrgAuthorization(ctx, authInput, logent.OrgAuthForbidden)
			err := apierror.FromCode(openapi.ErrorCodeForbidden, "forbidden")
			return identitystore.OrgRecord{}, &err
		}
		logent.OrgAuthorization(ctx, authInput, logent.OrgAuthNotVisible)
		err := apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
		return identitystore.OrgRecord{}, &err
	}
	logent.OrgAuthorization(ctx, authInput, logent.OrgAuthAllowed)
	org, err := s.store.Identity().GetOrg(ctx, orgID)
	if err != nil {
		apiErr := apierror.OrgScoped(err)
		return identitystore.OrgRecord{}, &apiErr
	}
	logent.Org(ctx, org)
	return org, nil
}

func (s *Server) projectScope(
	ctx context.Context,
	orgIDRaw string,
	projectIDRaw string,
	action string,
) (projectScopeRecord, *apierror.ResponseError) {
	if s.store == nil {
		err := apierror.FromCode(openapi.ErrorCodeServiceUnavailable, "store unavailable")
		return projectScopeRecord{}, &err
	}
	orgID, ok := parseOpenAPIPublicID(publicid.KindOrganization, orgIDRaw)
	if !ok {
		err := apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
		return projectScopeRecord{}, &err
	}
	projectID, ok := parseOpenAPIPublicID(publicid.KindProject, projectIDRaw)
	if !ok {
		err := apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
		return projectScopeRecord{}, &err
	}
	roles, scopeErr := s.authorizeProject(ctx, orgID, projectID, action)
	if scopeErr != nil {
		return projectScopeRecord{}, scopeErr
	}
	org, err := s.store.Identity().GetOrg(ctx, orgID)
	if err != nil {
		apiErr := apierror.OrgScoped(err)
		return projectScopeRecord{}, &apiErr
	}
	project, err := s.store.Identity().GetProject(ctx, orgID, projectID)
	if err != nil {
		apiErr := apierror.ProjectScoped(err)
		return projectScopeRecord{}, &apiErr
	}
	logent.Org(ctx, org)
	logent.Project(ctx, project)
	return projectScopeRecord{org: org, project: project, roles: roles}, nil
}

func (s *Server) authorizeProject(
	ctx context.Context,
	orgID uuid.UUID,
	projectID uuid.UUID,
	action string,
) ([]string, *apierror.ResponseError) {
	if s.store == nil {
		err := apierror.FromCode(openapi.ErrorCodeServiceUnavailable, "store unavailable")
		return nil, &err
	}
	principal, ok := principalFromContext(ctx)
	if !ok || !identitystore.IsAccountPrincipal(principal) {
		err := apierror.FromCode(openapi.ErrorCodeForbidden, "forbidden")
		return nil, &err
	}
	authInput := identitystore.AuthorizeProjectInput{
		Principal: principal,
		OrgID:     orgID,
		ProjectID: projectID,
		Action:    action,
	}
	roles, err := s.store.Identity().ProjectRoles(ctx, principal, orgID, projectID)
	if err != nil {
		err := authorizationAPIError(ctx, err)
		return nil, &err
	}
	if !identitystore.ProjectRolesAllow(roles, action) {
		if identitystore.ProjectRolesAllow(roles, identitystore.ProjectActionRead) {
			logent.ProjectAuthorization(ctx, authInput, logent.ProjectAuthForbidden)
			err := apierror.FromCode(openapi.ErrorCodeForbidden, "forbidden")
			return nil, &err
		}
		logent.ProjectAuthorization(ctx, authInput, logent.ProjectAuthNotVisible)
		err := apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
		return nil, &err
	}
	logent.ProjectAuthorization(ctx, authInput, logent.ProjectAuthAllowed)
	return roles, nil
}

func (s *Server) authorizeOrgManage(ctx context.Context, orgID uuid.UUID) error {
	allowed, err := s.canManageOrg(ctx, orgID)
	if err != nil {
		return err
	}
	if !allowed {
		return apierror.FromCode(openapi.ErrorCodeForbidden, "forbidden")
	}
	return nil
}

func (s *Server) canManageOrg(ctx context.Context, orgID uuid.UUID) (bool, error) {
	principal, ok := principalFromContext(ctx)
	if !ok || !identitystore.IsAccountPrincipal(principal) {
		return false, nil
	}
	allowed, err := s.store.Identity().AuthorizeOrg(
		ctx,
		identitystore.AuthorizeOrgInput{Principal: principal, OrgID: orgID, Action: identitystore.OrgActionManage},
	)
	if err != nil {
		return false, authorizationAPIError(ctx, err)
	}
	return allowed, nil
}

func (s *Server) machineScope(
	ctx context.Context,
	orgIDRaw string,
	machineIDRaw string,
	action string,
) (executionstore.MachineRecord, *apierror.ResponseError) {
	if s.store == nil {
		err := apierror.FromCode(openapi.ErrorCodeServiceUnavailable, "store unavailable")
		return executionstore.MachineRecord{}, &err
	}
	orgID, ok := parseOpenAPIPublicID(publicid.KindOrganization, orgIDRaw)
	if !ok {
		err := apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
		return executionstore.MachineRecord{}, &err
	}
	machineID, ok := parseOpenAPIPublicID(publicid.KindMachine, machineIDRaw)
	if !ok {
		err := apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
		return executionstore.MachineRecord{}, &err
	}
	principal, ok := principalFromContext(ctx)
	if !ok || !identitystore.IsAccountPrincipal(principal) {
		err := apierror.FromCode(openapi.ErrorCodeForbidden, "forbidden")
		return executionstore.MachineRecord{}, &err
	}
	authInput := executionstore.AuthorizeMachineInput{
		Principal: principal,
		OrgID:     orgID,
		MachineID: machineID,
		Action:    action,
	}
	allowed, err := s.store.Execution().AuthorizeMachine(ctx, authInput)
	if err != nil {
		err := authorizationAPIError(ctx, err)
		return executionstore.MachineRecord{}, &err
	}
	if !allowed {
		orgAllowed, err := s.store.Identity().AuthorizeOrg(
			ctx,
			identitystore.AuthorizeOrgInput{Principal: principal, OrgID: orgID, Action: identitystore.OrgActionManage},
		)
		if err != nil {
			err := authorizationAPIError(ctx, err)
			return executionstore.MachineRecord{}, &err
		}
		if orgAllowed {
			if _, err := s.store.Execution().GetMachine(ctx, orgID, machineID); err != nil {
				apiErr := apierror.OrgScoped(err)
				return executionstore.MachineRecord{}, &apiErr
			}
		}
		logent.MachineAuthorization(ctx, authInput, logent.MachineAuthForbidden)
		apiErr := apierror.FromCode(openapi.ErrorCodeForbidden, "forbidden")
		return executionstore.MachineRecord{}, &apiErr
	}
	machine, err := s.store.Execution().GetMachine(ctx, orgID, machineID)
	if err != nil {
		apiErr := apierror.OrgScoped(err)
		return executionstore.MachineRecord{}, &apiErr
	}
	logent.MachineAuthorization(ctx, authInput, logent.MachineAuthAllowed)
	logent.Machine(ctx, machine)
	return machine, nil
}

func authorizationAPIError(ctx context.Context, err error) apierror.ResponseError {
	logent.AuthorizationCheckFailed(ctx, err)
	return apierror.FromError(err)
}

func (s *Server) agentScope(
	ctx context.Context,
	orgIDRaw string,
	projectIDRaw string,
	agentIDRaw string,
	action string,
) (identitystore.OrgRecord, identitystore.ProjectRecord, executionstore.AgentRecord, *apierror.ResponseError) {
	scope, scopeErr := s.projectScope(ctx, orgIDRaw, projectIDRaw, action)
	if scopeErr != nil {
		return identitystore.OrgRecord{}, identitystore.ProjectRecord{}, executionstore.AgentRecord{}, scopeErr
	}
	agentID, ok := parseOpenAPIPublicID(publicid.KindAgent, agentIDRaw)
	if !ok {
		err := apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
		return identitystore.OrgRecord{}, identitystore.ProjectRecord{}, executionstore.AgentRecord{}, &err
	}
	agent, err := s.store.Execution().GetAgentInProject(ctx, scope.project.ID, agentID)
	if err != nil {
		apiErr := apierror.ProjectScoped(err)
		return identitystore.OrgRecord{}, identitystore.ProjectRecord{}, executionstore.AgentRecord{}, &apiErr
	}
	logent.Agent(ctx, agent)
	return scope.org, scope.project, agent, nil
}
