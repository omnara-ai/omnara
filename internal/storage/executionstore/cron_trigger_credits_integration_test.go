//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/crontrigger"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

func TestCronTriggersSkipWithoutOmnaraCredits(t *testing.T) {
	t.Parallel()
	f, _ := cronIntegrationFixture(t)
	provisionHostedModelForCronTest(t, f.ctx, f.store, f.user.ID)
	hosted := mustCreateConfigAndProfileBookmarkFromYAML(t, f.ctx, f.store, "cron-hosted", "Cron Hosted", `
instruction: Report.
model:
  provider_config: omnara-hosted
  name: hosted-model
`)
	launch, err := f.store.Execution().LaunchAgent(f.ctx, executionstore.LaunchAgentInput{
		ProjectID: testProjectID, ProfileID: hosted.ID, AgentConfigID: hosted.CurrentConfigID,
		LaunchedBy: userPrincipal(f.user.ID), IdempotencyKey: "cron-hosted-agent",
	})
	require.NoError(t, err)
	create := func(name string, target executionstore.CronTriggerTarget, message string) uuid.UUID {
		record, err := f.store.Execution().CreateCronTrigger(f.ctx, executionstore.CreateCronTriggerInput{
			ProjectID: testProjectID, Name: name, Enabled: true, CronExpression: "0 9 * * *",
			Timezone: "UTC", IdempotencyKey: name, Target: target, MessageTemplate: message,
		})
		require.NoError(t, err)
		return record.ID
	}
	hostedTriggers := []uuid.UUID{
		create("hosted-profile", executionstore.CronTriggerTarget{
			Kind: executionstore.CronTriggerTargetAgentProfile, ID: hosted.ID,
		}, "Report."),
		create("hosted-agent", executionstore.CronTriggerTarget{
			Kind: executionstore.CronTriggerTargetAgent, ID: launch.Agent.ID,
			DeliveryMode: executionstore.CronTriggerDeliveryModeQueued,
		}, "Report."),
		create("hosted-integration", executionstore.CronTriggerTarget{
			Kind: executionstore.CronTriggerTargetIntegration, ID: f.integration.ID,
			Settings: cronIntegrationSettings(t, hosted.ID, "C123", "Daily", "Report."),
		}, ""),
	}
	create("own-key-profile", executionstore.CronTriggerTarget{
		Kind: executionstore.CronTriggerTargetAgentProfile, ID: f.profile.ID,
	}, "Report.")
	_, err = f.store.pool.Exec(f.ctx, `UPDATE cron_triggers SET next_fire_after=now()-interval '1 minute'
 WHERE project_id=$1 AND deleted_at IS NULL`, testProjectID)
	require.NoError(t, err)
	setManagedWorkAdmissionForTest(t, f.ctx, f.store.pool, testOrgID, false)
	countAgents := func() int {
		var count int
		require.NoError(t, f.store.pool.QueryRow(f.ctx,
			`SELECT count(*) FROM agents WHERE project_id=$1`, testProjectID).Scan(&count))
		return count
	}
	countInputs := func() int {
		var count int
		require.NoError(t, f.store.pool.QueryRow(f.ctx, `SELECT count(*) FROM agent_inputs
 WHERE agent_id=$1 AND input_kind='content'`, launch.Agent.ID).Scan(&count))
		return count
	}
	countReceipts := func() int {
		var count int
		require.NoError(t, f.store.pool.QueryRow(f.ctx, `SELECT count(*) FROM integration_inbox`).Scan(&count))
		return count
	}
	agentsBefore, inputsBefore := countAgents(), countInputs()

	service := crontrigger.NewService(f.store.Execution(), nil, slog.Default())
	stats, err := service.FireDueTriggers(f.ctx)
	require.NoError(t, err)
	require.Equal(t, crontrigger.FireStats{Claimed: 5, Queued: 1, Launched: 1}, stats)
	require.Equal(t, agentsBefore+1, countAgents(), "only the own-key profile launches")
	require.Equal(t, inputsBefore, countInputs())
	require.Equal(t, 2, countReceipts(), "the own-key schedule queues a run and the hosted one a skip notice")
	for _, id := range hostedTriggers {
		current, err := f.store.Execution().GetCronTrigger(f.ctx, testProjectID, id)
		require.NoError(t, err)
		require.True(t, current.Enabled)
		require.Nil(t, current.LastFiredAt)
		require.NotNil(t, current.NextFireAfter)
		require.True(t, current.NextFireAfter.After(time.Now()))
		require.NotNil(t, current.FailureReport, current.Name)
		require.NotNil(t, current.FailureReport.Code, current.Name)
		require.Equal(t, storeerr.ManagedWorkAdmissionDeniedCode, *current.FailureReport.Code, current.Name)
		message := storeerr.InsufficientOmnaraCreditsMessage
		if current.Target.Kind == executionstore.CronTriggerTargetIntegration {
			message = "Scheduled integration action skipped: insufficient Omnara credits."
		}
		require.Equal(t, message, current.FailureReport.Message)
		require.False(t, current.FailureReport.WillRetry)
	}
	stats, err = service.FireDueTriggers(f.ctx)
	require.NoError(t, err)
	require.Equal(t, crontrigger.FireStats{}, stats)

	setManagedWorkAdmissionForTest(t, f.ctx, f.store.pool, testOrgID, true)
	_, err = f.store.pool.Exec(f.ctx, `UPDATE cron_triggers SET next_fire_after=now()-interval '2 minutes'
 WHERE id=ANY($1)`, hostedTriggers)
	require.NoError(t, err)
	stats, err = service.FireDueTriggers(f.ctx)
	require.NoError(t, err)
	require.Equal(t, crontrigger.FireStats{Claimed: 3, Queued: 1, Launched: 1, Inputs: 1}, stats)
	require.Equal(t, 3, countReceipts())
	for _, id := range hostedTriggers {
		current, err := f.store.Execution().GetCronTrigger(f.ctx, testProjectID, id)
		require.NoError(t, err)
		require.Nil(t, current.FailureReport, current.Name)
		require.NotNil(t, current.LastFiredAt, current.Name)
	}
}

