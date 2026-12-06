package orglifecycle

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

type AssistantUpdateResult struct {
	Updated int64
	Next    uuid.UUID
	More    bool
}

func (s *Service) UpdateAssistants(
	ctx context.Context,
	limit int32,
	after uuid.UUID,
) (AssistantUpdateResult, error) {
	result := AssistantUpdateResult{Next: after}
	assistants, err := s.q.ListAssistantsForUpdate(ctx, dbsqlc.ListAssistantsForUpdateParams{
		DefinitionVersion: AssistantDefinitionVersion, AfterAgentID: after, LimitCount: limit,
	})
	if err != nil {
		return result, fmt.Errorf("list assistants: %w", err)
	}
	var failures []error
	for _, assistant := range assistants {
		if ctx.Err() != nil {
			return result, errors.Join(ctx.Err(), errors.Join(failures...))
		}
		result.Next = assistant.AgentID
		moved, err := s.updateAssistant(ctx, assistant)
		if err != nil {
			failures = append(failures, fmt.Errorf("update assistant %s: %w", assistant.AgentID, err))
		}
		if moved {
			result.Updated++
		}
	}
	reachedTheLast := len(assistants) < int(limit)
	if reachedTheLast {
		result.Next = uuid.Nil
	}
	result.More = !reachedTheLast
	return result, errors.Join(failures...)
}

func (s *Service) updateAssistant(
	ctx context.Context,
	assistant dbsqlc.ListAssistantsForUpdateRow,
) (bool, error) {
	model, found, err := assistantModel(ctx, s.q, assistant.OrgID, assistant.ProjectID, assistant.ConfiguredModelID)
	if err != nil || !found {
		return false, err
	}
	compiled, err := compileAssistantPreset(model)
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
		AssistantDefinitionVersion: AssistantDefinitionVersion,
	})
	if errors.Is(err, storeerr.ErrStateTransitionConflict) || errors.Is(err, storeerr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
