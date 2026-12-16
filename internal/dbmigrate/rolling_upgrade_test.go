//go:build integration && upgrade

package dbmigrate_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	schemamigrations "github.com/omnara-ai/omnara/migrations"
	"github.com/stretchr/testify/require"
)

func TestRollingUpgradeSQL(t *testing.T) {
	base := os.Getenv("OMNARA_UPGRADE_BASE")
	require.NotEmpty(t, os.Getenv("OMNARA_TEST_DATABASE_URL"))
	require.True(t, filepath.IsAbs(base), "expected an absolute release source path")

	t.Run("reject transient breakage", testTransientBreakage)
	t.Run("reject invalid cached and fresh plans", testInvalidUpgradePlans)
	t.Run("required columns use the released baseline", testRequiredUpgradeColumns)
	t.Run("enforced checks protect released inserts", testUpgradeCheckConstraints)
	t.Run("check released writes against changed constraints", testReleasedWrites)
	t.Run("review replacements and block physical rewrites", testUpgradeStorage)
	t.Run("compare physical indexes on surviving tables", testUpgradeIndexStorage)
	t.Run("protect existing indexes and allow new tables", testIndexLocks)
	t.Run("reject index created and dropped in one transaction", testTransientIndexBuild)
	t.Run("concurrent index recovery protects released upserts", testConcurrentIndexRecovery)
	t.Run("nontransactional Go migration recovery", testGoMigrationRecovery)

	queries := releasedQueries(t, base)
	released := integrationdb.MigrationFiles(t, filepath.Join(base, "migrations"))
	candidate := integrationdb.MigrationFiles(t, "../../migrations")
	require.GreaterOrEqual(t, len(candidate), len(released), "candidate predates the published schema")
	if len(candidate) == len(released) {
		t.Log("No pending cluster migrations")
		return
	}

	require.NoError(t, checkReleasedSQL(t, queries, candidate, len(released)))
}

func releasedQueries(t *testing.T, base string) []integrationdb.SQLCQuery {
	t.Helper()
	header := regexp.MustCompile(`(?m)^(?:--|/\*) name: (\S+) `)
	var queries []integrationdb.SQLCQuery
	for _, pkg := range []struct{ source, generated string }{
		{"internal/storage/queries", "internal/storage/internal/dbsqlc"},
		{
			"internal/storage/internal/agentexecution/queries",
			"internal/storage/internal/agentexecution/internal/executiondb",
		},
	} {
		var expected, found []string
		sources, err := filepath.Glob(filepath.Join(base, pkg.source, "*.sql"))
		require.NoError(t, err)
		for _, path := range sources {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			for _, match := range header.FindAllSubmatch(data, -1) {
				expected = append(expected, string(match[1]))
			}
		}
		require.NotEmpty(t, expected, "no released queries in %s", pkg.source)
		files, err := filepath.Glob(filepath.Join(base, pkg.generated, "*.go"))
		require.NoError(t, err)
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			for _, query := range integrationdb.GeneratedQueries(t, path) {
				found = append(found, query.Name)
				queries = append(queries, query)
			}
		}
		require.ElementsMatch(t, expected, found, "released query coverage in %s", pkg.generated)
	}
	t.Logf("Loaded %d released PostgreSQL queries", len(queries))
	return queries
}

func prepareUpgradeChecks(t *testing.T, conn *pgx.Conn, queries []integrationdb.SQLCQuery) []string {
	t.Helper()
	_, err := conn.Exec(t.Context(), "SET plan_cache_mode = force_generic_plan")
	require.NoError(t, err)
	checks := make([]string, len(queries))
	for i, query := range queries {
		name := fmt.Sprintf("released_%d", i)
		desc, err := conn.Prepare(t.Context(), name, query.SQL)
		require.NoError(t, err, "prepare released query %s", query.Name)
		args := ""
		if n := len(desc.ParamOIDs); n > 0 {
			args = "(NULL" + strings.Repeat(",NULL", n-1) + ")"
		}
		checks[i] = "EXPLAIN EXECUTE " + name + args + "; EXPLAIN (GENERIC_PLAN) " + query.SQL
	}
	return checks
}

type upgradeIndexPlan struct {
	Build    pgx.Identifier
	Retire   pgx.Identifier
	CreateOn []pgx.Identifier
	Drop     []pgx.Identifier
}

func pendingIndexPlans(t *testing.T, files []string) map[string]upgradeIndexPlan {
	t.Helper()
	args := []string{"postgres-plan"}
	var names []string
	for _, path := range files {
		if filepath.Ext(path) == ".sql" {
			abs, err := filepath.Abs(path)
			require.NoError(t, err)
			args = append(args, abs)
			names = append(names, filepath.Base(path))
		}
	}
	if len(names) == 0 {
		return nil
	}
	out, err := runMigrationCheck(t, nil, args...)
	require.NoError(t, err, "check pending PostgreSQL migrations")
	var plans map[string]upgradeIndexPlan
	require.NoError(t, json.Unmarshal(out, &plans))
	for _, name := range names {
		require.Contains(t, plans, name, "missing migration plan")
	}
	return plans
}

