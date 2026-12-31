//go:build integration

package machinepool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/errutil"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/secretstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestManagerStopsProvisioningRetriesAfterDeletionStarts(t *testing.T) {
	stubProvisionRetryDelays(t)
	createErr := errors.New("create sandbox")
	deleteErr := errors.New("delete sandbox")
	for _, test := range []struct {
		name         string
		created      bool
		deleteErrors []error
		wantState    executionstore.MachineLifecycleState
		wantDeleted  []string
	}{
		{
			name:        "deleted",
			created:     true,
			wantState:   executionstore.MachineLifecycleStateDeleted,
			wantDeleted: []string{"sandbox", "sandbox"},
		},
		{
			name:         "delete failed",
			created:      true,
			deleteErrors: []error{deleteErr},
			wantState:    executionstore.MachineLifecycleStateDeleteFailed,
			wantDeleted:  []string{"sandbox", "sandbox"},
		},
		{
			name:      "sandbox not found",
			wantState: executionstore.MachineLifecycleStateDeleteFailed,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			f := newProvisionDeletionFixture(t)
			f.provider.deleteErrors = test.deleteErrors
			attempts := 0
			f.provider.provision = func() (providers.ProvisionMachineResult, error) {
				attempts++
				if attempts > 1 {
					return providers.ProvisionMachineResult{ProviderResourceID: "recreated-sandbox"}, nil
				}
				f.provider.inspectFound = test.created
				_ = f.deleteMachine(ctx, f.markDeleting(t))
				return providers.ProvisionMachineResult{}, createErr
			}

			require.ErrorIs(t, f.provisionMachine(ctx), storeerr.ErrStateTransitionConflict)
			require.Equal(t, 1, attempts)
			require.Equal(t, test.wantDeleted, f.provider.deletedResourceIDs)
			require.Equal(t, test.wantState, f.machine(t).LifecycleState)
		})
	}
}

func TestManagerDeletesSandboxCreatedAfterDeletion(t *testing.T) {
	stubProvisionRetryDelays(t)
	deleteErr := errors.New("delete sandbox")
	for _, test := range []struct {
		name           string
		cancel         bool
		lookupFailures int
		deleteErrors   []error
		wantDeleted    []string
	}{
		{
			name:        "created",
			wantDeleted: []string{"sandbox", "late-sandbox"},
		},
		{
			name:        "canceled",
			cancel:      true,
			wantDeleted: []string{"sandbox", "late-sandbox"},
		},
		{
			name:           "lookup retried",
			lookupFailures: 1,
			wantDeleted:    []string{"sandbox", "late-sandbox"},
		},
		{
			name:         "delete retried",
			deleteErrors: []error{nil, deleteErr},
			wantDeleted:  []string{"sandbox", "late-sandbox", "late-sandbox"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := newProvisionDeletionFixture(t)
			f.provider.inspectFound = true
			f.provider.deleteErrors = test.deleteErrors
			f.provider.provision = func() (providers.ProvisionMachineResult, error) {
				require.NoError(t, f.deleteMachine(ctx, f.markDeleting(t)))
				if test.lookupFailures > 0 {
					f.failMachineLookups(t, test.lookupFailures)
				}
				if test.cancel {
					cancel()
				}
				return providers.ProvisionMachineResult{ProviderResourceID: "late-sandbox"}, nil
			}

			err := f.provisionMachine(ctx)
			require.Error(t, err)
			require.NotErrorIs(t, err, deleteErr)
			require.Equal(t, test.wantDeleted, f.provider.deletedResourceIDs)
			require.Equal(t, executionstore.MachineLifecycleStateDeleted, f.machine(t).LifecycleState)
		})
	}
}

