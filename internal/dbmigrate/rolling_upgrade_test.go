//go:build integration && upgrade

package dbmigrate_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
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
	"gopkg.in/yaml.v3"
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
	t.Run("review changed defaults used by released writes", testChangedDefaults)
	t.Run("recheck released queries when a table changes identity", testQueryTargetSwap)
	t.Run("protect released reads and existing tables", testUpgradeStorage)
	t.Run("require validated checks before SET NOT NULL", testNotNullValidation)
	t.Run("compare physical indexes on surviving tables", testUpgradeIndexStorage)
	t.Run("protect existing indexes and allow new tables", testIndexLocks)
	t.Run("separate backfills from blocking table changes", testBackfillLocks)
	t.Run("reject index created and dropped in one transaction", testTransientIndexBuild)
	t.Run("retire materialized view indexes and reject missing indexes", testIndexRetirement)
	t.Run("concurrent index recovery protects released upserts", testConcurrentIndexRecovery)
	t.Run("nontransactional Go migration recovery", testGoMigrationRecovery)

	queries := releasedQueries(t, base)
	released := integrationdb.MigrationFiles(t, filepath.Join(base, "migrations"))
	candidate := integrationdb.MigrationFiles(t, "../../migrations")
	require.GreaterOrEqual(t, len(candidate), len(released), "candidate predates the published schema")
	for i, path := range released {
		require.Equal(t, filepath.Base(path), filepath.Base(candidate[i]), "released migration renamed")
		before, err := os.ReadFile(path)
		require.NoError(t, err)
		after, err := os.ReadFile(candidate[i])
		require.NoError(t, err)
		require.True(t, bytes.Equal(before, after), "released migration %s changed", filepath.Base(path))
	}
	if len(candidate) == len(released) {
		t.Log("No pending cluster migrations")
		return
	}

	require.NoError(t, checkReleasedSQL(t, queries, candidate, len(released)))
}

func releasedQueries(t *testing.T, base string) []integrationdb.SQLCQuery {
	t.Helper()
	var config struct {
		SQL []struct {
			Engine  string
			Queries string
			Gen     struct {
				Go struct{ Out string }
			}
		}
	}
	data, err := os.ReadFile(filepath.Join(base, "sqlc.yaml"))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(data, &config))
	header := regexp.MustCompile(`(?m)^(?:--|/\*) name: (\S+) `)
	var queries []integrationdb.SQLCQuery
	for _, pkg := range config.SQL {
		if pkg.Engine != "postgresql" {
			continue
		}
		require.True(t, filepath.IsLocal(pkg.Queries) && filepath.IsLocal(pkg.Gen.Go.Out),
			"expected relative sqlc query and Go output directories for %q", pkg.Queries)
		var expected, found []string
		sources, err := filepath.Glob(filepath.Join(base, pkg.Queries, "*.sql"))
		require.NoError(t, err)
		for _, path := range sources {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			for _, match := range header.FindAllSubmatch(data, -1) {
				expected = append(expected, string(match[1]))
			}
		}
		require.NotEmpty(t, expected, "no released queries in %s", pkg.Queries)
		files, err := filepath.Glob(filepath.Join(base, pkg.Gen.Go.Out, "*.go"))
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
		require.ElementsMatch(t, expected, found, "released query coverage in %s", pkg.Gen.Go.Out)
	}
	require.NotEmpty(t, queries, "no PostgreSQL queries in released sqlc.yaml")
	t.Logf("Loaded %d released PostgreSQL queries", len(queries))
	return queries
}

type columnOrigin struct {
	table  uint32
	number uint16
}

