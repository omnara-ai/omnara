//go:build integration

package dbmigrate_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestOrgMemberAssistantMigration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool := integrationdb.OpenUnmigratedPool(t, ctx)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, 83))

	orgID, userID, claim := uuid.New(), uuid.New(), uuid.New()
	var seed pgx.Batch
	seed.Queue(`INSERT INTO users(id, display_name, created_at, updated_at)
		VALUES ($1, 'Owner', now(), now())`, userID)
	seed.Queue(`INSERT INTO orgs(id, name, idempotency_key, created_at, updated_at)
		VALUES ($1, 'Test Org', 'test-org', now(), now())`, orgID)
	seed.Queue(`INSERT INTO org_memberships(org_id,user_id,role,created_at)
		VALUES($1,$2,'owner',now())`, orgID, userID)
	seed.Queue(`INSERT INTO default_model_provider_provisioning_jobs(
		organization_id,creator_user_id,attempt_count,claim_token,claim_expires_at)
		VALUES($1,$2,2,$3,now() + interval '1 hour')`, orgID, userID, claim)
	require.NoError(t, pool.SendBatch(ctx, &seed).Close())

	require.NoError(t, applyProductionPostgresMigrationsThrough(t, ctx, db, 85))
	var unselected, needsProvider, setupPending bool
	var attempts int
	var activeClaim uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT
		m.omnara_assistant_agent_id IS NULL, j.installed_provider_id IS NULL, j.assistant_setup_pending,
		j.attempt_count, j.claim_token
		FROM org_memberships m
		JOIN default_model_provider_provisioning_jobs j ON j.organization_id=m.org_id AND j.creator_user_id=m.user_id
		WHERE m.org_id=$1 AND m.user_id=$2`, orgID, userID).
		Scan(&unselected, &needsProvider, &setupPending, &attempts, &activeClaim))
	require.True(t, unselected)
	require.True(t, needsProvider)
	require.True(t, setupPending)
	require.Equal(t, 2, attempts)
	require.Equal(t, claim, activeClaim)

	var validIndexes, validatedConstraints int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM pg_index
		WHERE indexrelid IN ('agents_assistant_idx'::regclass, 'org_memberships_assistant_idx'::regclass,
			'agent_inputs_content_actor_idx'::regclass, 'tool_calls_custom_expiry_idx'::regclass)
			AND indisvalid AND indisready`).Scan(&validIndexes))
	require.Equal(t, 4, validIndexes)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE convalidated AND
		((conrelid = 'org_memberships'::regclass AND conname IN
		('org_memberships_assistant_agent_fk', 'org_memberships_assistant_user_check')) OR
		 (conrelid = 'tool_calls'::regclass AND conname IN ('tool_calls_timeout_shape', 'tool_calls_expiry_shape')))
	`).Scan(&validatedConstraints))
	require.Equal(t, 4, validatedConstraints)
}