func TestManagerReportsUndeletedLateSandbox(t *testing.T) {
	stubProvisionRetryDelays(t)
	ctx := context.Background()
	deleteErr := errors.New("delete sandbox")
	f := newProvisionDeletionFixture(t)
	f.provider.inspectFound = true
	f.provider.deleteErrors = []error{nil, deleteErr, deleteErr, deleteErr, deleteErr}
	f.provider.provision = func() (providers.ProvisionMachineResult, error) {
		require.NoError(t, f.deleteMachine(ctx, f.markDeleting(t)))
		return providers.ProvisionMachineResult{ProviderResourceID: "late-sandbox"}, nil
	}

	require.ErrorIs(t, f.provisionMachine(ctx), deleteErr)
	require.Len(t, f.provider.deletedResourceIDs, 1+providerProvisionRetryAttempts)
}

func TestManagerRetriesLateSandboxDeletionWithoutCredential(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                string
		provisioningExpired bool
		beforeDelete        func(context.Context) error
		wantErr             error
	}{
		{
			name:         "slow delete",
			beforeDelete: waitForDeleteTimeout,
			wantErr:      storeerr.ErrStateTransitionConflict,
		},
		{
			name:         "provider retry delay",
			beforeDelete: rateLimitDelete("6"),
			wantErr:      storeerr.ErrStateTransitionConflict,
		},
		{
			name:                "provisioning expired",
			provisioningExpired: true,
			beforeDelete:        rateLimitDelete("6"),
			wantErr:             context.Canceled,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, expire := context.WithCancel(context.Background())
			defer expire()
			f := newProvisionDeletionFixture(t)
			f.provider.inspectFound = true
			f.provider.provision = func() (providers.ProvisionMachineResult, error) {
				f.deletePool(t)
				require.NoError(t, f.deletePoolCredential())
				f.provider.beforeDelete = func(ctx context.Context) error {
					f.provider.beforeDelete = nil
					return test.beforeDelete(ctx)
				}
				if test.provisioningExpired {
					expire()
				}
				return providers.ProvisionMachineResult{ProviderResourceID: "late-sandbox"}, nil
			}

			err := f.manager.provisionMachine(ctx, context.Background(), f.orgID, f.machineID)
			require.ErrorIs(t, err, test.wantErr)
			require.NotErrorIs(t, err, errLateResourceNotDeleted)
			require.Equal(t, []string{"sandbox", "late-sandbox", "late-sandbox"}, f.provider.deletedResourceIDs)
		})
	}
}

func TestManagerBoundsLateSandboxCleanupAfterCancellation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		beforeDelete func(context.Context) error
	}{
		{name: "waiting to retry", beforeDelete: rateLimitDelete("60")},
		{name: "deleting", beforeDelete: waitForDeleteTimeout},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := newProvisionDeletionFixture(t)
			f.provider.inspectFound = true
			var canceledAt time.Time
			f.provider.provision = func() (providers.ProvisionMachineResult, error) {
				require.NoError(t, f.deleteMachine(ctx, f.markDeleting(t)))
				f.provider.beforeDelete = test.beforeDelete
				canceledAt = time.Now()
				cancel()
				return providers.ProvisionMachineResult{ProviderResourceID: "late-sandbox"}, nil
			}

			err := f.provisionMachine(ctx)
			require.Less(t, time.Since(canceledAt), 2*providerDeletionTimeout)
			require.Error(t, err)
			require.False(t, errutil.OnlyMatches(err, context.Canceled))
			require.Equal(t, []string{"sandbox", "late-sandbox"}, f.provider.deletedResourceIDs)
		})
	}
}

func TestManagerLeavesUnrecordedSandboxToDeletion(t *testing.T) {
	stubProvisionRetryDelays(t)
	ctx := context.Background()
	f := newProvisionDeletionFixture(t)
	f.provider.inspectFound = true
	attempts := 0
	var deleting executionstore.MachineRecord
	f.provider.provision = func() (providers.ProvisionMachineResult, error) {
		attempts++
		if attempts == 1 {
			deleting = f.markDeleting(t)
		}
		return providers.ProvisionMachineResult{ProviderResourceID: "sandbox"}, errors.New("start sandbox")
	}

	require.ErrorIs(t, f.provisionMachine(ctx), storeerr.ErrStateTransitionConflict)
	require.Equal(t, 1, attempts)
	require.Empty(t, f.provider.deletedResourceIDs)
	require.NoError(t, f.deleteMachine(ctx, deleting))
	require.Equal(t, []string{"sandbox"}, f.provider.deletedResourceIDs)
	require.Equal(t, executionstore.MachineLifecycleStateDeleted, f.machine(t).LifecycleState)
}

