//go:build integration && upgrade

package dbmigrate_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	schemamigrations "github.com/omnara-ai/omnara/migrations"
	"github.com/stretchr/testify/require"
)

func testTransientBreakage(t *testing.T) {
	files := integrationdb.MigrationFiles(t, "testdata/rolling-upgrade/migrations")
	queries := []integrationdb.SQLCQuery{
		{Name: "ReadLegacyValue", SQL: "SELECT legacy_value FROM records WHERE id = $1"},
	}
	err := checkReleasedSQL(t, queries, files, 1)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "42703", pgErr.Code)
	require.ErrorContains(t, err, "000002_drop.sql")
	require.ErrorContains(t, err, "ReadLegacyValue")
	require.NoError(t, checkReleasedSQL(t, queries, files, len(files)), "restored schema")
}

func testInvalidUpgradePlans(t *testing.T) {
	ctx := t.Context()
	pool := integrationdb.OpenUnmigratedPool(t, ctx)
	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	_, err = pool.Exec(ctx, `
CREATE TABLE records (id bigint PRIMARY KEY, value text);
CREATE FUNCTION lookup(uuid) RETURNS text LANGUAGE sql AS $$ SELECT $1::text $$`)
	require.NoError(t, err)
	checks, _ := prepareUpgradeChecks(t, conn.Conn(), []integrationdb.SQLCQuery{
		{Name: "ReadValue", SQL: "SELECT value FROM records WHERE id = $1"},
		{Name: "InsertRecord", SQL: "INSERT INTO records (id) VALUES ($1) ON CONFLICT (id) DO NOTHING"},
		{Name: "Lookup", SQL: "SELECT lookup($1)"},
	})
	for _, check := range checks {
		_, err = conn.Exec(ctx, check)
		require.NoError(t, err)
	}
	_, err = pool.Exec(ctx, `
ALTER TABLE records ALTER COLUMN value TYPE varchar(100), DROP CONSTRAINT records_pkey;
CREATE FUNCTION lookup(bigint) RETURNS text LANGUAGE sql AS $$ SELECT $1::text $$`)
	require.NoError(t, err)
	for i, wantCode := range []string{"0A000", "42P10", "42725"} {
		_, err = conn.Exec(ctx, checks[i])
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr, checks[i])
		require.Equal(t, wantCode, pgErr.Code, checks[i])
	}
}

func upgradeSchemaFixture(t *testing.T) *pgx.Conn {
	t.Helper()
	pool := integrationdb.OpenUnmigratedPool(t, t.Context())
	conn, err := pool.Acquire(t.Context())
	require.NoError(t, err)
	t.Cleanup(conn.Release)
	return conn.Conn()
}