func prepareUpgradeChecks(
	t *testing.T, conn *pgx.Conn, queries []integrationdb.SQLCQuery,
) ([]string, map[columnOrigin]string) {
	t.Helper()
	_, err := conn.Exec(t.Context(), "SET plan_cache_mode = force_generic_plan")
	require.NoError(t, err)
	checks := make([]string, len(queries))
	reads := make(map[columnOrigin]string)
	for i, query := range queries {
		name := fmt.Sprintf("released_%d", i)
		desc, err := conn.Prepare(t.Context(), name, query.SQL)
		require.NoError(t, err, "prepare released query %s", query.Name)
		for _, field := range desc.Fields {
			if field.TableOID != 0 && field.TableAttributeNumber != 0 {
				reads[columnOrigin{field.TableOID, field.TableAttributeNumber}] = query.Name
			}
		}
		args := ""
		if n := len(desc.ParamOIDs); n > 0 {
			args = "(NULL" + strings.Repeat(",NULL", n-1) + ")"
		}
		checks[i] = "EXPLAIN EXECUTE " + name + args + "; EXPLAIN (GENERIC_PLAN) " + query.SQL
	}
	return checks, reads
}

type constraintStep struct {
	Schema, Table, SetNotNull, DropConstraint string
	MissingDefault                            string
	Statement                                 int
	Immediate, AfterLoad                      bool
}

type upgradeMigrationPlan struct {
	BackfillLocks []pgx.Identifier
	Constraints   []constraintStep
	Build         pgx.Identifier
	Retire        pgx.Identifier
	CreateOn      []pgx.Identifier
	Drop          []pgx.Identifier
}

