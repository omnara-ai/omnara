//go:build integration

package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/bearertoken"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestConnectBYOMachineCreatesMachineTokenAndSelectedGrants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool)
	secondProjectID := testID("machine-connection-second-project")
	unselectedProjectID := testID("machine-connection-unselected-project")
	now := time.Date(2026, 8, 3, 12, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx, `
INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at)
VALUES
  ($1, $3, 'Second Machine Connection Project', 'machine-connection-second-project', $4, $4),
  ($2, $3, 'Unselected Machine Connection Project', 'machine-connection-unselected-project', $4, $4)
`, secondProjectID, unselectedProjectID, testOrgID, now)
	require.NoError(t, err, "seed projects")
	result, err := store.Execution().ConnectBYOMachine(ctx, executionstore.ConnectBYOMachineInput{
		OrgID:       testOrgID,
		DisplayName: "Connected Machine",
		ProjectIDs:  []uuid.UUID{secondProjectID, testProjectID},
		TokenName:   "web-console",
	})
	require.NoError(t, err, "connect machine")
	require.True(t, result.Machine.Created, "unexpected machine: %+v", result.Machine)
	require.Equal(t, "Connected Machine", result.Machine.DisplayName, "unexpected machine: %+v", result.Machine)
	require.Equal(t, result.Machine.ID, result.DaemonToken.Record.MachineID, "unexpected token record: %+v",
		result.DaemonToken.Record)
	require.NoError(t, bearertoken.Validate(result.DaemonToken.Token, bearertoken.KindDaemon),
		"connected machine token is not canonical")
	require.Equal(t, 2, len(result.ProjectGrants), "project grants")
	for index, projectID := range []uuid.UUID{secondProjectID, testProjectID} {
		grant := result.ProjectGrants[index]
		if grant.ProjectID != projectID || grant.MachineID != result.Machine.ID || !grant.Created {
			t.Fatalf("unexpected project grant %d: %+v", index, grant)
		}
	}
	if _, _, err := store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		MachineID: result.Machine.ID,
	}); !errors.Is(err, storeerr.ErrConflict) || errors.Is(err, storeerr.ErrIdempotencyConflict) {
		t.Fatalf("duplicate project grant error = %v, want ErrConflict", err)
	}
	require.Equal(t, 0, countProjectMachineGrantsForMachineForTest(t, ctx, store, testOrgID, unselectedProjectID,
		result.Machine.ID), "unselected project grant count")
	principal, err := store.Execution().AuthenticateMachineDaemonToken(ctx, result.DaemonToken.Token)
	require.NoError(t, err, "authenticate connected machine token")
	require.Equal(t, result.Machine.ID, principal.ID, "token machine")
	withoutGrants, err := store.Execution().ConnectBYOMachine(ctx, executionstore.ConnectBYOMachineInput{
		OrgID:       testOrgID,
		DisplayName: "Connected Without Grants",
		ProjectIDs:  []uuid.UUID{},
		TokenName:   "web-console",
	})
	require.NoError(t, err, "connect machine without grants")
	require.Equal(t, 0, len(withoutGrants.ProjectGrants), "project grants without selections")
}

func TestConnectBYOMachineRollsBackEveryResourceWhenGrantCreationFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool)
	if _, err := pool.Exec(ctx, `
CREATE FUNCTION fail_machine_connection_grant() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'forced machine connection grant failure';
END
$$;
CREATE TRIGGER fail_machine_connection_grant
BEFORE INSERT ON project_machine_grants
FOR EACH ROW EXECUTE FUNCTION fail_machine_connection_grant()
`); err != nil {
		t.Fatalf("install grant failure trigger: %v", err)
	}
	tokenName := "machine-connection-rollback"
	_, err := store.Execution().ConnectBYOMachine(ctx, executionstore.ConnectBYOMachineInput{
		OrgID:       testOrgID,
		DisplayName: "Rolled Back Machine",
		ProjectIDs:  []uuid.UUID{testProjectID},
		TokenName:   tokenName,
	})
	require.Error(t, err, "connect machine succeeded despite forced grant failure")
	var machineCount int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*) FROM machines WHERE org_id = $1 AND display_name = 'Rolled Back Machine'
`, testOrgID).Scan(&machineCount), "count rolled back machines")
	require.Equal(t, 0, machineCount, "rolled back machine count")
	var tokenCount int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*) FROM machine_daemon_tokens WHERE org_id = $1 AND name = $2
`, testOrgID, tokenName).Scan(&tokenCount), "count rolled back tokens")
	require.Equal(t, 0, tokenCount, "rolled back token count")
	var grantCount int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*) FROM project_machine_grants WHERE org_id = $1 AND project_id = $2
