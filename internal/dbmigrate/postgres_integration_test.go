//go:build integration

package dbmigrate_test

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/omnara-ai/omnara/internal/dbmigrate"
	"github.com/omnara-ai/omnara/internal/resourcename"
	"github.com/omnara-ai/omnara/internal/skills"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	schemamigrations "github.com/omnara-ai/omnara/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostgresMigrationsReplayIdempotently(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, db := openPostgresMigrationTestDB(t, ctx)
	require.NoError(t, applyProductionPostgresMigrations(ctx, db), "idempotent migration replay")

	var applied int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*)
		 FROM goose_db_version
		 WHERE version_id > 0 AND is_applied`).Scan(&applied))
	migrationFiles := integrationdb.MigrationFiles(t, "../../migrations")
	require.Equal(t, len(migrationFiles), applied, "applied production migrations")
}

func TestPostgresNameStoragePolicies(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, _ := openPostgresMigrationTestDB(t, ctx)
	tests := []struct {
		value string
		want  bool
	}{
		{value: "", want: false},
		{value: "Studio  54", want: true},
		{value: "Café", want: true},
		{value: "Cafe\u0301", want: false},
		{value: "研究開発 شركة برمجيات", want: true},
		{value: "🚀 Lab", want: true},
		{value: strings.Repeat("界", resourcename.MaxCodePoints), want: true},
		{value: strings.Repeat("界", resourcename.MaxCodePoints+1), want: false},
		{value: " Acme", want: false},
		{value: "Acme ", want: false},
		{value: "Acme\u00a0Labs", want: false},
		{value: "Acme\u2003Labs", want: false},
		{value: "Acme\tLabs", want: false},
		{value: "Acme\u007fLabs", want: false},
		{value: "Acme\ufffdLabs", want: false},
	}
	for _, test := range tests {
		var got bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT resource_name_storage_is_valid($1)`,
			test.value).Scan(&got), "validate resource name %q in PostgreSQL", test.value)
		assert.Equal(t, test.want, got, "PostgreSQL resource-name validity for %q", test.value)
	}

	skillNames := []string{
		"deploy",
		"deploy-api",
		"Deploy",
		"deploy_api",
		"café",
		strings.Repeat("a", skills.MaxSkillNameChars+1),
	}
	for _, name := range skillNames {
		want := skills.ValidateName(name) == nil
		var got bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT skill_name_is_valid($1)`, name).Scan(&got),
			"validate skill name %q in PostgreSQL", name)
		assert.Equal(t, want, got, "PostgreSQL skill-name validity for %q", name)
	}
}

func TestPostgresStoredOrgScopeColumnsMatchOwnershipBoundaries(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, db := openPostgresMigrationTestDB(t, ctx)
	const expected = "agent_config_definitions,agent_configs,agent_machine_bindings,agents,budgets," +
		"configured_model_revisions,configured_models,daemon_runtimes,event_webhook_deliveries," +
		"event_webhooks,hourly_machine_usage,hourly_model_costs," +
		"integrations,machine_daemon_tokens,machine_online_intervals,machine_pools,machine_usage_periods," +
		"machines,mcp_server_catalogs," +
		"model_call_contexts,model_provider_configs,org_api_keys,org_invitations,org_managed_work_admission," +
		"org_memberships,org_resource_limit_overrides,otel_export_deliveries,otel_exporters," +
		"pending_model_costs,process_actions,processes," +
		"project_machine_grants,project_machine_pool_grants,project_memberships," +
		"project_model_grants,projects,secret_grants,secret_oauth_refresh_leases," +
		"secret_versions,secrets,skill_grants,skills"
	var actual string
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT coalesce(string_agg(column_info.table_name, ',' ORDER BY column_info.table_name), '')
FROM information_schema.columns column_info
JOIN information_schema.tables table_info
  ON table_info.table_schema = column_info.table_schema
 AND table_info.table_name = column_info.table_name
WHERE column_info.table_schema = current_schema()
  AND column_info.column_name = 'org_id'
  AND table_info.table_type = 'BASE TABLE'
`).Scan(&actual))
	require.Equal(t, expected, actual, "stored org_id columns")
}