func testRequiredUpgradeColumns(t *testing.T) {
	ctx := t.Context()
	conn := upgradeSchemaFixture(t)
	exec := func(statement string) {
		t.Helper()
		_, err := conn.Exec(ctx, statement)
		require.NoError(t, err)
	}
	exec("CREATE TABLE records (id bigint PRIMARY KEY, existing text)")
	released := readUpgradeSchema(t, conn)
	exec(`
CREATE TABLE new_records (value text NOT NULL);
ALTER TABLE records
    ALTER COLUMN existing SET NOT NULL,
    ADD COLUMN optional text,
    ADD COLUMN enabled boolean NOT NULL DEFAULT false,
    ADD COLUMN sequence_id bigint GENERATED ALWAYS AS IDENTITY,
    ADD COLUMN computed bigint GENERATED ALWAYS AS (id + 1) STORED NOT NULL`)
	expanded := readUpgradeSchema(t, conn)
	_, err := checkReleasedWrites(t, nil, released.changedWriteChecks(released, expanded, "expand"))
	require.NoError(t, err)

	exec("ALTER TABLE records ALTER COLUMN optional SET NOT NULL, ALTER COLUMN enabled DROP DEFAULT")
	contracted := readUpgradeSchema(t, conn)
	changes := expanded.changedWriteChecks(released, contracted, "contract")
	require.Len(t, changes, 2)
	require.ElementsMatch(t, []string{"enabled", "optional"}, append(changes[0].New, changes[1].New...))
	_, err = checkReleasedWrites(t, nil, changes)
	require.ErrorContains(t, err, "omitting new columns")
	_, err = checkReleasedWrites(t, nil, expanded.changedWriteChecks(expanded, contracted, "contract"))
	require.NoError(t, err)

	exec("ALTER TABLE records RENAME COLUMN existing TO renamed")
	renamed := readUpgradeSchema(t, conn)
	changes = contracted.changedWriteChecks(contracted, renamed, "rename")
	require.Len(t, changes, 1)
	require.Empty(t, changes[0].New)

	exec("ALTER TABLE records ADD COLUMN existing text NOT NULL")
	reused := readUpgradeSchema(t, conn)
	changes = renamed.changedWriteChecks(contracted, reused, "reuse")
	require.Len(t, changes, 1)
	require.Equal(t, []string{"existing"}, changes[0].New)

	exec("DROP TABLE records; CREATE TABLE records (id bigint PRIMARY KEY, fresh text NOT NULL)")
	changes = reused.changedWriteChecks(contracted, readUpgradeSchema(t, conn), "replace")
	require.Len(t, changes, 2)
	require.ElementsMatch(t, []string{"fresh"}, append(changes[0].New, changes[1].New...))
}

func testUpgradeCheckConstraints(t *testing.T) {
	ctx := t.Context()
	conn := upgradeSchemaFixture(t)
	exec := func(sql string) {
		t.Helper()
		_, err := conn.Exec(ctx, sql)
		require.NoError(t, err)
	}
	exec("CREATE TABLE records (id bigint PRIMARY KEY)")
	released := readUpgradeSchema(t, conn)
	check := func() error {
		t.Helper()
		changes := released.changedWriteChecks(released, readUpgradeSchema(t, conn), "add checks")
		_, err := checkReleasedWrites(t, nil, changes)
		return err
	}
	exec(`ALTER TABLE records
  ADD COLUMN channel text DEFAULT 'web',
  ADD COLUMN derived bigint GENERATED ALWAYS AS (id + 1) STORED CHECK (derived IS NOT NULL),
  ADD CONSTRAINT needs_channel CHECK (id > 0 AND channel IS NOT NULL) NOT VALID`)
	require.NoError(t, check())
	exec("INSERT INTO records (id) VALUES (1)")
	exec("ALTER TABLE records ALTER COLUMN channel DROP DEFAULT")
	exec("ALTER TABLE records RENAME TO renamed")
	require.ErrorContains(t, check(), "renamed.needs_channel")
	_, err := conn.Exec(ctx, "INSERT INTO renamed (id) VALUES (2)")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)
	exec("ALTER TABLE renamed DROP CONSTRAINT needs_channel")
	exec("ALTER TABLE renamed ADD CHECK (channel IS NOT NULL OR id > 0)")
	require.NoError(t, check())
	exec("INSERT INTO renamed (id) VALUES (2)")
}

