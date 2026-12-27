//go:build integration

package tools

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func claimNormalModelCallForToolsTest(
	t *testing.T,
	ctx context.Context,
	store *storage.Store,
	projectID, agentID uuid.UUID,
	runtime executionstore.AgentRuntimeLockRecord,
	openingInputIDs []uuid.UUID,
	agentConfigID uuid.UUID,
	inputEventSequence int64,
	sourceModelCallContextID uuid.UUID,
) executionstore.ModelCallClaim {
	t.Helper()
	sourceModelOutputID := uuid.Nil
	if sourceModelCallContextID != uuid.Nil {
		output, found, err := store.Execution().GetModelOutputForContext(ctx, projectID, agentID,
			sourceModelCallContextID)
		require.NoError(t, err, "load source model output")
		require.True(t, found, "source model context %s has no output", sourceModelCallContextID)
		sourceModelOutputID = output.ID
	}
	prepared1, err := store.Execution().
		PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
			ProjectID:                projectID,
			AgentID:                  agentID,
			RuntimeLockID:            runtime.ID,
			OpeningInputIDs:          openingInputIDs,
			SourceModelCallContextID: sourceModelCallContextID,
			SourceModelOutputID:      sourceModelOutputID,
		})
	claim := prepared1.Claim

	require.NoError(t, err, "claim normal model call")
	return claim
}