func runMigrationCheck(t *testing.T, input []byte, args ...string) ([]byte, error) {
	t.Helper()
	args = append([]string{"-C", "../../tools/ci", "run", "./migrationcheck"}, args...)
	cmd := exec.CommandContext(t.Context(), "go", args...)
	cmd.Env = append(cmd.Environ(), "CGO_ENABLED=0")
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func (plan upgradeIndexPlan) checkLocks(t *testing.T, pool *pgxpool.Pool) error {
	t.Helper()
	kind := func(id pgx.Identifier) string {
		t.Helper()
		var k string
		require.NoError(t, pool.QueryRow(t.Context(),
			"SELECT coalesce((SELECT relkind::text FROM pg_class WHERE oid=to_regclass($1)), '')",
			id.Sanitize()).Scan(&k))
		return k
	}
	for _, table := range plan.CreateOn {
		if k := kind(table); k == "r" || k == "m" {
			return fmt.Errorf("use CREATE INDEX CONCURRENTLY on existing table %s; "+
				"attach unique or primary key constraints with USING INDEX", table.Sanitize())
		}
	}
	for _, index := range plan.Drop {
		if kind(index) == "i" {
			return fmt.Errorf("use DROP INDEX CONCURRENTLY for existing index %s", index.Sanitize())
		}
	}
	if plan.Build != nil && kind(plan.Build) != "" {
		return fmt.Errorf("index name %s is already in use. Build under a new name before retiring the old index",
			plan.Build.Sanitize())
	}
	return nil
}

func (plan upgradeIndexPlan) interrupt(t *testing.T, pool *pgxpool.Pool, files []string, v int64) {
	t.Helper()
	ctx := t.Context()
	index := plan.Build
	block := "SELECT pg_current_snapshot()"
	if plan.Retire != nil {
		index = plan.Retire
		var table string
		err := pool.QueryRow(ctx, "SELECT indrelid::regclass::text FROM pg_index WHERE indexrelid=to_regclass($1)",
			index.Sanitize()).Scan(&table)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		require.NoError(t, err)
		block = "LOCK TABLE " + table + " IN ACCESS SHARE MODE"
	}
	holder, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	require.NoError(t, err)
	defer func() { _ = holder.Rollback(ctx) }()
	_, err = holder.Exec(ctx, block)
	require.NoError(t, err)

	cfg := pool.Config().ConnConfig.Copy()
	cfg.RuntimeParams["lock_timeout"] = "250ms"
	cfg.RuntimeParams["statement_timeout"] = "10s"
	migrator := stdlib.OpenDB(*cfg)
	defer func() { _ = migrator.Close() }()
	err = applyPostgresFilesThrough(t, ctx, migrator, files, v)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr, "expected to interrupt %s", index.Sanitize())
	require.Equal(t, "55P03", pgErr.Code, "interrupt %s: %v", index.Sanitize(), err)
	require.Equal(t, v-1, currentPostgresMigrationVersion(t, ctx, migrator))
	var invalid bool
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT NOT indisvalid FROM pg_index WHERE indexrelid=to_regclass($1)", index.Sanitize()).Scan(&invalid))
	require.True(t, invalid, "did not interrupt %s mid-operation", index.Sanitize())
}

func (plan upgradeIndexPlan) checkRecovery(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if plan.Build != nil {
		var valid bool
		require.NoError(t, pool.QueryRow(t.Context(), `
SELECT indisvalid AND indisready AND indislive FROM pg_index WHERE indexrelid=to_regclass($1)`,
			plan.Build.Sanitize()).Scan(&valid))
		require.True(t, valid, "retry left index %s unusable", plan.Build.Sanitize())
	}
	if plan.Retire != nil {
		var dropped bool
		require.NoError(t, pool.QueryRow(t.Context(),
			"SELECT to_regclass($1) IS NULL", plan.Retire.Sanitize()).Scan(&dropped))
		require.True(t, dropped, "retry left index %s behind", plan.Retire.Sanitize())
	}
}

