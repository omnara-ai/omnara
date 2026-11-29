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
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/lifecyclelock"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
)

// AssistantUpdateCursor is how far a pass over the assistants behind the current definition
// has got. The zero value starts a pass.
type AssistantUpdateCursor struct {
	started           bool
	definitionVersion int32
	agentID           uuid.UUID
}

type AssistantUpdateResult struct {
	Updated int64
	// Where the rest of the pass continues, when More.
	Next AssistantUpdateCursor
	// The batch was full, so the pass has more to look at.
	More bool
}

// UpdateAssistants moves built-in assistants whose configuration was built from an older
// definition onto the one this release ships, a batch at a time from where the pass has got
// to. Each keeps what is its own: its conversation, its model, its key. An assistant that
// cannot be moved now is passed over, and looked at again by the next pass.
func (s *Service) UpdateAssistants(
	ctx context.Context,
	options agentconfig.CompileOptions,
	limit int32,
	after AssistantUpdateCursor,
) (AssistantUpdateResult, error) {
	return s.updateAssistants(ctx, shippedAssistantDefinition(), options, limit, after)
}

func (s *Service) updateAssistants(
	ctx context.Context,
	definition assistantDefinition,
	options agentconfig.CompileOptions,
	limit int32,
	after AssistantUpdateCursor,
) (AssistantUpdateResult, error) {
	list := dbsqlc.ListAssistantsBehindDefinitionParams{
		DefinitionVersion: definition.version, LimitCount: limit,
		AfterDefinitionVersion: math.MinInt32,
	}
	if after.started {
		list.AfterDefinitionVersion, list.AfterAgentID = after.definitionVersion, after.agentID
	}
	behind, err := s.q.ListAssistantsBehindDefinition(ctx, list)
	if err != nil {
		return AssistantUpdateResult{}, fmt.Errorf("list assistants behind the current definition: %w", err)
	}
	result := AssistantUpdateResult{More: len(behind) >= int(limit)}
	var failures []error
	for _, assistant := range behind {
		if ctx.Err() != nil {
			result.More = true
			break
		}
		result.Next = AssistantUpdateCursor{
			started: true, definitionVersion: assistant.DefinitionVersion, agentID: assistant.AgentID,
		}
		moved, err := s.updateAssistant(ctx, definition, options, assistant)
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

// updateAssistant moves one assistant in a single transaction: the record of the definition
// it runs and the configuration built from that definition change together or not at all.
// It reports false for an assistant it leaves as it is: one that another process has already
// moved this far, or one whose model the project can no longer use.
func (s *Service) updateAssistant(
	ctx context.Context,
	definition assistantDefinition,
	options agentconfig.CompileOptions,
	assistant dbsqlc.ListAssistantsBehindDefinitionRow,
) (bool, error) {
	return agentexecution.Retry(ctx, "update_assistant", func(ctx context.Context) (bool, error) {
		unit, err := s.cell.Begin(ctx)
		if err != nil {
			return false, err
		}
		defer func() { _ = unit.Rollback(ctx) }()
		tx := unit.DB()
		q := dbsqlc.New(tx)
		if err := lifecyclelock.EnterActiveProject(ctx, tx, assistant.OrgID, assistant.ProjectID); err != nil {
			if errors.Is(err, storeerr.ErrNotFound) {
				return false, nil
			}
			return false, err
		}
		secretID, err := q.ClaimAssistantDefinitionVersion(ctx, dbsqlc.ClaimAssistantDefinitionVersionParams{
			AgentID: assistant.AgentID, DefinitionVersion: definition.version,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("claim the definition version: %w", err)
		}
		// Read under the claim, so this is the configuration the switch replaces.
		current, err := q.GetAssistantCurrentConfig(ctx, dbsqlc.GetAssistantCurrentConfigParams{
			ProjectID: assistant.ProjectID, AgentID: assistant.AgentID,
		})
		if err != nil {
			return false, fmt.Errorf("read the current configuration: %w", err)
		}
		if executionstore.AgentState(current.State) != executionstore.AgentStateActive {
			return false, nil
		}
		model, found, err := assistantModel(ctx, q, assistant.OrgID, assistant.ProjectID, current.ConfiguredModelID)
		if err != nil || !found {
			return false, err
		}
		compiled, err := compileAssistantPreset(definition, current.McpUrl, options, model, secretID)
		if err != nil {
			return false, err
		}
		// The same definition under a new number has nothing to switch to.
		if compiled.Hash != current.EffectiveDefinitionHash {
			_, err := s.execution.ChangeAgentConfigInUnit(ctx, unit, executionstore.ChangeAgentConfigInput{
				CreateAgentConfigInput: executionstore.CreateAgentConfigInput{
					OrgID: assistant.OrgID, ProjectID: assistant.ProjectID, Source: compiled.Source,
					SourceFormat: string(compiled.SourceFormat), ConfiguredModelID: model.ID,
					CompiledDefinition: compiled.CanonicalJSON, EffectiveDefinitionHash: compiled.Hash,
				},
				AgentID:                 assistant.AgentID,
				ExpectedCurrentConfigID: current.CurrentConfigID,
				ActorType:               identitystore.PrincipalTypeSystem,
				Reason:                  "assistant_update",
			})
			if err != nil {
				return false, err
			}
		}
		if err := unit.Commit(ctx, "update assistant"); err != nil {
			return false, err
		}
		return true, nil
	})
}
