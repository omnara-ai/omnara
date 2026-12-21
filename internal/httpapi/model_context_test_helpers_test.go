//go:build integration

package httpapi

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func claimNormalModelCallForHTTPTest(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	projectID, agentID uuid.UUID,
	runtime executionstore.AgentRuntimeLockRecord,
	openingInputIDs []uuid.UUID,
	agentConfigID uuid.UUID,
	inputEventSequence int64,
) executionstore.ModelCallClaim {
	t.Helper()
	prepared1, err := store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:       projectID,
			AgentID:         agentID,
			RuntimeLockID:   runtime.ID,
			OpeningInputIDs: openingInputIDs,
		})
	claim := prepared1.Claim

	require.NoError(t, err, "claim normal model call")
	return claim
}

type modelCallProviderIdentityForHTTPTest struct {
	Slug       string
	APIFormat  modelprotocol.APIFormat
	APIVariant modelprotocol.APIVariant
}

func loadModelCallProviderIdentityForHTTPTest(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	projectID uuid.UUID,
	modelCallContext executionstore.ModelCallContextRecord,
) modelCallProviderIdentityForHTTPTest {
	t.Helper()
	config, found, err := store.Execution().GetAgentConfig(ctx, projectID, modelCallContext.AgentConfigID)
	require.NoError(t, err, "load agent config %s", modelCallContext.AgentConfigID)
	require.True(t, found, "load agent config %s", modelCallContext.AgentConfigID)
	revision, err := store.Models().GetConfiguredModelRevisionDisplay(ctx, config.OrgID,
		modelCallContext.ConfiguredModelRevisionID)
	require.NoError(t, err, "load configured model revision %s", modelCallContext.ConfiguredModelRevisionID)
	return modelCallProviderIdentityForHTTPTest{
		Slug:       revision.ProviderModelSlug,
		APIFormat:  revision.APIFormat,
		APIVariant: revision.APIVariant,
	}
}
