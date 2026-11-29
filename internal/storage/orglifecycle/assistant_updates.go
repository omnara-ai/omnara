package orglifecycle

import (
	"context"
	"errors"
	"fmt"

	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
)

// UpdateAssistants moves up to limit built-in assistants whose configuration was built from
// an older definition onto the one this release ships. Each keeps what is its own: its
// conversation, its model, its key. It reports how many it moved and whether the batch was
// full, which is what says more may be waiting.
func (s *Service) UpdateAssistants(
	ctx context.Context,
	options agentconfig.CompileOptions,
	limit int32,
) (int64, bool, error) {
	return s.updateAssistants(ctx, shippedAssistantDefinition(), options, limit)
}

func (s *Service) updateAssistants(
	ctx context.Context,
	definition assistantDefinition,
	options agentconfig.CompileOptions,
	limit int32,
) (int64, bool, error) {
	behind, err := s.q.ListAssistantsBehindDefinition(ctx, dbsqlc.ListAssistantsBehindDefinitionParams{
		DefinitionVersion: definition.version, LimitCount: limit,
	})
	if err != nil {
		return 0, false, fmt.Errorf("list assistants behind the current definition: %w", err)
	}
	var updated int64
	var failures []error
	for _, assistant := range behind {
		if ctx.Err() != nil {
			break
		}
		done, err := s.updateAssistant(ctx, definition, options, assistant)
		if err != nil {
			failures = append(failures, fmt.Errorf("update assistant %s: %w", assistant.AgentID, err))
			continue
		}
		if done {
			updated++
		}
	}
	return updated, len(behind) >= int(limit), errors.Join(failures...)
}

// updateAssistant reports false for an assistant it has to leave as it is for now: one whose
// model the project can no longer use has nothing to be rebuilt with.
func (s *Service) updateAssistant(
	ctx context.Context,
	definition assistantDefinition,
	options agentconfig.CompileOptions,
	assistant dbsqlc.ListAssistantsBehindDefinitionRow,
) (bool, error) {
	model, found, err := assistantModel(ctx, s.q, assistant.OrgID, assistant.ProjectID, assistant.ConfiguredModelID)
	if err != nil || !found {
		return false, err
	}
	compiled, err := compileAssistantPreset(definition, assistant.McpUrl, options, model, assistant.SecretID)
	if err != nil {
		return false, err
	}
	// The same definition under a new number has nothing to switch to.
	if compiled.Hash != assistant.EffectiveDefinitionHash {
		_, err := s.execution.ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
			CreateAgentConfigInput: executionstore.CreateAgentConfigInput{
				OrgID: assistant.OrgID, ProjectID: assistant.ProjectID, Source: compiled.Source,
				SourceFormat: string(compiled.SourceFormat), ConfiguredModelID: model.ID,
				CompiledDefinition: compiled.CanonicalJSON, EffectiveDefinitionHash: compiled.Hash,
			},
			AgentID:                 assistant.AgentID,
			ExpectedCurrentConfigID: assistant.CurrentConfigID,
			ActorType:               identitystore.PrincipalTypeSystem,
			Reason:                  "assistant_update",
			IdempotencyKey:          fmt.Sprintf("assistant-definition-%d", definition.version),
		})
		if err != nil {
			return false, err
		}
	}
	if err := s.q.RaiseAssistantDefinitionVersion(ctx, dbsqlc.RaiseAssistantDefinitionVersionParams{
		AgentID: assistant.AgentID, DefinitionVersion: definition.version,
	}); err != nil {
		return false, fmt.Errorf("record the definition version: %w", err)
	}
	return true, nil
}
