//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/resourcemeta"
	"github.com/omnara-ai/omnara/internal/secrets"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/omnara-ai/omnara/internal/storage/management"
	"github.com/omnara-ai/omnara/internal/storage/modelstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/storagefixture"
	"github.com/stretchr/testify/require"
)

func TestScheduledLaunchRechecksOmnaraCreditsBeforePosting(t *testing.T) {
	f := newScheduledJourney(t)
	receipt := f.fire()
	f.useHostedModel()
	f.setManagedWorkAllowed(false)

	worker := NewIntegrationInboxWorker(f.store.Integrations(), f.consumer, IntegrationInboxWorkerOptions{})
	err := worker.consume(t.Context(), receipt)
	require.ErrorIs(t, err, storeerr.ErrManagedWorkAdmissionDenied)
	require.Zero(t, f.provider.posts)
	f.requireFailedWithoutAgents(receipt)
}

func TestScheduledLaunchRechecksOmnaraCreditsAfterSavingPlan(t *testing.T) {
	f := newScheduledJourney(t)
	receipt := f.fire()
	f.useHostedModel()
	f.provider.ensure = func(context.Context) error { return errors.New("thread preparation unavailable") }
	worker := NewIntegrationInboxWorker(f.store.Integrations(), f.consumer, IntegrationInboxWorkerOptions{})
	err := worker.consume(t.Context(), receipt)
	require.ErrorContains(t, err, "thread preparation unavailable")
	saved, err := f.store.Integrations().GetIntegrationInbox(t.Context(), f.ids.ProjectID, receipt.ID)
	require.NoError(t, err)
	require.NotEmpty(t, saved.Plan)

	f.setManagedWorkAllowed(false)
	f.provider.ensure = nil
	_, err = f.pool.Exec(t.Context(),
		`UPDATE integration_inbox SET next_attempt_at=now()-interval '1 second' WHERE id=$1`, receipt.ID)
	require.NoError(t, err)
	err = worker.consume(t.Context(), f.claim())
	require.ErrorIs(t, err, storeerr.ErrManagedWorkAdmissionDenied)
	require.Equal(t, 1, f.provider.posts)
	f.requireFailedWithoutAgents(receipt)
}

func TestScheduledSkipNoticePostsOneLine(t *testing.T) {
	f := newScheduledJourney(t)
	receipt := f.skipForCredits()

	worker := NewIntegrationInboxWorker(f.store.Integrations(), f.consumer, IntegrationInboxWorkerOptions{})
	require.NoError(t, worker.consume(t.Context(), receipt))
	require.Equal(t, []string{
		"Skipped “Daily update”: the Omnara agent is unavailable. Please contact the integration owner.",
	}, f.provider.openings)
	require.Zero(t, f.provider.ensures)
	saved, err := f.store.Integrations().GetIntegrationInbox(t.Context(), f.ids.ProjectID, receipt.ID)
	require.NoError(t, err)
	require.Equal(t, integrationstore.IntegrationInboxCompleted, saved.State)
	var agents int
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT count(*) FROM agents WHERE project_id=$1",
		f.ids.ProjectID).Scan(&agents))
	require.Zero(t, agents)
	trigger, err := f.store.Execution().GetCronTrigger(t.Context(), f.ids.ProjectID, f.trigger.ID)
	require.NoError(t, err)
	require.Nil(t, trigger.LastRun)
}

func TestScheduledSkipNoticeStopsWhenPostIsNotSaved(t *testing.T) {
	f := newScheduledJourney(t)
	receipt := f.skipForCredits()
	integration, err := f.store.Integrations().GetIntegrationByID(t.Context(), f.integrationID)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	f.provider.publish = func(context.Context) error {
		cancel()
		return nil
	}
	_, err = f.handler.Handle(ctx, receipt.Lease(), receipt, integration)
	require.ErrorIs(t, err, ErrScheduledActionFailed, "an unsaved post must not be retried and posted again")
	require.Equal(t, 1, f.provider.posts)
}

