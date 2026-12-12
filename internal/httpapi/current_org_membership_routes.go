package httpapi

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/orglifecycle"
)

func (s strictOpenAPIServer) currentOrgMembershipResponse(
	ctx context.Context, principal identitystore.PrincipalRecord, orgID uuid.UUID,
) (openapi.CurrentOrgMembership, error) {
	member, err := s.server.store.Organizations().GetCurrentOrgMembership(ctx, principal, orgID)
	if err != nil {
		return openapi.CurrentOrgMembership{}, apierror.OrgScoped(err)
	}
	org, err := publicID(publicid.KindOrganization, orgID)
	if err != nil {
		return openapi.CurrentOrgMembership{}, err
	}
	user, err := publicID(publicid.KindUser, principal.ID)
	if err != nil {
		return openapi.CurrentOrgMembership{}, err
	}
	var assistant *openapi.MemberAssistant
	if member.Assistant != nil {
		agentID, err := publicID(publicid.KindAgent, member.Assistant.AgentID)
		if err != nil {
			return openapi.CurrentOrgMembership{}, err
		}
		projectID, err := publicID(publicid.KindProject, member.Assistant.ProjectID)
		if err != nil {
			return openapi.CurrentOrgMembership{}, err
		}
		assistant = &openapi.MemberAssistant{AgentId: agentID, ProjectId: projectID}
	}
	return openapi.CurrentOrgMembership{
		OrgId: org, UserId: user, Role: member.Role, CreatedAt: member.CreatedAt,
		Assistant: nullableFromPtr(assistant), AssistantSetupPending: member.AssistantSetupPending,
		WelcomePending: member.WelcomePending,
	}, nil
}

func (s strictOpenAPIServer) GetCurrentOrgMembership(
	ctx context.Context,
	_ openapi.GetCurrentOrgMembershipRequestObject,
) (openapi.GetCurrentOrgMembershipResponseObject, error) {
	org, err := orgScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	principal, _ := principalFromContext(ctx)
	response, err := s.currentOrgMembershipResponse(ctx, principal, org.ID)
	if err != nil {
		return nil, err
	}
	return openapi.GetCurrentOrgMembership200JSONResponse(response), nil
}

func (s strictOpenAPIServer) UpdateCurrentOrgMembership(
	ctx context.Context,
	request openapi.UpdateCurrentOrgMembershipRequestObject,
) (openapi.UpdateCurrentOrgMembershipResponseObject, error) {
	org, err := orgScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	principal, _ := principalFromContext(ctx)
	if request.Body == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "request body is required")
	}
	input := orglifecycle.UpdateCurrentOrgMembershipInput{
		Principal: principal, OrgID: org.ID, DismissWelcome: request.Body.WelcomePending != nil,
	}
	if field := request.Body.AssistantAgentId; field.IsSpecified() {
		id := uuid.Nil
		if !field.IsNull() {
			var ok bool
			id, ok = parseOpenAPIPublicID(publicid.KindAgent, field.MustGet())
			if !ok {
				return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid assistant_agent_id")
			}
		}
		input.AssistantAgentID = &id
	}
	if err := s.server.store.Organizations().UpdateCurrentOrgMembership(ctx, input); err != nil {
		return nil, apierror.OrgScoped(err)
	}
	response, err := s.currentOrgMembershipResponse(ctx, principal, org.ID)
	if err != nil {
		return nil, err
	}
	return openapi.UpdateCurrentOrgMembership200JSONResponse(response), nil
}

func (s strictOpenAPIServer) CreateAssistantAgent(
	ctx context.Context,
	request openapi.CreateAssistantAgentRequestObject,
) (openapi.CreateAssistantAgentResponseObject, error) {
	org, err := orgScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	principal, _ := principalFromContext(ctx)
	if request.Body == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "request body is required")
	}
	body := request.Body
	projectID, ok := parseOpenAPIPublicID(publicid.KindProject, body.ProjectId)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid project_id")
	}
	modelID, ok := parseOpenAPIPublicID(publicid.KindConfiguredModel, body.ModelId)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid model_id")
	}
	var key string
	if request.Params.IdempotencyKey != nil {
		key = *request.Params.IdempotencyKey
	}
	agentID, err := s.server.store.Organizations().CreateAssistantAgent(ctx, orglifecycle.CreateAssistantAgentInput{
		Principal: principal, OrgID: org.ID, ProjectID: projectID, ModelID: modelID, IdempotencyKey: key,
	})
	if err != nil {
		return nil, apierror.OrgScoped(err)
	}
	publicAgent, err := publicID(publicid.KindAgent, agentID)
	if err != nil {
		return nil, err
	}
	return openapi.CreateAssistantAgent200JSONResponse{AgentId: publicAgent}, nil
}