func TestManagerStaleProvisioningLeavesNewerAttemptAlone(t *testing.T) {
	stubProvisionRetryDelays(t)
	ctx := context.Background()
	f := newProvisionDeletionFixture(t)
	attempts := 0
	f.provider.provision = func() (providers.ProvisionMachineResult, error) {
		attempts++
		_, err := f.pool.Exec(ctx, `
UPDATE machines SET provision_attempts = 2, provider_resource_id = 'sandbox'
WHERE org_id = $1 AND id = $2`,
			f.orgID, f.machineID)
		require.NoError(t, err)
		return providers.ProvisionMachineResult{ProviderResourceID: "sandbox"}, errors.New("stale attempt")
	}

	require.ErrorIs(t, f.provisionMachine(ctx), storeerr.ErrStateTransitionConflict)
	require.Equal(t, 1, attempts)
	require.Empty(t, f.provider.deletedResourceIDs)
	require.Equal(t, executionstore.MachineLifecycleStateProvisioning, f.machine(t).LifecycleState)
}

func TestManagerCleansUpRejectedProvisionWhenLookupFails(t *testing.T) {
	stubProvisionRetryDelays(t)
	ctx := context.Background()
	f := newProvisionDeletionFixture(t)
	f.provider.inspectFound = true
	f.provider.provision = func() (providers.ProvisionMachineResult, error) {
		f.failMachineLookups(t, providerProvisionRetryAttempts)
		return providers.ProvisionMachineResult{}, providers.ErrPermanent
	}

	require.ErrorIs(t, f.provisionMachine(ctx), providers.ErrPermanent)
	require.Equal(t, executionstore.MachineLifecycleStateDeleted, f.machine(t).LifecycleState)
}

func TestManagerDeletesSandboxCreatedAfterProvisioningGivesUp(t *testing.T) {
	stubProvisionRetryDelays(t)
	ctx := context.Background()
	deleteErr := errors.New("delete sandbox")
	f := newProvisionDeletionFixture(t)
	f.provider.inspectFound = true
	f.provider.deleteErrors = []error{nil, deleteErr, deleteErr, deleteErr, deleteErr, deleteErr}
	f.provider.provision = func() (providers.ProvisionMachineResult, error) {
		return providers.ProvisionMachineResult{}, providers.ErrPermanent
	}
	require.ErrorIs(t, f.provisionMachine(ctx), providers.ErrPermanent)
	deleted := f.machine(t)
	require.Equal(t, executionstore.MachineLifecycleStateDeleted, deleted.LifecycleState)

	f.provider.inspectResourceID = "late-sandbox"
	require.ErrorIs(t, f.reconcileLateResources(t, 1), deleteErr)
	deletedIDs := []string{"sandbox", "late-sandbox", "late-sandbox", "late-sandbox", "late-sandbox"}
	require.Equal(t, deletedIDs, f.provider.deletedResourceIDs)
	require.NoError(t, f.reconcileLateResources(t, 1))
	deletedIDs = append(deletedIDs, "late-sandbox", "late-sandbox")
	require.Equal(t, deletedIDs, f.provider.deletedResourceIDs)
	require.Equal(t, deleted, f.machine(t))

	f.provider.inspectFound = false
	require.NoError(t, f.reconcileLateResources(t, 1))
	require.Equal(t, deletedIDs, f.provider.deletedResourceIDs)
}