func TestCronTriggerSkipsManagedMachineWithoutOmnaraCredits(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := newIntegrationStore(pool, storage.WithMachinePoolProviders(mergingMachinePoolProviders{}))
	managedPool := createDefaultMachinePoolForTest(t, ctx, store, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{OrgID: testOrgID, Provider: "test.provider", MaxTotalMachines: 3},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU: 1, DefaultMachineMemoryMB: 1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"default"}`),
		},
	))
	require.NoError(t, provisionDefaultMachinePoolGrantsForProject(ctx, store, testOrgID, testProjectID))
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, ctx, store, "cron-machine", "Cron Machine", `
instruction: Use a managed machine.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+managedPool.Name+`
    max_machines: 1
    initial_num_machines: 1
`)
	trigger, err := store.Execution().CreateCronTrigger(ctx, executionstore.CreateCronTriggerInput{
		ProjectID: testProjectID, Name: "machine-profile", Enabled: true, CronExpression: "0 9 * * *",
		Timezone: "UTC", IdempotencyKey: "machine-profile", MessageTemplate: "Report.",
		Target: executionstore.CronTriggerTarget{Kind: executionstore.CronTriggerTargetAgentProfile, ID: profile.ID},
	})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE cron_triggers SET next_fire_after=now()-interval '1 minute' WHERE id=$1`,
		trigger.ID)
	require.NoError(t, err)
	setManagedWorkAdmissionForTest(t, ctx, pool, testOrgID, false)

	service := crontrigger.NewService(store.Execution(), nil, slog.Default())
	stats, err := service.FireDueTriggers(ctx)
	require.NoError(t, err)
	require.Equal(t, crontrigger.FireStats{Claimed: 1}, stats)
	current, err := store.Execution().GetCronTrigger(ctx, testProjectID, trigger.ID)
	require.NoError(t, err)
	require.NotNil(t, current.FailureReport)
	require.NotNil(t, current.FailureReport.Code)
	require.Equal(t, storeerr.ManagedWorkAdmissionDeniedCode, *current.FailureReport.Code)
	require.NotNil(t, current.NextFireAfter)
	require.True(t, current.NextFireAfter.After(time.Now()), "a denied launch moves to the next occurrence")
	var claimed bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT claim_token IS NOT NULL FROM cron_triggers WHERE id=$1`,
		trigger.ID).Scan(&claimed))
	require.False(t, claimed)
}

