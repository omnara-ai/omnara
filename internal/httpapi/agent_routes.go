package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/agentconfigcompile"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/log/logent"
	"github.com/omnara-ai/omnara/internal/machinepool"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

func (s strictOpenAPIServer) CreateAgentConfig(
	ctx context.Context,
	request openapi.CreateAgentConfigRequestObject,
) (openapi.CreateAgentConfigResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.createAgentConfig(ctx, request, scope.project)
}

func (s strictOpenAPIServer) createAgentConfig(
	ctx context.Context,
	request openapi.CreateAgentConfigRequestObject,
	project identitystore.ProjectRecord,
) (openapi.CreateAgentConfigResponseObject, error) {
	if request.Body == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "request body is required")
	}
	compiled, err := s.server.compileAgentConfigSourceForProject(
		ctx,
		project,
		string(request.Body.SourceFormat),
		request.Body.Source,
	)
	if err != nil {
		return nil, agentConfigCompileError(err)
	}
	config, err := s.server.store.Execution().CreateAgentConfig(ctx, compiled.CreateInput(project.ID))
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	response, err := s.server.agentConfigResponseFromRecord(ctx, config)
	if err != nil {
		return nil, err
	}
	if config.Created {
		return openapi.CreateAgentConfig201JSONResponse(response), nil
	}
	return openapi.CreateAgentConfig200JSONResponse(response), nil
}

func (s strictOpenAPIServer) GetAgentConfig(
	ctx context.Context,
	request openapi.GetAgentConfigRequestObject,
) (openapi.GetAgentConfigResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.getAgentConfig(ctx, request, scope.project)
}

func (s strictOpenAPIServer) getAgentConfig(
	ctx context.Context,
	request openapi.GetAgentConfigRequestObject,
	project identitystore.ProjectRecord,
) (openapi.GetAgentConfigResponseObject, error) {
	config, err := s.agentConfigInProject(ctx, project, request.AgentConfigID)
	if err != nil {
		return nil, err
	}
	response, err := s.server.agentConfigResponseFromRecord(ctx, config)
	if err != nil {
		return nil, err
	}
	return openapi.GetAgentConfig200JSONResponse(response), nil
}

func (s strictOpenAPIServer) GetAgentConfigGeneratedSource(
	ctx context.Context,
	request openapi.GetAgentConfigGeneratedSourceRequestObject,
) (openapi.GetAgentConfigGeneratedSourceResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	config, err := s.agentConfigInProject(ctx, scope.project, request.AgentConfigID)
	if err != nil {
		return nil, err
	}
	format := agentconfig.SourceFormatYAML
	if request.Params.SourceFormat != nil {
		format = agentconfig.SourceFormat(*request.Params.SourceFormat)
	}
	source, err := agentconfigcompile.GenerateSource(
		ctx, s.server.store, scope.project.OrgID, scope.project.ID, config, format,
	)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	return openapi.GetAgentConfigGeneratedSource200JSONResponse{Source: source}, nil
}

func (s strictOpenAPIServer) agentConfigInProject(
	ctx context.Context,
	project identitystore.ProjectRecord,
	publicConfigID string,
) (executionstore.AgentConfigRecord, error) {
	configID, ok := parseOpenAPIPublicID(publicid.KindAgentConfig, publicConfigID)
	if !ok {
		return executionstore.AgentConfigRecord{}, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	config, found, err := s.server.store.Execution().GetAgentConfig(ctx, project.ID, configID)
	if err != nil {
		return executionstore.AgentConfigRecord{}, apierror.ProjectScoped(err)
	}
	if !found {
		return executionstore.AgentConfigRecord{}, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	return config, nil
}

func (s strictOpenAPIServer) CreateAgentProfile(
	ctx context.Context,
	request openapi.CreateAgentProfileRequestObject,
) (openapi.CreateAgentProfileResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.createAgentProfile(ctx, request, scope.project)
}

func (s strictOpenAPIServer) createAgentProfile(
	ctx context.Context,
	request openapi.CreateAgentProfileRequestObject,
	project identitystore.ProjectRecord,
) (openapi.CreateAgentProfileResponseObject, error) {
	if request.Body == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "request body is required")
	}
	if strings.TrimSpace(request.Body.Config) == "" {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "config is required")
	}
	configID, ok := parseOpenAPIPublicID(publicid.KindAgentConfig, request.Body.Config)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid config")
	}
	principal, _ := principalFromContext(ctx)
	if principal.ID == uuid.Nil {
		return nil, apierror.FromCode(openapi.ErrorCodeForbidden,
			"authenticated user principal is required to create an agent profile")
	}
	idempotencyKey := ""
	if request.Params.IdempotencyKey != nil {
		idempotencyKey = *request.Params.IdempotencyKey
	}
	if replay, found, err := s.server.store.Execution().GetAgentProfileCreationReplay(
		ctx, project.ID, idempotencyKey,
	); err != nil {
		return nil, apierror.ProjectScoped(err)
	} else if found {
		response, err := s.server.agentProfileResponseFromRecord(ctx, replay)
		if err != nil {
			return nil, err
		}
		return openapi.CreateAgentProfile200JSONResponse(response), nil
	}
	budgets, err := budgetAttachments(request.Body.Budgets)
	if err != nil {
		return nil, err
	}
	if len(budgets) > 0 {
		if err := s.server.authorizeOrgManage(ctx, project.OrgID); err != nil {
			return nil, err
		}
	}
	profile, err := s.server.store.Execution().CreateAgentProfile(ctx, executionstore.CreateAgentProfileInput{
		ProjectID:       project.ID,
		Name:            request.Body.Name,
		CurrentConfigID: configID,
		IdempotencyKey:  idempotencyKey,
		Budgets:         budgets,
	})
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	response, err := s.server.agentProfileResponseFromRecord(ctx, profile)
	if err != nil {
		return nil, err
	}
	if profile.Created {
		return openapi.CreateAgentProfile201JSONResponse(response), nil
	}
	return openapi.CreateAgentProfile200JSONResponse(response), nil
}