func testReleasedWrites(t *testing.T) {
	dir := t.TempDir()
	for i, sql := range []string{
		"CREATE TABLE records (id bigint PRIMARY KEY, retryable boolean NOT NULL DEFAULT false)",
		"ALTER TABLE records ALTER COLUMN retryable DROP DEFAULT",
		"ALTER TABLE records ALTER COLUMN retryable SET DEFAULT false",
	} {
		path := filepath.Join(dir, fmt.Sprintf("%06d_retry.sql", i+1))
		require.NoError(t, os.WriteFile(path, []byte("-- +goose Up\n"+sql+";\n"), 0o600))
	}
	files := integrationdb.MigrationFiles(t, dir)
	queries := []integrationdb.SQLCQuery{{Name: "CreateRecord", SQL: "INSERT INTO records (id) VALUES ($1)"}}
	err := checkReleasedSQL(t, queries, files, 1)
	require.ErrorContains(t, err, "000002_retry.sql")
	require.ErrorContains(t, err, "CreateRecord")
	require.ErrorContains(t, err, "would violate records.")
	require.ErrorContains(t, err, "retryable")
	queries[0].SQL = "INSERT INTO records (id, retryable) VALUES ($1, $2)"
	require.NoError(t, checkReleasedSQL(t, queries, files, 1))

	conn := upgradeSchemaFixture(t)
	_, err = conn.Exec(t.Context(), "CREATE TABLE leases (id int CHECK (id >= 0), owner uuid, token uuid)")
	require.NoError(t, err)
	base := readUpgradeSchema(t, conn)
	_, err = conn.Exec(t.Context(), `
CREATE FUNCTION validate_lease() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.id < 0 THEN RAISE EXCEPTION 'invalid lease'; END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER validate_lease BEFORE INSERT ON leases FOR EACH ROW EXECUTE FUNCTION validate_lease();
CREATE FUNCTION fill_owner() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN NEW.owner := coalesce(NEW.owner, uuidv7()); RETURN NEW; END $$;
CREATE TRIGGER fill_owner BEFORE INSERT ON leases FOR EACH ROW WHEN (NEW.id = 1) EXECUTE FUNCTION fill_owner();
CREATE TRIGGER reset_owner BEFORE UPDATE OF id ON leases FOR EACH ROW EXECUTE FUNCTION fill_owner();
ALTER TABLE leases ALTER COLUMN owner SET NOT NULL, ADD CONSTRAINT needs_token CHECK (token IS NOT NULL) NOT VALID`)
	require.NoError(t, err)
	withTrigger := readUpgradeSchema(t, conn)
	changes := base.changedWriteChecks(base, withTrigger, "leases.sql")
	acquire := integrationdb.SQLCQuery{Name: "Acquire", SQL: "INSERT INTO leases (id, token) VALUES ($1, uuidv7())"}
	reset := integrationdb.SQLCQuery{Name: "Reset", SQL: "UPDATE leases SET id = DEFAULT, owner = NULL WHERE id = $1"}
	_, err = checkReleasedWrites(t, []integrationdb.SQLCQuery{acquire}, changes)
	require.ErrorContains(t, err, "Acquire (INSERT) would violate leases.")
	_, err = checkReleasedWrites(t, []integrationdb.SQLCQuery{reset}, changes)
	require.ErrorContains(t, err, "Reset (UPDATE) would violate leases.")

	_, err = conn.Exec(t.Context(), acquire.SQL, 1)
	require.NoError(t, err)
	_, err = conn.Exec(t.Context(), acquire.SQL, 2)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23502", pgErr.Code)
	require.Equal(t, "owner", pgErr.ColumnName)

	queries = []integrationdb.SQLCQuery{{Name: "Renew", SQL: "UPDATE leases SET token = $1 WHERE id = $2"}}
	warnings, err := checkReleasedWrites(t, queries, changes)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "needs_token")

	_, err = conn.Exec(t.Context(), `CREATE OR REPLACE FUNCTION fill_owner() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RETURN NEW; END $$`)
	require.NoError(t, err)
	edited := readUpgradeSchema(t, conn)
	warnings, err = withTrigger.compareTables(edited, withTrigger, nil)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "BEFORE")
	changes = withTrigger.changedWriteChecks(withTrigger, edited, "edit_function.sql")
	touch := integrationdb.SQLCQuery{Name: "Touch", SQL: "UPDATE leases SET id=1"}
	warnings, err = checkReleasedWrites(t, []integrationdb.SQLCQuery{touch}, changes)
	require.NoError(t, err)
	require.Empty(t, warnings)
	_, err = checkReleasedWrites(t, []integrationdb.SQLCQuery{acquire}, changes)
	require.ErrorContains(t, err, "edit_function.sql")

	_, err = conn.Exec(t.Context(), "DROP TRIGGER reset_owner ON leases")
	require.NoError(t, err)
	insertOnly := readUpgradeSchema(t, conn)
	changes = edited.changedWriteChecks(withTrigger, insertOnly, "drop_update_trigger.sql")
	_, err = checkReleasedWrites(t, []integrationdb.SQLCQuery{reset}, changes)
	require.ErrorContains(t, err, "drop_update_trigger.sql")
	require.ErrorContains(t, err, "Reset (UPDATE) would violate leases.")

	_, err = conn.Exec(t.Context(), "DROP TRIGGER fill_owner ON leases")
	require.NoError(t, err)
	changes = insertOnly.changedWriteChecks(withTrigger, readUpgradeSchema(t, conn), "drop_insert_trigger.sql")
	_, err = checkReleasedWrites(t, []integrationdb.SQLCQuery{acquire}, changes)
	require.ErrorContains(t, err, "drop_insert_trigger.sql")
	require.ErrorContains(t, err, "Acquire (INSERT) would violate leases.")
}