func TestManagerRecheckHonorsProviderRetryDelay(t *testing.T) {
	t.Parallel()
	f := newProvisionDeletionFixture(t)
	f.provider.inspectFound = true
	f.provider.provision = func() (providers.ProvisionMachineResult, error) {
		return providers.ProvisionMachineResult{}, providers.ErrPermanent
	}
	require.ErrorIs(t, f.provisionMachine(context.Background()), providers.ErrPermanent)

	f.provider.inspectResourceID = "late-sandbox"
	f.provider.beforeDelete = func(ctx context.Context) error {
		f.provider.beforeDelete = nil
		return rateLimitDelete("11")(ctx)
	}
	start := time.Now()
	require.NoError(t, f.reconcileLateResources(t, 1))
	require.GreaterOrEqual(t, time.Since(start), 11*time.Second)
	require.Equal(t, []string{"sandbox", "late-sandbox", "late-sandbox"}, f.provider.deletedResourceIDs)
}

func TestManagerDeletesSandboxCreatedAfterPoolDeletion(t *testing.T) {
	ctx := context.Background()
	f := newProvisionDeletionFixture(t)
	f.provider.inspectFound = true
	f.provider.provision = func() (providers.ProvisionMachineResult, error) {
		return providers.ProvisionMachineResult{}, providers.ErrPermanent
	}
	require.ErrorIs(t, f.provisionMachine(ctx), providers.ErrPermanent)
	f.deletePool(t)

	f.provider.inspectResourceID = "late-sandbox"
	require.NoError(t, f.reconcileLateResources(t, 1))
	require.Equal(t, []string{"sandbox", "late-sandbox"}, f.provider.deletedResourceIDs)
}

func TestManagerDeletesSandboxCreatedAfterPoolCredentialDeletion(t *testing.T) {
	f := newProvisionDeletionFixture(t)
	f.provider.inspectFound = true
	f.provider.provision = func() (providers.ProvisionMachineResult, error) {
		f.deletePool(t)
		require.NoError(t, f.deletePoolCredential())
		return providers.ProvisionMachineResult{ProviderResourceID: "late-sandbox"}, nil
	}

	require.ErrorIs(t, f.provisionMachine(context.Background()), storeerr.ErrStateTransitionConflict)
	require.Equal(t, []string{"sandbox", "late-sandbox"}, f.provider.deletedResourceIDs)
}

func TestManagerPoolCredentialStaysInUseUntilPoolsFinishDeleting(t *testing.T) {
	ctx := context.Background()
	f := newProvisionDeletionFixture(t)
	f.provider.inspectFound = true
	f.provider.provisionResourceID = "sandbox"
	require.NoError(t, f.provisionMachine(ctx))
	idlePool, err := createCleanupPoolForManagerTest(t, ctx, f.store, f.orgID, f.credentialID, "idle", `{}`, 1)
	require.NoError(t, err)

	_, err = f.manager.Execution.DeleteMachinePool(ctx, f.orgID, idlePool.ID)
	require.NoError(t, err)
	require.ErrorIs(t, f.deletePoolCredential(), storeerr.ErrConflict)
	machines, err := f.manager.Execution.DeleteMachinePool(ctx, f.orgID, f.machine(t).MachinePoolID)
	require.NoError(t, err)
	require.ErrorIs(t, f.deletePoolCredential(), storeerr.ErrConflict)
	_, err = f.manager.DeleteMachines(ctx, machines)
	require.NoError(t, err)
	require.NoError(t, f.deletePoolCredential())
}