func (s strictOpenAPIServer) UpdateAgentProfile(
	ctx context.Context,
	request openapi.UpdateAgentProfileRequestObject,
) (openapi.UpdateAgentProfileResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.updateAgentProfile(ctx, request, scope.project)
}

func (s strictOpenAPIServer) updateAgentProfile(
	ctx context.Context,
	request openapi.UpdateAgentProfileRequestObject,
	project identitystore.ProjectRecord,
) (openapi.UpdateAgentProfileResponseObject, error) {
	profileID, ok := parseOpenAPIPublicID(publicid.KindAgentProfile, request.AgentProfileID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	if request.Body == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "request body is required")
	}
	principal, _ := principalFromContext(ctx)
	if principal.ID == uuid.Nil {
		return nil, apierror.FromCode(openapi.ErrorCodeForbidden,
			"authenticated user principal is required to update an agent profile")
	}
	if strings.TrimSpace(request.Body.ExpectedCurrentConfigId) == "" {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "expected_current_config_id is required")
	}
	expectedCurrentConfigID, ok := parseOpenAPIPublicID(publicid.KindAgentConfig, request.Body.ExpectedCurrentConfigId)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid expected_current_config_id")
	}
	if strings.TrimSpace(request.Body.Config) == "" {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "config is required")
	}
	configID, ok := parseOpenAPIPublicID(publicid.KindAgentConfig, request.Body.Config)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid config")
	}
	idempotencyKey := ""
	if request.Params.IdempotencyKey != nil {
		idempotencyKey = *request.Params.IdempotencyKey
	}
	profile, err := s.server.store.Execution().RetargetAgentProfile(ctx, executionstore.RetargetAgentProfileInput{
		ProjectID:               project.ID,
		ProfileID:               profileID,
		ExpectedCurrentConfigID: expectedCurrentConfigID,
		IdempotencyKey:          idempotencyKey,
		ConfigID:                configID,
	})
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	response, err := s.server.agentProfileResponseFromRecord(ctx, profile)
	if err != nil {
		return nil, err
	}
	return openapi.UpdateAgentProfile200JSONResponse(response), nil
}

func (s strictOpenAPIServer) RenameAgentProfile(
	ctx context.Context,
	request openapi.RenameAgentProfileRequestObject,
) (openapi.RenameAgentProfileResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	profileID, ok := parseOpenAPIPublicID(publicid.KindAgentProfile, request.AgentProfileID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	if request.Body == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "request body is required")
	}
	if request.Body.Name == "" {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "name is required")
	}
	principal, _ := principalFromContext(ctx)
	if principal.ID == uuid.Nil {
		return nil, apierror.FromCode(openapi.ErrorCodeForbidden,
			"authenticated user principal is required to rename an agent profile")
	}
	profile, err := s.server.store.Execution().RenameAgentProfile(ctx, executionstore.RenameAgentProfileInput{
		ProjectID: scope.project.ID,
		ProfileID: profileID,
		Name:      request.Body.Name,
	})
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	response, err := s.server.agentProfileResponseFromRecord(ctx, profile)
	if err != nil {
		return nil, err
	}
	return openapi.RenameAgentProfile200JSONResponse(response), nil
}

func (s strictOpenAPIServer) GetAgentProfile(
	ctx context.Context,
	request openapi.GetAgentProfileRequestObject,
) (openapi.GetAgentProfileResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.getAgentProfile(ctx, request, scope.project)
}

func (s strictOpenAPIServer) getAgentProfile(
	ctx context.Context,
	request openapi.GetAgentProfileRequestObject,
	project identitystore.ProjectRecord,
) (openapi.GetAgentProfileResponseObject, error) {
	profileID, ok := parseOpenAPIPublicID(publicid.KindAgentProfile, request.AgentProfileID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	profile, err := s.server.store.Execution().GetAgentProfile(ctx, project.ID, profileID)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	response, err := s.server.agentProfileResponseFromRecord(ctx, profile)
	if err != nil {
		return nil, err
	}
	return openapi.GetAgentProfile200JSONResponse(response), nil
}

func (s strictOpenAPIServer) DeleteAgentProfile(
	ctx context.Context,
	request openapi.DeleteAgentProfileRequestObject,
) (openapi.DeleteAgentProfileResponseObject, error) {
	if r, ok := openAPIHTTPRequest(ctx); ok && r.Header.Get("Idempotency-Key") != "" {
		return nil, apierror.FromCode(
			openapi.ErrorCodeInvalidRequest,
			"idempotency key is not supported for agent profile delete",
		)
	}
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.deleteAgentProfile(ctx, request, scope.project)
}

func (s strictOpenAPIServer) deleteAgentProfile(
	ctx context.Context,
	request openapi.DeleteAgentProfileRequestObject,
	project identitystore.ProjectRecord,
) (openapi.DeleteAgentProfileResponseObject, error) {
	profileID, ok := parseOpenAPIPublicID(publicid.KindAgentProfile, request.AgentProfileID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	canDeleteBudgets, err := s.server.canManageOrg(ctx, project.OrgID)
	if err != nil {
		return nil, err
	}
	if err := s.server.store.Execution().DeleteAgentProfile(ctx, project.ID, profileID, canDeleteBudgets); err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	return openapi.DeleteAgentProfile204Response{}, nil
}

func (s strictOpenAPIServer) GetAgent(
	ctx context.Context,
	request openapi.GetAgentRequestObject,
) (openapi.GetAgentResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.getAgent(ctx, request, scope.agent)
}

func (s strictOpenAPIServer) getAgent(
	ctx context.Context,
	request openapi.GetAgentRequestObject,
	agent executionstore.AgentRecord,
) (openapi.GetAgentResponseObject, error) {
	response, err := s.server.currentAgentResponse(ctx, agent)
	if err != nil {
		return nil, err
	}
	return openapi.GetAgent200JSONResponse(response), nil
}

func (s strictOpenAPIServer) GetAgentSubagents(
	ctx context.Context,
	request openapi.GetAgentSubagentsRequestObject,
) (openapi.GetAgentSubagentsResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	limit, err := parseOpenAPIPageLimit(request.Params.Limit)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	params := request.Params
	if params.ParentAgentId == nil || *params.ParentAgentId == "" {
		if params.Cursor != nil && *params.Cursor != "" {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "cursor requires parent_agent_id")
		}
		tree, err := s.server.store.Execution().ListAgentSubagentTree(ctx, scope.agent.ProjectID, scope.agent.ID, limit)
		if err != nil {
			return nil, apierror.ProjectScoped(err)
		}
		return subagentTreeResponse(tree)
	}
	parentAgentID, err := publicid.Decode(publicid.KindAgent, *params.ParentAgentId)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid parent_agent_id")
	}
	var after *executionstore.SubagentCursor
	if params.Cursor != nil && *params.Cursor != "" {
		cursor, err := listing.DecodeKeysetToken(*params.Cursor, *params.ParentAgentId)
		if err != nil {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, errMalformedCursor.Error())
		}
		cursorID, err := publicid.Decode(publicid.KindAgent, cursor.ID)
		if err != nil {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, errMalformedCursor.Error())
		}
		after = &executionstore.SubagentCursor{SortAt: cursor.CreatedAt, ID: cursorID}
	}
	tree, err := s.server.store.Execution().ListAgentSubagentBranch(
		ctx, scope.agent.ProjectID, scope.agent.RootAgentID, parentAgentID, after, limit,
	)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	return subagentTreeResponse(tree)
}

