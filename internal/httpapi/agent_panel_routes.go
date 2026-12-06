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

func agentPanelScopeResponse(scope orglifecycle.AgentPanelScope) (openapi.AgentPanelScope, error) {
	orgID, err := publicID(publicid.KindOrganization, scope.OrgID)
	if err != nil {
		return openapi.AgentPanelScope{}, err
	}
	projectID, err := publicID(publicid.KindProject, scope.ProjectID)
	if err != nil {
		return openapi.AgentPanelScope{}, err
	}
	return openapi.AgentPanelScope{
		OrgId:       orgID,
		ProjectId:   projectID,
		OrgName:     scope.OrgName,
		ProjectName: scope.ProjectName,
	}, nil
}

func (s strictOpenAPIServer) agentPanelResponse(
	ctx context.Context,
	principal identitystore.PrincipalRecord, orgID uuid.UUID,
) (openapi.AgentPanel, error) {
	record, err := s.server.store.Organizations().GetAgentPanel(ctx, principal, orgID)
	if err != nil {
		return openapi.AgentPanel{}, apierror.OrgScoped(err)
	}
	response := openapi.AgentPanel{
		State: openapi.AgentPanelState(record.State),
	}
	if record.Selection != nil {
		scope, err := agentPanelScopeResponse(record.Selection.AgentPanelScope)
		if err != nil {
			return openapi.AgentPanel{}, err
		}
		agentID, err := publicID(publicid.KindAgent, record.Selection.AgentID)
		if err != nil {
			return openapi.AgentPanel{}, err
		}
		response.Selection = &openapi.AgentPanelSelection{
			AgentId:    agentID,
			Name:       record.Selection.Name,
			Scope:      scope,
			CanOperate: record.Selection.CanOperate,
		}
	}
	return response, nil
}

func (s strictOpenAPIServer) GetAgentPanel(
	ctx context.Context,
	_ openapi.GetAgentPanelRequestObject,
) (openapi.GetAgentPanelResponseObject, error) {
	org, err := orgScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	principal, _ := principalFromContext(ctx)
	response, err := s.agentPanelResponse(ctx, principal, org.ID)
	if err != nil {
		return nil, err
	}
	return openapi.GetAgentPanel200JSONResponse(response), nil
}

func (s strictOpenAPIServer) UpdateAgentPanel(
	ctx context.Context,
	request openapi.UpdateAgentPanelRequestObject,
) (openapi.UpdateAgentPanelResponseObject, error) {
	org, err := orgScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	principal, _ := principalFromContext(ctx)
	if request.Body == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "request body is required")
	}
	input := orglifecycle.UpdateAgentPanelInput{Principal: principal, OrgID: org.ID}
	if !request.Body.AgentId.IsNull() {
		var ok bool
		input.AgentID, ok = parseOpenAPIPublicID(publicid.KindAgent, request.Body.AgentId.MustGet())
		if !ok {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid agent_id")
		}
	}
	if err := s.server.store.Organizations().UpdateAgentPanel(ctx, input); err != nil {
		return nil, apierror.OrgScoped(err)
	}
	response, err := s.agentPanelResponse(ctx, principal, org.ID)
	if err != nil {
		return nil, err
	}
	return openapi.UpdateAgentPanel200JSONResponse(response), nil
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
	response, err := s.agentPanelResponse(ctx, principal, org.ID)
	if err != nil {
		return nil, err
	}
	return openapi.CreateAssistantAgent200JSONResponse{AgentId: publicAgent, Panel: response}, nil
}
