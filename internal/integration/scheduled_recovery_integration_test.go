//go:build integration

package integration

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/omnara-ai/omnara/internal/integration/discord"
	"github.com/omnara-ai/omnara/internal/integrationdefinition"
	"github.com/omnara-ai/omnara/internal/storage/integrationstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scheduledPlanResponseFailure struct {
	IntegrationRoutingStore
	commitErr, readErr error
	planSaved          bool
}

func (s *scheduledPlanResponseFailure) WithIntegrationInboxLease(
	ctx context.Context,
	lease integrationstore.IntegrationInboxLease,
	fn func(*integrationstore.IntegrationInboxLeaseTx) error,
) error {
	var froze bool
	err := s.IntegrationRoutingStore.WithIntegrationInboxLease(
		ctx, lease, func(work *integrationstore.IntegrationInboxLeaseTx) error {
			unplanned := len(work.Receipt().Plan) == 0
			if err := fn(work); err != nil {
				return err
			}
			froze = unplanned && len(work.Receipt().Plan) != 0
			return nil
		},
	)
	if err == nil && froze {
		s.planSaved = true
		return s.commitErr
	}
	return err
}

func (s *scheduledPlanResponseFailure) GetIntegrationInbox(
	ctx context.Context, projectID, receiptID uuid.UUID,
) (integrationstore.IntegrationInboxRecord, error) {
	if s.planSaved && s.readErr != nil {
		err := s.readErr
		s.readErr = nil
		return integrationstore.IntegrationInboxRecord{}, err
	}
	return s.IntegrationRoutingStore.GetIntegrationInbox(ctx, projectID, receiptID)
}

func TestScheduledLaunchReusesCommittedPlanAfterLostResponse(t *testing.T) {
	t.Parallel()
	for _, failRead := range []bool{false, true} {
		name := "commit response lost"
		if failRead {
			name = "read response lost"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newScheduledJourney(t)
			receipt := f.fire()
			failure := errors.New("injected plan response lost")
			store := &scheduledPlanResponseFailure{IntegrationRoutingStore: f.store.Integrations()}
			if failRead {
				store.readErr = failure
			} else {
				store.commitErr = failure
			}
			f.consumer.inbox = store
			f.handler.inbox = store
			f.consumer.router.integrations = store
			worker := NewIntegrationInboxWorker(f.store.Integrations(), f.consumer, IntegrationInboxWorkerOptions{})
			err := worker.consume(t.Context(), receipt)
			if failRead {
				require.ErrorIs(t, err, failure)
				require.NotErrorIs(t, err, ErrScheduledActionFailed)
				saved, readErr := f.store.Integrations().GetIntegrationInbox(t.Context(), f.ids.ProjectID, receipt.ID)
				require.NoError(t, readErr)
				require.Equal(t, integrationstore.IntegrationInboxQueued, saved.State)
				require.NotEmpty(t, saved.Plan)
				_, err = f.pool.Exec(t.Context(),
					`UPDATE integration_inbox SET next_attempt_at=now()-interval '1 second' WHERE id=$1`, receipt.ID)
				require.NoError(t, err)
				receipt = f.claim()
				err = worker.consume(t.Context(), receipt)
			}
			require.NoError(t, err)
			require.True(t, store.planSaved)
			saved, err := f.store.Integrations().GetIntegrationInbox(t.Context(), f.ids.ProjectID, receipt.ID)
			require.NoError(t, err)
			require.Equal(t, integrationstore.IntegrationInboxCompleted, saved.State)
			require.NotEmpty(t, saved.Plan)
			var agents int
			require.NoError(t, f.pool.QueryRow(t.Context(),
				`SELECT count(*) FROM agents WHERE project_id=$1`, f.ids.ProjectID).Scan(&agents))
			require.Equal(t, 1, agents)
			require.Equal(t, 1, f.provider.posts, "a saved plan must prevent reposting after either lost response")
		})
	}
}