func provisionHostedModelForCronTest(t *testing.T, ctx context.Context, store *Store, userID uuid.UUID) {
	t.Helper()
	tx, err := store.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	credential, _, err := store.Secrets().CreateTx(ctx, tx, secretstore.CreateSecretInput{
		OrgID: testOrgID, ManagementKind: management.Cluster, OwnerKind: secretstore.SecretOwnerOrg,
		Name: "omnara-hosted-credential", Material: secrets.GenericMaterial{Value: "test-key"},
		Metadata: resourcemeta.Metadata{}, Actor: userPrincipal(userID),
	})
	require.NoError(t, err)
	_, err = store.Models().ProvisionDefaultTx(ctx, tx, testOrgID, testProjectID, userID, credential.ID,
		modelstore.DefaultModelProviderTemplate{
			Provisioner: "cron-test", Name: "omnara-hosted", CredentialSecretName: credential.Name,
			APIFormat: modelprotocol.APIFormatOpenAIResponses, BaseURL: "https://api.openai.com/v1",
			AuthKind: modelstore.ModelProviderAuthKindBearerToken,
			Models: []modelstore.DefaultConfiguredModelTemplate{{
				Name: "hosted-model", ProviderModelSlug: "hosted-model",
				ContextWindowTokens: 128000, MaxOutputTokens: new(8192),
			}},
		})
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
}

func TestCronTriggerSkipsHostedMachineIntegrationWithoutOmnaraCredits(t *testing.T) {
	t.Parallel()
	f, _ := cronIntegrationFixture(t)
	managedPool := createDefaultMachinePoolForTest(t, f.ctx, f.store, storagefixture.MachinePoolInputWithDefaultMachine(
		executionstore.CreateMachinePoolInput{OrgID: testOrgID, Provider: "test.provider", MaxTotalMachines: 3},
		storagefixture.DefaultMachineFields{
			DefaultMachineCPU: 1, DefaultMachineMemoryMB: 1024,
			DefaultMachineProviderOptions: json.RawMessage(`{"image":"default"}`),
		},
	))
	require.NoError(t, provisionDefaultMachinePoolGrantsForProject(f.ctx, f.store, testOrgID, testProjectID))
	profile := mustCreateConfigAndProfileBookmarkFromYAML(t, f.ctx, f.store, "own-key-hosted-machine",
		"Own Key Hosted Machine", `
instruction: Use a managed machine.
model:
  provider_config: openai-prod
  name: gpt-test
machine_sources:
  - machine_pool_name: `+managedPool.Name+`
    max_machines: 1
    initial_num_machines: 1
`)
	trigger, err := f.store.Execution().CreateCronTrigger(f.ctx, executionstore.CreateCronTriggerInput{
		ProjectID: testProjectID, Name: "hosted-machine-thread", Enabled: true, CronExpression: "0 9 * * *",
		Timezone: "UTC", IdempotencyKey: "hosted-machine-thread",
		Target: executionstore.CronTriggerTarget{
			Kind: executionstore.CronTriggerTargetIntegration, ID: f.integration.ID,
			Settings: cronIntegrationSettings(t, profile.ID, "C123", "Daily", "Report."),
		},
	})
	require.NoError(t, err)
	_, err = f.store.pool.Exec(f.ctx, `UPDATE cron_triggers SET next_fire_after=now()-interval '1 minute'
 WHERE project_id=$1 AND deleted_at IS NULL`, testProjectID)
	require.NoError(t, err)
	setManagedWorkAdmissionForTest(t, f.ctx, f.store.pool, testOrgID, false)
	service := crontrigger.NewService(f.store.Execution(), nil, slog.Default())

	stats, err := service.FireDueTriggers(f.ctx)
	require.NoError(t, err)
	require.Equal(t, crontrigger.FireStats{Claimed: 2, Queued: 1}, stats,
		"the own-key profile without machines still queues")
	current, err := f.store.Execution().GetCronTrigger(f.ctx, testProjectID, trigger.ID)
	require.NoError(t, err)
	require.NotNil(t, current.FailureReport)
	require.NotNil(t, current.FailureReport.Code)
	require.Equal(t, storeerr.ManagedWorkAdmissionDeniedCode, *current.FailureReport.Code)
	_, err = service.Run(f.ctx, testProjectID, trigger.ID, "click-1")
	require.ErrorIs(t, err, storeerr.ErrManagedWorkAdmissionDenied)
	var receipts int
	require.NoError(t, f.store.pool.QueryRow(f.ctx, `SELECT count(*) FROM integration_inbox`).Scan(&receipts))
	require.Equal(t, 2, receipts, "the own-key run and the hosted skip notice")

	_, err = f.store.pool.Exec(f.ctx, `DELETE FROM project_machine_pool_grants
 WHERE project_id=$1 AND machine_pool_id=$2`, testProjectID, managedPool.ID)
	require.NoError(t, err)
	_, err = f.store.pool.Exec(f.ctx, `UPDATE cron_triggers SET next_fire_after=now()-interval '2 minutes'
 WHERE id=$1`, trigger.ID)
	require.NoError(t, err)
	stats, err = service.FireDueTriggers(f.ctx)
	require.NoError(t, err)
	require.Equal(t, crontrigger.FireStats{Claimed: 1, Queued: 1}, stats,
		"a machine pool the project can no longer use is not a credits problem")
}

