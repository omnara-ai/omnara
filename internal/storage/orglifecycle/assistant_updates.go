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

// AssistantUpdateCursor is where the next run of the assistant update starts. The zero value
// starts both of its passes from the beginning.
type AssistantUpdateCursor struct {
	// The last assistant looked at in the pass over those behind the release's definition.
	BehindVersion int32
	BehindAgentID uuid.UUID
	// The last assistant looked at in the pass over those already on the release's
	// definition, which checks that each is at the installation's address.
	CurrentAgentID uuid.UUID
}

type AssistantUpdateResult struct {
	Updated int64
	// Where the next run starts.
	Next AssistantUpdateCursor
	// There is more to do now, so the next run should follow soon.
	More bool
}

// UpdateAssistants brings built-in assistants in line with what this process would build: the
// definition this release ships, reached at mcpURL. Each assistant keeps what is its own: its
// conversation, its model, its key.
//
// A run looks at one window of each of two passes, each going on from where it last stopped.
// The first is over the assistants behind the definition. The second is over the assistants
// already on it, for any that are not at mcpURL: one created by a process that still had
// another address, or one that could not be moved when the address changed. That pass never
// ends. It goes round the assistants a window a run, so an assistant off the address is
// always found, at a cost per run that does not grow with their number. With no mcpURL it is
// left out, and an assistant keeps its address.
//
// An assistant that cannot be moved now is passed over and looked at again the next time
// round, so it holds up neither the ones after it nor the other pass.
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
	// A full window with something to move in it suggests the address has changed for them all.
	result.More = result.More || (moved && len(current) >= int(limit))
	return result, errors.Join(failures...)
}

// updateAssistant rebuilds one assistant's configuration and switches the assistant to it.
// The switch and the agent's record of the definition it runs are one step, taken only if
// the assistant still runs the configuration it was listed with and is not on a later
// definition. It reports false for an assistant it leaves as it is: one that already runs
// what would be built, one that another process moved first, or one whose model the project
// can no longer use.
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
	if assistant.DefinitionVersion == definition.version && compiled.Hash == assistant.EffectiveDefinitionHash {
		return false, nil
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
