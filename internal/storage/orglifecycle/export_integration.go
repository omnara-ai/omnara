//go:build integration

package orglifecycle

import (
	"context"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/agentexecution"
)

func (s *Service) DeleteProjectOnceForIntegration(
	ctx context.Context,
	orgID, projectID uuid.UUID,
	actor *executionstore.ActorParams,
) ([]executionstore.MachineRecord, error) {
	return agentexecution.ReplanTest(ctx,
		func(ctx context.Context) ([]executionstore.MachineRecord, error) {
			return s.deleteProjectOnce(ctx, orgID, projectID, actor)
		})
}

func (s *Service) DeleteOrganizationOnceForIntegration(
	ctx context.Context,
	orgID uuid.UUID,
	deletedBy identitystore.PrincipalRecord,
) ([]executionstore.MachineRecord, error) {
	return agentexecution.ReplanTest(ctx,
		func(ctx context.Context) ([]executionstore.MachineRecord, error) {
			return s.deleteOrganizationOnce(ctx, orgID, deletedBy)
		})
}

// UpdateAssistantsToForIntegration runs the assistant update as another release would: with
// a definition numbered version whose instructions are instruction.
func (s *Service) UpdateAssistantsToForIntegration(
	ctx context.Context,
	mcpURL string,
	version int32,
	instruction string,
	limit int32,
	after AssistantUpdateCursor,
) (AssistantUpdateResult, error) {
	return s.updateAssistants(ctx, assistantDefinition{version: version, instruction: instruction},
		mcpURL, agentconfig.CompileOptions{}, limit, after)
}