`, testOrgID, testProjectID).Scan(&grantCount), "count rolled back grants")
	require.Equal(t, 0, grantCount, "rolled back grant count")
}

func TestConnectBYOMachineRejectsInvalidProjectSelections(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	store := NewStore(pool)
	baseInput := executionstore.ConnectBYOMachineInput{
		OrgID:       testOrgID,
		DisplayName: "Invalid Project Connection",
		TokenName:   "web-console",
	}
	duplicateInput := baseInput
	duplicateInput.ProjectIDs = []uuid.UUID{testProjectID, testProjectID}
	_, err := store.Execution().ConnectBYOMachine(ctx, duplicateInput)
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest, "duplicate project IDs error = %v, want ErrInvalidRequest", err)
	deletedProjectID := testID("machine-connection-deleted-project")
	now := time.Date(2026, 8, 3, 13, 0, 0, 0, time.UTC)
	_, err = pool.Exec(ctx, `
INSERT INTO projects(id, org_id, name, idempotency_key, created_at, updated_at, deleted_at)
VALUES ($1, $2, 'Deleted Machine Connection Project', 'machine-connection-deleted-project', $3, $3, $3)
`, deletedProjectID, testOrgID, now)
	require.NoError(t, err, "seed deleted project")
	deletedInput := baseInput
	deletedInput.ProjectIDs = []uuid.UUID{deletedProjectID}
	_, err = store.Execution().ConnectBYOMachine(ctx, deletedInput)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "deleted project error = %v, want ErrNotFound", err)
	machine, err := store.Execution().CreateDaemonMachine(ctx, executionstore.CreateDaemonMachineInput{
		OrgID:       testOrgID,
		DisplayName: "Deleted Project Grant Machine",
	})
	require.NoError(t, err, "create machine for deleted project grant")
	_, _, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:     testOrgID,
		ProjectID: deletedProjectID,
		MachineID: machine.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "grant to deleted project error")
	_, err = store.Execution().DeleteMachine(ctx, executionstore.DeleteMachineInput{
		OrgID:     testOrgID,
		MachineID: machine.ID,
	})
	require.NoError(t, err, "delete project grant machine")
	_, _, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		MachineID: machine.ID,
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "grant deleted machine error")
	_, _, err = store.Execution().CreateProjectMachineGrant(ctx, executionstore.CreateProjectMachineGrantInput{
		OrgID:     testOrgID,
		ProjectID: testProjectID,
		MachineID: testID("missing-project-grant-machine"),
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound, "grant missing machine error")
	var invalidMachineCount int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT count(*) FROM machines WHERE org_id = $1 AND display_name = 'Invalid Project Connection'
`, testOrgID).Scan(&invalidMachineCount), "count invalid-project machines")
	require.Equal(t, 0, invalidMachineCount, "invalid-project machine count")
}