func TestManagerDeletesSandboxCreatedAfterHostedMachineConnected(t *testing.T) {
	ctx := context.Background()
	f := newProvisionDeletionFixture(t)
	t.Setenv("OMNARA_TEST_CAPTURE_TOKEN", "cluster-token")
	now := time.Now()
	var hostedPoolID uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `
INSERT INTO machine_pools(
    org_id, name, management_kind, provider, provider_auth_env_var,
    default_machine_cpu, default_machine_memory_mb, max_total_machines, created_at, updated_at
) VALUES ($1, 'Hosted Pool', 'cluster', 'capture', 'OMNARA_TEST_CAPTURE_TOKEN', 1, 1024, 1, $2, $2)
RETURNING id`, f.orgID, now).Scan(&hostedPoolID))
	hostedPool, err := f.manager.Execution.GetMachinePool(ctx, f.orgID, hostedPoolID)
	require.NoError(t, err)
	machineID, _, resourceID := seedInactiveRuntimeMachine(t, ctx, f.pool, hostedPool, "hosted", now)
	f.machineID = machineID
	require.NoError(t, f.deleteMachine(ctx, f.markDeleting(t)))

	f.provider.inspectFound = true
	f.provider.inspectResourceID = "late-sandbox"
	require.NoError(t, f.reconcileLateResources(t, 1))
	require.Equal(t, []string{resourceID, "late-sandbox"}, f.provider.deletedResourceIDs)
}

func TestManagerRechecksOnlyRecentlyProvisionedDeletedMachines(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name   string
		remove func(*testing.T, provisionDeletionFixture)
	}{
		{
			name:   "not deleted",
			remove: func(*testing.T, provisionDeletionFixture) {},
		},
		{
			name: "provisioned too long ago",
			remove: func(t *testing.T, f provisionDeletionFixture) {
				require.NoError(t, f.deleteMachine(ctx, f.markDeleting(t)))
				_, err := f.pool.Exec(ctx, `
UPDATE machines SET provider_provision_attempted_at = statement_timestamp() - interval '361 minutes'
WHERE org_id = $1 AND id = $2`, f.orgID, f.machineID)
				require.NoError(t, err)
			},
		},
		{
			name: "pool credential deleted",
			remove: func(t *testing.T, f provisionDeletionFixture) {
				f.deletePool(t)
				require.NoError(t, f.deletePoolCredential())
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newProvisionDeletionFixture(t)
			f.provider.inspectFound = true
			f.provider.provisionResourceID = "sandbox"
			require.NoError(t, f.provisionMachine(ctx))
			test.remove(t, f)
			deletes := len(f.provider.deletedResourceIDs)

			require.NoError(t, f.reconcileLateResources(t, 0))
			require.Len(t, f.provider.deletedResourceIDs, deletes)
		})
	}
}

func waitForDeleteTimeout(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

func rateLimitDelete(retryAfter string) func(context.Context) error {
	return func(context.Context) error {
		return providers.WithResponse(errors.New("delete sandbox"), providers.HTTPResponse{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": {retryAfter}},
		})
	}
}

type provisionDeletionFixture struct {
	pool             *pgxpool.Pool
	store            *storage.Store
	manager          Manager
	provider         *captureProvider
	orgID, machineID uuid.UUID
	credentialID     uuid.UUID
	actorID          uuid.UUID
}

func newProvisionDeletionFixture(t *testing.T) provisionDeletionFixture {
	t.Helper()
	ctx := context.Background()
	pool := openManagerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(managerIntegrationKeyWrapper(t)),
		storage.WithMachinePoolProviders(machinePoolProviderTestResolvers{}))
	now := time.Now().Add(-time.Hour)
	orgID := seedManagerOrg(t, ctx, pool, "provision-deletion", now)
	projectID, actorID := seedManagerProjectActor(t, ctx, pool, store, orgID, "provision-deletion-project",
		"provision-deletion@example.com", now)
	secretID := createProviderAuthSecretForManagerTest(t, ctx, pool, store, orgID, "provider-auth", "token")
	machinePool, err := createCleanupPoolForManagerTest(t, ctx, store, orgID, secretID, "provision-deletion", `{}`, 1)
	require.NoError(t, err)
	machineID := insertPoolMachineForManagerTest(t, ctx, pool, machinePool, "provisioning", "", now)
	grant, err := store.Execution().
		CreateProjectMachinePoolGrant(ctx, executionstore.CreateProjectMachinePoolGrantInput{
			OrgID:         orgID,
			ProjectID:     projectID,
			MachinePoolID: machinePool.ID,
		})
	require.NoError(t, err)
	_, err = pool.Exec(
		ctx,
		`INSERT INTO project_machine_grants(org_id, project_id, machine_id, source_kind, project_machine_pool_grant_id, description, metadata, created_at, updated_at) VALUES ($1, $2, $3, 'pool', $4, '', '{}'::jsonb, $5, $5)`,
		orgID,
		projectID,
		machineID,
		grant.ID,
		now,
	)
	require.NoError(t, err)
	provider := &captureProvider{inspectResourceID: "sandbox"}
	return provisionDeletionFixture{
		pool:  pool,
		store: store,
		manager: Manager{
			Execution:    store.Execution(),
			Identity:     store.Identity(),
			Catalog:      testProviderCatalog(&testProviderDefinition{provider: provider}),
			PublicAPIURL: "https://api.omnara.test/api/v1",
		},
		provider:     provider,
		orgID:        orgID,
		machineID:    machineID,
		credentialID: secretID,
		actorID:      actorID,
	}
}