func subagentTreeResponse(tree executionstore.AgentSubagentTree) (openapi.GetAgentSubagentsResponseObject, error) {
	response, err := publicAgentSubagentTreeResponse(tree)
	if err != nil {
		return nil, err
	}
	return openapi.GetAgentSubagents200JSONResponse(response), nil
}

func (s strictOpenAPIServer) ListAgents(
	ctx context.Context,
	request openapi.ListAgentsRequestObject,
) (openapi.ListAgentsResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	response, err := s.listAgents(ctx, request.Params, projectListScope(scope.project))
	if err != nil {
		return nil, err
	}
	return openapi.ListAgents200JSONResponse(response), nil
}

type resourceListScope struct {
	key        string
	orgID      uuid.UUID
	projectIDs []uuid.UUID
}

func projectListScope(project identitystore.ProjectRecord) resourceListScope {
	return resourceListScope{
		key:        project.OrgID.String() + "/" + project.ID.String(),
		orgID:      project.OrgID,
		projectIDs: []uuid.UUID{project.ID},
	}
}

func (s strictOpenAPIServer) listAgents(
	ctx context.Context,
	params openapi.ListAgentsParams,
	scope resourceListScope,
) (openapi.ListAgentsResponse, error) {
	limit, err := parseOpenAPIPageLimit(params.Limit)
	if err != nil {
		return openapi.ListAgentsResponse{}, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	filters := executionstore.AgentListFilters{}
	if params.AgentProfileId != nil && *params.AgentProfileId != "" {
		agentProfileID, err := publicid.Decode(publicid.KindAgentProfile, *params.AgentProfileId)
		if err != nil {
			return openapi.ListAgentsResponse{}, apierror.FromCode(
				openapi.ErrorCodeInvalidRequest, "invalid agent profile filter",
			)
		}
		filters.AgentProfileID = &agentProfileID
	}
	if params.ParentAgentId != nil && *params.ParentAgentId != "" {
		parentAgentID, err := publicid.Decode(publicid.KindAgent, *params.ParentAgentId)
		if err != nil {
			return openapi.ListAgentsResponse{}, apierror.FromCode(
				openapi.ErrorCodeInvalidRequest, "invalid parent agent filter",
			)
		}
		filters.ParentAgentID = &parentAgentID
	}
	if params.IncludeSubagents != nil {
		filters.IncludeSubagents = *params.IncludeSubagents
	}
	if params.IncludeArchived != nil {
		filters.IncludeArchived = *params.IncludeArchived
	}
	if params.ActivityState != nil {
		state := *params.ActivityState
		if !state.Valid() {
			return openapi.ListAgentsResponse{}, apierror.FromCode(
				openapi.ErrorCodeInvalidRequest, "invalid activity state filter",
			)
		}
		filters.ActivityState = string(state)
		if state == openapi.AgentActivityStateArchived {
			filters.IncludeArchived = true
		}
	}
	extra := struct {
		AgentProfileID   *uuid.UUID
		ParentAgentID    *uuid.UUID
		IncludeSubagents bool
		IncludeArchived  bool
		ActivityState    string
	}{
		filters.AgentProfileID, filters.ParentAgentID, filters.IncludeSubagents,
		filters.IncludeArchived, filters.ActivityState,
	}
	list, err := parseResourceListQuery(resourceListQueryInput{
		Name: params.Name, Sort: optionalString(params.Sort),
		Cursor: params.Cursor, ListKind: "agents",
		Scope: scope.key, IDKind: publicid.KindAgent,
		AllowedSorts: defaultResourceSorts, Extra: extra,
	})
	if err != nil {
		return openapi.ListAgentsResponse{}, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	page, err := s.server.store.Execution().ListAgentsForProjects(ctx, executionstore.ListAgentsForProjectsInput{
		ProjectIDs: scope.projectIDs, Filters: filters, List: list, Limit: limit,
	})
	if err != nil {
		return openapi.ListAgentsResponse{}, apierror.ProjectScoped(err)
	}
	data := make([]openapi.Agent, 0, len(page.Agents))
	for _, agent := range page.Agents {
		response, err := publicAgentResponseFromRecord(agent)
		if err != nil {
			return openapi.ListAgentsResponse{}, err
		}
		data = append(data, response)
	}
	if valueOrZero(params.IncludeUsage) {
		if err := s.addAgentUsage(ctx, scope.orgID, page.Agents, data); err != nil {
			return openapi.ListAgentsResponse{}, err
		}
	}
	nextCursor, err := encodeResourceListNextCursor(
		page.HasMore, page.Next, list, "agents", scope.key, publicid.KindAgent, extra,
	)
	if err != nil {
		return openapi.ListAgentsResponse{}, err
	}
	return openapi.ListAgentsResponse{Data: data, NextCursor: nullableFromPtr(nextCursor)}, nil
}

// addAgentUsage fills in each listed agent's usage, batched across the page so
// a list doesn't need a request per agent.
func (s strictOpenAPIServer) addAgentUsage(
	ctx context.Context,
	orgID uuid.UUID,
	agents []executionstore.AgentRecord,
	data []openapi.Agent,
) error {
	projectIDs := make([]uuid.UUID, 0, len(agents))
	agentIDs := make([]uuid.UUID, 0, len(agents))
	for _, agent := range agents {
		if !slices.Contains(projectIDs, agent.ProjectID) {
			projectIDs = append(projectIDs, agent.ProjectID)
		}
		agentIDs = append(agentIDs, agent.ID)
	}
	totals, err := s.server.store.Execution().AgentUsageTotals(ctx, executionstore.AgentUsageTotalsInput{
		OrgID: orgID, ProjectIDs: projectIDs, AgentIDs: agentIDs,
	})
	if err != nil {
		return apierror.ProjectScoped(err)
	}
	for index, agent := range agents {
		usage := usageTotalsResponse(totals[agent.ID])
		data[index].Usage = &usage
	}
	return nil
}

func (s strictOpenAPIServer) ListAgentProfiles(
	ctx context.Context,
	request openapi.ListAgentProfilesRequestObject,
) (openapi.ListAgentProfilesResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	response, err := s.listAgentProfiles(ctx, request.Params, projectListScope(scope.project))
	if err != nil {
		return nil, err
	}
	return openapi.ListAgentProfiles200JSONResponse(response), nil
}

func (s strictOpenAPIServer) listAgentProfiles(
	ctx context.Context,
	params openapi.ListAgentProfilesParams,
	scope resourceListScope,
) (openapi.ListAgentProfilesResponse, error) {
	limit, err := parseOpenAPIPageLimit(params.Limit)
	if err != nil {
		return openapi.ListAgentProfilesResponse{}, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	window := executionstore.UsageWindow{Since: params.StatsSince}
	if err := window.Validate(); err != nil {
		return openapi.ListAgentProfilesResponse{}, apierror.FromCode(
			openapi.ErrorCodeInvalidRequest, "stats_since must fall on a UTC hour",
		)
	}
	filters := executionstore.AgentProfileListFilters{}
	list, err := parseResourceListQuery(resourceListQueryInput{
		Name: params.Name, Sort: optionalString(params.Sort),
		Cursor: params.Cursor, ListKind: "agent_profiles",
		Scope: scope.key, IDKind: publicid.KindAgentProfile,
		AllowedSorts: defaultResourceSorts,
	})
	if err != nil {
		return openapi.ListAgentProfilesResponse{}, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	page, err := s.server.store.Execution().ListAgentProfilesForProjects(
		ctx,
		executionstore.ListAgentProfilesForProjectsInput{
			ProjectIDs: scope.projectIDs, Filters: filters, List: list, Limit: limit,
		},
	)
	if err != nil {
		return openapi.ListAgentProfilesResponse{}, apierror.ProjectScoped(err)
	}
	data := make([]openapi.AgentProfileSummary, 0, len(page.Profiles))
	for _, profile := range page.Profiles {
		response, err := s.server.agentProfileSummaryFromRecord(ctx, profile)
		if err != nil {
			return openapi.ListAgentProfilesResponse{}, err
		}
		data = append(data, response)
	}
	if valueOrZero(params.IncludeStats) {
		if err := s.addAgentProfileStats(ctx, scope.orgID, page.Profiles, window, data); err != nil {
			return openapi.ListAgentProfilesResponse{}, err
		}
	}
	nextCursor, err := encodeResourceListNextCursor(
		page.HasMore, page.Next, list, "agent_profiles", scope.key, publicid.KindAgentProfile, nil,
	)
	if err != nil {
		return openapi.ListAgentProfilesResponse{}, err
	}
	return openapi.ListAgentProfilesResponse{Data: data, NextCursor: nullableFromPtr(nextCursor)}, nil
}

// addAgentProfileStats fills in each listed profile's stats, batched across the
// page so a list doesn't need a request per profile.
func (s strictOpenAPIServer) addAgentProfileStats(
	ctx context.Context,
	orgID uuid.UUID,
	profiles []executionstore.AgentProfileRecord,
	window executionstore.UsageWindow,
	data []openapi.AgentProfileSummary,
) error {
	projectIDs := make([]uuid.UUID, 0, len(profiles))
	profileIDs := make([]uuid.UUID, 0, len(profiles))
	for _, profile := range profiles {
		if !slices.Contains(projectIDs, profile.ProjectID) {
			projectIDs = append(projectIDs, profile.ProjectID)
		}
		profileIDs = append(profileIDs, profile.ID)
	}
	stats, err := s.server.store.Execution().AgentProfileStats(ctx, executionstore.AgentProfileStatsInput{
		OrgID: orgID, ProjectIDs: projectIDs, AgentProfileIDs: profileIDs,
		Window: window,
	})
	if err != nil {
		return apierror.ProjectScoped(err)
	}
	for index, profile := range profiles {
		entry := stats[profile.ID]
		data[index].Stats = &openapi.AgentProfileStats{
			AgentCount: entry.AgentCount,
			Usage:      usageTotalsResponse(entry.Usage),
		}
	}
	return nil
}

func (s strictOpenAPIServer) CreateAgent(
	ctx context.Context,
	request openapi.CreateAgentRequestObject,
) (openapi.CreateAgentResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.createAgent(ctx, request, scope.project)
}

func (s strictOpenAPIServer) createAgent(
	ctx context.Context,
	request openapi.CreateAgentRequestObject,
	project identitystore.ProjectRecord,
) (openapi.CreateAgentResponseObject, error) {
	if request.Body == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "request body is required")
	}
	principal, ok := principalFromContext(ctx)
	if !ok || !identitystore.IsAccountPrincipal(principal) {
		return nil, apierror.FromCode(
			openapi.ErrorCodeForbidden,
			"authenticated account principal is required to create an agent",
		)
	}
	profileID := uuid.Nil
	if request.Body.Profile != nil && *request.Body.Profile != "" {
		var ok bool
		profileID, ok = parseOpenAPIPublicID(publicid.KindAgentProfile, *request.Body.Profile)
		if !ok {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid profile")
		}
	}
	configID := uuid.Nil
	if request.Body.Config != nil {
		configID, ok = parseOpenAPIPublicID(publicid.KindAgentConfig, *request.Body.Config)
		if !ok {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid config")
		}
	}
	idempotencyKey := ""
	if request.Params.IdempotencyKey != nil {
		idempotencyKey = *request.Params.IdempotencyKey
	}
	configSource := request.Body.ConfigSource
	if configSource != nil && configID != uuid.Nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "send only one of config or config_source")
	}
	if profileID == uuid.Nil && configID == uuid.Nil && configSource == nil {
		return nil, apierror.FromCode(
			openapi.ErrorCodeInvalidRequest,
			"one of profile, config, or config_source is required",
		)
	}
	message := ""
	if request.Body.Message != nil {
		message = *request.Body.Message
	}
	input := executionstore.LaunchAgentInput{
		ProjectID:      project.ID,
		ProfileID:      profileID,
		AgentConfigID:  configID,
		LaunchedBy:     principal,
		Name:           request.Body.Name,
		Message:        message,
		IdempotencyKey: idempotencyKey,
		TraceParent:    valueOrEmpty(request.Params.Traceparent),
	}
	// Replay before compiling config_source or resolving integration references, which may have
	// changed since launch. The kernel repeats this lookup under the launch key lock.
	if replay, found, err := s.server.store.Execution().GetAgentLaunchReplay(
		ctx, project.ID, idempotencyKey,
	); err != nil {
		return nil, apierror.ProjectScoped(err)
	} else if found {
		response, err := currentAgentEnvelope(replay)
		if err != nil {
			return nil, err
		}
		return openapi.CreateAgent200JSONResponse(response), nil
	}
	if configSource != nil {
		// config_source saves a new config, so it needs the same access as CreateAgentConfig.
		if _, err := s.server.authorizeProject(ctx, project.OrgID, project.ID,
			identitystore.ProjectActionManage); err != nil {
			return nil, *err
		}
		compiled, err := s.server.compileAgentConfigSourceForProject(
			ctx, project, string(configSource.SourceFormat), configSource.Source,
		)
		if err != nil {
			return nil, agentConfigCompileError(err)
		}
		config := compiled.CreateInput(project.ID)
		input.DerivedConfig = &config
	}
	input, err := s.preparePublicAgentLaunch(ctx, project, principal, *request.Body, input)
	if err != nil {
		return nil, err
	}
	result, err := s.server.store.Execution().LaunchAgent(ctx, input)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	s.server.startLaunchMachineProvisioning(ctx, logpkg.LoggerFromContext(ctx), result)
	logent.Agent(ctx, result.Agent)
	if result.AgentInput.ID != uuid.Nil {
		logent.AgentInput(ctx, result.AgentInput)
	}
	logent.MCPConnections(ctx, result.MCPConnections)
	if result.Created {
		response, err := s.server.launchAgentResponse(ctx, result)
		if err != nil {
			return nil, err
		}
		return openapi.CreateAgent201JSONResponse(response), nil
	}
	response, err := currentAgentEnvelope(result.Agent)
	if err != nil {
		return nil, err
	}
	return openapi.CreateAgent200JSONResponse(response), nil
}

