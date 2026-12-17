package httpapi

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/agentconfigcompile"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
)

func (s strictOpenAPIServer) preparePublicAgentLaunch(
	ctx context.Context,
	project identitystore.ProjectRecord,
	principal identitystore.PrincipalRecord,
	body openapi.CreateAgentRequest,
	input executionstore.LaunchAgentInput,
) (executionstore.LaunchAgentInput, error) {
	if body.InitialInput != nil {
		if body.Message != nil {
			return input, apierror.FromCode(openapi.ErrorCodeInvalidRequest,
				"initial_input is mutually exclusive with message")
		}
		initial, err := publicLaunchInitialInput(project, principal, *body.InitialInput)
		if err != nil {
			return input, err
		}
		input.InitialInput = initial
	}
	budgets, err := budgetAttachments(body.Budgets)
	if err != nil {
		return input, err
	}
	if len(budgets) > 0 {
		if err := s.server.authorizeOrgManage(ctx, project.OrgID); err != nil {
			return input, err
		}
		input.Budgets = budgets
	}
	additions := agentconfig.IntegrationCapabilitiesSource{}
	if body.Tools != nil {
		additions.Tools = *body.Tools
	}
	if body.InteractionHandlers != nil {
		additions.InteractionHandlers = *body.InteractionHandlers
	}
	hasConfigAdditions := len(additions.Tools) > 0 || len(additions.InteractionHandlers) > 0
	hasSubscriptions := body.Subscriptions != nil && len(*body.Subscriptions) > 0
	if !hasConfigAdditions && !hasSubscriptions {
		return input, nil
	}
	if _, err := s.server.authorizeProject(ctx, project.OrgID, project.ID,
		identitystore.ProjectActionManage); err != nil {
		return input, *err
	}
	if body.Subscriptions != nil {
		for _, source := range *body.Subscriptions {
			integrationID, ok := parseOpenAPIPublicID(publicid.KindIntegration, source.IntegrationId)
			if !ok {
				return input, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid subscription integration_id")
			}
			attachment := integrationstore.IntegrationSubscriptionAttachment{
				IntegrationID: integrationID, Conversation: source.Conversation,
			}
			input.Subscriptions = append(input.Subscriptions, attachment)
		}
	}
	if !hasConfigAdditions {
		return input, nil
	}
	base, err := s.publicLaunchBaseConfig(ctx, project, &input)
	if err != nil {
		return input, err
	}
	derived, err := agentconfigcompile.DeriveIntegrationConfig(
		ctx, s.server.store, project.OrgID, project.ID, s.server.agentConfigOptions, base, additions,
	)
	if err != nil {
		return input, agentConfigCompileError(err)
	}
	config := derived.CreateInput(project.ID)
	input.AgentConfigID, input.DerivedConfig = uuid.Nil, &config
	return input, nil
}

func (s strictOpenAPIServer) publicLaunchBaseConfig(
	ctx context.Context,
	project identitystore.ProjectRecord,
	input *executionstore.LaunchAgentInput,
) (executionstore.AgentConfigRecord, error) {
	if input.DerivedConfig != nil {
		return executionstore.AgentConfigRecord{
			ConfiguredModelID:       input.DerivedConfig.ConfiguredModelID,
			CompiledDefinition:      input.DerivedConfig.CompiledDefinition,
			EffectiveDefinitionHash: input.DerivedConfig.EffectiveDefinitionHash,
		}, nil
	}
	configID := input.AgentConfigID
	if configID == uuid.Nil {
		profile, err := s.server.store.Execution().GetAgentProfile(ctx, project.ID, input.ProfileID)
		if err != nil {
			return executionstore.AgentConfigRecord{}, apierror.ProjectScoped(err)
		}
		configID = profile.CurrentConfigID
		input.DerivedBaseConfigID = configID
	}
	base, found, err := s.server.store.Execution().GetAgentConfig(ctx, project.ID, configID)
	if err != nil {
		return executionstore.AgentConfigRecord{}, apierror.ProjectScoped(err)
	}
	if !found {
		return executionstore.AgentConfigRecord{}, apierror.FromCode(openapi.ErrorCodeNotFound, "agent config not found")
	}
	return base, nil
}

func publicLaunchInitialInput(
	project identitystore.ProjectRecord,
	principal identitystore.PrincipalRecord,
	body openapi.AgentLaunchInitialInput,
) (*executionstore.LaunchInitialInput, error) {
	actor, err := requestActorParams(project, principal, body.Actor)
	if err != nil {
		return nil, err
	}
	blocks, err := rawJSONFromContentBlocks(body.ContentBlocks)
	if err != nil {
		return nil, err
	}
	return &executionstore.LaunchInitialInput{ContentBlocks: blocks, Actor: actor}, nil
}
