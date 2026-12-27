//go:build integration

package executionstore_test

import (
	"context"
	"errors"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestCronTriggerNamesUseResourceNamePolicy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	_, store := newSeededIntegrationStore(t, ctx)
	profile := createLaunchTestAgent(t, ctx, store, "cron-trigger-name-profile", testAgentConfigYAML())

	base := executionstore.CreateCronTriggerInput{
		ProjectID:       testProjectID,
		Name:            " Nightly Review ",
		Target:          executionstore.CronTriggerTarget{Kind: executionstore.CronTriggerTargetAgentProfile, ID: profile.ID},
		CronExpression:  "0 9 * * *",
		Timezone:        "UTC",
		MessageTemplate: "Review the queue.",
		Enabled:         true,
		IdempotencyKey:  "cron-trigger-invalid-name",
	}
	if _, err := store.Execution().CreateCronTrigger(ctx, base); !errors.Is(err, storeerr.ErrInvalidRequest) {
		t.Fatalf("create cron trigger with boundary whitespace error = %v, want invalid request", err)
	}

	base.Name = "Nightly 🚀 Review"
	base.IdempotencyKey = "cron-trigger-valid-name"
	created, err := store.Execution().CreateCronTrigger(ctx, base)
	require.NoError(t, err, "create cron trigger")
	require.Equal(t, base.Name, created.Name, "created cron trigger name")

	invalidName := " invalid trigger "
	_, err = store.Execution().UpdateCronTrigger(ctx, executionstore.UpdateCronTriggerInput{
		ProjectID: testProjectID,
		TriggerID: created.ID,
		Name:      &invalidName,
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "update cron trigger with invalid name error")
}