func TestPostgresStoredProjectScopeColumnsMatchOwnershipBoundaries(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, db := openPostgresMigrationTestDB(t, ctx)
	const expected = "actors,agent_config_definitions,agent_configs,agent_inputs,agent_interactions," +
		"agent_machine_bindings,agent_profile_versions," +
		"agent_profiles,agents,budgets,cron_triggers,event_webhooks,hourly_machine_usage,hourly_model_costs," +
		"integration_inbox," +
		"integration_runtime," +
		"integration_states,integration_subscriptions,integration_targets,integrations," +
		"machine_usage_periods,memory_stores,model_call_contexts,otel_exporters,pending_model_costs," +
		"process_actions,processes," +
		"project_machine_grants,project_machine_pool_grants,project_memberships,project_model_grants,tool_calls"
	var actual string
	require.NoError(t, db.QueryRowContext(ctx, `
	SELECT coalesce(string_agg(column_info.table_name, ',' ORDER BY column_info.table_name), '')
	FROM information_schema.columns column_info
	JOIN information_schema.tables table_info
	  ON table_info.table_schema = column_info.table_schema
	 AND table_info.table_name = column_info.table_name
	WHERE column_info.table_schema = current_schema()
	  AND column_info.column_name = 'project_id'
	  AND table_info.table_type = 'BASE TABLE'
	`).Scan(&actual))
	require.Equal(t, expected, actual, "stored project_id columns")
}

func TestPostgresProjectOrganizationIsImmutable(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, db := openPostgresMigrationTestDB(t, ctx)
	var originalOrgID, otherOrgID, projectID string
	for name, destination := range map[string]*string{"original": &originalOrgID, "other": &otherOrgID} {
		require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO orgs(name, created_at, updated_at)
VALUES ($1, statement_timestamp(), statement_timestamp())
RETURNING id::text
`, name).Scan(destination))
	}
	require.NoError(t, db.QueryRowContext(ctx, `
INSERT INTO projects(org_id, name, created_at, updated_at)
VALUES ($1, 'immutable-project', statement_timestamp(), statement_timestamp())
RETURNING id::text
`, originalOrgID).Scan(&projectID))
	_, err := db.ExecContext(ctx, `UPDATE projects SET org_id = $1 WHERE id = $2`, otherOrgID, projectID)
	require.Error(t, err, "project organization update succeeded")
	var retainedOrgID string
	require.NoError(t,
		db.QueryRowContext(ctx, `SELECT org_id::text FROM projects WHERE id = $1`, projectID).Scan(&retainedOrgID))
	require.Equal(t, originalOrgID, retainedOrgID, "project org_id")
}

func TestPostgresAuthoredSchemaIdentifiersStayBelowTruncationLimit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, db := openPostgresMigrationTestDB(t, ctx)
	var identifiers string
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT coalesce(string_agg(kind || ':' || owner || '.' || name, ',' ORDER BY kind, owner, name), '')
FROM (
  SELECT 'relation' AS kind, namespace.nspname AS owner, relation.relname AS name
  FROM pg_class relation
  JOIN pg_namespace namespace ON namespace.oid = relation.relnamespace
  WHERE namespace.oid = current_schema()::regnamespace
    AND NOT EXISTS (
      SELECT 1
      FROM pg_constraint constraint_info
      WHERE constraint_info.conindid = relation.oid
    )
  UNION ALL
  SELECT 'column', column_info.attrelid::regclass::text, column_info.attname
  FROM pg_attribute column_info
  WHERE column_info.attrelid IN (
    SELECT relation.oid
    FROM pg_class relation
    WHERE relation.relnamespace = current_schema()::regnamespace
  )
    AND column_info.attnum > 0
    AND NOT column_info.attisdropped
  UNION ALL
  SELECT 'trigger', trigger_info.tgrelid::regclass::text, trigger_info.tgname
  FROM pg_trigger trigger_info
  WHERE trigger_info.tgrelid IN (
    SELECT relation.oid
    FROM pg_class relation
    WHERE relation.relnamespace = current_schema()::regnamespace
  )
    AND NOT trigger_info.tgisinternal
  UNION ALL
  SELECT 'function', current_schema(), function_info.proname
  FROM pg_proc function_info
  WHERE function_info.pronamespace = current_schema()::regnamespace
  UNION ALL
  SELECT 'policy', policy_info.polrelid::regclass::text, policy_info.polname
  FROM pg_policy policy_info
  WHERE policy_info.polrelid IN (
    SELECT relation.oid
    FROM pg_class relation
    WHERE relation.relnamespace = current_schema()::regnamespace
  )
) identifiers
WHERE octet_length(name) >= 63
`).Scan(&identifiers))
	require.Equal(t, "", identifiers, "authored schema identifiers at PostgreSQL's 63-byte truncation limit")
}