func (s strictOpenAPIServer) UpdateAgentConfig(
	ctx context.Context,
	request openapi.UpdateAgentConfigRequestObject,
) (openapi.UpdateAgentConfigResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.updateAgentConfig(ctx, request, scope.project, scope.agent)
}

func (s strictOpenAPIServer) updateAgentConfig(
	ctx context.Context,
	request openapi.UpdateAgentConfigRequestObject,
	project identitystore.ProjectRecord,
	agent executionstore.AgentRecord,
) (openapi.UpdateAgentConfigResponseObject, error) {
	if request.Body == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "request body is required")
	}
	principal, ok := principalFromContext(ctx)
	if !ok || !identitystore.IsAccountPrincipal(principal) {
		return nil, apierror.FromCode(openapi.ErrorCodeForbidden,
			"authenticated account principal is required to change an agent config")
	}
	compiled, err := s.server.compileAgentConfigSourceForProject(
		ctx,
		project,
		string(request.Body.SourceFormat),
		request.Body.Source,
	)
	if err != nil {
		return nil, agentConfigCompileError(err)
	}
	expectedCurrentConfigID := uuid.Nil
	if request.Body.ExpectedCurrentConfigId != nil {
		expectedCurrentConfigID, ok = parseOpenAPIPublicID(
			publicid.KindAgentConfig,
			*request.Body.ExpectedCurrentConfigId,
		)
		if !ok {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid expected_current_config_id")
		}
	}
	idempotencyKey := ""
	if request.Params.IdempotencyKey != nil {
		idempotencyKey = *request.Params.IdempotencyKey
	}
	result, err := s.server.store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput:  compiled.CreateInput(project.ID),
		AgentID:                 agent.ID,
		ExpectedCurrentConfigID: expectedCurrentConfigID,
		ActorType:               principal.Type,
		ActorID:                 principal.ID,
		Reason:                  "api",
		IdempotencyKey:          idempotencyKey,
	})
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	s.server.startPoolMachineDeletion(ctx, result.DeleteMachines)
	config, err := s.server.agentConfigResponseFromRecord(ctx, result.AgentConfig)
	if err != nil {
		return nil, err
	}
	input, err := publicAgentInputResponseFromRecord(result.ConfigChange.AgentInput)
	if err != nil {
		return nil, err
	}
	eventID, err := publicID(publicid.KindAgentEvent, result.ConfigChange.Event.ID)
	if err != nil {
		return nil, err
	}
	return openapi.UpdateAgentConfig200JSONResponse(
		openapi.UpdateAgentConfigResponse{AgentConfig: config, AgentInput: input, EventId: eventID},
	), nil
}