func (f *scheduledJourney) skipForCredits() integrationstore.IntegrationInboxRecord {
	t := f.t
	t.Helper()
	f.useHostedModel()
	f.setManagedWorkAllowed(false)
	_, err := f.pool.Exec(t.Context(), "UPDATE cron_triggers SET next_fire_after=$2 WHERE id=$1", f.trigger.ID,
		time.Now().UTC().Truncate(time.Minute).Add(-time.Hour))
	require.NoError(t, err)
	claims, err := f.store.Execution().ClaimDueCronTriggers(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, claims.Claimed, 1)
	queued, err := f.store.Execution().CreateCronTriggerIntegrationEvent(t.Context(), claims.Claimed[0])
	require.NoError(t, err)
	require.False(t, queued)
	return f.claim()
}

func (f *scheduledJourney) useHostedModel() {
	t, ctx := f.t, f.t.Context()
	t.Helper()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	credential, _, err := f.store.Secrets().CreateTx(ctx, tx, secretstore.CreateSecretInput{
		OrgID: f.ids.OrgID, ManagementKind: management.Cluster, OwnerKind: secretstore.SecretOwnerOrg,
		Name: "omnara-hosted-credential", Material: secrets.GenericMaterial{Value: "test-key"},
		Metadata: resourcemeta.Metadata{},
		Actor:    identitystore.PrincipalRecord{Type: identitystore.PrincipalTypeUser, ID: f.ids.ProviderAdminUserID},
	})
	require.NoError(t, err)
	_, err = f.store.Models().ProvisionDefaultTx(ctx, tx, f.ids.OrgID, f.ids.ProjectID,
		f.ids.ProviderAdminUserID, credential.ID, modelstore.DefaultModelProviderTemplate{
			Provisioner: "scheduled-test", Name: "omnara-hosted", CredentialSecretName: credential.Name,
			APIFormat: modelprotocol.APIFormatOpenAIResponses, BaseURL: "https://api.openai.com/v1",
			AuthKind: modelstore.ModelProviderAuthKindBearerToken,
			Models: []modelstore.DefaultConfiguredModelTemplate{{
				Name: "hosted-model", ProviderModelSlug: "hosted-model",
				ContextWindowTokens: 128000, MaxOutputTokens: new(8192),
			}},
		})
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	hosted := storagefixture.SeedAgentConfig(t, ctx, f.store.Models(), f.store.Execution(), f.ids.OrgID,
		f.ids.ProjectID, "instruction: report\nmodel:\n  provider_config: omnara-hosted\n  name: hosted-model\n")
	_, err = f.store.Execution().RetargetAgentProfile(ctx, executionstore.RetargetAgentProfileInput{
		ProjectID: f.ids.ProjectID, ProfileID: f.profile.ID,
		ExpectedCurrentConfigID: f.profile.CurrentConfigID, ConfigID: hosted.ID,
	})
	require.NoError(t, err)
}

func (f *scheduledJourney) setManagedWorkAllowed(allowed bool) {
	f.t.Helper()
	_, err := f.pool.Exec(f.t.Context(), `INSERT INTO org_managed_work_admission(org_id, new_managed_work_allowed)
 VALUES ($1, $2) ON CONFLICT (org_id) DO UPDATE SET new_managed_work_allowed=$2`, f.ids.OrgID, allowed)
	require.NoError(f.t, err)
}

func (f *scheduledJourney) requireFailedWithoutAgents(receipt integrationstore.IntegrationInboxRecord) {
	t := f.t
	t.Helper()
	saved, err := f.store.Integrations().GetIntegrationInbox(t.Context(), f.ids.ProjectID, receipt.ID)
	require.NoError(t, err)
	require.Equal(t, integrationstore.IntegrationInboxFailed, saved.State)
	var agents int
	require.NoError(t, f.pool.QueryRow(t.Context(), "SELECT count(*) FROM agents WHERE project_id=$1",
		f.ids.ProjectID).Scan(&agents))
	require.Zero(t, agents)
}
