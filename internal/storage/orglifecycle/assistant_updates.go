package orglifecycle

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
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

type assistantCompiler func(
	ctx context.Context, orgID, projectID uuid.UUID, format agentconfig.SourceFormat, source string,
) (executionstore.CreateAgentConfigInput, error)

func (s *Service) UpdateAssistants(
	ctx context.Context,
	limit int32,
	after uuid.UUID,
	compile assistantCompiler,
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
		moved, err := s.updateAssistant(ctx, assistant, compile)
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
	compile assistantCompiler,
) (bool, error) {
	current, found, err := s.execution.GetAgentConfig(ctx, assistant.ProjectID, assistant.CurrentConfigID)
	if err != nil || !found {
		return false, err
	}
	model, found, err := assistantModel(ctx, s.q, assistant.OrgID, assistant.ProjectID, current.ConfiguredModelID)
	if err != nil || !found {
		return false, err
	}
	format := agentconfig.SourceFormat(current.SourceFormat)
	merged, err := applyAssistantPreset(format, current.Source, model)
	if err != nil {
		return false, err
	}
	next, err := compile(ctx, assistant.OrgID, assistant.ProjectID, format, merged.Source)
	if storeerr.IsNotFound(err) || errors.Is(err, agentconfig.ErrModelDoesNotSupportTools) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, before, err := agentconfig.SplitAssistantFields(agentconfig.SourceFormatJSON, current.CompiledDefinition)
	if err != nil {
		return false, err
	}
	_, after, err := agentconfig.SplitAssistantFields(agentconfig.SourceFormatJSON, next.CompiledDefinition)
	if err != nil {
		return false, err
	}
	if !reflect.DeepEqual(before, after) {
		return false, errors.New("assistant update would change another configured resource or setting")
	}
	_, err = s.execution.ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput:     next,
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
