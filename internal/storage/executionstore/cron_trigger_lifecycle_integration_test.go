//go:build integration

package executionstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestCronTriggerAdmissionSerializesWithProjectDeletion(t *testing.T) {
	t.Parallel()
	t.Run("creation wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixture := newMachineLifecycleLockOrderFixture(t, ctx, "cron-create-wins")
		actor := scopeDeletionActor(t, fixture)

		controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
		require.NoError(t, dbsqlc.New(controlTx).LockResourceCreation(
			ctx,
			dbsqlc.LockResourceCreationParams{ResourceKind: "cron_triggers", Scope: testProjectID.String()},
		), "lock cron trigger creation")

		createDone := integrationdb.RunAsync(func() (executionstore.CronTriggerRecord, error) {
			return fixture.store.Execution().CreateCronTrigger(context.Background(),
				cronTriggerInput("Cron Before Deletion", fixture.agent.ID, true))
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockResourceCreation", 1)

		deleteDone := integrationdb.RunAsyncError(func() error {
			_, deleteErr := fixture.store.Organizations().DeleteProjectOnceForIntegration(context.Background(),
				testOrgID, testProjectID, actor)
			return deleteErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockProjectLifecycleExclusive", 1)
		require.NoError(t, controlTx.Commit(ctx), "release cron creation control transaction")

		createOutcome := integrationdb.Await(t, createDone, "cron trigger creation")
		require.NoError(t, createOutcome.Err, "create cron trigger before project deletion")
		created := createOutcome.Value
		require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"),
			"delete project after cron trigger creation")

		var activeCount, deletedCount int
		require.NoError(t, fixture.pool.QueryRow(
			ctx,
			`SELECT
			   count(*) FILTER (WHERE deleted_at IS NULL)::integer,
			   count(*) FILTER (WHERE deleted_at IS NOT NULL)::integer
			 FROM cron_triggers
			 WHERE id = $1`,
			created.ID,
		).Scan(&activeCount, &deletedCount), "count cron trigger after project deletion")
		require.Equal(t, 0, activeCount, "cron trigger rows after deletion")
		require.Equal(t, 1, deletedCount, "cron trigger rows after deletion")
	})

	for _, operation := range []string{"create", "enable"} {
		t.Run("deletion wins "+operation, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newMachineLifecycleLockOrderFixture(t, ctx, "cron-delete-wins-"+operation)
			actor := scopeDeletionActor(t, fixture)

			var existing executionstore.CronTriggerRecord
			if operation == "enable" {
				var err error
				existing, err = fixture.store.Execution().CreateCronTrigger(ctx,
					cronTriggerInput("Cron Rejected Enable", fixture.agent.ID, false))
				require.NoError(t, err, "create disabled cron trigger")
			}

			controlTx := integrationdb.BeginTx(t, ctx, fixture.pool)
			_, err := dbsqlc.New(controlTx).LockAgentInProject(ctx,
				dbsqlc.LockAgentInProjectParams{ProjectID: testProjectID, ID: fixture.agent.ID})
			require.NoError(t, err, "lock project agent")

			deleteDone := integrationdb.RunAsyncError(func() error {
				_, deleteErr := fixture.store.Organizations().DeleteProjectOnceForIntegration(context.Background(),
					testOrgID, testProjectID, actor)
				return deleteErr
			})
			integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockAgentInProject", 1)

			admissionDone := integrationdb.RunAsyncError(func() error {
				if operation == "create" {
					_, createErr := fixture.store.Execution().CreateCronTrigger(context.Background(),
						cronTriggerInput("Cron Rejected Create", fixture.agent.ID, true))
					return createErr
				}
				enabled := true
				_, updateErr := fixture.store.Execution().UpdateCronTrigger(
					context.Background(),
					executionstore.UpdateCronTriggerInput{
						ProjectID: testProjectID,
						TriggerID: existing.ID,
						Enabled:   &enabled,
					},
				)
				return updateErr
			})
			integrationdb.WaitForNamedLockWaiters(t, ctx, fixture.pool, "LockProjectLifecycleShared", 1)
			require.NoError(t, controlTx.Commit(ctx), "release project deletion control transaction")

			require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project before cron trigger %s",
				operation)
			require.ErrorIs(t, integrationdb.Await(t, admissionDone,
				"rejected cron trigger "+operation), storeerr.ErrNotFound, "cron trigger %s", operation)

			if operation == "create" {
				var count int
				require.NoError(t, fixture.pool.QueryRow(ctx,
					`SELECT count(*)::integer FROM cron_triggers WHERE project_id = $1 AND name = $2`, testProjectID,
					"Cron Rejected Create").Scan(&count), "count rejected cron trigger")
				require.Equal(t, 0, count, "rejected cron trigger rows")
				return
			}

			var enabled bool
			var deletedAt *time.Time
			require.NoError(t, fixture.pool.QueryRow(ctx, `SELECT enabled, deleted_at FROM cron_triggers WHERE id = $1`,
				existing.ID).Scan(&enabled, &deletedAt), "load rejected cron trigger enable")
			require.False(t, enabled, "cron trigger after rejected enable")
			require.NotNil(t, deletedAt, "cron trigger after rejected enable")
		})
	}
}

func cronTriggerInput(name string, agentID uuid.UUID, enabled bool) executionstore.CreateCronTriggerInput {
	return executionstore.CreateCronTriggerInput{
		ProjectID:       testProjectID,
		Name:            name,
		Target:          executionstore.CronTriggerTarget{Kind: executionstore.CronTriggerTargetAgent, ID: agentID},
		CronExpression:  "0 9 * * *",
		Timezone:        "UTC",
		MessageTemplate: "Run the scheduled task.",
		Enabled:         enabled,
		IdempotencyKey:  name,
	}
}
