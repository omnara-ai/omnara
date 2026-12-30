//go:build integration

package executionstore_test

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/crontrigger"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestCronTriggerRun(t *testing.T) {
	t.Parallel()
	f, integrationTrigger := cronIntegrationFixture(t)
	launch, err := f.store.Execution().LaunchAgent(f.ctx, executionstore.LaunchAgentInput{
		ProjectID: testProjectID, ProfileID: f.profile.ID, AgentConfigID: f.profile.CurrentConfigID,
		LaunchedBy: userPrincipal(f.user.ID), IdempotencyKey: "cron-run-agent",
	})
	require.NoError(t, err)
	create := func(name string, target executionstore.CronTriggerTarget) executionstore.CronTriggerRecord {
		record, err := f.store.Execution().CreateCronTrigger(f.ctx, executionstore.CreateCronTriggerInput{
			ProjectID: testProjectID, Name: name, CronExpression: "0 9 * * *", Timezone: "UTC",
			IdempotencyKey: name, Target: target, MessageTemplate: "Report {{.trigger.name}}.",
		})
		require.NoError(t, err)
		return record
	}
	profileTrigger := create("paused-profile", executionstore.CronTriggerTarget{
		Kind: executionstore.CronTriggerTargetAgentProfile, ID: f.profile.ID,
	})
	agentTrigger := create("paused-agent", executionstore.CronTriggerTarget{
		Kind: executionstore.CronTriggerTargetAgent, ID: launch.Agent.ID,
		DeliveryMode: executionstore.CronTriggerDeliveryModeQueued,
	})
	_, err = f.store.pool.Exec(f.ctx, `UPDATE cron_triggers SET failure_report=jsonb_build_object(
 'message','earlier failure','will_retry',false,'failed_at','2026-01-01T00:00:00.000000Z') WHERE id=ANY($1)`,
		[]uuid.UUID{profileTrigger.ID, agentTrigger.ID, integrationTrigger.ID})
	require.NoError(t, err)
	service := crontrigger.NewService(f.store.Execution(), nil, slog.Default())
	count := func(query string, args ...any) int {
		var n int
		require.NoError(t, f.store.pool.QueryRow(f.ctx, query, args...).Scan(&n))
		return n
	}

	launched, err := service.Run(f.ctx, testProjectID, profileTrigger.ID, "click-1")
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, launched)
	replayed, err := service.Run(f.ctx, testProjectID, profileTrigger.ID, "click-1")
	require.NoError(t, err)
	require.Equal(t, launched, replayed)
	var message string
	require.NoError(t, f.store.pool.QueryRow(f.ctx, `SELECT block.text_content FROM agent_inputs input
 JOIN content_blocks block ON block.owner_agent_input_id=input.id WHERE input.agent_id=$1`, launched).Scan(&message))
	require.Equal(t, "Report paused-profile.", message)

	received, err := service.Run(f.ctx, testProjectID, agentTrigger.ID, "click-1")
	require.NoError(t, err)
	require.Equal(t, launch.Agent.ID, received)
	_, err = service.Run(f.ctx, testProjectID, agentTrigger.ID, "click-1")
	require.NoError(t, err)
	require.Equal(t, 1, count(`SELECT count(*) FROM agent_inputs WHERE agent_id=$1 AND input_kind='content'`,
		launch.Agent.ID))

	queued, err := service.Run(f.ctx, testProjectID, integrationTrigger.ID, "click-1")
	require.NoError(t, err)
	require.Equal(t, uuid.Nil, queued)
	_, err = service.Run(f.ctx, testProjectID, integrationTrigger.ID, "click-1")
	require.NoError(t, err)
	require.Equal(t, 1, count(`SELECT count(*) FROM integration_inbox WHERE receipt_key=$1`,
		executionstore.CronTriggerRunIdempotencyKey(integrationTrigger.ID, "click-1")))
	current, err := f.store.Execution().GetCronTrigger(f.ctx, testProjectID, integrationTrigger.ID)
	require.NoError(t, err)
	require.NotNil(t, current.LastRun)
	require.Equal(t, executionstore.CronTriggerLastRunQueued, current.LastRun.State)
	require.Nil(t, current.LastFiredAt)
	require.NotNil(t, current.FailureReport, "a manual run leaves the scheduler's failure report alone")
	require.True(t, current.NextFireAfter.Equal(*integrationTrigger.NextFireAfter))

	for _, id := range []uuid.UUID{profileTrigger.ID, agentTrigger.ID} {
		current, err := f.store.Execution().GetCronTrigger(f.ctx, testProjectID, id)
		require.NoError(t, err)
		require.False(t, current.Enabled)
		require.Nil(t, current.NextFireAfter)
		require.Nil(t, current.LastFiredAt)
		require.NotNil(t, current.FailureReport)
	}
	_, err = f.store.pool.Exec(f.ctx, `UPDATE integrations SET state='disconnected' WHERE project_id=$1 AND id=$2`,
		testProjectID, f.integration.ID)
	require.NoError(t, err)
	_, err = service.Run(f.ctx, testProjectID, integrationTrigger.ID, "click-3")
	require.ErrorIs(t, err, storeerr.ErrConflict)
	require.NotErrorIs(t, err, storeerr.ErrUnauthorized)
	_, err = service.Run(f.ctx, testProjectID, uuid.New(), "click-1")
	require.ErrorIs(t, err, storeerr.ErrNotFound)
}