func TestCronTriggerRecoversLaunchedProfileWithoutOmnaraCredits(t *testing.T) {
	t.Parallel()
	f, _ := cronIntegrationFixture(t)
	provisionHostedModelForCronTest(t, f.ctx, f.store, f.user.ID)
	hosted := mustCreateConfigAndProfileBookmarkFromYAML(t, f.ctx, f.store, "recover-hosted", "Recover Hosted", `
instruction: Report.
model:
  provider_config: omnara-hosted
  name: hosted-model
`)
	trigger, err := f.store.Execution().CreateCronTrigger(f.ctx, executionstore.CreateCronTriggerInput{
		ProjectID: testProjectID, Name: "recover-hosted", Enabled: true, CronExpression: "0 9 * * *",
		Timezone: "UTC", IdempotencyKey: "recover-hosted", MessageTemplate: "Report.",
		Target: executionstore.CronTriggerTarget{Kind: executionstore.CronTriggerTargetAgentProfile, ID: hosted.ID},
	})
	require.NoError(t, err)
	due := time.Date(2026, 3, 9, 1, 30, 0, 0, time.UTC)
	_, err = f.store.pool.Exec(f.ctx, `UPDATE cron_triggers SET next_fire_after=$2 WHERE id=$1`, trigger.ID, due)
	require.NoError(t, err)
	_, err = f.store.Execution().LaunchAgent(f.ctx, executionstore.LaunchAgentInput{
		ProjectID: testProjectID, ProfileID: hosted.ID, AgentConfigID: hosted.CurrentConfigID,
		LaunchedBy: userPrincipal(f.user.ID), Message: "Report.",
		IdempotencyKey: "cron_trigger:" + trigger.ID.String() + ":" + due.Format(time.RFC3339),
	})
	require.NoError(t, err)
	setManagedWorkAdmissionForTest(t, f.ctx, f.store.pool, testOrgID, false)

	service := crontrigger.NewService(f.store.Execution(), nil, slog.Default())
	stats, err := service.FireDueTriggers(f.ctx)
	require.NoError(t, err)
	require.Equal(t, crontrigger.FireStats{Claimed: 1, Launched: 1}, stats)
	current, err := f.store.Execution().GetCronTrigger(f.ctx, testProjectID, trigger.ID)
	require.NoError(t, err)
	require.NotNil(t, current.LastFiredAt, "an occurrence that already launched completes as fired")
	require.Nil(t, current.FailureReport)
	var agents int
	require.NoError(t, f.store.pool.QueryRow(f.ctx, `SELECT count(*) FROM agents WHERE project_id=$1`,
		testProjectID).Scan(&agents))
	require.Equal(t, 1, agents)
}