func TestPostgresExplicitConstraintNamesStayBelowTruncationLimit(t *testing.T) {
	t.Parallel()
	migrationFiles, err := filepath.Glob("../../migrations/*.sql")
	require.NoError(t, err)
	constraintNamePattern := regexp.MustCompile(`(?is)\b(?:ADD\s+)?CONSTRAINT\s+("(?:[^"]|"")*"|[a-z_][a-z0-9_$]*)\s+` +
		`(?:CHECK\b|UNIQUE\b|PRIMARY\s+KEY\b|EXCLUDE\b|FOREIGN\s+KEY\b|` +
		`REFERENCES\b|NOT\s+NULL\b|NULL\b|DEFAULT\b|GENERATED\b)`)
	columnReference := `owner_id uuid CONSTRAINT owner_reference_contract REFERENCES owners(id)`
	if match := constraintNamePattern.FindStringSubmatch(
		columnReference,
	); len(match) != 2 || match[1] != "owner_reference_contract" {
		t.Fatalf("explicit constraint matcher missed column-level reference: %q", match)
	}
	for _, migrationFile := range migrationFiles {
		body, readErr := os.ReadFile(migrationFile)
		require.NoError(t, readErr)
		for _, match := range constraintNamePattern.FindAllSubmatch(body, -1) {
			name := string(match[1])
			if strings.HasPrefix(name, `"`) {
				name = strings.ReplaceAll(strings.Trim(name, `"`), `""`, `"`)
			}
			assert.Less(t, len([]byte(name)), 63,
				"explicit constraint name %q in %s reaches PostgreSQL's 63-byte truncation limit", name, migrationFile)
		}
	}
}

func TestPostgresSchemaHasNoExactDuplicateIndexes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, db := openPostgresMigrationTestDB(t, ctx)
	var duplicates string
	require.NoError(t, db.QueryRowContext(ctx, `
WITH index_info AS (
  SELECT index_catalog.indrelid,
         index_catalog.indexrelid,
         index_catalog.indisexclusion,
         access_method.amname,
         index_catalog.indnkeyatts,
         index_catalog.indnatts,
         index_catalog.indkey::text AS keys,
         index_catalog.indcollation::text AS collations,
         index_catalog.indclass::text AS classes,
         index_catalog.indoption::text AS options,
         coalesce(pg_get_expr(index_catalog.indexprs, index_catalog.indrelid), '') AS expressions,
         coalesce(pg_get_expr(index_catalog.indpred, index_catalog.indrelid), '') AS predicate
  FROM pg_index index_catalog
  JOIN pg_class index_relation ON index_relation.oid = index_catalog.indexrelid
  JOIN pg_am access_method ON access_method.oid = index_relation.relam
  WHERE index_relation.relnamespace = current_schema()::regnamespace
    AND index_catalog.indisvalid
    AND index_catalog.indisready
), duplicate_groups AS (
  SELECT indrelid,
         string_agg(indexrelid::regclass::text, '+' ORDER BY indexrelid::regclass::text) AS names
  FROM index_info
  GROUP BY indrelid, indisexclusion, amname, indnkeyatts, indnatts,
           keys, collations, classes, options, expressions, predicate
  HAVING count(*) > 1
)
SELECT coalesce(string_agg(indrelid::regclass::text || ':' || names, ',' ORDER BY indrelid::regclass::text), '')
FROM duplicate_groups
`).Scan(&duplicates))
	require.Equal(t, "", duplicates, "exact duplicate indexes")
}

