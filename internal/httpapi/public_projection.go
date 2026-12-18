package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/httpapi/publicevents"
	"github.com/omnara-ai/omnara/internal/integration/slack"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/listing"
)

func publicAgentResponseFromRecord(record executionstore.AgentRecord) (openapi.Agent, error) {
	id, err := publicID(publicid.KindAgent, record.ID)
	if err != nil {
		return openapi.Agent{}, err
	}
	orgID, err := publicID(publicid.KindOrganization, record.OrgID)
	if err != nil {
		return openapi.Agent{}, err
	}
	projectID, err := publicID(publicid.KindProject, record.ProjectID)
	if err != nil {
		return openapi.Agent{}, err
	}
	agentProfileID, err := idOrEmpty(publicid.KindAgentProfile, record.AgentProfileID)
	if err != nil {
		return openapi.Agent{}, err
	}
	currentConfigID, err := idOrEmpty(publicid.KindAgentConfig, record.CurrentConfigID)
	if err != nil {
		return openapi.Agent{}, err
	}
	parentAgentID, err := idOrEmpty(publicid.KindAgent, record.ParentAgentID)
	if err != nil {
		return openapi.Agent{}, err
	}
	response := openapi.Agent{
		Id:         id,
		OrgId:      orgID,
		ProjectId:  projectID,
		State:      openapi.AgentState(record.State),
		Name:       record.Name,
		CreatedAt:  record.CreatedAt,
		UpdatedAt:  record.UpdatedAt,
		ArchivedAt: record.ArchivedAt,
	}
	if record.IntegrationTarget.Provider != "" &&
		record.IntegrationTarget.ScopeRef != "" &&
		record.IntegrationTarget.ScopeKind != "" {
		scope, err := integrationdefinition.ParseConversation(
			record.IntegrationTarget.Provider, record.IntegrationTarget.ScopeKind, record.IntegrationTarget.ScopeRef,
		)
		if err != nil {
			return openapi.Agent{}, err
		}
		conversation, err := scope.ConversationJSON()
		if err != nil {
			return openapi.Agent{}, err
		}
		target := openapi.IntegrationTarget{
			Provider:     string(record.IntegrationTarget.Provider),
			Conversation: conversation,
			DisplayName:  record.IntegrationTarget.DisplayName,
		}
		if providerURI := integrationTargetProviderURI(record.IntegrationTarget); providerURI != "" {
			target.ProviderUri = &providerURI
		}
		response.IntegrationTarget = &target
	}
	if currentConfigID != "" {
		response.CurrentConfigId = &currentConfigID
	}
	if agentProfileID != "" {
		response.AgentProfileId = &agentProfileID
	}
	if parentAgentID != "" {
		response.ParentAgentId = &parentAgentID
	}
	if record.SubagentKey != "" {
		response.SubagentKey = &record.SubagentKey
	}
	if record.Activity != nil {
		state := openapi.AgentActivityState(record.Activity.State)
		if !state.Valid() {
			return openapi.Agent{}, fmt.Errorf("invalid agent activity state %q", record.Activity.State)
		}
		activity, err := publicAgentActivity(state, *record.Activity)
		if err != nil {
			return openapi.Agent{}, err
		}
		response.Activity = &activity
	}
	if record.Model.ProviderConfig != "" && record.Model.Name != "" {
		response.Model = &openapi.AgentModel{
			ProviderConfig: record.Model.ProviderConfig,
			Name:           record.Model.Name,
		}
	}
	return response, nil
}

func publicAgentSubagentTreeResponse(
	tree executionstore.AgentSubagentTree,
) (openapi.GetAgentSubagentsResponse, error) {
	rootAgentID, err := publicID(publicid.KindAgent, tree.RootAgentID)
	if err != nil {
		return openapi.GetAgentSubagentsResponse{}, err
	}
	agents := make([]openapi.AgentSubagentTreeNode, 0, len(tree.Agents))
	for _, record := range tree.Agents {
		node, err := publicAgentSubagentTreeNode(record)
		if err != nil {
			return openapi.GetAgentSubagentsResponse{}, err
		}
		agents = append(agents, node)
	}
	branches := make([]openapi.AgentSubagentBranch, 0, len(tree.Branches))
	for _, branch := range tree.Branches {
		parentAgentID, err := publicID(publicid.KindAgent, branch.ParentAgentID)
		if err != nil {
			return openapi.GetAgentSubagentsResponse{}, err
		}
		var nextCursor *string
		if branch.Next != nil {
			nextCursor, err = encodeSubagentCursor(*branch.Next, parentAgentID)
			if err != nil {
				return openapi.GetAgentSubagentsResponse{}, err
			}
		}
		branches = append(branches, openapi.AgentSubagentBranch{
			ParentAgentId: parentAgentID,
			NextCursor:    nullableFromPtr(nextCursor),
		})
	}
	return openapi.GetAgentSubagentsResponse{
		RootAgentId: rootAgentID,
		Agents:      agents,
		Branches:    branches,
	}, nil
}

