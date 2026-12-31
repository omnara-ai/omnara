package httpapi

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

func (s strictOpenAPIServer) ListAgentProfileVersions(
	ctx context.Context,
	request openapi.ListAgentProfileVersionsRequestObject,
) (openapi.ListAgentProfileVersionsResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	profileID, ok := parseOpenAPIPublicID(publicid.KindAgentProfile, request.AgentProfileID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	limit, err := parseOpenAPIPageLimit(request.Params.Limit)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	cursorScope := "agent_profile_versions:" + request.AgentProfileID
	before, err := decodePositionCursor(request.Params.Cursor, cursorScope)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	page, err := s.server.store.Execution().ListAgentProfileVersions(ctx, executionstore.ListAgentProfileVersionsInput{
		ProjectID:        scope.project.ID,
		ProfileID:        profileID,
		BeforeGeneration: int(before),
		Limit:            limit,
	})
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	data := make([]openapi.AgentProfileVersionSummary, 0, len(page.Versions))
	for _, version := range page.Versions {
		item, err := s.server.agentProfileVersionSummaryFromRecord(ctx, version)
		if err != nil {
			return nil, err
		}
		data = append(data, item)
	}
	var last int64
	if len(page.Versions) > 0 {
		last = int64(page.Versions[len(page.Versions)-1].Generation)
	}
	next, err := encodePositionCursor(page.HasMore, last, cursorScope)
	if err != nil {
		return nil, err
	}
	return openapi.ListAgentProfileVersions200JSONResponse{Data: data, NextCursor: nullableFromPtr(next)}, nil
}

func (s strictOpenAPIServer) GetAgentProfileVersion(
	ctx context.Context,
	request openapi.GetAgentProfileVersionRequestObject,
) (openapi.GetAgentProfileVersionResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	profileID, ok := parseOpenAPIPublicID(publicid.KindAgentProfile, request.AgentProfileID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	version, err := s.server.store.Execution().GetAgentProfileVersion(
		ctx, scope.project.ID, profileID, int(request.Generation),
	)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	summary, err := s.server.agentProfileVersionSummaryFromRecord(ctx, version)
	if err != nil {
		return nil, err
	}
	config, err := agentConfigDetailResponse(summary.Config, version.Config.CompiledDefinition)
	if err != nil {
		return nil, err
	}
	return openapi.GetAgentProfileVersion200JSONResponse{
		AgentProfileId: summary.AgentProfileId,
		Generation:     summary.Generation,
		ConfigId:       summary.ConfigId,
		Reason:         summary.Reason,
		Current:        summary.Current,
		CreatedAt:      summary.CreatedAt,
		Config:         config,
	}, nil
}

func (s strictOpenAPIServer) RestoreAgentProfileVersion(
	ctx context.Context,
	request openapi.RestoreAgentProfileVersionRequestObject,
) (openapi.RestoreAgentProfileVersionResponseObject, error) {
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
	principal, _ := principalFromContext(ctx)
	if principal.ID == uuid.Nil {
		return nil, apierror.FromCode(openapi.ErrorCodeForbidden,
			"authenticated user principal is required to restore an agent profile version")
	}
	if strings.TrimSpace(request.Body.ExpectedCurrentConfigId) == "" {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "expected_current_config_id is required")
	}
	expectedCurrentConfigID, ok := parseOpenAPIPublicID(publicid.KindAgentConfig, request.Body.ExpectedCurrentConfigId)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid expected_current_config_id")
	}
	idempotencyKey := ""
	if request.Params.IdempotencyKey != nil {
		idempotencyKey = *request.Params.IdempotencyKey
	}
	profile, err := s.server.store.Execution().RestoreAgentProfileVersion(
		ctx,
		executionstore.RestoreAgentProfileVersionInput{
			ProjectID:               scope.project.ID,
			ProfileID:               profileID,
			Generation:              int(request.Generation),
			ExpectedCurrentConfigID: expectedCurrentConfigID,
			IdempotencyKey:          idempotencyKey,
		},
	)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	response, err := s.server.agentProfileResponseFromRecord(ctx, profile)
	if err != nil {
		return nil, err
	}
	return openapi.RestoreAgentProfileVersion200JSONResponse(response), nil
}

