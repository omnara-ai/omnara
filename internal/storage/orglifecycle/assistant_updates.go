package orglifecycle

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type AssistantUpdateCursor struct {
	BehindVersion  int32
	BehindAgentID  uuid.UUID
	CurrentAgentID uuid.UUID
}

type AssistantUpdateResult struct {
	Updated int64
	Next    AssistantUpdateCursor
	More    bool
}

func (s *Service) UpdateAssistants(
	ctx context.Context,
	mcpURL string,
	options agentconfig.CompileOptions,
	limit int32,
	after AssistantUpdateCursor,
) (AssistantUpdateResult, error) {
	return s.updateAssistants(ctx, shippedAssistantDefinition(), mcpURL, options, limit, after)
}

func (s *Service) updateAssistants(
	ctx context.Context,
	definition assistantDefinition,
	mcpURL string,
	options agentconfig.CompileOptions,
	limit int32,
	after AssistantUpdateCursor,
) (AssistantUpdateResult, error) {
	result := AssistantUpdateResult{Next: after}
	if mcpURL != "" {
		asCompiled, err := agentconfig.ValidateMCPURL(
			mcpURL, options.AllowInsecureLocalMCPHTTP, options.EndpointAllowlist)
		if err != nil {
			return result, fmt.Errorf("installation MCP address: %w", err)
		}
		mcpURL = asCompiled
	}
	var failures []error
	update := func(assistant dbsqlc.ListAssistantsForUpdateRow) bool {
		moved, err := s.updateAssistant(ctx, definition, mcpURL, options, assistant)
		if err != nil {
			failures = append(failures, fmt.Errorf("update assistant %s: %w", assistant.AgentID, err))
		}
		if moved {
			result.Updated++
		}
		return moved
	}

	behind, err := s.q.ListAssistantsForUpdate(ctx, dbsqlc.ListAssistantsForUpdateParams{
		ThroughDefinitionVersion: definition.version - 1, LimitCount: limit,
		AfterDefinitionVersion: after.BehindVersion, AfterAgentID: after.BehindAgentID,
	})
	if err != nil {
		return result, fmt.Errorf("list assistants behind the definition: %w", err)
	}
	for _, assistant := range behind {
		if ctx.Err() != nil {
			result.More = true
			return result, errors.Join(failures...)
		}
		result.Next.BehindVersion, result.Next.BehindAgentID = assistant.DefinitionVersion, assistant.AgentID
		update(assistant)
	}
	result.More = len(behind) >= int(limit)
	if !result.More {
		result.Next.BehindVersion, result.Next.BehindAgentID = 0, uuid.Nil
	}
	if mcpURL == "" {
		return result, errors.Join(failures...)
	}

	current, err := s.q.ListAssistantsForUpdate(ctx, dbsqlc.ListAssistantsForUpdateParams{
		ThroughDefinitionVersion: definition.version, LimitCount: limit,
		AfterDefinitionVersion: definition.version, AfterAgentID: after.CurrentAgentID,
	})
	if err != nil {
		return result, errors.Join(append(failures, fmt.Errorf("list assistants on the definition: %w", err))...)
	}
	moved := false
	for _, assistant := range current {
		if ctx.Err() != nil {
			result.More = true
			return result, errors.Join(failures...)
		}
		result.Next.CurrentAgentID = assistant.AgentID
		if assistant.McpUrl != mcpURL && update(assistant) {
			moved = true
		}
	}
	if len(current) < int(limit) {
		result.Next.CurrentAgentID = uuid.Nil
	}
	addressChangedForMany := moved && len(current) >= int(limit)
	result.More = result.More || addressChangedForMany
	return result, errors.Join(failures...)
}

func (s *Service) updateAssistant(
	ctx context.Context,
	definition assistantDefinition,
	mcpURL string,
	options agentconfig.CompileOptions,
	assistant dbsqlc.ListAssistantsForUpdateRow,
) (bool, error) {
	secretID, err := uuid.Parse(assistant.SecretID)
	if err != nil {
		return false, fmt.Errorf("read which secret holds the assistant's key: %w", err)
	}
	model, found, err := assistantModel(ctx, s.q, assistant.OrgID, assistant.ProjectID, assistant.ConfiguredModelID)
	if err != nil || !found {
		return false, err
	}
	if mcpURL == "" {
		mcpURL = assistant.McpUrl
	}
	compiled, err := compileAssistantPreset(definition, mcpURL, options, model, secretID)
	if err != nil {
		return false, err
	}
	_, err = s.execution.ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: executionstore.CreateAgentConfigInput{
			OrgID: assistant.OrgID, ProjectID: assistant.ProjectID, Source: compiled.Source,
			SourceFormat: string(compiled.SourceFormat), ConfiguredModelID: model.ID,
			CompiledDefinition: compiled.CanonicalJSON, EffectiveDefinitionHash: compiled.Hash,
		},
		AgentID:                    assistant.AgentID,
		ExpectedCurrentConfigID:    assistant.CurrentConfigID,
		ActorType:                  identitystore.PrincipalTypeSystem,
		Reason:                     "assistant_update",
		AssistantDefinitionVersion: definition.version,
	})
	if errors.Is(err, storeerr.ErrStateTransitionConflict) || errors.Is(err, storeerr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