func checkReleasedSQL(t *testing.T, queries []integrationdb.SQLCQuery, candidate []string, baseline int) error {
	t.Helper()
	ctx := t.Context()
	plans := pendingIndexPlans(t, candidate[baseline:])
	pool := integrationdb.OpenUnmigratedPool(t, ctx)
	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()
	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()
	apply := func(version int) {
		t.Helper()
		name := filepath.Base(candidate[version-1])
		t.Logf("Checking %s", name)
		require.NoError(t, applyPostgresFilesThrough(t, ctx, db, candidate, int64(version)), name)
		require.Equal(t, int64(version), currentPostgresMigrationVersion(t, ctx, db), name)
	}
	apply(baseline)
	released := readUpgradeSchema(t, conn.Conn())
	checks := prepareUpgradeChecks(t, conn.Conn(), queries)
	check := func(stage string) error {
		for i, query := range checks {
			if _, err := conn.Exec(ctx, query); err != nil {
				return fmt.Errorf("released query %s failed at %s: %w", queries[i].Name, stage, err)
			}
		}
		return nil
	}
	if err := check("released baseline"); err != nil {
		return err
	}
	previous := released
	var changes []upgradeWriteCheck
	for version := baseline + 1; version <= len(candidate); version++ {
		name := filepath.Base(candidate[version-1])
		plan := plans[name]
		if err := plan.checkLocks(t, pool); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		concurrentIndex := plan.Build != nil || plan.Retire != nil
		if concurrentIndex {
			t.Logf("Interrupting %s before retry", name)
			plan.interrupt(t, pool, candidate, int64(version))
			if err := check("interrupted " + name); err != nil {
				return err
			}
		}
		apply(version)
		plan.checkRecovery(t, pool)
		current := readUpgradeSchema(t, conn.Conn())
		changes = append(changes, previous.changedWriteChecks(released, current, name)...)
		warnings, err := previous.compareStorage(current)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if !concurrentIndex && transactionalMigration(name, version) {
			if err := previous.checkIndexes(current); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		for _, warning := range warnings {
			upgradeWarning(name + ": " + warning)
		}
		if err := check(name); err != nil {
			return err
		}
		previous = current
	}
	warnings, err := checkReleasedWrites(t, queries, changes)
	for _, warning := range warnings {
		upgradeWarning(warning)
	}
	return err
}

func upgradeWarning(message string) {
	fmt.Printf("::warning::%s\n", strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(message))
}

func transactionalMigration(name string, version int) bool {
	if filepath.Ext(name) == ".go" {
		for _, m := range schemamigrations.GoMigrations() {
			if m.Version == int64(version) {
				return m.UpFnNoTxContext == nil
			}
		}
	}
	return true
}

type upgradeIndex struct {
	Name    string
	Managed bool
}

type upgradeTable struct {
	oid            uint32
	file           uint32
	nullable       map[string]bool
	constraints    map[uint32]string
	indexes        map[string]upgradeIndex
	checks         map[uint32]upgradeWriteCheck
	beforeTriggers []string
}

type upgradeSchema struct {
	namespace string
	byName    map[string]upgradeTable
	byOID     map[uint32]upgradeTable
}

type upgradeWriteCheck struct {
	Migration, Schema, Table, Name, Expression string
	NoDefault, New                             []string
	Nullable                                   map[string]bool
}

func readUpgradeSchema(t *testing.T, conn *pgx.Conn) upgradeSchema {
	t.Helper()
	rows, err := conn.Query(t.Context(), `
SELECT current_schema(), c.relname, c.oid, c.relfilenode,
       (SELECT jsonb_object_agg(a.attname, NOT a.attnotnull)
        FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped),
       (SELECT jsonb_object_agg(k.oid, CASE WHEN k.convalidated THEN k.conname ELSE '' END)
        FROM pg_constraint k WHERE k.conrelid = c.oid AND k.contype IN ('c','f')),
       (SELECT jsonb_object_agg(i.reltablespace::text || '/' || i.relfilenode::text,
           jsonb_build_object('Name', i.relname, 'Managed', EXISTS (
               SELECT FROM pg_constraint k WHERE k.conrelid = c.oid AND k.conindid = i.oid
                   AND k.contype IN ('p','u','x'))))
        FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid
        WHERE x.indrelid = c.oid AND i.relkind = 'i'),
       (SELECT jsonb_object_agg(k.oid, jsonb_build_object(
           'Name', k.conname,
           'Expression', CASE WHEN k.contype = 'n' THEN format('%I IS NOT NULL', a.attname)
                              ELSE pg_get_expr(k.conbin, k.conrelid) END,
           'NoDefault', ARRAY(
               SELECT b.attname FROM pg_attribute b JOIN pg_type t ON t.oid = b.atttypid
               WHERE b.attrelid = c.oid AND b.attnum = ANY(k.conkey) AND NOT b.attisdropped
                 AND NOT b.atthasdef AND b.attidentity = '' AND b.attgenerated = '' AND t.typdefault IS NULL
               ORDER BY b.attnum)))
        FROM pg_constraint k LEFT JOIN pg_attribute a
          ON k.contype = 'n' AND a.attrelid = c.oid AND a.attnum = k.conkey[1]
        WHERE k.conrelid = c.oid AND k.contype IN ('n','c') AND k.conenforced),
       ARRAY(SELECT pg_get_triggerdef(t.oid) FROM pg_trigger t
             WHERE t.tgrelid = c.oid AND t.tgtype & 3 = 3 AND (t.tgtype & 4 <> 0 OR t.tgtype & 16 <> 0)
               AND t.tgenabled IN ('O','A') AND NOT t.tgisinternal)
FROM pg_class c
WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind IN ('r', 'p', 'm')`)
	require.NoError(t, err)
	defer rows.Close()
	schema := upgradeSchema{byName: make(map[string]upgradeTable), byOID: make(map[uint32]upgradeTable)}
	for rows.Next() {
		var name string
		var table upgradeTable
		require.NoError(t, rows.Scan(&schema.namespace, &name, &table.oid, &table.file, &table.nullable,
			&table.constraints, &table.indexes, &table.checks, &table.beforeTriggers))
		schema.byName[name] = table
		schema.byOID[table.oid] = table
	}
	require.NoError(t, rows.Err())
	return schema
}

func (previous upgradeSchema) checkIndexes(current upgradeSchema) error {
	for name, table := range current.byName {
		old, ok := previous.byOID[table.oid]
		if !ok {
			continue
		}
		for file, index := range table.indexes {
			if _, found := old.indexes[file]; !found {
				return fmt.Errorf("index %s was built or rebuilt on existing table %s inside a transaction, "+
					"blocking writes. Use CONCURRENTLY in a separate migration where supported", index.Name, name)
			}
		}
		for file, index := range old.indexes {
			if _, found := table.indexes[file]; !found && !index.Managed {
				return fmt.Errorf("index %s was removed from existing table %s inside a transaction; "+
					"use DROP INDEX CONCURRENTLY", index.Name, name)
			}
		}
	}
	return nil
}

func (previous upgradeSchema) compareStorage(current upgradeSchema) ([]string, error) {
	var warnings []string
	for name, table := range current.byName {
		if old, ok := previous.byName[name]; ok && old.oid != table.oid {
			warnings = append(warnings, fmt.Sprintf("table %s was replaced. Verify data preservation", name))
		}
		old, ok := previous.byOID[table.oid]
		if !ok {
			continue
		}
		if old.file != table.file {
			return nil, fmt.Errorf("storage for existing table %s was rewritten or replaced during migration", name)
		}
		for id, constraint := range table.constraints {
			if _, existed := old.constraints[id]; !existed && constraint != "" {
				warnings = append(warnings, fmt.Sprintf("review immediate validation of %s.%s", name, constraint))
			}
		}
	}
	slices.Sort(warnings)
	return warnings, nil
}

func (previous upgradeSchema) originalTable(name string, oid uint32) (upgradeTable, bool) {
	if table, ok := previous.byOID[oid]; ok {
		return table, true
	}
	table, ok := previous.byName[name]
	return table, ok
}

func (previous upgradeSchema) changedWriteChecks(
	released, current upgradeSchema, migration string,
) []upgradeWriteCheck {
	var changes []upgradeWriteCheck
	for name, table := range current.byName {
		base, ok := released.originalTable(name, table.oid)
		if !ok {
			continue
		}
		before := previous.byName[name]
		lostTrigger := slices.ContainsFunc(before.beforeTriggers, func(trigger string) bool {
			return !slices.Contains(table.beforeTriggers, trigger)
		})
		for id, check := range table.checks {
			old, exists := before.checks[id]
			if exists && !lostTrigger && old.Expression == check.Expression && slices.Equal(old.NoDefault, check.NoDefault) {
				continue
			}
			check.Migration, check.Schema, check.Table = migration, current.namespace, name
			check.Nullable = base.nullable
			for _, column := range check.NoDefault {
				if _, existed := base.nullable[column]; !existed {
					check.New = append(check.New, column)
				}
			}
			changes = append(changes, check)
		}
	}
	slices.SortFunc(changes, func(a, b upgradeWriteCheck) int {
		if a.Table != b.Table {
			return strings.Compare(a.Table, b.Table)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return changes
}

func checkReleasedWrites(
	t *testing.T, queries []integrationdb.SQLCQuery, checks []upgradeWriteCheck,
) ([]string, error) {
	t.Helper()
	if len(checks) == 0 {
		return nil, nil
	}
	input, err := json.Marshal(struct {
		Queries []integrationdb.SQLCQuery
		Checks  []upgradeWriteCheck
	}{queries, checks})
	require.NoError(t, err)
	out, err := runMigrationCheck(t, input, "postgres-checks")
	if err != nil {
		return nil, err
	}
	var warnings []string
	require.NoError(t, json.Unmarshal(out, &warnings))
	return warnings, nil
}