type subagentCursorToken struct {
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
	Scope     string    `json:"scope,omitempty"`
	ExcludeID string    `json:"exclude_id,omitempty"`
}

func encodeSubagentCursor(cursor executionstore.SubagentCursor, parentAgentID string) (*string, error) {
	lastID, err := publicID(publicid.KindAgent, cursor.ID)
	if err != nil {
		return nil, err
	}
	excludeID, err := idOrEmpty(publicid.KindAgent, cursor.ExcludeID)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(subagentCursorToken{
		CreatedAt: cursor.SortAt.UTC(),
		ID:        lastID,
		Scope:     parentAgentID,
		ExcludeID: excludeID,
	})
	if err != nil {
		return nil, err
	}
	token := base64.RawURLEncoding.EncodeToString(payload)
	return &token, nil
}

func decodeSubagentCursor(raw, parentAgentID string) (executionstore.SubagentCursor, error) {
	if len(raw) > listing.MaxCursorTokenLength {
		return executionstore.SubagentCursor{}, errMalformedCursor
	}
	payload, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(payload) > listing.MaxCursorPayloadLength {
		return executionstore.SubagentCursor{}, errMalformedCursor
	}
	var token subagentCursorToken
	if err := json.Unmarshal(payload, &token); err != nil {
		return executionstore.SubagentCursor{}, errMalformedCursor
	}
	if token.CreatedAt.IsZero() || token.ID == "" || token.Scope != parentAgentID {
		return executionstore.SubagentCursor{}, errMalformedCursor
	}
	cursorID, err := publicid.Decode(publicid.KindAgent, token.ID)
	if err != nil {
		return executionstore.SubagentCursor{}, errMalformedCursor
	}
	cursor := executionstore.SubagentCursor{SortAt: token.CreatedAt, ID: cursorID}
	if token.ExcludeID != "" {
		excludeID, err := publicid.Decode(publicid.KindAgent, token.ExcludeID)
		if err != nil {
			return executionstore.SubagentCursor{}, errMalformedCursor
		}
		cursor.ExcludeID = excludeID
	}
	return cursor, nil
}

func publicAgentSubagentTreeNode(
	record executionstore.SubagentTreeNode,
) (openapi.AgentSubagentTreeNode, error) {
	id, err := publicID(publicid.KindAgent, record.ID)
	if err != nil {
		return openapi.AgentSubagentTreeNode{}, err
	}
	projectID, err := publicID(publicid.KindProject, record.ProjectID)
	if err != nil {
		return openapi.AgentSubagentTreeNode{}, err
	}
	agentProfileID, err := idOrEmpty(publicid.KindAgentProfile, record.AgentProfileID)
	if err != nil {
		return openapi.AgentSubagentTreeNode{}, err
	}
	parentAgentID, err := idOrEmpty(publicid.KindAgent, record.ParentAgentID)
	if err != nil {
		return openapi.AgentSubagentTreeNode{}, err
	}
	activityState := openapi.AgentActivityState(record.Activity.State)
	if !activityState.Valid() {
		return openapi.AgentSubagentTreeNode{}, fmt.Errorf("invalid agent activity state %q", record.Activity.State)
	}
	activity, err := publicAgentActivity(activityState, record.Activity)
	if err != nil {
		return openapi.AgentSubagentTreeNode{}, err
	}
	node := openapi.AgentSubagentTreeNode{
		Id:           id,
		ProjectId:    projectID,
		Name:         record.Name,
		State:        openapi.AgentSubagentTreeNodeState(record.State),
		Activity:     activity,
		HasSubagents: record.HasSubagents,
		CreatedAt:    record.CreatedAt,
		UpdatedAt:    record.UpdatedAt,
		ArchivedAt:   record.ArchivedAt,
	}
	if agentProfileID != "" {
		node.AgentProfileId = &agentProfileID
	}
	if parentAgentID != "" {
		node.ParentAgentId = &parentAgentID
	}
	if record.SubagentKey != "" {
		node.SubagentKey = &record.SubagentKey
	}
	return node, nil
}

func integrationTargetProviderURI(target executionstore.IntegrationTargetDisplay) string {
	switch target.Provider {
	case integrationdefinition.ProviderSlack:
		return slack.ConversationURI(target.ProviderTenantID, target.ScopeRef)
	default:
		return ""
	}
}