func (s *Server) startLaunchMachineProvisioning(
	parent context.Context,
	logger *slog.Logger,
	result executionstore.LaunchAgentResult,
) {
	if s.machinePoolManager == nil {
		return
	}
	s.machinePoolManager.StartLaunchProvisioning(
		parent,
		logger,
		result.Agent.OrgID,
		result.ProvisionMachineIDs,
	)
}

func (s *Server) startPoolMachineDeletion(parent context.Context, machines []executionstore.MachineRecord) {
	if s.machinePoolManager == nil || len(machines) == 0 {
		return
	}
	logger := s.log
	if logger == nil {
		logger = slog.Default()
	}
	go func() {
		ctx, cancel := context.WithTimeout(
			context.WithoutCancel(parent),
			machinepool.DefaultImmediateDeletionTimeout,
		)
		defer cancel()
		if _, err := s.machinePoolManager.DeleteMachines(ctx, machines); err != nil {
			logger.Warn("pool machine deletion failed", "error", err)
		}
	}()
}

func currentAgentEnvelope(record executionstore.AgentRecord) (openapi.CurrentAgentResponse, error) {
	agent, err := publicAgentResponseFromRecord(record)
	if err != nil {
		return openapi.CurrentAgentResponse{}, err
	}
	return openapi.CurrentAgentResponse{Agent: agent}, nil
}