func TestPostgresUniqueConstraintsDoNotRedundantlySupersetPrimaryKeys(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, db := openPostgresMigrationTestDB(t, ctx)
	var redundant string
	require.NoError(t, db.QueryRowContext(ctx, `
WITH primary_keys AS (
  SELECT primary_key.conrelid, primary_key.conkey
  FROM pg_constraint primary_key
  WHERE primary_key.connamespace = current_schema()::regnamespace
    AND primary_key.contype = 'p'
), redundant_unique_constraints AS (
  SELECT unique_constraint.conrelid,
         unique_constraint.conname
  FROM pg_constraint unique_constraint
  JOIN primary_keys
    ON primary_keys.conrelid = unique_constraint.conrelid
  WHERE unique_constraint.connamespace = current_schema()::regnamespace
    AND unique_constraint.contype = 'u'
    AND unique_constraint.conkey @> primary_keys.conkey
    AND cardinality(unique_constraint.conkey) > cardinality(primary_keys.conkey)
    AND NOT EXISTS (
      SELECT 1
      FROM pg_constraint foreign_key
      WHERE foreign_key.contype = 'f'
        AND foreign_key.confrelid = unique_constraint.conrelid
        AND foreign_key.confkey = unique_constraint.conkey
    )
)
SELECT coalesce(string_agg(
  conrelid::regclass::text || '.' || conname, ','
  ORDER BY conrelid::regclass::text, conname
), '')
FROM redundant_unique_constraints
`).Scan(&redundant))
	require.Equal(t, "", redundant,
		"unique constraints redundantly contain primary keys without a referencing foreign key")
}

const mutatingForeignKeysWithoutSupportingIndexesQuery = `
WITH mutating_foreign_keys AS (
  SELECT constraint_info.conrelid,
         constraint_info.conname,
         constraint_info.conkey,
         CASE count(*) FILTER (WHERE NOT child_column.attnotnull)
           WHEN 0 THEN NULL
           WHEN 1 THEN string_agg(format('(%I IS NOT NULL)', child_column.attname), '')
             FILTER (WHERE NOT child_column.attnotnull)
           ELSE '(' || string_agg(
             format('(%I IS NOT NULL)', child_column.attname),
             ' AND ' ORDER BY foreign_key_column.ordinal
           ) FILTER (WHERE NOT child_column.attnotnull) || ')'
         END AS nullable_key_predicate
  FROM pg_constraint constraint_info
  CROSS JOIN LATERAL unnest(constraint_info.conkey) WITH ORDINALITY
    AS foreign_key_column(attnum, ordinal)
  JOIN pg_attribute child_column
    ON child_column.attrelid = constraint_info.conrelid
   AND child_column.attnum = foreign_key_column.attnum
  WHERE constraint_info.connamespace = current_schema()::regnamespace
    AND constraint_info.contype = 'f'
    AND constraint_info.confdeltype IN ('c', 'n', 'd')
  GROUP BY constraint_info.conrelid, constraint_info.conname, constraint_info.conkey
), unsupported_foreign_keys AS (
  SELECT foreign_key.conrelid,
         foreign_key.conname
  FROM mutating_foreign_keys foreign_key
  WHERE NOT EXISTS (
    SELECT 1
    FROM pg_index index_info
    WHERE index_info.indrelid = foreign_key.conrelid
      AND index_info.indisvalid
      AND index_info.indisready
      AND index_info.indnkeyatts >= cardinality(foreign_key.conkey)
      AND (
        SELECT array_agg(index_column.attnum ORDER BY index_column.attnum)
        FROM unnest(index_info.indkey) WITH ORDINALITY index_column(attnum, ordinal)
        WHERE index_column.ordinal <= cardinality(foreign_key.conkey)
      ) = (
          SELECT array_agg(foreign_key_column.attnum ORDER BY foreign_key_column.attnum)
          FROM unnest(foreign_key.conkey) foreign_key_column(attnum)
        )
      AND (
        index_info.indpred IS NULL
        OR (
          foreign_key.nullable_key_predicate IS NOT NULL
          AND pg_get_expr(index_info.indpred, index_info.indrelid) =
            foreign_key.nullable_key_predicate
        )
      )
  )
)
SELECT coalesce(string_agg(
  conrelid::regclass::text || '.' || conname, ','
  ORDER BY conrelid::regclass::text, conname
), '')
FROM unsupported_foreign_keys
`

func TestPostgresMutatingForeignKeysHaveSupportingIndexes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, db := openPostgresMigrationTestDB(t, ctx)
	unsupported := mutatingForeignKeysWithoutSupportingIndexes(t, ctx, db)
	require.Equal(t, "", unsupported, "mutating foreign keys without full-key indexes")
}

func TestPostgresMutatingForeignKeyIndexesRejectIncompletePredicates(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, db := openPostgresMigrationTestDB(t, ctx)
	_, err := db.ExecContext(ctx, `
DROP INDEX user_auth_tokens_email_idx;
CREATE INDEX user_auth_tokens_incomplete_email_idx
    ON user_auth_tokens(user_id, user_email_id)
    WHERE consumed_at IS NULL;
`)
	require.NoError(t, err)
	unsupported := mutatingForeignKeysWithoutSupportingIndexes(t, ctx, db)
	require.Contains(t, unsupported, "user_auth_tokens.",
		"incomplete partial index unexpectedly supported user-auth-token cascade: %s", unsupported)
}

