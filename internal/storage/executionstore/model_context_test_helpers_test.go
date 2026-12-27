//go:build integration

package executionstore_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func currentModelRevisionForConfig(
	t *testing.T,
	ctx context.Context,
	store *Store,
	projectID, agentConfigID uuid.UUID,
) uuid.UUID {
	t.Helper()
	config, found, err := store.Execution().GetAgentConfig(ctx, projectID, agentConfigID)
	require.NoError(t, err, "load agent config %s", agentConfigID)
	require.True(t, found, "load agent config %s", agentConfigID)
	configuredModel, err := store.Models().GetConfiguredModel(ctx, config.OrgID, config.ConfiguredModelID)
	require.NoError(t, err, "load configured model %s", config.ConfiguredModelID)
	return configuredModel.CurrentRevisionID
}

func modelProviderSlugForContext(
	t *testing.T,
	ctx context.Context,
	store *Store,
	projectID, agentID, modelCallContextID uuid.UUID,
) string {
	t.Helper()
	modelContext, found, err := store.Execution().GetModelCallContext(ctx, projectID, agentID, modelCallContextID)
	require.NoError(t, err, "load model call context %s", modelCallContextID)
	require.True(t, found, "load model call context %s", modelCallContextID)
	revision, err := store.Models().GetConfiguredModelRevisionForUse(ctx, modelContext.OrgID,
		modelContext.ConfiguredModelRevisionID)
	require.NoError(t, err, "load configured model revision")
	return revision.ProviderModelSlug
}