func (s *Server) currentAgentResponse(
	ctx context.Context,
	record executionstore.AgentRecord,
) (openapi.GetAgentResponse, error) {
	activity, err := s.store.Execution().GetAgentActivity(ctx, record.ProjectID, record.ID)
	if err != nil {
		return openapi.GetAgentResponse{}, apierror.ProjectScoped(err)
	}
	record.Activity = &activity
	agent, err := publicAgentResponseFromRecord(record)
	if err != nil {
		return openapi.GetAgentResponse{}, err
	}
	records, err := s.store.Execution().ListAgentMachineBindings(ctx, record.ProjectID, record.ID)
	if err != nil {
		return openapi.GetAgentResponse{}, apierror.ProjectScoped(err)
	}
	machineIDs := make([]openapi.MachineID, 0, len(records))
	seen := make(map[uuid.UUID]bool, len(records))
	for _, binding := range records {
		if binding.State != executionstore.AgentMachineBindingStateAttached || seen[binding.MachineID] {
			continue
		}
		seen[binding.MachineID] = true
		machineID, err := publicID(publicid.KindMachine, binding.MachineID)
		if err != nil {
			return openapi.GetAgentResponse{}, err
		}
		machineIDs = append(machineIDs, machineID)
	}
	connections, err := s.store.Execution().ListAgentMCPConnections(ctx, record.ProjectID, record.ID)
	if err != nil {
		return openapi.GetAgentResponse{}, apierror.ProjectScoped(err)
	}
	mcpConnections := make([]openapi.AgentMCPConnection, 0, len(connections))
	for _, connection := range connections {
		mcpConnections = append(mcpConnections, openapi.AgentMCPConnection{
			ServerKey:       connection.ServerKey,
			EndpointUrl:     connection.EndpointURL,
			State:           openapi.AgentMCPConnectionState(connection.State),
			ProtocolVersion: ptrFromNonEmpty(connection.ProtocolVersion),
			InitializeError: connection.InitializeError,
			CreatedAt:       connection.CreatedAt,
			UpdatedAt:       connection.UpdatedAt,
		})
	}
	return openapi.GetAgentResponse{
		Agent:          agent,
		Managed:        record.OmnaraAssistantDefinitionVersion != nil,
		MachineIds:     machineIDs,
		McpConnections: mcpConnections,
	}, nil
}

func (s *Server) launchAgentResponse(
	ctx context.Context,
	result executionstore.LaunchAgentResult,
) (openapi.LaunchAgentResponse, error) {
	agent, err := publicAgentResponseFromRecord(result.Agent)
	if err != nil {
		return openapi.LaunchAgentResponse{}, err
	}
	config, err := s.agentConfigResponseFromRecord(ctx, result.AgentConfig)
	if err != nil {
		return openapi.LaunchAgentResponse{}, err
	}
	response := openapi.LaunchAgentResponse{
		Agent:       agent,
		AgentConfig: config,
	}
	bindings := make([]openapi.AgentMachineBinding, 0, len(result.MachineBindings))
	for _, record := range result.MachineBindings {
		binding, err := publicAgentMachineBindingResponse(record)
		if err != nil {
			return openapi.LaunchAgentResponse{}, err
		}
		bindings = append(bindings, binding)
	}
	response.MachineBindings = bindings
	if result.AgentInput.ID != uuid.Nil {
		input, err := publicAgentInputResponseFromRecordWithContent(result.AgentInput, result.InputContentBlocks)
		if err != nil {
			return openapi.LaunchAgentResponse{}, err
		}
		response.AgentInput = &input
	}
	return response, nil
}

func publicAgentMachineBindingResponse(
	record executionstore.AgentMachineBindingRecord,
) (openapi.AgentMachineBinding, error) {
	id, err := publicID(publicid.KindAgentMachineBinding, record.ID)
	if err != nil {
		return openapi.AgentMachineBinding{}, err
	}
	projectID, err := publicID(publicid.KindProject, record.ProjectID)
	if err != nil {
		return openapi.AgentMachineBinding{}, err
	}
	agentID, err := publicID(publicid.KindAgent, record.AgentID)
	if err != nil {
		return openapi.AgentMachineBinding{}, err
	}
	machineID, err := publicID(publicid.KindMachine, record.MachineID)
	if err != nil {
		return openapi.AgentMachineBinding{}, err
	}
	var envOverlay map[string]*string
	if err := json.Unmarshal(record.EnvOverlay, &envOverlay); err != nil {
		return openapi.AgentMachineBinding{}, err
	}
	var secretEnvOverlay map[string]*openapi.SecretID
	if err := publicSecretIDs(record.SecretEnvOverlay, &secretEnvOverlay); err != nil {
		return openapi.AgentMachineBinding{}, err
	}
	return openapi.AgentMachineBinding{
		Id:               id,
		ProjectId:        projectID,
		AgentId:          agentID,
		MachineId:        machineID,
		BindingKind:      openapi.AgentMachineBindingKind(record.BindingKind),
		State:            openapi.AgentMachineBindingState(record.State),
		Description:      record.Description,
		Cwd:              record.Cwd,
		EnvOverlay:       envOverlay,
		SecretEnvOverlay: secretEnvOverlay,
		CreatedAt:        record.CreatedAt,
		UpdatedAt:        record.UpdatedAt,
	}, nil
}