func TestCronTriggerRunRefusesWithoutOmnaraCredits(t *testing.T) {
	t.Parallel()
	f, _ := cronIntegrationFixture(t)
	provisionHostedModelForCronTest(t, f.ctx, f.store, f.user.ID)
	hosted := mustCreateConfigAndProfileBookmarkFromYAML(t, f.ctx, f.store, "run-hosted", "Run Hosted", `
instruction: Report.
model:
  provider_config: omnara-hosted
  name: hosted-model
`)
	profileTrigger, err := f.store.Execution().CreateCronTrigger(f.ctx, executionstore.CreateCronTriggerInput{
		ProjectID: testProjectID, Name: "hosted-profile", Enabled: true, CronExpression: "0 9 * * *",
		Timezone: "UTC", IdempotencyKey: "hosted-profile", MessageTemplate: "Report.",
		Target: executionstore.CronTriggerTarget{Kind: executionstore.CronTriggerTargetAgentProfile, ID: hosted.ID},
	})
	require.NoError(t, err)
	integrationTrigger, err := f.store.Execution().CreateCronTrigger(f.ctx, executionstore.CreateCronTriggerInput{
		ProjectID: testProjectID, Name: "hosted-integration", Enabled: true, CronExpression: "0 9 * * *",
		Timezone: "UTC", IdempotencyKey: "hosted-integration",
		Target: executionstore.CronTriggerTarget{
			Kind: executionstore.CronTriggerTargetIntegration, ID: f.integration.ID,
			Settings: cronIntegrationSettings(t, hosted.ID, "C123", "Daily", "Report."),
		},
	})
	require.NoError(t, err)
	service := crontrigger.NewService(f.store.Execution(), nil, slog.Default())
	launched, err := service.Run(f.ctx, testProjectID, profileTrigger.ID, "before")
	require.NoError(t, err)
	agentTrigger, err := f.store.Execution().CreateCronTrigger(f.ctx, executionstore.CreateCronTriggerInput{
		ProjectID: testProjectID, Name: "hosted-agent", Enabled: true, CronExpression: "0 9 * * *",
		Timezone: "UTC", IdempotencyKey: "hosted-agent", MessageTemplate: "Report.",
		Target: executionstore.CronTriggerTarget{
			Kind: executionstore.CronTriggerTargetAgent, ID: launched,
			DeliveryMode: executionstore.CronTriggerDeliveryModeQueued,
		},
	})
	require.NoError(t, err)
	_, err = service.Run(f.ctx, testProjectID, agentTrigger.ID, "before")
	require.NoError(t, err)
	setManagedWorkAdmissionForTest(t, f.ctx, f.store.pool, testOrgID, false)

	for _, id := range []uuid.UUID{profileTrigger.ID, agentTrigger.ID} {
		replayed, err := service.Run(f.ctx, testProjectID, id, "before")
		require.NoError(t, err, "a replay returns the earlier run even after credits run out")
		require.Equal(t, launched, replayed)
	}
	for _, id := range []uuid.UUID{profileTrigger.ID, agentTrigger.ID, integrationTrigger.ID} {
		_, err := service.Run(f.ctx, testProjectID, id, "after")
		require.ErrorIs(t, err, storeerr.ErrManagedWorkAdmissionDenied)
	}
	current, err := f.store.Execution().GetCronTrigger(f.ctx, testProjectID, integrationTrigger.ID)
	require.NoError(t, err)
	require.Nil(t, current.FailureReport)
	var agents, inputs, receipts int
	require.NoError(t, f.store.pool.QueryRow(f.ctx, `SELECT count(*) FROM agents WHERE project_id=$1`,
		testProjectID).Scan(&agents))
	require.NoError(t, f.store.pool.QueryRow(f.ctx, `SELECT count(*) FROM agent_inputs
 WHERE agent_id=$1 AND input_kind='content'`, launched).Scan(&inputs))
	require.NoError(t, f.store.pool.QueryRow(f.ctx, `SELECT count(*) FROM integration_inbox`).Scan(&receipts))
	require.Equal(t, 1, agents)
	require.Equal(t, 2, inputs)
	require.Zero(t, receipts)
	_, err = f.store.Execution().LaunchAgent(f.ctx, executionstore.LaunchAgentInput{
		ProjectID: testProjectID, ProfileID: hosted.ID, LaunchedBy: userPrincipal(f.user.ID), Message: "Report.",
	})
	require.NoError(t, err, "launches outside schedules keep their current behavior")
}