func TestConnectBYOMachineSerializesWithScopeDeletion(t *testing.T) {
	t.Parallel()
	t.Run("connection wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		pool, store := newSeededIntegrationStore(t, ctx)
		user := mustCreateIdentityUser(t, ctx, store, "machine-connection-wins@example.com", "Machine Connection Wins")
		actor, err := executionstore.OmnaraActorParams(testOrgID, userPrincipal(user.ID))
		require.NoError(t, err, "build project deletion actor")

		controlTx := integrationdb.BeginTx(t, ctx, pool)
		require.NoError(t, dbsqlc.New(controlTx).LockResourceCreation(
			ctx,
			dbsqlc.LockResourceCreationParams{ResourceKind: "machines", Scope: testOrgID.String()},
		), "lock machine creation")

		connectDone := integrationdb.RunAsync(func() (executionstore.ConnectBYOMachineResult, error) {
			return store.Execution().ConnectBYOMachine(ctx, executionstore.ConnectBYOMachineInput{
				OrgID:       testOrgID,
				DisplayName: "Connected Before Project Deletion",
				ProjectIDs:  []uuid.UUID{testProjectID},
				TokenName:   "connection-wins",
			})
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockResourceCreation", 1)

		deleteDone := integrationdb.RunAsyncError(func() error {
			_, deleteErr := store.Organizations().DeleteProjectOnceForIntegration(ctx, testOrgID, testProjectID, actor)
			return deleteErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockProjectLifecycleExclusive", 1)
		require.NoError(t, controlTx.Commit(ctx), "release machine connection control transaction")

		connected := integrationdb.AwaitSuccess(t, connectDone, "connect machine before project deletion")
		require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project after machine connection")

		var machineActive, tokenActive bool
		var grantCount int
		require.NoError(t, pool.QueryRow(ctx, `
SELECT machine.deleted_at IS NULL AND machine.lifecycle_state = 'active',
       token.revoked_at IS NULL,
       (SELECT count(*)::integer
        FROM project_machine_grants project_grant
        WHERE project_grant.org_id = machine.org_id
          AND project_grant.project_id = $3
          AND project_grant.machine_id = machine.id)
FROM machines machine
JOIN machine_daemon_tokens token ON token.org_id = machine.org_id
  AND token.machine_id = machine.id
  AND token.id = $2
WHERE machine.org_id = $1 AND machine.id = $4
`, testOrgID, connected.DaemonToken.Record.ID, testProjectID, connected.Machine.ID).Scan(&machineActive, &tokenActive,
			&grantCount), "load connected machine after project deletion")
		require.True(t, machineActive, "connected state after project deletion")
		require.True(t, tokenActive, "connected state after project deletion")
		require.Equal(t, 0, grantCount, "connected state after project deletion")
	})

	t.Run("deletion wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		pool, store := newSeededIntegrationStore(t, ctx)
		user := mustCreateIdentityUser(t, ctx, store, "project-deletion-wins@example.com", "Project Deletion Wins")
		actor, err := executionstore.OmnaraActorParams(testOrgID, userPrincipal(user.ID))
		require.NoError(t, err, "build project deletion actor")

		controlTx := integrationdb.BeginTx(t, ctx, pool)
		_, err = controlTx.Exec(ctx, `SELECT id FROM projects WHERE org_id = $1 AND id = $2 FOR UPDATE`, testOrgID,
			testProjectID)
		require.NoError(t, err, "lock project row")

		deleteDone := integrationdb.RunAsyncError(func() error {
			_, deleteErr := store.Organizations().DeleteProjectOnceForIntegration(ctx, testOrgID, testProjectID, actor)
			return deleteErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "DeleteProject", 1)

		connectDone := integrationdb.RunAsyncError(func() error {
			_, connectErr := store.Execution().ConnectBYOMachine(ctx, executionstore.ConnectBYOMachineInput{
				OrgID:       testOrgID,
				DisplayName: "Rejected Project Connection",
				ProjectIDs:  []uuid.UUID{testProjectID},
				TokenName:   "deletion-wins",
			})
			return connectErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockProjectLifecycleShared", 1)
		require.NoError(t, controlTx.Commit(ctx), "release project deletion control transaction")

		require.NoError(t, integrationdb.Await(t, deleteDone, "project deletion"), "delete project before machine connection")
		require.ErrorIs(t, integrationdb.Await(t, connectDone, "rejected machine connection"), storeerr.ErrNotFound,
			"machine connection after project deletion error")

		var machineCount, tokenCount int
		require.NoError(t, pool.QueryRow(ctx, `
SELECT (SELECT count(*)::integer
        FROM machines
        WHERE org_id = $1 AND display_name = 'Rejected Project Connection'),
       (SELECT count(*)::integer
        FROM machine_daemon_tokens
        WHERE org_id = $1 AND name = 'deletion-wins')
`, testOrgID).Scan(&machineCount, &tokenCount), "count rejected machine connection state")
		require.Equal(t, 0, machineCount, "rejected machine connection rows")
		require.Equal(t, 0, tokenCount, "rejected machine connection rows")
	})

	t.Run("organization deletion wins", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		pool, store := newSeededIntegrationStore(t, ctx)
		owner := createSecretTestUser(t, ctx, store, "Organization Deletion Wins", "owner")

		controlTx := integrationdb.BeginTx(t, ctx, pool)
		_, err := controlTx.Exec(ctx, `SELECT id FROM orgs WHERE id = $1 FOR UPDATE`, testOrgID)
		require.NoError(t, err, "lock organization row")

		deleteDone := integrationdb.RunAsyncError(func() error {
			_, deleteErr := store.Organizations().DeleteOrganizationOnceForIntegration(ctx, testOrgID,
				userPrincipal(owner.ID))
			return deleteErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "DeleteOrganization", 1)

		connectDone := integrationdb.RunAsyncError(func() error {
			_, connectErr := store.Execution().ConnectBYOMachine(ctx, executionstore.ConnectBYOMachineInput{
				OrgID:       testOrgID,
				DisplayName: "Rejected Organization Connection",
				TokenName:   "organization-deletion-wins",
			})
			return connectErr
		})
		integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockOrganizationLifecycleShared", 1)
		require.NoError(t, controlTx.Commit(ctx), "release organization deletion control transaction")

		require.NoError(t, integrationdb.Await(t, deleteDone, "organization deletion"),
			"delete organization before machine connection")
		require.ErrorIs(t, integrationdb.Await(
			t, connectDone, "rejected organization machine connection",
		), storeerr.ErrNotFound, "machine connection after organization deletion error")

		var machineCount, tokenCount int
		require.NoError(t, pool.QueryRow(ctx, `
SELECT (SELECT count(*)::integer
        FROM machines
        WHERE org_id = $1 AND display_name = 'Rejected Organization Connection'),
       (SELECT count(*)::integer
        FROM machine_daemon_tokens
        WHERE org_id = $1 AND name = 'organization-deletion-wins')
`, testOrgID).Scan(&machineCount, &tokenCount), "count rejected organization machine connection state")
		require.Equal(t, 0, machineCount, "rejected organization machine connection rows")
		require.Equal(t, 0, tokenCount, "rejected organization machine connection rows")
	})
}