func (f provisionDeletionFixture) provisionMachine(ctx context.Context) error {
	return f.manager.ProvisionMachine(ctx, f.orgID, f.machineID)
}

func (f provisionDeletionFixture) machine(t *testing.T) executionstore.MachineRecord {
	t.Helper()
	machine, err := f.manager.Execution.GetMachine(context.Background(), f.orgID, f.machineID)
	require.NoError(t, err)
	return machine
}

func (f provisionDeletionFixture) markDeleting(t *testing.T) executionstore.MachineRecord {
	t.Helper()
	deleting, marked, err := f.manager.Execution.MarkPoolMachineDeleting(
		context.Background(),
		executionstore.MachineDeletingInput{
			OrgID:                    f.orgID,
			MachineID:                f.machineID,
			LifecycleReasonCode:      "agent_archived",
			LifecycleReasonMessage:   "agent archived",
			ExpectedLifecycleVersion: f.machine(t).LifecycleVersion,
		},
	)
	require.NoError(t, err)
	require.True(t, marked)
	return deleting
}

func (f provisionDeletionFixture) deleteMachine(ctx context.Context, deleting executionstore.MachineRecord) error {
	_, err := f.manager.DeleteMachines(ctx, []executionstore.MachineRecord{deleting})
	return err
}

func (f provisionDeletionFixture) deletePool(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	machines, err := f.manager.Execution.DeleteMachinePool(ctx, f.orgID, f.machine(t).MachinePoolID)
	require.NoError(t, err)
	_, err = f.manager.DeleteMachines(ctx, machines)
	require.NoError(t, err)
	require.Equal(t, executionstore.MachineLifecycleStateDeleted, f.machine(t).LifecycleState)
}

func (f provisionDeletionFixture) deletePoolCredential() error {
	_, err := f.store.Secrets().DeleteSecret(context.Background(), secretstore.DeleteSecretInput{
		OrgID: f.orgID, SecretID: f.credentialID, Actor: managerUserPrincipal(f.actorID),
	})
	return err
}

func (f provisionDeletionFixture) reconcileLateResources(t *testing.T, wantCandidates int) error {
	t.Helper()
	candidates, err := f.manager.ReconcileLateResources(context.Background(), slog.New(slog.DiscardHandler))
	require.Equal(t, wantCandidates, candidates)
	return err
}

func (f provisionDeletionFixture) failMachineLookups(t *testing.T, failures int) {
	t.Helper()
	_, err := f.pool.Exec(context.Background(), fmt.Sprintf(`
CREATE SEQUENCE test_machine_lookups;
CREATE FUNCTION test_machine_lookup() RETURNS boolean LANGUAGE plpgsql AS $$
BEGIN
  IF nextval('test_machine_lookups') <= %d THEN
    RAISE EXCEPTION 'test machine lookup failure';
  END IF;
  RETURN true;
END;
$$;
CREATE OR REPLACE VIEW machine_connection_states AS
SELECT id AS machine_id, org_id, 'offline'::text AS connection_state
FROM machines WHERE test_machine_lookup();`, failures))
	require.NoError(t, err)
}