func mutatingForeignKeysWithoutSupportingIndexes(
	t *testing.T,
	ctx context.Context,
	db *sql.DB,
) string {
	t.Helper()
	var unsupported string
	require.NoError(t, db.QueryRowContext(ctx, mutatingForeignKeysWithoutSupportingIndexesQuery).Scan(&unsupported))
	return unsupported
}

func TestOpenPostgresAppliesSessionDefaultsToEveryConnection(t *testing.T) {
	t.Parallel()
	databaseURL := testDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	db, err := dbmigrate.OpenPostgres(ctx, databaseURL)
	require.NoError(t, err, "open migration database")
	defer func() { _ = db.Close() }()

	connections := make([]*sql.Conn, 0, 3)
	defer func() {
		for _, conn := range connections {
			_ = conn.Close()
		}
	}()
	for range 3 {
		conn, err := db.Conn(ctx)
		require.NoError(t, err, "acquire migration connection")
		connections = append(connections, conn)
		var applicationName, lockTimeout, statementTimeout string
		require.NoError(t, conn.QueryRowContext(ctx, `
SELECT current_setting('application_name'),
       current_setting('lock_timeout'),
       current_setting('statement_timeout')
`).Scan(&applicationName, &lockTimeout, &statementTimeout), "read migration session settings")
		if applicationName != "omnara-migrate" || lockTimeout != "30s" || statementTimeout != "15min" {
			t.Fatalf("migration session settings = (%q, %q, %q)", applicationName, lockTimeout, statementTimeout)
		}
	}
}

func TestMigrationLockTimeoutScope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, override, transactional, session string }{
		{"default", "", "3s", "30s"},
		{"explicit", "7s", "7s", "7s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := integrationdb.OpenUnmigratedPool(t, ctx)
			u, err := url.Parse(generatedDatabaseURL(t, pool))
			require.NoError(t, err)
			if tc.override != "" {
				q := u.Query()
				q.Set("lock_timeout", tc.override)
				u.RawQuery = q.Encode()
			}
			const init = "-- +goose Up\nCREATE TABLE settings (id int GENERATED ALWAYS AS IDENTITY, val text);\n"
			const record = "INSERT INTO settings (val) VALUES (current_setting('lock_timeout'));"
			files := fstest.MapFS{
				"000001_tx.sql":    {Data: []byte(init + record)},
				"000002_no_tx.sql": {Data: []byte("-- +goose NO TRANSACTION\n-- +goose Up\n" + record)},
			}
			txMigration := goose.NewGoMigration(3, &goose.GoFunc{RunTx: func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, record)
				return err
			}}, nil)
			dbMigration := goose.NewGoMigration(4, &goose.GoFunc{RunDB: func(ctx context.Context, db *sql.DB) error {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if _, err := tx.ExecContext(ctx, record); err != nil {
					return err
				}
				return tx.Commit()
			}}, nil)
			require.NoError(t, dbmigrate.RunPostgres(ctx, u.String(), files, 10*time.Second, txMigration, dbMigration))
			var settings []string
			require.NoError(t, pool.QueryRow(ctx, "SELECT array_agg(val ORDER BY id) FROM settings").Scan(&settings))
			require.Equal(t, []string{tc.transactional, tc.session, tc.transactional, tc.session}, settings)
		})
	}
}