func pendingMigrationPlans(t *testing.T, files []string) map[string]upgradeMigrationPlan {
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
	var plans map[string]upgradeMigrationPlan
	decoder := json.NewDecoder(bytes.NewReader(out))
	decoder.DisallowUnknownFields()
	require.NoError(t, decoder.Decode(&plans))
	require.ErrorIs(t, decoder.Decode(new(any)), io.EOF)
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

func (plan upgradeMigrationPlan) checkLocks(t *testing.T, pool *pgxpool.Pool) error {
	t.Helper()
	kind := func(id pgx.Identifier) string {
		t.Helper()
		var k string
		require.NoError(t, pool.QueryRow(t.Context(),
			"SELECT coalesce((SELECT relkind::text FROM pg_class WHERE oid=to_regclass($1)), '')",
			id.Sanitize()).Scan(&k))
		return k
	}
	for _, table := range plan.BackfillLocks {
		if k := kind(table); k == "r" || k == "p" || k == "m" {
			return fmt.Errorf("move the backfill to a separate migration to release the lock on %s first. "+
				"Keep trigger protections in place between migrations", table.Sanitize())
		}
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

func (plan upgradeMigrationPlan) interrupt(t *testing.T, pool *pgxpool.Pool, files []string, v int64) error {
	t.Helper()
	ctx := t.Context()
	index := plan.Build
	block := "SELECT pg_current_snapshot()"
	if plan.Retire != nil {
		index = plan.Retire
		var table string
		err := pool.QueryRow(ctx, `
SELECT indrelid::regclass::text FROM pg_index JOIN pg_class i ON i.oid = indexrelid
WHERE i.relkind = 'i' AND indexrelid = to_regclass($1)`, index.Sanitize()).Scan(&table)
		if err != nil {
			return fmt.Errorf("find existing non-partitioned index %s before retirement: %w", index.Sanitize(), err)
		}
		block = "EXPLAIN SELECT 1 FROM ONLY " + table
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
	return nil
}

func (plan upgradeMigrationPlan) checkRecovery(t *testing.T, pool *pgxpool.Pool) {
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
	plans := pendingMigrationPlans(t, candidate[baseline:])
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
	checks, reads := prepareUpgradeChecks(t, conn.Conn(), queries)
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
			if err := plan.interrupt(t, pool, candidate, int64(version)); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if err := check("interrupted " + name); err != nil {
				return err
			}
		}
		apply(version)
		plan.checkRecovery(t, pool)
		current := readUpgradeSchema(t, conn.Conn())
		warnings, err := previous.compareTables(current, released, reads)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		proofs, err := previous.validationChecks(current, plan, name)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		changes = append(changes, proofs...)
		changes = append(changes, previous.changedWriteChecks(released, current, name)...)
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

type upgradeConstraint struct {
	upgradeWriteCheck
	Defaults  map[string]string
	NotNull   string
	Validated bool
}

type upgradeTable struct {
	name                 string
	oid                  uint32
	file                 uint32
	isView               bool
	referencingViews     []string
	numbers              map[string]uint16
	byNumber             map[uint16]string
	nullable             map[string]bool
	requiredWithoutValue []string
	constraints          map[uint32]upgradeConstraint
	indexes              map[string]upgradeIndex
	beforeTriggers       []string
}

type upgradeSchema struct {
	namespace string
	byName    map[string]upgradeTable
	byOID     map[uint32]upgradeTable
}

type upgradeWriteCheck struct {
	Migration, Schema, Table, Name, Expression string
	NoDefault, New, ChangedDefaults            []string
	ProofFor, ViaView                          string
	Recheck, DefaultsOnly                      bool
	Nullable                                   map[string]bool
}

func readUpgradeSchema(t *testing.T, conn *pgx.Conn) upgradeSchema {
	t.Helper()
	rows, err := conn.Query(t.Context(), `
SELECT current_schema(), c.relname, c.oid, c.relfilenode, c.relkind = 'v',
       ARRAY(SELECT v.view_name::text FROM information_schema.view_table_usage v
             WHERE v.table_schema = current_schema() AND v.view_schema = current_schema() AND v.table_name = c.relname),
       (SELECT jsonb_object_agg(a.attname, a.attnum)
        FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped),
       (SELECT jsonb_object_agg(a.attname, NOT a.attnotnull)
        FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped),
       ARRAY(SELECT a.attname FROM pg_attribute a
             WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped AND c.relkind = 'r'
               AND a.attnotnull AND NOT a.atthasmissing AND a.attidentity = '' AND a.attgenerated = ''),
       (SELECT jsonb_object_agg(i.reltablespace::text || '/' || i.relfilenode::text,
           jsonb_build_object('Name', i.relname, 'Managed', EXISTS (
               SELECT FROM pg_constraint k WHERE k.conrelid = c.oid AND k.conindid = i.oid
                   AND k.contype IN ('p','u','x'))))
        FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid
        WHERE x.indrelid = c.oid AND i.relkind = 'i'),
       (SELECT jsonb_object_agg(k.oid, jsonb_build_object(
           'Name', k.conname, 'Validated', k.convalidated, 'NotNull', a.attname,
           'Expression', CASE WHEN k.contype = 'n' THEN format('%I IS NOT NULL', a.attname)
                              ELSE pg_get_expr(k.conbin, k.conrelid) END,
           'Defaults', (SELECT jsonb_object_agg(b.attname, pg_get_expr(d.adbin, d.adrelid))
               FROM pg_attrdef d JOIN pg_attribute b ON b.attrelid = d.adrelid AND b.attnum = d.adnum
               WHERE k.contype = 'c' AND d.adrelid = c.oid AND d.adnum = ANY(k.conkey) AND b.attgenerated = ''),
           'NoDefault', ARRAY(
               SELECT b.attname FROM pg_attribute b JOIN pg_type t ON t.oid = b.atttypid
               WHERE b.attrelid = c.oid AND b.attnum = ANY(k.conkey) AND NOT b.attisdropped
                 AND NOT b.atthasdef AND b.attidentity = '' AND b.attgenerated = '' AND t.typdefault IS NULL
               ORDER BY b.attnum)))
        FROM pg_constraint k LEFT JOIN pg_attribute a
          ON k.contype = 'n' AND a.attrelid = c.oid AND a.attnum = k.conkey[1]
        WHERE k.conrelid = c.oid AND k.contype IN ('n','c','f') AND k.conenforced),
       ARRAY(SELECT pg_get_triggerdef(t.oid) || pg_get_functiondef(t.tgfoid) FROM pg_trigger t
             WHERE t.tgrelid = c.oid AND t.tgtype & 3 = 3 AND (t.tgtype & 4 <> 0 OR t.tgtype & 16 <> 0)
               AND t.tgenabled IN ('O','A') AND NOT t.tgisinternal ORDER BY t.tgname)
FROM pg_class c
WHERE c.relnamespace = current_schema()::regnamespace AND c.relkind IN ('r', 'p', 'm', 'v')`)
	require.NoError(t, err)
	defer rows.Close()
	schema := upgradeSchema{byName: make(map[string]upgradeTable), byOID: make(map[uint32]upgradeTable)}
	for rows.Next() {
		var table upgradeTable
		require.NoError(t, rows.Scan(&schema.namespace, &table.name, &table.oid, &table.file, &table.isView,
			&table.referencingViews, &table.numbers, &table.nullable, &table.requiredWithoutValue,
			&table.indexes, &table.constraints, &table.beforeTriggers))
		table.byNumber = make(map[uint16]string, len(table.numbers))
		for column, number := range table.numbers {
			table.byNumber[number] = column
		}
		schema.byName[table.name] = table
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

func (table upgradeTable) required(number uint16) bool {
	name, exists := table.byNumber[number]
	return exists && !table.nullable[name]
}

func (table upgradeTable) queryTarget(current upgradeSchema) upgradeTable {
	if target, ok := current.byName[table.name]; ok && !target.isView {
		return target
	}
	return current.byOID[table.oid]
}

func (previous upgradeSchema) compareTables(
	current, released upgradeSchema, reads map[columnOrigin]string,
) ([]string, error) {
	for origin, query := range reads {
		base := released.byOID[origin.table]
		if !base.required(origin.number) {
			continue
		}
		target := base.queryTarget(current)
		col := base.byNumber[origin.number]
		if target.oid == base.oid {
			col = target.byNumber[origin.number]
		}
		if target.nullable[col] {
			return nil, fmt.Errorf("released query %s reads %s.%s as required, but it can now be NULL. "+
				"First release a version that omits the column or returns a NULL-safe expression", query, base.name, col)
		}
	}

	var warnings []string
	for name, table := range current.byName {
		if old, ok := previous.byName[name]; ok && old.oid != table.oid {
			warnings = append(warnings, fmt.Sprintf("table %s was replaced. Verify data and released writes", name))
		}
		old, ok := previous.byOID[table.oid]
		if !ok {
			continue
		}
		if old.file != table.file {
			return nil, fmt.Errorf("storage for existing table %s was rewritten or replaced during migration", name)
		}
		base := released.byOID[table.oid]
		for col, number := range table.numbers {
			if oldNumber, existed := old.numbers[col]; existed && oldNumber != number {
				return nil, fmt.Errorf("column %s.%s was replaced in one migration", name, col)
			}
			if !table.nullable[col] || !old.required(number) || !base.required(number) {
				continue
			}
			warnings = append(warnings, fmt.Sprintf("review indirect reads of %s.%s before dropping NOT NULL", name, col))
		}
		if !slices.Equal(old.beforeTriggers, table.beforeTriggers) {
			warnings = append(warnings, fmt.Sprintf("review changes to BEFORE triggers or functions on %s", name))
		}
	}
	slices.Sort(warnings)
	return warnings, nil
}

type constraintOrder struct {
	setNotNull map[string]int
	drop       map[string]int
}

func (plan upgradeMigrationPlan) constraintOrders(previous, current upgradeSchema) (map[uint32]constraintOrder, error) {
	orders := make(map[uint32]constraintOrder)
	for _, step := range plan.Constraints {
		if step.Schema != "" && step.Schema != current.namespace {
			continue
		}
		table, ok := current.byName[step.Table]
		if !ok {
			table = previous.byName[step.Table]
		}
		old, exists := previous.byOID[table.oid]
		if !exists && !step.AfterLoad {
			continue
		}
		if step.Immediate {
			return nil, fmt.Errorf("add constraints on %s with NOT VALID and validate in a separate migration", step.Table)
		}
		if col := step.MissingDefault; col != "" {
			if old.numbers[col] == 0 {
				return nil, fmt.Errorf("add NOT NULL column %s.%s with a non-null default in ADD COLUMN "+
					"so existing rows have a value", step.Table, col)
			}
			continue
		}
		order, ok := orders[table.oid]
		if !ok {
			order = constraintOrder{setNotNull: make(map[string]int), drop: make(map[string]int)}
			orders[table.oid] = order
		}
		if col := step.SetNotNull; col != "" {
			if original := old.byNumber[table.numbers[col]]; original != "" {
				col = original
			}
			order.setNotNull[col] = step.Statement
		}
		if name := step.DropConstraint; name != "" && order.drop[name] == 0 {
			order.drop[name] = step.Statement
		}
	}

	return orders, nil
}

func (previous upgradeSchema) validationChecks(
	current upgradeSchema, plan upgradeMigrationPlan, migration string,
) ([]upgradeWriteCheck, error) {
	orders, err := plan.constraintOrders(previous, current)
	if err != nil {
		return nil, err
	}
	var proofs []upgradeWriteCheck
	for name, table := range current.byName {
		old, exists := previous.byOID[table.oid]
		if !exists {
			continue
		}
		order := orders[table.oid]
		for id, constraint := range table.constraints {
			if _, existed := old.constraints[id]; existed || !constraint.Validated {
				continue
			}
			if constraint.NotNull == "" {
				return nil, fmt.Errorf("add %s.%s with NOT VALID and validate in a separate migration", name, constraint.Name)
			}
			col := old.byNumber[table.numbers[constraint.NotNull]]
			if col == "" && slices.Contains(table.requiredWithoutValue, constraint.NotNull) {
				return nil, fmt.Errorf("new NOT NULL column %s.%s has no value for existing rows", name, constraint.NotNull)
			}
			if col == "" || order.setNotNull[col] != 0 {
				continue
			}
			if order.setNotNull == nil {
				order.setNotNull = make(map[string]int)
			}
			order.setNotNull[col] = 0
		}
		for col, set := range order.setNotNull {
			var predicates []string
			for checkID, check := range old.constraints {
				if !check.Validated || check.NotNull != "" || check.Expression == "" {
					continue
				}
				_, retained := table.constraints[checkID]
				if retained || (set > 0 && order.drop[check.Name] > set) {
					predicates = append(predicates, "("+check.Expression+")")
				}
			}
			if len(predicates) == 0 {
				return nil, fmt.Errorf("validate a CHECK proving %s.%s IS NOT NULL before SET NOT NULL", name, col)
			}
			proofs = append(proofs, upgradeWriteCheck{Migration: migration, Table: name, Name: col,
				ProofFor: col, Expression: strings.Join(predicates, " AND ")})
		}
	}
	return proofs, nil
}

func (previous upgradeSchema) changedWriteChecks(
	released, current upgradeSchema, migration string,
) []upgradeWriteCheck {
	var changes []upgradeWriteCheck
	for name, table := range current.byName {
		base, ok := released.byName[name]
		if !ok {
			base, ok = released.byOID[table.oid]
		}
		if !ok || base.queryTarget(current).oid != table.oid {
			continue
		}
		before := previous.byOID[table.oid]
		if before.name != name {
			before = upgradeTable{}
		}
		lostTrigger := slices.ContainsFunc(before.beforeTriggers, func(trigger string) bool {
			return !slices.Contains(table.beforeTriggers, trigger)
		})
		for id, constraint := range table.constraints {
			check := constraint.upgradeWriteCheck
			if check.Expression == "" {
				continue
			}
			old, exists := before.constraints[id]
			check.Recheck = exists && old.Expression == check.Expression && slices.Equal(old.NoDefault, check.NoDefault)
			for col, expr := range constraint.Defaults {
				if prior, ok := old.Defaults[col]; ok && prior != expr {
					check.ChangedDefaults = append(check.ChangedDefaults, col)
				}
			}
			if check.Recheck && !lostTrigger {
				if len(check.ChangedDefaults) == 0 {
					continue
				}
				check.DefaultsOnly = true
			}
			check.Migration, check.Schema, check.Table = migration, current.namespace, name
			check.Nullable = base.nullable
			for _, column := range check.NoDefault {
				_, existed := base.numbers[column]
				if table.oid == base.oid {
					_, existed = base.byNumber[table.numbers[column]]
				}
				if !existed {
					check.New = append(check.New, column)
				}
			}
			changes = append(changes, check)
			for _, view := range table.referencingViews {
				if _, ok := released.byName[view]; ok {
					check.ViaView = view
					changes = append(changes, check)
				}
			}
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