func TestScheduledDiscordStartupFailureIsTerminal(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		deleteProfile bool
		unknown       bool
		wantPosts     int
	}{
		{name: "plan write fails after publication", wantPosts: 1},
		{name: "profile deleted during publication", deleteProfile: true, wantPosts: 1},
		{name: "publication remains unknown", unknown: true, wantPosts: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f, remote := newScheduledDiscordJourney(t)
			receipt := f.fire()
			nonce := base64.RawURLEncoding.EncodeToString(receipt.ID[:])
			var posts atomic.Int32
			remote.override = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/api/v10/channels/300/messages" {
					return false
				}
				if !assert.Equal(t, http.MethodPost, r.Method, "recovery must not scan history") {
					w.WriteHeader(http.StatusNotFound)
					return true
				}
				posts.Add(1)
				var body struct {
					Nonce string `json:"nonce"`
				}
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
					w.WriteHeader(http.StatusBadRequest)
					return true
				}
				assert.Equal(t, nonce, body.Nonce)
				if test.unknown {
					w.WriteHeader(http.StatusInternalServerError)
					return true
				}
				if test.deleteProfile {
					if !assert.NoError(t, f.store.Execution().DeleteAgentProfile(r.Context(), f.ids.ProjectID, f.profile.ID, true)) {
						w.WriteHeader(http.StatusInternalServerError)
						return true
					}
				}
				assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
					"id": "500", "channel_id": "300", "author": map[string]any{"id": "22", "bot": true},
					"nonce": body.Nonce,
				}))
				return true
			}
			if !test.deleteProfile && !test.unknown {
				_, err := f.pool.Exec(t.Context(), `
CREATE FUNCTION fail_scheduled_plan() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'injected scheduled plan failure';
END $$;
CREATE TRIGGER fail_scheduled_plan BEFORE UPDATE OF plan ON integration_inbox
FOR EACH ROW WHEN (OLD.plan IS NULL AND NEW.plan IS NOT NULL)
EXECUTE FUNCTION fail_scheduled_plan()`)
				require.NoError(t, err)
			}
			worker := NewIntegrationInboxWorker(f.store.Integrations(), f.consumer, IntegrationInboxWorkerOptions{})
			err := worker.consume(t.Context(), receipt)
			require.ErrorIs(t, err, ErrScheduledActionFailed)
			if !test.deleteProfile && !test.unknown {
				var pgErr *pgconn.PgError
				require.ErrorAs(t, err, &pgErr)
				require.Equal(t, "injected scheduled plan failure", pgErr.Message)
			}
			saved, err := f.store.Integrations().GetIntegrationInbox(t.Context(), f.ids.ProjectID, receipt.ID)
			require.NoError(t, err)
			require.Equal(t, integrationstore.IntegrationInboxFailed, saved.State)
			require.Equal(t, 1, saved.AttemptCount)
			require.Empty(t, saved.Plan)
			require.EqualValues(t, test.wantPosts, posts.Load())
			require.Zero(t, remote.posts, "thread preparation must wait for a frozen plan")
			var agents int
			require.NoError(t, f.pool.QueryRow(t.Context(),
				`SELECT count(*) FROM agents WHERE project_id=$1`, f.ids.ProjectID).Scan(&agents))
			require.Zero(t, agents, "a failed plan or deleted profile must never leave an orphan agent")
			_, err = f.pool.Exec(t.Context(),
				`UPDATE integration_inbox SET next_attempt_at=now()-interval '1 second' WHERE id=$1`, receipt.ID)
			require.NoError(t, err)
			worked, err := worker.RunOnce(t.Context())
			require.NoError(t, err)
			require.False(t, worked, "a terminal startup failure must not repost through the retry budget")
			require.EqualValues(t, test.wantPosts, posts.Load())
		})
	}
}