func TestMigrationLockRetries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, header, statement, code string
		attempts, effects             int
		backoffDeadline               time.Duration
	}{
		{"recovers per version", "", "SELECT pg_advisory_xact_lock(42) WHERE currval('attempts') % 2 = 1;", "", 6, 3, 0},
		{"exhausted", "", "SELECT pg_advisory_xact_lock(42);", "55P03", 3, 0, 0},
		{"deadline during backoff", "", "SELECT pg_advisory_xact_lock(42);", "55P03", 1, 0, 2 * time.Second},
		{"nontransactional", "-- +goose NO TRANSACTION\n", "SELECT pg_advisory_xact_lock(42);", "55P03", 1, 1, 0},
		{"unrelated error", "", "SELECT 1 / 0;", "22012", 1, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			pool := integrationdb.OpenUnmigratedPool(t, ctx)
			holder, err := pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = holder.Rollback(ctx) }()
			_, err = holder.Exec(ctx, "SELECT pg_advisory_xact_lock(42)")
			require.NoError(t, err)
			work := &fstest.MapFile{Data: []byte(tc.header + "-- +goose Up\n" +
				"INSERT INTO effects VALUES (nextval('attempts'));\n" + tc.statement + "\n")}
			files := fstest.MapFS{
				"000001_base.sql": {Data: []byte("-- +goose Up\nCREATE SEQUENCE attempts;\nCREATE TABLE effects (n bigint);\n")},
				"000002_work.sql": work,
				"000003_work.sql": work,
				"000004_work.sql": work,
			}
			u, err := url.Parse(generatedDatabaseURL(t, pool))
			require.NoError(t, err)
			q := u.Query()
			q.Set("lock_timeout", "50ms")
			u.RawQuery = q.Encode()
			err = dbmigrate.RunPostgres(ctx, u.String(), files, cmp.Or(tc.backoffDeadline, 30*time.Second))
			if tc.backoffDeadline != 0 {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				var failed *goose.PartialError
				require.ErrorAs(t, err, &failed)
				require.Equal(t, int64(2), failed.Failed.Source.Version)
			}
			if tc.code == "" {
				require.NoError(t, err)
			} else {
				var pgErr *pgconn.PgError
				require.ErrorAs(t, err, &pgErr)
				require.Equal(t, tc.code, pgErr.Code)
			}
			var attempts, effects int
			require.NoError(t, pool.QueryRow(ctx,
				"SELECT last_value, (SELECT count(*) FROM effects) FROM attempts").Scan(&attempts, &effects))
			require.Equal(t, tc.attempts, attempts)
			require.Equal(t, tc.effects, effects)
		})
	}
}

func TestRunPostgresHonorsWholeRunTimeout(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := integrationdb.OpenUnmigratedPool(t, ctx)
	databaseURL := generatedDatabaseURL(t, pool)

	slow := fstest.MapFS{
		"000001_slow.sql": {Data: []byte(`-- +goose Up
CREATE TABLE slow_probe(id bigint PRIMARY KEY);
SELECT pg_sleep(10);
`)},
	}
	started := time.Now()
	err := dbmigrate.RunPostgres(ctx, databaseURL, slow, 200*time.Millisecond)
	require.ErrorIs(t, err, context.DeadlineExceeded, "bounded migration error = %v, want deadline exceeded", err)
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("bounded migration returned after %s", elapsed)
	}

	var tableExists bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('slow_probe') IS NOT NULL`).Scan(&tableExists))
	require.False(t, tableExists, "timed-out migration left schema changes behind")
}

func TestPostgresMigrationsUseConfiguredPgTrgmSchema(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := integrationdb.OpenUnmigratedPool(t, ctx)
	for _, statement := range []string{
		`DROP EXTENSION IF EXISTS pg_trgm`,
		`CREATE SCHEMA extensions`,
		`CREATE EXTENSION pg_trgm WITH SCHEMA extensions`,
		`CREATE SCHEMA agents`,
	} {
		_, err := pool.Exec(ctx, statement)
		require.NoError(t, err)
	}

	config := pool.Config().ConnConfig.Copy()
	config.RuntimeParams["search_path"] = "agents,extensions"
	db := stdlib.OpenDB(*config)
	defer func() { _ = db.Close() }()
	require.NoError(t, applyProductionPostgresMigrations(ctx, db), "migrate with configured pg_trgm schema")

	var extensionSchema string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT namespace.nspname
		 FROM pg_catalog.pg_extension AS extension
		 JOIN pg_catalog.pg_namespace AS namespace
		   ON namespace.oid = extension.extnamespace
		 WHERE extension.extname = 'pg_trgm'`).Scan(&extensionSchema))
	require.Equal(t, "extensions", extensionSchema, "pg_trgm schema")

	var indexes int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*)
		 FROM pg_catalog.pg_indexes
		 WHERE schemaname = 'agents'
		   AND indexname IN (
		       'projects_name_trgm_idx',
		       'secrets_name_trgm_idx',
		       'agent_profiles_name_trgm_idx',
		       'agents_name_trgm_idx',
		       'machines_display_name_trgm_idx',
		       'skills_name_trgm_idx'
		   )`).Scan(&indexes))
	require.Equal(t, 6, indexes, "trigram indexes in product schema")
}

func TestPostgresMigrationsInstallPgTrgmInProductSchema(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := integrationdb.OpenUnmigratedPool(t, ctx)
	for _, statement := range []string{
		`DROP EXTENSION IF EXISTS pg_trgm`,
		`DROP SCHEMA public CASCADE`,
		`CREATE SCHEMA agents`,
	} {
		_, err := pool.Exec(ctx, statement)
		require.NoError(t, err)
	}

	config := pool.Config().ConnConfig.Copy()
	config.RuntimeParams["search_path"] = "agents"
	db := stdlib.OpenDB(*config)
	defer func() { _ = db.Close() }()
	require.NoError(t, applyProductionPostgresMigrations(ctx, db), "migrate without public schema")

	var extensionSchema string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT namespace.nspname
		 FROM pg_catalog.pg_extension AS extension
		 JOIN pg_catalog.pg_namespace AS namespace
		   ON namespace.oid = extension.extnamespace
		 WHERE extension.extname = 'pg_trgm'`).Scan(&extensionSchema))
	require.Equal(t, "agents", extensionSchema, "pg_trgm schema")
	conn, err := db.Conn(ctx)
	require.NoError(t, err, "open empty-search-path connection")
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(ctx, `SET search_path TO ''`)
	require.NoError(t, err, "clear search path")
	_, err = conn.ExecContext(ctx, `INSERT INTO agents.orgs(name, created_at, updated_at)
		 VALUES ('Qualified Organization', now(), now())`)
	require.NoError(t, err, "insert through qualified table with empty search path")
}