func testUpgradeStorage(t *testing.T) {
	ctx := t.Context()
	conn := upgradeSchemaFixture(t)
	apply := func(statement string) upgradeSchema {
		t.Helper()
		_, err := conn.Exec(ctx, statement)
		require.NoError(t, err)
		return readUpgradeSchema(t, conn)
	}
	base := apply(`CREATE TABLE records (id bigint, label text NOT NULL, stamp text NOT NULL, optional text);
CREATE VIEW readable AS SELECT stamp FROM records`)
	_, reads := prepareUpgradeChecks(t, conn, []integrationdb.SQLCQuery{
		{Name: "ReadLabel", SQL: "SELECT label AS value, optional FROM records"},
		{Name: "ReadStamp", SQL: "SELECT stamp FROM readable"},
	})
	tightened := apply("ALTER TABLE records ALTER COLUMN optional SET NOT NULL")
	restored := apply("ALTER TABLE records ALTER COLUMN optional DROP NOT NULL")
	warnings, err := tightened.compareTables(restored, base, reads)
	require.NoError(t, err)
	require.Empty(t, warnings)
	indirect := apply("ALTER TABLE records ALTER COLUMN stamp DROP NOT NULL")
	warnings, err = restored.compareTables(indirect, base, reads)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "records.stamp")
	relaxed := apply("ALTER TABLE records ALTER COLUMN label DROP NOT NULL")
	_, err = indirect.compareTables(relaxed, base, reads)
	require.ErrorContains(t, err, "ReadLabel")
	replaced := apply("ALTER TABLE records DROP COLUMN label, ADD COLUMN label text")
	_, err = relaxed.compareTables(replaced, base, reads)
	require.ErrorContains(t, err, "records.label")
	staged := apply(`ALTER TABLE records ADD COLUMN active boolean NOT NULL DEFAULT false,
ADD CONSTRAINT positive CHECK (id > 0) NOT VALID`)
	_, err = replaced.validationChecks(staged, upgradeMigrationPlan{}, "stage.sql")
	require.NoError(t, err)
	validated := apply("ALTER TABLE records VALIDATE CONSTRAINT positive")
	_, err = staged.validationChecks(validated, upgradeMigrationPlan{}, "validate.sql")
	require.NoError(t, err)
	immediate := apply("ALTER TABLE records ADD CONSTRAINT bounded CHECK (id < 100)")
	_, err = validated.validationChecks(immediate, upgradeMigrationPlan{}, "immediate.sql")
	require.ErrorContains(t, err, "records.bounded")
	fk := apply("CREATE TABLE parent (id bigint PRIMARY KEY); " +
		"ALTER TABLE records ADD CONSTRAINT link FOREIGN KEY (id) REFERENCES parent")
	_, err = immediate.validationChecks(fk, upgradeMigrationPlan{}, "fk.sql")
	require.ErrorContains(t, err, "records.link")
	swapped := apply("ALTER TABLE records RENAME TO archive; CREATE TABLE records (id bigint)")
	warnings, err = fk.compareTables(swapped, base, reads)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "records was replaced")
	rewritten := apply("ALTER TABLE records ADD COLUMN created_at timestamptz DEFAULT clock_timestamp()")
	_, err = swapped.compareTables(rewritten, base, reads)
	require.ErrorContains(t, err, "storage for existing table records")
}

