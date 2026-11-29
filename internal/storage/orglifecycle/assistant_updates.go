package orglifecycle

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

// AssistantUpdateCursor says which built-in assistants a pass is over and how far it has
// got. The zero value starts a pass over the ones behind the definition this release ships.
type AssistantUpdateCursor struct {
	everyone          bool
	started           bool
	definitionVersion int32
	agentID           uuid.UUID
}

// EveryAssistant starts a pass that also looks at the assistants already on this release's
// definition. A process makes one such pass when it starts, because what else goes into an
// assistant's configuration comes from the process's settings, which change only with it.
func EveryAssistant() AssistantUpdateCursor {
	return AssistantUpdateCursor{everyone: true}
}

type AssistantUpdateResult struct {
	Updated int64
	// Where the pass continues, when More.
	Next AssistantUpdateCursor
	// The pass is not over.
	More bool
}

// UpdateAssistants brings built-in assistants in line with what this process would build: the
// definition this release ships, reached at mcpURL. It works through a batch from where the
// pass has got to. Each assistant keeps what is its own: its conversation, its model, its
// key. An assistant that cannot be moved now is passed over, and looked at again by the next
// pass. With no mcpURL an assistant keeps the address it has.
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
	list := dbsqlc.ListAssistantsForUpdateParams{
		ThroughDefinitionVersion: definition.version - 1, LimitCount: limit,
		AfterDefinitionVersion: math.MinInt32,
	}
	if after.everyone {
		list.ThroughDefinitionVersion = definition.version
	}
	if after.started {
		list.AfterDefinitionVersion, list.AfterAgentID = after.definitionVersion, after.agentID
	}
	assistants, err := s.q.ListAssistantsForUpdate(ctx, list)
	if err != nil {
		return AssistantUpdateResult{Next: after, More: true}, fmt.Errorf("list assistants to update: %w", err)
	}
	result := AssistantUpdateResult{Next: after, More: len(assistants) >= int(limit)}
	var failures []error
	for _, assistant := range assistants {
		if ctx.Err() != nil {
			result.More = true
			break
		}
		result.Next = AssistantUpdateCursor{
			everyone: after.everyone, started: true,
			definitionVersion: assistant.DefinitionVersion, agentID: assistant.AgentID,
		}
		moved, err := s.updateAssistant(ctx, definition, mcpURL, options, assistant)
		if err != nil {
			failures = append(failures, fmt.Errorf("update assistant %s: %w", assistant.AgentID, err))
			continue
		}
		if moved {
			result.Updated++
		}
	}
	return result, errors.Join(failures...)
}

// updateAssistant rebuilds one assistant's configuration and switches the assistant to it.
// The switch and the agent's record of the definition it runs are one step, taken only if
// the assistant still runs the configuration read here and is not on a later definition.
// It reports false for an assistant it leaves as it is: one that already runs what would be
// built, one that another process moved first, or one whose model the project can no longer
// use.
func (s *Service) updateAssistant(
	ctx context.Context,
	definition assistantDefinition,
	mcpURL string,
	options agentconfig.CompileOptions,
	assistant dbsqlc.ListAssistantsForUpdateRow,
) (bool, error) {
	current, err := s.q.GetAssistantCurrentConfig(ctx, dbsqlc.GetAssistantCurrentConfigParams{
		ProjectID: assistant.ProjectID, AgentID: assistant.AgentID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the current configuration: %w", err)
	}
	secretID, err := uuid.Parse(current.SecretID)
	if err != nil {
		return false, fmt.Errorf("read which secret holds the assistant's key: %w", err)
	}
	model, found, err := assistantModel(ctx, s.q, assistant.OrgID, assistant.ProjectID, current.ConfiguredModelID)
	if err != nil || !found {
		return false, err
	}
	if mcpURL == "" {
		mcpURL = current.McpUrl
	}
	compiled, err := compileAssistantPreset(definition, mcpURL, options, model, secretID)
	if err != nil {
		return false, err
	}
	if assistant.DefinitionVersion == definition.version && compiled.Hash == current.EffectiveDefinitionHash {
		return false, nil
	}
	_, err = s.execution.ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: executionstore.CreateAgentConfigInput{
			OrgID: assistant.OrgID, ProjectID: assistant.ProjectID, Source: compiled.Source,
			SourceFormat: string(compiled.SourceFormat), ConfiguredModelID: model.ID,
			CompiledDefinition: compiled.CanonicalJSON, EffectiveDefinitionHash: compiled.Hash,
		},
		AgentID:                    assistant.AgentID,
		ExpectedCurrentConfigID:    current.CurrentConfigID,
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
