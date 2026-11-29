package orglifecycle

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

// AssistantUpdateCursor says where the next run of the assistant update starts: which
// built-in assistants its pass is over, and how far the pass has got. The zero value starts
// a pass over the ones behind the definition this release ships.
type AssistantUpdateCursor struct {
	// The pass also looks at assistants already on this release's definition, for ones that
	// are not at the installation's address.
	current bool
	// One of those could not be moved yet.
	left bool

	started           bool
	definitionVersion int32
	agentID           uuid.UUID
}

// EveryAssistant starts a pass that also looks at the assistants already on this release's
// definition, for any that are not at the installation's address. A process starts with one,
// because the address is a setting that changes only with the process, and passes like it
// follow until one leaves no such assistant behind.
func EveryAssistant() AssistantUpdateCursor {
	return AssistantUpdateCursor{current: true}
}

type AssistantUpdateResult struct {
	Updated int64
	// Where the next run starts: further along this pass when More, at a new pass otherwise.
	Next AssistantUpdateCursor
	// The pass is not over.
	More bool
}

// UpdateAssistants brings built-in assistants in line with what this process would build: the
// definition this release ships, reached at mcpURL. A run looks at one window of assistants,
// from where the pass has got to. Each assistant keeps what is its own: its conversation, its
// model, its key. One that cannot be moved now is passed over and looked at again by a later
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
	current := after.current && mcpURL != ""
	list := dbsqlc.ListAssistantsForUpdateParams{
		ThroughDefinitionVersion: definition.version - 1, LimitCount: limit,
		AfterDefinitionVersion: math.MinInt32,
	}
	if current {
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
		result.Next.started = true
		result.Next.definitionVersion, result.Next.agentID = assistant.DefinitionVersion, assistant.AgentID
		behind := assistant.DefinitionVersion < definition.version
		if !behind && assistant.McpUrl == mcpURL {
			continue
		}
		outcome, err := s.updateAssistant(ctx, definition, mcpURL, options, assistant)
		if err != nil {
			failures = append(failures, fmt.Errorf("update assistant %s: %w", assistant.AgentID, err))
		}
		switch {
		case outcome == assistantMoved:
			result.Updated++
		case outcome == assistantLeft && !behind:
			result.Next.left = true
		}
	}
	if !result.More {
		// The pass is over. Assistants on this definition are looked at again by the next one
		// only while one of them is still off the address.
		result.Next = AssistantUpdateCursor{current: current && result.Next.left}
	}
	return result, errors.Join(failures...)
}

// What became of one assistant in a run.
type assistantUpdate int

const (
	// It could not be moved now: another process is moving it, its model is not available to
	// its project, or the change failed.
	assistantLeft assistantUpdate = iota
	assistantMoved
	// It already runs what would be built.
	assistantSettled
)

// updateAssistant rebuilds one assistant's configuration and switches the assistant to it.
// The switch and the agent's record of the definition it runs are one step, taken only if
// the assistant still runs the configuration it was listed with and is not on a later
// definition.
func (s *Service) updateAssistant(
	ctx context.Context,
	definition assistantDefinition,
	mcpURL string,
	options agentconfig.CompileOptions,
	assistant dbsqlc.ListAssistantsForUpdateRow,
) (assistantUpdate, error) {
	secretID, err := uuid.Parse(assistant.SecretID)
	if err != nil {
		return assistantLeft, fmt.Errorf("read which secret holds the assistant's key: %w", err)
	}
	model, found, err := assistantModel(ctx, s.q, assistant.OrgID, assistant.ProjectID, assistant.ConfiguredModelID)
	if err != nil || !found {
		return assistantLeft, err
	}
	if mcpURL == "" {
		mcpURL = assistant.McpUrl
	}
	compiled, err := compileAssistantPreset(definition, mcpURL, options, model, secretID)
	if err != nil {
		return assistantLeft, err
	}
	if assistant.DefinitionVersion == definition.version && compiled.Hash == assistant.EffectiveDefinitionHash {
		return assistantSettled, nil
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
		return assistantLeft, nil
	}
	if err != nil {
		return assistantLeft, err
	}
	return assistantMoved, nil
}