func TestCronTriggerCreditsSkipNoticeCadence(t *testing.T) {
	t.Parallel()
	f, _ := cronIntegrationFixture(t)
	provisionHostedModelForCronTest(t, f.ctx, f.store, f.user.ID)
	hosted := mustCreateConfigAndProfileBookmarkFromYAML(t, f.ctx, f.store, "notice-hosted", "Notice Hosted", `
instruction: Report.
model:
  provider_config: omnara-hosted
  name: hosted-model
`)
	trigger, err := f.store.Execution().CreateCronTrigger(f.ctx, executionstore.CreateCronTriggerInput{
		ProjectID: testProjectID, Name: "daily-thread", Enabled: true, CronExpression: "0 9 * * *",
		Timezone: "UTC", IdempotencyKey: "daily-thread",
		Target: executionstore.CronTriggerTarget{
			Kind: executionstore.CronTriggerTargetIntegration, ID: f.integration.ID,
			Settings: cronIntegrationSettings(t, hosted.ID, "C123", "Daily", "Report."),
		},
	})
	require.NoError(t, err)
	service := crontrigger.NewService(f.store.Execution(), nil, slog.Default())
	fire := func(due string) {
		t.Helper()
		_, err := f.store.pool.Exec(f.ctx, `UPDATE cron_triggers SET next_fire_after=$2 WHERE id=$1`, trigger.ID, due)
		require.NoError(t, err)
		_, err = service.FireDueTriggers(f.ctx)
		require.NoError(t, err)
	}
	lastSkipLastWeek := func() {
		t.Helper()
		_, err := f.store.pool.Exec(f.ctx, `UPDATE cron_triggers SET failure_report=jsonb_set(failure_report,
 '{failed_at}', to_jsonb(to_char((now()-interval '7 days') AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')))
 WHERE id=$1`, trigger.ID)
		require.NoError(t, err)
	}
	noticeKeys := func() []string {
		t.Helper()
		rows, err := f.store.pool.Query(f.ctx, `SELECT receipt_key FROM integration_inbox
 WHERE convert_from(payload, 'UTF8')::jsonb ? 'skip_notice' ORDER BY receipt_key`)
		require.NoError(t, err)
		keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		return keys
	}
	key := func(due string) string { return "cron_trigger:" + trigger.ID.String() + ":" + due }

	setManagedWorkAdmissionForTest(t, f.ctx, f.store.pool, testOrgID, false)
	fire("2026-11-18T09:00:00Z")
	fire("2026-11-19T09:00:00Z")
	require.Equal(t, []string{key("2026-11-18T09:00:00Z")}, noticeKeys(), "only the first skip of the week posts")
	var notice string
	require.NoError(t, f.store.pool.QueryRow(f.ctx, `SELECT payload #>> '{skip_notice,channel_id}'
 FROM (SELECT convert_from(payload, 'UTF8')::jsonb AS payload FROM integration_inbox WHERE receipt_key=$1) notice
 WHERE NOT payload ? 'settings'`, key("2026-11-18T09:00:00Z")).Scan(&notice))
	require.Equal(t, "C123", notice, "a notice carries its channel and no launch settings")
	current, err := f.store.Execution().GetCronTrigger(f.ctx, testProjectID, trigger.ID)
	require.NoError(t, err)
	require.Nil(t, current.LastRun, "a notice is not a run")

	lastSkipLastWeek()
	fire("2026-11-24T09:00:00Z")
	fire("2026-11-25T09:00:00Z")
	require.Equal(t, []string{key("2026-11-18T09:00:00Z"), key("2026-11-24T09:00:00Z")}, noticeKeys(),
		"the first skip of a new week posts, even when the schedule's Monday run never happened")

	setManagedWorkAdmissionForTest(t, f.ctx, f.store.pool, testOrgID, true)
	fire("2026-11-26T09:00:00Z")
	setManagedWorkAdmissionForTest(t, f.ctx, f.store.pool, testOrgID, false)
	fire("2026-11-27T09:00:00Z")
	require.Equal(t, []string{
		key("2026-11-18T09:00:00Z"), key("2026-11-24T09:00:00Z"), key("2026-11-27T09:00:00Z"),
	}, noticeKeys(), "skipping again after a successful run posts right away")
	current, err = f.store.Execution().GetCronTrigger(f.ctx, testProjectID, trigger.ID)
	require.NoError(t, err)
	require.NotNil(t, current.LastRun)
	require.Equal(t, executionstore.CronTriggerLastRunQueued, current.LastRun.State)
}