func (s strictOpenAPIServer) ListAgentConfigVersions(
	ctx context.Context,
	request openapi.ListAgentConfigVersionsRequestObject,
) (openapi.ListAgentConfigVersionsResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	limit, err := parseOpenAPIPageLimit(request.Params.Limit)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	cursorScope := "agent_config_versions:" + request.AgentID
	before, err := decodePositionCursor(request.Params.Cursor, cursorScope)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	page, err := s.server.store.Execution().ListAgentConfigVersions(ctx, executionstore.ListAgentConfigVersionsInput{
		ProjectID:     scope.project.ID,
		AgentID:       scope.agent.ID,
		BeforeVersion: int(before),
		Limit:         limit,
	})
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	data := make([]openapi.AgentConfigVersion, 0, len(page.Versions))
	for _, version := range page.Versions {
		item, err := s.server.agentConfigVersionFromRecord(ctx, version)
		if err != nil {
			return nil, err
		}
		data = append(data, item)
	}
	var last int64
	if len(page.Versions) > 0 {
		last = int64(page.Versions[len(page.Versions)-1].Version)
	}
	next, err := encodePositionCursor(page.HasMore, last, cursorScope)
	if err != nil {
		return nil, err
	}
	return openapi.ListAgentConfigVersions200JSONResponse{Data: data, NextCursor: nullableFromPtr(next)}, nil
}

func (s *Server) agentProfileVersionSummaryFromRecord(
	ctx context.Context,
	record executionstore.AgentProfileVersionRecord,
) (openapi.AgentProfileVersionSummary, error) {
	profileID, err := publicID(publicid.KindAgentProfile, record.ProfileID)
	if err != nil {
		return openapi.AgentProfileVersionSummary{}, err
	}
	configID, err := publicID(publicid.KindAgentConfig, record.ConfigID)
	if err != nil {
		return openapi.AgentProfileVersionSummary{}, err
	}
	config, err := s.agentConfigSummaryFromRecord(ctx, record.Config)
	if err != nil {
		return openapi.AgentProfileVersionSummary{}, err
	}
	return openapi.AgentProfileVersionSummary{
		AgentProfileId: profileID,
		Generation:     int32(record.Generation), //nolint:gosec // generations are stored as int4.
		ConfigId:       configID,
		Reason:         record.Reason,
		Current:        record.Current,
		CreatedAt:      record.CreatedAt,
		Config:         config,
	}, nil
}

func (s *Server) agentConfigVersionFromRecord(
	ctx context.Context,
	record executionstore.AgentConfigVersionRecord,
) (openapi.AgentConfigVersion, error) {
	agentID, err := publicID(publicid.KindAgent, record.AgentID)
	if err != nil {
		return openapi.AgentConfigVersion{}, err
	}
	inputID, err := publicID(publicid.KindAgentInput, record.AgentInputID)
	if err != nil {
		return openapi.AgentConfigVersion{}, err
	}
	configID, err := publicID(publicid.KindAgentConfig, record.ConfigID)
	if err != nil {
		return openapi.AgentConfigVersion{}, err
	}
	config, err := s.agentConfigSummaryFromRecord(ctx, record.Config)
	if err != nil {
		return openapi.AgentConfigVersion{}, err
	}
	response := openapi.AgentConfigVersion{
		AgentId:      agentID,
		Version:      int32(record.Version), //nolint:gosec // versions are bounded by int4 row numbers.
		Sequence:     record.Sequence,
		AgentInputId: inputID,
		ConfigId:     configID,
		Reason:       record.Reason,
		Current:      record.Current,
		CreatedAt:    record.CreatedAt,
		Config:       config,
	}
	if record.ActorID != uuid.Nil {
		actorID, err := publicID(publicid.KindActor, record.ActorID)
		if err != nil {
			return openapi.AgentConfigVersion{}, err
		}
		response.ActorId = &actorID
	}
	return response, nil
}