func (s *Server) agentConfigResponseFromRecord(
	ctx context.Context,
	record executionstore.AgentConfigRecord,
) (openapi.AgentConfig, error) {
	summary, err := s.agentConfigSummaryFromRecord(ctx, record)
	if err != nil {
		return openapi.AgentConfig{}, err
	}
	return agentConfigDetailResponse(summary, record.CompiledDefinition)
}

func agentConfigDetailResponse(
	summary openapi.AgentConfigSummary,
	compiled json.RawMessage,
) (openapi.AgentConfig, error) {
	verified, err := agentconfig.VerifiedDefinition(compiled, summary.EffectiveDefinitionHash)
	if err != nil {
		return openapi.AgentConfig{}, err
	}
	definition, err := publicCompiledDefinition(verified)
	if err != nil {
		return openapi.AgentConfig{}, err
	}
	return openapi.AgentConfig{
		Id:                      summary.Id,
		OrgId:                   summary.OrgId,
		ProjectId:               summary.ProjectId,
		Source:                  summary.Source,
		SourceFormat:            (*openapi.AgentConfigSourceFormat)(summary.SourceFormat),
		EffectiveDefinitionHash: summary.EffectiveDefinitionHash,
		Model:                   summary.Model,
		InstructionHash:         summary.InstructionHash,
		CreatedAt:               summary.CreatedAt,
		CompiledDefinition:      definition,
	}, nil
}

func (s *Server) agentProfileResponseFromRecord(
	ctx context.Context,
	record executionstore.AgentProfileRecord,
) (openapi.AgentProfile, error) {
	summary, err := s.agentProfileSummaryFromRecord(ctx, record)
	if err != nil {
		return openapi.AgentProfile{}, err
	}
	config, err := agentConfigDetailResponse(summary.CurrentConfig, record.CurrentConfig.CompiledDefinition)
	if err != nil {
		return openapi.AgentProfile{}, err
	}
	return openapi.AgentProfile{
		Id: summary.Id, OrgId: summary.OrgId, ProjectId: summary.ProjectId,
		Name: summary.Name, CurrentConfigId: summary.CurrentConfigId,
		CurrentGeneration: summary.CurrentGeneration, CurrentConfig: config,
		CreatedAt: summary.CreatedAt, UpdatedAt: summary.UpdatedAt,
	}, nil
}

func (s *Server) agentProfileSummaryFromRecord(
	ctx context.Context,
	record executionstore.AgentProfileRecord,
) (openapi.AgentProfileSummary, error) {
	id, err := publicID(publicid.KindAgentProfile, record.ID)
	if err != nil {
		return openapi.AgentProfileSummary{}, err
	}
	orgID, err := publicID(publicid.KindOrganization, record.OrgID)
	if err != nil {
		return openapi.AgentProfileSummary{}, err
	}
	projectID, err := publicID(publicid.KindProject, record.ProjectID)
	if err != nil {
		return openapi.AgentProfileSummary{}, err
	}
	currentConfigID, err := publicID(publicid.KindAgentConfig, record.CurrentConfigID)
	if err != nil {
		return openapi.AgentProfileSummary{}, err
	}
	currentConfig, err := s.agentConfigSummaryFromRecord(ctx, record.CurrentConfig)
	if err != nil {
		return openapi.AgentProfileSummary{}, err
	}
	return openapi.AgentProfileSummary{
		Id:                id,
		OrgId:             orgID,
		ProjectId:         projectID,
		Name:              record.Name,
		CurrentConfigId:   currentConfigID,
		CurrentGeneration: int32(record.CurrentGeneration),
		CurrentConfig:     currentConfig,
		CreatedAt:         record.CreatedAt,
		UpdatedAt:         record.UpdatedAt,
	}, nil
}

