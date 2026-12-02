package httpapi

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

func (s strictOpenAPIServer) ListToolCalls(
	ctx context.Context,
	request openapi.ListToolCallsRequestObject,
) (openapi.ListToolCallsResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	limit, after, err := parseOpenAPIPageParams(
		request.Params.Limit,
		request.Params.Cursor,
		publicid.KindToolCall,
	)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	var state executionstore.ToolCallState
	if request.Params.State != nil {
		state = executionstore.ToolCallState(*request.Params.State)
	}
	var toolType toolcatalog.Type
	if request.Params.Type != nil {
		toolType = toolcatalog.Type(*request.Params.Type)
	}
	var parentToolCallID uuid.UUID
	if request.Params.ParentToolCallId != nil {
		id, ok := parseOpenAPIPublicID(publicid.KindToolCall, *request.Params.ParentToolCallId)
		if !ok {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid parent_tool_call_id")
		}
		parentToolCallID = id
	}
	agentIDs := []uuid.UUID{scope.agent.ID}
	if request.Params.IncludeSubagents != nil && *request.Params.IncludeSubagents {
		descendants, err := s.server.store.Execution().ListAgentDescendantIDs(ctx, scope.project.ID, scope.agent.ID)
		if err != nil {
			return nil, apierror.ProjectScoped(err)
		}
		agentIDs = append(agentIDs, descendants...)
	}
	page, err := s.server.store.Execution().ListToolCalls(ctx, executionstore.ListToolCallsInput{
		ProjectID:        scope.project.ID,
		AgentIDs:         agentIDs,
		State:            state,
		Type:             toolType,
		ParentToolCallID: parentToolCallID,
		Limit:            limit,
		After:            after,
	})
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	response, err := toolCallsListResponse(page)
	if err != nil {
		return nil, err
	}
	return openapi.ListToolCalls200JSONResponse(response), nil
}

func (s strictOpenAPIServer) ListProjectToolCalls(
	ctx context.Context,
	request openapi.ListProjectToolCallsRequestObject,
) (openapi.ListProjectToolCallsResponseObject, error) {
	scope, err := projectScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	limit, after, err := parseOpenAPIPageParams(request.Params.Limit, request.Params.Cursor, publicid.KindToolCall)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, err.Error())
	}
	var state executionstore.ToolCallState
	if request.Params.State != nil {
		state = executionstore.ToolCallState(*request.Params.State)
	}
	var toolType toolcatalog.Type
	if request.Params.Type != nil {
		toolType = toolcatalog.Type(*request.Params.Type)
	}
	var names []string
	if request.Params.Names != nil {
		names = *request.Params.Names
	}
	var agentProfileID *uuid.UUID
	if request.Params.AgentProfileId != nil {
		id, err := publicid.Decode(publicid.KindAgentProfile, *request.Params.AgentProfileId)
		if err != nil {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid agent profile filter")
		}
		agentProfileID = &id
	}
	page, err := s.server.store.Execution().ListUnfinishedProjectToolCalls(
		ctx,
		executionstore.ListUnfinishedProjectToolCallsInput{
			ProjectID:      scope.project.ID,
			AgentProfileID: agentProfileID,
			State:          state,
			Type:           toolType,
			Names:          names,
			Limit:          limit,
			After:          after,
		},
	)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	response, err := toolCallsListResponse(page)
	if err != nil {
		return nil, err
	}
	return openapi.ListProjectToolCalls200JSONResponse(response), nil
}

func toolCallsListResponse(page executionstore.ListToolCallsResult) (openapi.ListToolCallsResponse, error) {
	data := make([]openapi.ToolCall, 0, len(page.ToolCalls))
	var last executionstore.ToolCallSummary
	for _, toolCall := range page.ToolCalls {
		response, err := publicToolCallFromSummary(toolCall)
		if err != nil {
			return openapi.ListToolCallsResponse{}, err
		}
		data = append(data, response)
		last = toolCall
	}
	nextCursor, err := encodeNextCursor(
		page.HasMore,
		last.CreatedAt,
		publicid.KindToolCall,
		last.ID,
	)
	if err != nil {
		return openapi.ListToolCallsResponse{}, err
	}
	return openapi.ListToolCallsResponse{
		Data:       data,
		NextCursor: nullableFromPtr(nextCursor),
	}, nil
}