func publicArtifactResponseFromRecord(
	orgIDValue uuid.UUID,
	record artifactstore.ArtifactRecord,
) (openapi.Artifact, error) {
	id, err := publicID(publicid.KindArtifact, record.ID)
	if err != nil {
		return openapi.Artifact{}, err
	}
	orgID, err := publicID(publicid.KindOrganization, orgIDValue)
	if err != nil {
		return openapi.Artifact{}, err
	}
	projectID, err := publicID(publicid.KindProject, record.ProjectID)
	if err != nil {
		return openapi.Artifact{}, err
	}
	agentID, err := publicID(publicid.KindAgent, record.AgentID)
	if err != nil {
		return openapi.Artifact{}, err
	}
	response := openapi.Artifact{
		Id:        id,
		OrgId:     orgID,
		ProjectId: projectID,
		AgentId:   agentID,
		SizeBytes: record.SizeBytes,
		CreatedAt: record.CreatedAt,
	}
	if record.ContentType != "" {
		response.ContentType = &record.ContentType
	}
	if record.Filename != "" {
		response.Filename = &record.Filename
	}
	if record.Digest != "" {
		response.Digest = &record.Digest
	}
	return response, nil
}

func publicToolCallFromSummary(
	record executionstore.ToolCallSummary,
) (openapi.ToolCall, error) {
	toolCallID, err := publicID(publicid.KindToolCall, record.ID)
	if err != nil {
		return openapi.ToolCall{}, err
	}
	agentID, err := publicID(publicid.KindAgent, record.AgentID)
	if err != nil {
		return openapi.ToolCall{}, err
	}
	turnID, err := publicID(publicid.KindAgentTurn, record.TurnID)
	if err != nil {
		return openapi.ToolCall{}, err
	}
	input, err := publicevents.ToolInput(record.Input, "tool call input")
	if err != nil {
		return openapi.ToolCall{}, err
	}
	response := openapi.ToolCall{
		Id:             toolCallID,
		AgentId:        agentID,
		TurnId:         turnID,
		ProviderCallId: record.ProviderCallID,
		Name:           record.Name,
		Input:          input,
		Type:           openapi.ToolCallType(record.Type),
		State:          openapi.ToolCallState(record.State),
		CreatedAt:      record.CreatedAt,
	}
	if record.Outcome != "" {
		outcome, err := publicevents.ToolCallOutcome(record.Outcome)
		if err != nil {
			return openapi.ToolCall{}, err
		}
		response.Outcome = &outcome
	}
	response.CompletedAt = record.CompletedAt
	if record.TimeoutSeconds != nil {
		seconds := int(*record.TimeoutSeconds)
		response.TimeoutSeconds = &seconds
	}
	if record.ExpiresIn != nil {
		left := record.ExpiresIn.Milliseconds()
		response.ExpiresInMs = &left
	}
	response.Caller = openapi.ToolCallCaller(record.Caller)
	if record.ParentToolCallID != uuid.Nil {
		parentID, err := publicID(publicid.KindToolCall, record.ParentToolCallID)
		if err != nil {
			return openapi.ToolCall{}, err
		}
		response.ParentToolCallId = &parentID
	}
	return response, nil
}

func publicToolResultFromRecord(
	toolCall executionstore.ToolCallRecord,
	event executionstore.TypedAgentEventRecord,
	contentBlocks json.RawMessage,
) (openapi.ToolResult, error) {
	agentID, err := publicID(publicid.KindAgent, toolCall.AgentID)
	if err != nil {
		return openapi.ToolResult{}, err
	}
	toolCallID, err := publicID(publicid.KindToolCall, toolCall.ID)
	if err != nil {
		return openapi.ToolResult{}, err
	}
	blocks, err := publicevents.ToolResultContentBlocks(contentBlocks)
	if err != nil {
		return openapi.ToolResult{}, err
	}
	outcome, err := publicevents.ToolCallOutcome(toolCall.Outcome)
	if err != nil {
		return openapi.ToolResult{}, err
	}
	result := openapi.ToolResult{
		AgentId:       agentID,
		ToolCallId:    toolCallID,
		Outcome:       outcome,
		ContentBlocks: blocks,
	}
	if event.Event.ID == uuid.Nil {
		if toolCall.CompletedAt == nil {
			return openapi.ToolResult{}, fmt.Errorf("tool result %s has neither an event nor a completion time", toolCall.ID)
		}
		result.CreatedAt = *toolCall.CompletedAt
		return result, nil
	}
	id, err := publicID(publicid.KindAgentEvent, event.Event.ID)
	if err != nil {
		return openapi.ToolResult{}, err
	}
	result.EventId, result.CreatedAt = &id, event.Event.At
	return result, nil
}