func TestCronTriggerIntegrationRenderFailureSkips(t *testing.T) {
	t.Parallel()
	f, _ := cronIntegrationFixture(t)
	broken, err := f.store.Execution().CreateCronTrigger(f.ctx, executionstore.CreateCronTriggerInput{
		ProjectID: testProjectID, Name: "broken-opening-with-a-long-name", Enabled: true, CronExpression: "0 9 * * *",
		Timezone: "UTC", IdempotencyKey: "broken-opening",
		Target: executionstore.CronTriggerTarget{
			Kind: executionstore.CronTriggerTargetIntegration, ID: f.integration.ID,
			Settings: cronIntegrationSettings(t, f.profile.ID, "C123",
				strings.Repeat("{{.trigger.name}}", 100), "Report."),
		},
	})
	require.NoError(t, err)
	service := crontrigger.NewService(f.store.Execution(), nil, slog.Default())

	_, err = service.Run(f.ctx, testProjectID, broken.ID, "click-1")
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest)
	_, err = f.store.pool.Exec(f.ctx, `UPDATE cron_triggers SET next_fire_after=now()-interval '1 minute'
 WHERE project_id=$1 AND deleted_at IS NULL`, testProjectID)
	require.NoError(t, err)
	stats, err := service.FireDueTriggers(f.ctx)
	require.NoError(t, err)
	require.Equal(t, crontrigger.FireStats{Claimed: 2, Queued: 1}, stats)
	current, err := f.store.Execution().GetCronTrigger(f.ctx, testProjectID, broken.ID)
	require.NoError(t, err)
	require.NotNil(t, current.FailureReport)
	require.Equal(t, "Scheduled integration action skipped: invalid settings.", current.FailureReport.Message)
	var receipts int
	require.NoError(t, f.store.pool.QueryRow(f.ctx, `SELECT count(*) FROM integration_inbox WHERE receipt_key LIKE $1`,
		"cron_trigger:"+broken.ID.String()+"%").Scan(&receipts))
	require.Zero(t, receipts)
}