func (s strictOpenAPIServer) GetToolCall(
	ctx context.Context,
	request openapi.GetToolCallRequestObject,
) (openapi.GetToolCallResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	toolCallID, ok := parseOpenAPIPublicID(publicid.KindToolCall, request.ToolCallID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	record, err := s.server.store.Execution().GetToolCallSummary(ctx, scope.project.ID, scope.agent.ID, toolCallID)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	toolCall, err := publicToolCallFromSummary(record)
	if err != nil {
		return nil, err
	}
	return openapi.GetToolCall200JSONResponse(toolCall), nil
}

func (s strictOpenAPIServer) SubmitToolCallResult(
	ctx context.Context,
	request openapi.SubmitToolCallResultRequestObject,
) (openapi.SubmitToolCallResultResponseObject, error) {
	scope, err := agentScopeFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if request.Body == nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "request body is required")
	}
	toolCallID, ok := parseOpenAPIPublicID(publicid.KindToolCall, request.ToolCallID)
	if !ok {
		return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
	}
	existing, err := s.server.store.Execution().GetToolCallSummary(
		ctx,
		scope.project.ID,
		scope.agent.ID,
		toolCallID,
	)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	if existing.Type == toolcatalog.ToolTypeCustom && existing.State == executionstore.ToolCallStateCompleted {
		return nil, apierror.FromCode(openapi.ErrorCodeToolCallAlreadyCompleted, "custom tool call is already completed")
	}
	if existing.Type != toolcatalog.ToolTypeCustom ||
		existing.State != executionstore.ToolCallStateReady {
		return nil, apierror.FromCode(openapi.ErrorCodeConflict, "custom tool call is not ready for a result")
	}
	outcome := executionstore.ToolResultOutcome(request.Body.Outcome)
	switch outcome {
	case executionstore.ToolResultOutcomeSucceeded, executionstore.ToolResultOutcomeFailed:
	default:
		return nil, apierror.FromCode(
			openapi.ErrorCodeInvalidRequest,
			"custom tool result outcome must be succeeded or failed",
		)
	}
	contentBlocks, err := rawJSONFromContentBlocks(request.Body.ContentBlocks)
	if err != nil {
		return nil, err
	}
	contentBlocks, err = s.server.extractInlineMedia(ctx, mediaIngestContext{
		ProjectID:      scope.project.ID,
		AgentID:        scope.agent.ID,
		IdempotencyKey: "tool-result:" + toolCallID.String(),
	}, contentBlocks)
	if err != nil {
		return nil, mediaIngestAPIError(err)
	}
	result, err := s.server.store.Execution().CompleteCustomToolCall(
		ctx,
		executionstore.CompleteCustomToolCallInput{
			ProjectID:     scope.project.ID,
			AgentID:       scope.agent.ID,
			ID:            toolCallID,
			Outcome:       outcome,
			ContentBlocks: contentBlocks,
		},
	)
	if err != nil {
		return nil, apierror.ProjectScoped(err)
	}
	existing.State = result.ToolCall.State
	existing.Outcome = result.ToolCall.Outcome
	existing.CompletedAt = result.ToolCall.CompletedAt
	toolCall, err := publicToolCallFromSummary(existing)
	if err != nil {
		return nil, err
	}
	toolResult, err := publicToolResultFromRecord(
		result.ToolCall,
		result.Event,
		result.ContentBlocks,
	)
	if err != nil {
		return nil, err
	}
	response := openapi.SubmitToolCallResultResponse{
		ToolCall:   toolCall,
		ToolResult: toolResult,
	}
	return openapi.SubmitToolCallResult201JSONResponse(response), nil
}