func TestScheduledDiscordLeaseLossBeforePlanCanLeaveUnusedHeading(t *testing.T) {
	t.Parallel()
	f, remote := newScheduledDiscordJourney(t)
	receipt := f.fire()
	nonce := base64.RawURLEncoding.EncodeToString(receipt.ID[:])
	var posts atomic.Int32
	remote.override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v10/channels/300/messages" {
			return false
		}
		if !assert.Equal(t, http.MethodPost, r.Method) {
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		var body struct {
			Nonce string `json:"nonce"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&body)) {
			w.WriteHeader(http.StatusBadRequest)
			return true
		}
		assert.Equal(t, nonce, body.Nonce, "receipt nonce stays stable even across lease recovery")
		if posts.Add(1) == 1 {
			_, err := f.pool.Exec(r.Context(),
				`UPDATE integration_inbox SET claim_expires_at=now()-interval '1 second' WHERE id=$1`, receipt.ID)
			if !assert.NoError(t, err) {
				w.WriteHeader(http.StatusInternalServerError)
				return true
			}
		} else {
			remote.message.ID = "501"
		}
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"id": remote.message.ID, "channel_id": "300", "author": remote.message.Author, "nonce": body.Nonce,
		}))
		return true
	}
	worker := NewIntegrationInboxWorker(f.store.Integrations(), f.consumer, IntegrationInboxWorkerOptions{})
	err := worker.consume(t.Context(), receipt)
	require.ErrorIs(t, err, integrationstore.ErrIntegrationInboxLeaseLost)
	saved, err := f.store.Integrations().GetIntegrationInbox(t.Context(), f.ids.ProjectID, receipt.ID)
	require.NoError(t, err)
	require.Equal(t, integrationstore.IntegrationInboxProcessing, saved.State)
	require.Empty(t, saved.Plan)
	var agents int
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM agents WHERE project_id=$1`, f.ids.ProjectID).Scan(&agents))
	require.Zero(t, agents)
	require.Zero(t, remote.posts)
	recovered, err := f.store.Integrations().RecoverIntegrationInbox(t.Context(), 1)
	require.NoError(t, err)
	require.EqualValues(t, 1, recovered)
	resumed := f.claim()
	require.Equal(t, receipt.ID, resumed.ID)
	require.NotEqual(t, receipt.ClaimToken, resumed.ClaimToken)
	require.NoError(t, worker.consume(t.Context(), resumed))
	saved, err = f.store.Integrations().GetIntegrationInbox(t.Context(), f.ids.ProjectID, receipt.ID)
	require.NoError(t, err)
	require.Equal(t, integrationstore.IntegrationInboxCompleted, saved.State)
	plan, err := decodeIntegrationInboxPlan(saved.Plan)
	require.NoError(t, err)
	require.Equal(t, "501", plan.Message.Scope.Discord.ThreadID)
	replayed, err := f.consumer.Consume(t.Context(), resumed.Lease())
	require.NoError(t, err)
	require.Len(t, replayed, 1)
	require.False(t, replayed[0].Launch.Created)
	require.Equal(t, plan.Recipients[integrationdefinition.ScheduledLaunchKey].AgentID, replayed[0].Launch.Agent.ID)
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM agents WHERE project_id=$1`, f.ids.ProjectID).Scan(&agents))
	require.Equal(t, 1, agents, "the unused first heading must not have an agent")
	require.EqualValues(t, 2, posts.Load())
	require.Equal(t, 1, remote.posts, "only the replacement heading gets a thread")
}

func newScheduledDiscordJourney(t *testing.T) (*scheduledJourney, *discordInboxFixture) {
	t.Helper()
	f := newScheduledProviderJourney(t, integrationdefinition.ProviderDiscord)
	remote, provider := newDiscordInboxFixture(t)
	var err error
	remote.integrationSetup, err = f.store.Integrations().GetIntegrationByID(t.Context(), f.integrationID)
	require.NoError(t, err)
	remote.identity.ApplicationID = remote.integrationSetup.ProviderTenantID
	remote.message = discord.Message{ID: "500", ChannelID: "300", Author: discord.User{ID: "22", Bot: true}}
	f.handler.provider = provider
	return f, remote
}