func testNotNullValidation(t *testing.T) {
	ctx := t.Context()
	conn := upgradeSchemaFixture(t)
	_, err := conn.Exec(ctx, `
CREATE TABLE records (a int, b int, c int);
ALTER TABLE records ADD CONSTRAINT present CHECK (a IS NOT NULL AND b IS NOT NULL) NOT VALID;
ALTER TABLE records VALIDATE CONSTRAINT present;
ALTER TABLE records ADD CONSTRAINT unvalidated CHECK (c IS NOT NULL) NOT VALID`)
	require.NoError(t, err)
	before := readUpgradeSchema(t, conn)
	const set = "ALTER TABLE records ALTER COLUMN a SET NOT NULL, ALTER COLUMN b SET NOT NULL"
	const drop = "ALTER TABLE records DROP CONSTRAINT present;"
	cases := []struct {
		sql  string
		safe bool
	}{
		{set + ";", true},
		{set + "; " + drop, true},
		{set + ", DROP CONSTRAINT present;", false},
		{drop + " " + set + ";", false},
		{"ALTER TABLE records ALTER COLUMN c SET NOT NULL;", false},
		{"ALTER TABLE records ADD COLUMN flag bool DEFAULT false; ALTER TABLE records ALTER flag SET NOT NULL;", false},
		{"ALTER TABLE records RENAME COLUMN c TO d; ALTER TABLE records ALTER d SET NOT NULL;", false},
		{"ALTER TABLE records ALTER c SET NOT NULL; ALTER TABLE records ALTER c DROP NOT NULL;", false},
		{"ALTER TABLE records RENAME COLUMN a TO d; " +
			"ALTER TABLE records ALTER d SET NOT NULL, ALTER b SET NOT NULL;", true},
	}
	dir := t.TempDir()
	var paths []string
	for i, tc := range cases {
		path := filepath.Join(dir, fmt.Sprintf("%06d_lock.sql", i+1))
		require.NoError(t, os.WriteFile(path, []byte(tc.sql), 0o600))
		paths = append(paths, path)
	}
	plans := pendingMigrationPlans(t, paths)
	for i, tc := range cases {
		name := filepath.Base(paths[i])
		tx, err := conn.Begin(ctx)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, tc.sql)
		require.NoError(t, err, tc.sql)
		after := readUpgradeSchema(t, conn)
		require.NoError(t, tx.Rollback(ctx))
		proofs, err := before.validationChecks(after, plans[name], name)
		if err == nil {
			_, err = checkReleasedWrites(t, nil, proofs)
		}
		if tc.safe {
			require.NoError(t, err, tc.sql)
			require.Len(t, proofs, 2)
		} else {
			require.ErrorContains(t, err, "before SET NOT NULL", tc.sql)
		}
	}
}

func testUpgradeIndexStorage(t *testing.T) {
	conn := upgradeSchemaFixture(t)
	previous := readUpgradeSchema(t, conn)
	for _, tc := range []struct{ sql, want string }{
		{`CREATE TABLE records (id bigint, v varchar(20));
CREATE UNIQUE INDEX original ON records(v);
CREATE TABLE parent (id bigint) PARTITION BY RANGE (id);
CREATE TABLE child PARTITION OF parent FOR VALUES FROM (1) TO (100)`, ""},
		{"ALTER TABLE records ALTER COLUMN v TYPE varchar(100)", ""},
		{"ALTER TABLE records ADD CONSTRAINT uq UNIQUE USING INDEX original", ""},
		{"ALTER TABLE records DROP CONSTRAINT uq", ""},
		{"ALTER TABLE records RENAME TO moved; CREATE INDEX moved_idx ON moved(id)", "moved_idx"},
		{"REINDEX INDEX moved_idx", "moved_idx"},
		{"ALTER INDEX moved_idx RENAME TO renamed; DROP INDEX renamed", "moved_idx"},
		{"DO $$ BEGIN CREATE INDEX hidden ON moved(v); END $$", "hidden"},
		{"ALTER TABLE moved ADD CONSTRAINT ex EXCLUDE USING btree (id WITH =)", "ex"},
		{"CREATE INDEX parent_idx ON parent(id)", "existing table child"},
	} {
		_, err := conn.Exec(t.Context(), tc.sql)
		require.NoError(t, err)
		current := readUpgradeSchema(t, conn)
		err = previous.checkIndexes(current)
		if tc.want == "" {
			require.NoError(t, err, tc.sql)
		} else {
			require.ErrorContains(t, err, tc.want, tc.sql)
		}
		previous = current
	}
}