func TestPostgresMigrationFailureRollsBack(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, db := openPostgresMigrationTestDB(t, ctx)
	nextVersion := currentPostgresMigrationVersion(t, ctx, db) + 1
	failing := fstest.MapFS{
		fmt.Sprintf("%06d_failing.sql", nextVersion): {
			Data: []byte(`-- +goose Up
CREATE TABLE migration_transaction_probe(id bigint PRIMARY KEY);
SELECT missing_migration_function();
`),
		},
	}
	require.Error(t, dbmigrate.ApplyPostgres(ctx, db, failing), "failing migration unexpectedly succeeded")

	var probeExists bool
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT to_regclass('public.migration_transaction_probe') IS NOT NULL`).Scan(&probeExists))
	require.False(t, probeExists, "failed migration left its schema change behind")
}

func TestPostgresMigrationsSerializeConcurrentRunners(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, db := openPostgresMigrationTestDB(t, ctx)
	nextVersion := currentPostgresMigrationVersion(t, ctx, db) + 1
	locked := fstest.MapFS{
		fmt.Sprintf("%06d_locked.sql", nextVersion): {
			Data: []byte(`-- +goose Up
SELECT pg_sleep(0.2);
CREATE TABLE migration_lock_probe(id bigint PRIMARY KEY);
`),
		},
	}
	start := make(chan struct{})
	errs := make(chan error, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for range 2 {
		go func() {
			ready.Done()
			<-start
			errs <- dbmigrate.ApplyPostgres(ctx, db, locked)
		}()
	}
	ready.Wait()
	close(start)
	for range 2 {
		require.NoError(t, <-errs, "concurrent migration")
	}

	var applied int
	require.NoError(t, db.QueryRowContext(
		ctx,
		`SELECT count(*)
		 FROM goose_db_version
		 WHERE version_id = $1 AND is_applied`,
		nextVersion,
	).Scan(&applied))
	require.Equal(t, 1, applied, "concurrent migration records")
}

func TestPostgresRejectsNewerDatabaseVersion(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, db := openPostgresMigrationTestDB(t, ctx)
	newerVersion := currentPostgresMigrationVersion(t, ctx, db) + 1
	if _, err := db.ExecContext(
		ctx,
		`INSERT INTO goose_db_version(version_id, is_applied)
		 VALUES($1, true)`,
		newerVersion,
	); err != nil {
		t.Fatal(err)
	}
	err := applyProductionPostgresMigrations(ctx, db)
	require.Error(t, err, "newer database migration error")
	require.Contains(t, err.Error(), "newer than binary target", "newer database migration error")
}

func TestPostgresOlderMigratorSeesConcurrentNewerVersion(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, db := openPostgresMigrationTestDB(t, ctx)
	nextVersion := currentPostgresMigrationVersion(t, ctx, db) + 1
	newerVersion := nextVersion + 1
	nextMigration := []byte(`-- +goose Up
SELECT pg_sleep(1) /* omnara_concurrent_migration_probe */;
CREATE TABLE concurrent_migration_next(id bigint PRIMARY KEY);
`)
	older := fstest.MapFS{fmt.Sprintf("%06d_concurrent.sql", nextVersion): {Data: nextMigration}}
	newer := fstest.MapFS{
		fmt.Sprintf("%06d_concurrent.sql", nextVersion): {Data: nextMigration},
		fmt.Sprintf("%06d_newer.sql", newerVersion): {
			Data: []byte(`-- +goose Up
CREATE TABLE concurrent_migration_newer(id bigint PRIMARY KEY);
`),
		},
	}

	newerErr := make(chan error, 1)
	go func() {
		newerErr <- dbmigrate.ApplyPostgres(ctx, db, newer)
	}()

	for {
		var active bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE datname = current_database()
				  AND pid <> pg_backend_pid()
				  AND state = 'active'
				  AND query LIKE '%omnara_concurrent_migration_probe%'
			)`).Scan(&active))
		if active {
			break
		}
		select {
		case err := <-newerErr:
			t.Fatalf("newer migrator finished before concurrency probe: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}

	err := dbmigrate.ApplyPostgres(ctx, db, older)
	require.Error(t, err, "older concurrent migrator error")
	require.Contains(t, err.Error(), "newer than binary target", "older concurrent migrator error")
	require.NoError(t, <-newerErr, "newer concurrent migrator")
}

func openPostgresMigrationTestDB(
	t *testing.T,
	ctx context.Context,
) (*pgxpool.Pool, *sql.DB) {
	t.Helper()
	pool := integrationdb.OpenMigratedPool(t, ctx, "../../migrations")
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	return pool, db
}

func applyProductionPostgresMigrations(ctx context.Context, db *sql.DB) error {
	return dbmigrate.ApplyPostgres(ctx, db, os.DirFS("../../migrations"), schemamigrations.GoMigrations()...)
}

func applyProductionPostgresMigrationsThrough(
	t *testing.T,
	ctx context.Context,
	db *sql.DB,
	maximum int64,
) error {
	t.Helper()
	files := integrationdb.MigrationFiles(t, "../../migrations")
	return applyPostgresFilesThrough(t, ctx, db, files, maximum)
}

func applyPostgresFilesThrough(
	t *testing.T, ctx context.Context, db *sql.DB, files []string, maximum int64,
) error {
	t.Helper()
	goMigrations := schemamigrations.GoMigrations()
	selectedGoMigrations := goMigrations[:0]
	for _, migration := range goMigrations {
		if migration.Version <= maximum {
			selectedGoMigrations = append(selectedGoMigrations, migration)
		}
	}
	return dbmigrate.ApplyPostgres(ctx, db, migrationFilesThrough(t, files, maximum), selectedGoMigrations...)
}

func currentPostgresMigrationVersion(t *testing.T, ctx context.Context, db *sql.DB) int64 {
	t.Helper()
	var version int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT coalesce(max(version_id), 0)
		 FROM goose_db_version
		 WHERE is_applied`).Scan(&version))
	return version
}

func migrationFilesThrough(t *testing.T, files []string, maximum int64) fstest.MapFS {
	t.Helper()
	migrations := make(fstest.MapFS)
	for i, path := range files {
		if int64(i+1) > maximum {
			break
		}
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		migrations[filepath.Base(path)] = &fstest.MapFile{Data: data}
	}
	return migrations
}

func testDatabaseURL(t *testing.T) string {
	t.Helper()
	databaseURL := os.Getenv("OMNARA_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("OMNARA_TEST_DATABASE_URL is not set")
	}
	integrationdb.AssertTestDatabaseURL(t, databaseURL)
	return databaseURL
}

func generatedDatabaseURL(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	parsed, err := url.Parse(testDatabaseURL(t))
	require.NoError(t, err)
	if parsed.Scheme != "postgres" && parsed.Scheme != "postgresql" {
		t.Skip("whole-run URL test requires a PostgreSQL URL connection string")
	}
	parsed.Path = "/" + pool.Config().ConnConfig.Database
	return parsed.String()
}