func (s *Server) agentConfigSummaryFromRecord(
	ctx context.Context,
	record executionstore.AgentConfigRecord,
) (openapi.AgentConfigSummary, error) {
	id, err := publicID(publicid.KindAgentConfig, record.ID)
	if err != nil {
		return openapi.AgentConfigSummary{}, err
	}
	orgID, err := publicID(publicid.KindOrganization, record.OrgID)
	if err != nil {
		return openapi.AgentConfigSummary{}, err
	}
	projectID, err := publicID(publicid.KindProject, record.ProjectID)
	if err != nil {
		return openapi.AgentConfigSummary{}, err
	}
	response := openapi.AgentConfigSummary{
		Id:                      id,
		OrgId:                   orgID,
		ProjectId:               projectID,
		EffectiveDefinitionHash: record.EffectiveDefinitionHash,
		CreatedAt:               record.CreatedAt,
	}
	if record.Source != "" {
		source := record.Source
		response.Source = &source
	}
	if record.SourceFormat != "" {
		sourceFormat := openapi.AgentConfigSummarySourceFormat(record.SourceFormat)
		response.SourceFormat = &sourceFormat
	}
	contract, err := agentconfig.RuntimeContractFromCompiled(
		record.CompiledDefinition,
		record.EffectiveDefinitionHash,
	)
	if err != nil {
		return openapi.AgentConfigSummary{}, err
	}
	configuredModel, err := s.store.Models().GetConfiguredModelDisplay(ctx, record.OrgID, record.ConfiguredModelID)
	if err != nil {
		return openapi.AgentConfigSummary{}, err
	}
	revision, err := s.store.Models().GetConfiguredModelRevisionDisplay(
		ctx,
		record.OrgID,
		configuredModel.CurrentRevisionID,
	)
	if err != nil {
		return openapi.AgentConfigSummary{}, err
	}
	effectiveModel, err := s.agentConfigEffectiveModel(ctx, record, configuredModel, revision, contract.Model)
	if err != nil {
		return openapi.AgentConfigSummary{}, err
	}
	configuredModelID, err := publicID(publicid.KindConfiguredModel, record.ConfiguredModelID)
	if err != nil {
		return openapi.AgentConfigSummary{}, err
	}
	configuredModelRevisionID, err := publicID(publicid.KindConfiguredModelRevision, revision.ID)
	if err != nil {
		return openapi.AgentConfigSummary{}, err
	}
	response.Model = openapi.AgentConfigModel{
		ProviderConfig:         revision.ProviderConfigName,
		Name:                   revision.ConfiguredModelName,
		ConfiguredModelId:      configuredModelID,
		CurrentRevisionId:      configuredModelRevisionID,
		ProviderModelSlug:      revision.ProviderModelSlug,
		ApiFormat:              openapi.ModelAPIFormat(revision.APIFormat),
		ApiVariant:             string(revision.APIVariant),
		ContextWindowTokens:    effectiveModel.ContextWindowTokens,
		MaxOutputTokens:        nullableFromPtr(effectiveModel.MaxOutputTokens),
		DefaultMaxOutputTokens: nullableFromPtr(effectiveModel.DefaultMaxOutputTokens),
		DefaultCacheRetention: openapi.ModelCacheRetention(model.EffectiveCacheRetention(
			model.CacheRetention(effectiveModel.DefaultCacheRetention),
		)),
		SupportsTools:             effectiveModel.SupportsTools,
		SupportsReasoning:         effectiveModel.SupportsReasoning,
		DefaultReasoningEffort:    effectiveModel.DefaultReasoningEffort,
		SupportedReasoningEfforts: cloneStringSlice(effectiveModel.SupportedReasoningEfforts),
		InputModalities:           cloneStringSlice(effectiveModel.InputModalities),
		OutputModalities:          cloneStringSlice(effectiveModel.OutputModalities),
	}
	hash := instructionHash(contract.Instruction)
	response.InstructionHash = &hash
	return response, nil
}

func (s *Server) agentConfigEffectiveModel(
	ctx context.Context,
	record executionstore.AgentConfigRecord,
	configuredModel modelstore.ConfiguredModelRecord,
	revision modelstore.ConfiguredModelRevisionDisplayRecord,
	compiledModel agentconfig.ModelCompiled,
) (modelstore.ConfiguredModelRevisionRecord, error) {
	options := compiledModel.Overrides()
	grant, err := s.store.Models().GetActiveProjectModelGrantForConfiguredModel(
		ctx,
		record.OrgID,
		record.ProjectID,
		record.ConfiguredModelID,
	)
	if err == nil {
		return modelstore.EffectiveConfiguredModelForAgentOptions(
			revision.APIFormat,
			configuredModel,
			grant,
			options,
		)
	}
	if !storeerr.IsNotFound(err) {
		return modelstore.ConfiguredModelRevisionRecord{}, err
	}
	return modelstore.EffectiveConfiguredModelRevisionForAgentOptions(
		revision.APIFormat,
		revision.ConfiguredModelRevisionRecord,
		options,
	)
}

func instructionHash(instruction string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(instruction)))
	return hex.EncodeToString(sum[:])
}

func agentConfigSourceFormatFromString(value string) (agentconfig.SourceFormat, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case string(agentconfig.SourceFormatYAML):
		return agentconfig.SourceFormatYAML, nil
	case string(agentconfig.SourceFormatJSON):
		return agentconfig.SourceFormatJSON, nil
	case "":
		return "", fmt.Errorf("source_format is required")
	default:
		return "", fmt.Errorf("unsupported source_format %q; use yaml or json", value)
	}
}

// agentConfigSourceInput resolves a request's source and source_format into compiler input.
func agentConfigSourceInput(
	sourceFormatRaw string,
	source json.RawMessage,
) (agentconfig.SourceFormat, string, error) {
	sourceFormat, err := agentConfigSourceFormatFromString(sourceFormatRaw)
	if err != nil {
		return "", "", err
	}
	trimmed := bytes.TrimSpace(source)
	switch {
	case len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")):
		return "", "", errors.New("source is required")
	case trimmed[0] == '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return "", "", fmt.Errorf("source must be a string or JSON object: %w", err)
		}
		return sourceFormat, text, nil
	case trimmed[0] == '{':
		if sourceFormat != agentconfig.SourceFormatJSON {
			return "", "", errors.New("a JSON object source requires source_format json")
		}
		return sourceFormat, string(trimmed), nil
	default:
		return "", "", errors.New("source must be a string or JSON object")
	}
}

func (s *Server) compileAgentConfigSourceForProject(
	ctx context.Context,
	project identitystore.ProjectRecord,
	sourceFormatRaw string,
	rawSource json.RawMessage,
) (agentconfigcompile.Body, error) {
	sourceFormat, source, err := agentConfigSourceInput(sourceFormatRaw, rawSource)
	if err != nil {
		return agentconfigcompile.Body{}, err
	}
	return agentconfigcompile.Compile(
		ctx,
		s.store,
		project.OrgID,
		project.ID,
		s.agentConfigOptions,
		sourceFormat,
		source,
	)
}

func agentConfigCompileError(err error) apierror.ResponseError {
	var validationErr *agentconfig.ValidationError
	if !errors.As(err, &validationErr) {
		return apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	issues := make([]openapi.AgentConfigErrorIssue, 0, len(validationErr.Issues))
	for _, issue := range validationErr.Issues {
		converted := openapi.AgentConfigErrorIssue{Path: issue.Path, Message: issue.Message}
		if issue.Line > 0 {
			line := issue.Line
			converted.Line = &line
		}
		if issue.Column > 0 {
			column := issue.Column
			converted.Column = &column
		}
		issues = append(issues, converted)
	}
	return apierror.WithIssues(openapi.ErrorCodeInvalidRequest, validationErr.Error(), issues)
}