func publicAgentInputResponseFromRecord(record executionstore.AgentInputRecord) (openapi.AgentInput, error) {
	return publicAgentInputResponseFromRecordWithContent(record, record.ContentBlocks)
}

func publicAgentInputResponseFromRecordWithContent(
	record executionstore.AgentInputRecord,
	contentBlocks json.RawMessage,
) (openapi.AgentInput, error) {
	id, err := publicID(publicid.KindAgentInput, record.ID)
	if err != nil {
		return openapi.AgentInput{}, err
	}
	agentID, err := publicID(publicid.KindAgent, record.AgentID)
	if err != nil {
		return openapi.AgentInput{}, err
	}
	inputKind := openapi.AgentInputKind(record.InputKind)
	if !inputKind.Valid() {
		return openapi.AgentInput{}, fmt.Errorf("invalid agent input kind %q", record.InputKind)
	}
	state := openapi.AgentInputState(record.State)
	if !state.Valid() {
		return openapi.AgentInput{}, fmt.Errorf("invalid agent input state %q", record.State)
	}
	response := openapi.AgentInput{
		Id:           id,
		AgentId:      agentID,
		State:        state,
		DeliveryMode: openapi.AgentInputDeliveryMode(record.DeliveryMode),
		InputKind:    inputKind,
		QueuedAt:     record.QueuedAt,
		ScheduledFor: record.ScheduledFor,
	}
	if record.ActorID != uuid.Nil {
		actorID, err := publicID(publicid.KindActor, record.ActorID)
		if err != nil {
			return openapi.AgentInput{}, err
		}
		response.ActorId = &actorID
	}
	if inputKind == openapi.AgentInputKindContent && record.InputIdempotencyKey != "" {
		response.InputIdempotencyKey = &record.InputIdempotencyKey
	}
	if len(contentBlocks) != 0 {
		blocks, err := publicevents.AgentInputContentBlocks(contentBlocks)
		if err != nil {
			return openapi.AgentInput{}, err
		}
		response.ContentBlocks = &blocks
	}
	return response, nil
}

func publicAgentInputResponsesFromRecords(records []executionstore.AgentInputRecord) ([]openapi.AgentInput, error) {
	out := make([]openapi.AgentInput, 0, len(records))
	for _, record := range records {
		response, err := publicAgentInputResponseFromRecord(record)
		if err != nil {
			return nil, err
		}
		out = append(out, response)
	}
	return out, nil
}

func jsonOrFallback(raw json.RawMessage, fallback json.RawMessage) json.RawMessage {
	if len(raw) == 0 || string(raw) == "null" || !json.Valid(raw) {
		return fallback
	}
	return raw
}

func jsonMapOrFallback(raw json.RawMessage, fallback json.RawMessage) (map[string]interface{}, error) {
	var out map[string]interface{}
	if err := json.Unmarshal(jsonOrFallback(raw, fallback), &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]interface{}{}
	}
	return out, nil
}

func publicAgentActivity(
	state openapi.AgentActivityState,
	activity executionstore.AgentActivity,
) (openapi.AgentActivity, error) {
	processIDs, err := publicIDs(publicid.KindProcess, activity.RunningProcesses.IDs)
	if err != nil {
		return openapi.AgentActivity{}, err
	}
	subagentIDs, err := publicIDs(publicid.KindAgent, activity.WorkingSubagents.IDs)
	if err != nil {
		return openapi.AgentActivity{}, err
	}
	return openapi.AgentActivity{
		State:          state,
		LastActivityAt: activity.LastActivityAt,
		OpenInteractions: openapi.AgentOpenInteractions{
			QuestionCount:          activity.OpenQuestionCount,
			PermissionRequestCount: activity.OpenPermissionRequestCount,
		},
		RunningProcesses: openapi.AgentRunningProcesses{
			Count:      activity.RunningProcesses.Count,
			ProcessIds: processIDs,
		},
		WorkingSubagents: openapi.AgentWorkingSubagents{
			Count:    activity.WorkingSubagents.Count,
			AgentIds: subagentIDs,
		},
	}, nil
}

func publicIDs(kind publicid.Kind, ids []uuid.UUID) ([]string, error) {
	encoded := make([]string, 0, len(ids))
	for _, id := range ids {
		value, err := publicid.Encode(kind, id)
		if err != nil {
			return nil, err
		}
		encoded = append(encoded, value)
	}
	return encoded, nil
}