func testIndexLocks(t *testing.T) {
	ctx := t.Context()
	pool := integrationdb.OpenUnmigratedPool(t, ctx)
	_, err := pool.Exec(ctx, `
CREATE TABLE records (id bigint);
CREATE INDEX records_idx ON records(id);
CREATE TABLE partitions (id bigint) PARTITION BY RANGE(id)`)
	require.NoError(t, err)
	create := upgradeMigrationPlan{CreateOn: []pgx.Identifier{{"records"}}}
	require.ErrorContains(t, create.checkLocks(t, pool), "CREATE INDEX CONCURRENTLY")
	drop := upgradeMigrationPlan{Drop: []pgx.Identifier{{"public", "records_idx"}}}
	require.ErrorContains(t, drop.checkLocks(t, pool), "DROP INDEX CONCURRENTLY")
	reuse := upgradeMigrationPlan{Build: pgx.Identifier{"records_idx"}}
	require.ErrorContains(t, reuse.checkLocks(t, pool), "new name")
	create.CreateOn = []pgx.Identifier{{"new_table"}, {"partitions"}}
	require.NoError(t, create.checkLocks(t, pool))
}

func testBackfillLocks(t *testing.T) {
	dir := t.TempDir()
	for i, sql := range []string{
		"CREATE TABLE records (id int);",
		"CREATE TABLE archive (id int);\nALTER TABLE archive ADD COLUMN v int;\nUPDATE archive SET v = id;",
		"ALTER TABLE records ADD COLUMN v int;",
		"UPDATE records SET v = id;",
		"ALTER TABLE records ADD COLUMN label text;\nINSERT INTO archive SELECT id, v FROM records;",
	} {
		path := filepath.Join(dir, fmt.Sprintf("%06d_backfill.sql", i+1))
		require.NoError(t, os.WriteFile(path, []byte("-- +goose Up\n"+sql+"\n"), 0o600))
	}
	err := checkReleasedSQL(t, nil, integrationdb.MigrationFiles(t, dir), 1)
	require.ErrorContains(t, err, "000005_backfill.sql")
	require.ErrorContains(t, err, "separate migration")
	require.ErrorContains(t, err, "records")
}

func testTransientIndexBuild(t *testing.T) {
	initial := "testdata/rolling-upgrade/migrations/000001_initial.sql"
	backfill := filepath.Join(t.TempDir(), "000002_backfill.sql")
	const sql = `-- +goose Up
CREATE INDEX backfill_idx ON records(legacy_value);
UPDATE records SET legacy_value = 'unknown' WHERE legacy_value IS NULL;
DROP INDEX backfill_idx;
`
	require.NoError(t, os.WriteFile(backfill, []byte(sql), 0o600))
	err := checkReleasedSQL(t, nil, []string{initial, backfill}, 1)
	require.ErrorContains(t, err, "000002_backfill.sql")
	require.ErrorContains(t, err, "CREATE INDEX CONCURRENTLY")
}

func testIndexRetirement(t *testing.T) {
	dir := t.TempDir()
	for i, sql := range []string{
		"-- +goose Up\nCREATE MATERIALIZED VIEW cached AS SELECT 1 AS id WITH NO DATA;\nCREATE INDEX ix ON cached(id);",
		"-- +goose NO TRANSACTION\n-- +goose Up\nDROP INDEX CONCURRENTLY IF EXISTS ix;",
		"-- +goose NO TRANSACTION\n-- +goose Up\nDROP INDEX CONCURRENTLY IF EXISTS missing_idx;",
	} {
		path := filepath.Join(dir, fmt.Sprintf("%06d_drop.sql", i+1))
		require.NoError(t, os.WriteFile(path, []byte(sql+"\n"), 0o600))
	}
	err := checkReleasedSQL(t, nil, integrationdb.MigrationFiles(t, dir), 1)
	require.ErrorContains(t, err, "000003_drop.sql")
	require.ErrorContains(t, err, "missing_idx")
}

func testConcurrentIndexRecovery(t *testing.T) {
	dir := t.TempDir()
	for i, sql := range []string{
		"CREATE TABLE records (id bigint);\nCREATE UNIQUE INDEX original ON records(id);",
		"DROP INDEX CONCURRENTLY IF EXISTS replacement;\nCREATE UNIQUE INDEX CONCURRENTLY replacement ON records(id);",
		"DROP INDEX CONCURRENTLY IF EXISTS original;",
		"DROP INDEX CONCURRENTLY IF EXISTS replacement;",
	} {
		header := "-- +goose Up\n"
		if i > 0 {
			header = "-- +goose NO TRANSACTION\n" + header
		}
		path := filepath.Join(dir, fmt.Sprintf("%06d_index.sql", i+1))
		require.NoError(t, os.WriteFile(path, []byte(header+sql+"\n"), 0o600))
	}
	files := integrationdb.MigrationFiles(t, dir)
	queries := []integrationdb.SQLCQuery{
		{Name: "Upsert", SQL: "INSERT INTO records (id) VALUES ($1) ON CONFLICT (id) DO NOTHING"},
	}
	err := checkReleasedSQL(t, queries, files, 1)
	require.ErrorContains(t, err, "Upsert failed at interrupted 000004_index.sql")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "42P10", pgErr.Code)
}

func testGoMigrationRecovery(t *testing.T) {
	tests := map[int64]func(*testing.T, int64){
		55: testStorageToolsRecovery,
	}
	for _, m := range schemamigrations.GoMigrations() {
		if m.UpFnNoTxContext == nil {
			continue
		}
		test := tests[m.Version]
		require.NotNil(t, test, "nontransactional Go migration %06d needs a recovery test", m.Version)
		t.Run(fmt.Sprintf("%06d", m.Version), func(t *testing.T) {
			test(t, m.Version)
		})
		delete(tests, m.Version)
	}
	require.Empty(t, tests, "recovery tests must target registered nontransactional Go migrations")
}

func testStorageToolsRecovery(t *testing.T, version int64) {
	ctx := t.Context()
	files := integrationdb.MigrationFiles(t, "../../migrations")
	pool := integrationdb.OpenUnmigratedPool(t, ctx)
	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()
	require.NoError(t, applyPostgresFilesThrough(t, ctx, db, files, version-1))
	fixture := seedAgentConfigDefinitions(t, ctx, db)
	const before = `{"tools":{"read_file":{}}}`
	const after = `{"tools":{"storage_read":{}}}`
	id := fixture.insertConfig(t, ctx, nil, before, fmt.Sprintf("%x", sha256.Sum256([]byte(before))), time.Now())
	checkBackfill := func() {
		t.Helper()
		var matches bool
		require.NoError(t, db.QueryRowContext(ctx, `
SELECT compiled_definition = $2::jsonb AND effective_definition_hash = $3 FROM agent_configs WHERE id = $1`,
			id, after, fmt.Sprintf("%x", sha256.Sum256([]byte(after)))).Scan(&matches))
		require.True(t, matches)
	}
	plan := upgradeMigrationPlan{Build: pgx.Identifier{"tool_calls_memory_file_idx"}}
	require.NoError(t, plan.interrupt(t, pool, files, version))
	checkBackfill()
	require.NoError(t, applyPostgresFilesThrough(t, ctx, db, files, version))
	checkBackfill()
	plan.checkRecovery(t, pool)
}
