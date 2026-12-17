package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const autocommitSQL = "-- +goose NO TRANSACTION\n-- +goose Up\n"

func TestGooseAnnotations(t *testing.T) {
	for _, directive := range []string{
		"-- +goose NO TRANSACTION --", "-- +gooseNO TRANSACTION", "-- +goose NO TRANSACTION--",
		"-- +goose N--O TRANSACTION", "-- +goose ENVSUB ON", "-- +goose no transaction",
		"  -- +goose NO TRANSACTION", "-- +goose NO TRANSACTION ", "-- +GOOSE NO TRANSACTION",
	} {
		sql := directive + "\n-- +goose Up\nALTER TABLE records DROP COLUMN v;\nALTER TABLE records ADD COLUMN v text;"
		if _, err := planMigration(sql); err == nil || !strings.Contains(err.Error(), "Goose directive") {
			t.Errorf("expected to reject %q, got %v", directive, err)
		}
	}
	const canonical = "-- +goose Up\r\n-- +goose StatementBegin\r\nSELECT 1;\r\n-- +goose StatementEnd\r\n"
	if _, err := planMigration(canonical); err != nil {
		t.Fatal(err)
	}
}

func TestCheckPostgresConstraints(t *testing.T) {
	for _, tc := range []struct {
		expression string
		reject     bool
	}{
		{"new_a IS NOT NULL", true},
		{"NOT (new_b IS NULL)", true},
		{"existing > 0 AND new_a IS NOT NULL", true},
		{"new_a IS NOT NULL OR new_b IS NOT NULL", true},
		{"(existing > 0 AND new_a IS NOT NULL) OR new_b IS NOT NULL", true},
		{"new_a IS NOT NULL OR existing > 0", false},
		{"COALESCE(new_a, 0) IS NOT NULL", false},
		{"new_a IS NULL OR new_a > 0", false},
		{"new_a > 0", false},
		{"existing IS NOT NULL", false},
	} {
		input := fmt.Sprintf(`{"Checks":[{"Table":"items","Name":"ck","Expression":%q,"New":["new_a","new_b"]}]}`,
			tc.expression)
		err := checkPostgresConstraints(strings.NewReader(input), &bytes.Buffer{})
		if tc.reject {
			if err == nil || !strings.Contains(err.Error(), "items.ck rejects") {
				t.Errorf("expected rejection for %s, got %v", tc.expression, err)
			}
		} else if err != nil {
			t.Errorf("%s: %v", tc.expression, err)
		}
	}
}

func TestConstraintInput(t *testing.T) {
	for _, in := range []string{
		`{"Checks":[{"Table":"x","Name":"c","Expression":"a IS NOT NULL","NewColumns":["a"]}]}`,
		`{"Checks":[{"Table":"x","Expression":"a IS NOT NULL"}]}`,
		`{"Checks":[{"Name":"c","Expression":"a IS NOT NULL"}]}`,
		`{"Checks":[]}`,
	} {
		if err := checkPostgresConstraints(strings.NewReader(in), &bytes.Buffer{}); err == nil {
			t.Errorf("accepted malformed input %s", in)
		}
	}
}

func TestReleasedWrites(t *testing.T) {
	for _, tc := range []struct {
		sql, expression string
		reject, warn    bool
	}{
		{"INSERT INTO items DEFAULT VALUES", "a IS NOT NULL", true, false},
		{"INSERT INTO items (a) VALUES (1), (DEFAULT)", "a IS NOT NULL", true, false},
		{"INSERT INTO items (a) SELECT NULL::int", "a IS NOT NULL", true, false},
		{"INSERT INTO items (a) SELECT 1 UNION ALL SELECT NULL::int", "a IS NOT NULL", true, false},
		{"INSERT INTO items (a) SELECT NULL::int UNION SELECT 1", "a IS NOT NULL", true, false},
		{"INSERT INTO items (a) SELECT 1 UNION ALL VALUES (2), ($1)", "a IS NOT NULL", false, true},
		{"INSERT INTO items (a) SELECT 1 EXCEPT SELECT NULL::int", "a IS NOT NULL", false, true},
		{"INSERT INTO items (a) SELECT 1 INTERSECT SELECT NULL::int", "a IS NOT NULL", false, true},
		{"INSERT INTO items (a) SELECT NULL::int EXCEPT SELECT 1", "a IS NOT NULL", false, true},
		{"INSERT INTO items (a) SELECT NULL::int INTERSECT SELECT NULL::int", "a IS NOT NULL", false, true},
		{"INSERT INTO items (a) VALUES ('attached')", "a <> 'attached'", false, true},
		{"INSERT INTO items (a) VALUES (1)", "coalesce(b,0) > 0", false, true},
		{"INSERT INTO items (a,b) VALUES (1,DEFAULT),(DEFAULT,1)", "a IS NOT NULL OR b IS NOT NULL", false, false},
		{"WITH i AS (INSERT INTO items (b) VALUES (1) RETURNING b) INSERT INTO items (a) SELECT b FROM i",
			"a IS NOT NULL", true, false},
		{"UPDATE items SET a = DEFAULT", "a IS NOT NULL", true, false},
		{"UPDATE items SET (b, a) = (1, NULL)", "a IS NOT NULL", true, false},
		{"UPDATE items SET (b, a) = ROW(1, DEFAULT)", "a IS NOT NULL", true, false},
		{"UPDATE items SET (b, a) = (SELECT 1, NULL::int)", "a IS NOT NULL", true, false},
		{"UPDATE items SET (b, a) = ROW(NULL, 1)", "a IS NOT NULL", false, false},
		{"UPDATE items SET b = NULL", "a IS NOT NULL", false, false},
		{"UPDATE items SET a = $1::int", "a IS NOT NULL", false, true},
		{"INSERT INTO items (a) VALUES (NULLIF($1::text, ''))", "a IS NOT NULL", false, true},
		{"UPDATE items SET a = CASE WHEN $1 THEN NULL::int ELSE 1 END", "a IS NOT NULL", false, true},
		{"UPDATE items SET a = CASE WHEN $1 THEN 1 END", "a IS NOT NULL", false, true},
		{"UPDATE items SET a = CASE WHEN $1 THEN 1 ELSE NULLIF($2, 0) END", "a IS NOT NULL", false, true},
		{"UPDATE items SET a = CASE WHEN NULLIF($1, 0) IS NULL THEN 1 ELSE 2 END", "a IS NOT NULL", false, false},
		{"UPDATE items SET a = COALESCE(NULLIF($1, 0), 1)", "a IS NOT NULL", false, false},
		{"UPDATE items SET b = $1", "b IS NOT NULL", false, false},
		{"UPDATE other.items SET a = NULL", "a IS NOT NULL", false, false},
		{"WITH u AS (UPDATE items SET a = NULL RETURNING b) SELECT b FROM u", "a IS NOT NULL", true, false},
		{"INSERT INTO public.items (a,b) VALUES (1,2) ON CONFLICT (b) DO UPDATE SET a = NULL",
			"a IS NOT NULL", true, false},
		{"INSERT INTO items (a,b) VALUES (1,2) ON CONFLICT (b) DO UPDATE SET (b,a) = (2,NULL)",
			"a IS NOT NULL", true, false},
		{"INSERT INTO items (a,b) VALUES (1,2) ON CONFLICT (b) DO UPDATE SET b = NULL",
			"a IS NOT NULL", false, false},
		{"INSERT INTO items (a) VALUES (NULL)", "with_default IS NOT NULL", false, false},
		{"INSERT INTO items (with_default) VALUES (NULL)", "with_default IS NOT NULL", true, false},
	} {
		check := writeCheck{
			Migration: "change.sql", Schema: "public", Table: "items", Name: "ck", Expression: tc.expression,
			NoDefault: []string{"a", "b"}, Nullable: map[string]bool{"a": true, "b": false},
		}
		input, err := json.Marshal(map[string]any{
			"Queries": []map[string]string{{"Name": "WriteItem", "SQL": tc.sql}}, "Checks": []writeCheck{check},
		})
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err = checkPostgresConstraints(bytes.NewReader(input), &out)
		if tc.reject {
			if err == nil || !strings.Contains(err.Error(), "WriteItem") ||
				!strings.Contains(err.Error(), "would violate items.ck") {
				t.Errorf("expected rejection for %q, got %v", tc.sql, err)
			}
		} else if err != nil || strings.Contains(out.String(), "WriteItem") != tc.warn {
			t.Errorf("%q: got %v, warnings %s", tc.sql, err, out.String())
		}
	}
}

func TestPostgresMigrationPlan(t *testing.T) {
	for _, tc := range []struct {
		sql  string
		want migrationPlan
	}{
		{
			`CREATE INDEX idx ON app.records(id); DROP INDEX app.old, "old.two";`,
			migrationPlan{CreateOn: [][]string{{"app", "records"}}, Drop: [][]string{{"app", "old"}, {"old.two"}}},
		},
		{
			autocommitSQL + `DROP INDEX CONCURRENTLY IF EXISTS app."By Key";
CREATE UNIQUE INDEX CONCURRENTLY "By Key" ON app.records(id) WHERE active;`,
			migrationPlan{Build: []string{"app", "By Key"}},
		},
		{
			autocommitSQL + `ALTER TABLE records VALIDATE CONSTRAINT a, VALIDATE CONSTRAINT b;
DROP INDEX CONCURRENTLY IF EXISTS old_idx;`,
			migrationPlan{Retire: []string{"old_idx"}},
		},
		{"ALTER TABLE records ADD CONSTRAINT a CHECK (id > 0) NOT VALID;", migrationPlan{}},
		{"ALTER TABLE records ADD FOREIGN KEY (id) REFERENCES parent NOT VALID;", migrationPlan{}},
		{"CREATE TABLE archive AS SELECT id FROM records; ALTER TABLE archive ADD COLUMN ref int REFERENCES records(id);",
			migrationPlan{Constraints: []constraintStep{
				{Table: "archive", Statement: 2, Immediate: true, AfterLoad: true},
			}}},
		{"ALTER TABLE records ADD COLUMN n int DEFAULT NULL::int NOT NULL;",
			migrationPlan{Constraints: []constraintStep{
				{Table: "records", Statement: 1, MissingDefault: "n"},
			}}},
		{"ALTER TABLE records ADD COLUMN n int NOT NULL DEFAULT 1;", migrationPlan{}},
		{"ALTER TABLE records ADD COLUMN n bigserial NOT NULL;", migrationPlan{}},
		{"ALTER TABLE records ADD COLUMN n int GENERATED ALWAYS AS IDENTITY NOT NULL;", migrationPlan{}},
		{"ALTER TABLE records ADD COLUMN n int GENERATED ALWAYS AS (id + 1) STORED NOT NULL;", migrationPlan{}},
		{"ALTER TABLE records ADD COLUMN v int CHECK (v>0);",
			migrationPlan{Constraints: []constraintStep{{Table: "records", Statement: 1, Immediate: true}}}},
		{"ALTER TABLE records ADD CONSTRAINT fk FOREIGN KEY (id) REFERENCES parent; ALTER TABLE records DROP CONSTRAINT fk;",
			migrationPlan{Constraints: []constraintStep{
				{Table: "records", Statement: 1, Immediate: true}, {Table: "records", Statement: 2, DropConstraint: "fk"},
			}}},
		{"ALTER TABLE records ADD UNIQUE (id);", migrationPlan{CreateOn: [][]string{{"records"}}}},
		{"ALTER TABLE records ADD COLUMN id integer PRIMARY KEY;", migrationPlan{CreateOn: [][]string{{"records"}}}},
		{"ALTER TABLE records ADD CONSTRAINT uniq UNIQUE USING INDEX previous_idx;", migrationPlan{}},
		{"ALTER TABLE records VALIDATE CONSTRAINT a; ALTER TABLE records VALIDATE CONSTRAINT b;", migrationPlan{}},
		{"SET LOCAL lock_timeout = '1s'; ALTER TABLE records VALIDATE CONSTRAINT a;", migrationPlan{}},
		{"LOCK TABLE records IN ACCESS SHARE MODE; ALTER TABLE records VALIDATE CONSTRAINT a;", migrationPlan{}},
		{"LOCK TABLE records IN SHARE UPDATE EXCLUSIVE MODE; ALTER TABLE records VALIDATE CONSTRAINT a;", migrationPlan{}},
		{"ALTER TABLE records VALIDATE CONSTRAINT a; LOCK TABLE records;", migrationPlan{}},
	} {
		got, err := planMigration(tc.sql)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("plan for %q = %+v, %v, want %+v", tc.sql, got, err, tc.want)
		}
	}
}

func TestBackfillOrder(t *testing.T) {
	const alter = "ALTER TABLE app.records ADD COLUMN v int; "
	for _, write := range []string{
		"UPDATE app.records AS r SET v = r.id;",
		"DELETE FROM app.records WHERE id < 0;",
		"INSERT INTO archive SELECT id FROM app.records;",
		"WITH moved AS (DELETE FROM app.records RETURNING id) SELECT * FROM moved;",
		"MERGE INTO archive a USING app.records r ON a.id = r.id WHEN MATCHED THEN DELETE;",
		"CREATE TABLE archive AS SELECT id FROM app.records;",
	} {
		plan, err := planMigration(alter + write)
		if err != nil || !reflect.DeepEqual(plan.BackfillLocks, [][]string{{"app", "records"}}) {
			t.Errorf("expected app.records lock during %q, got %+v, %v", write, plan, err)
		}
	}
	for _, tc := range []struct {
		ddl   string
		table []string
	}{
		{"CREATE TABLE archive (id int REFERENCES app.records(id))", []string{"app", "records"}},
		{"CREATE TABLE archive (id int, FOREIGN KEY (id) REFERENCES app.records(id))", []string{"app", "records"}},
		{"ALTER TABLE records DISABLE TRIGGER guard", []string{"records"}},
		{"ALTER TABLE records ENABLE TRIGGER USER", []string{"records"}},
		{"ALTER TABLE records ALTER COLUMN v SET STORAGE EXTENDED", []string{"records"}},
		{"DROP TRIGGER guard ON records", []string{"records"}},
		{`DROP TRIGGER IF EXISTS "guard.v2" ON app."old.records"`, []string{"app", "old.records"}},
	} {
		plan, err := planMigration(tc.ddl + "; UPDATE archive SET v = id;")
		if err != nil || !reflect.DeepEqual(plan.BackfillLocks, [][]string{tc.table}) {
			t.Errorf("expected backfill lock after %q, got %+v, %v", tc.ddl, plan, err)
		}
	}
	for _, change := range []string{
		"ADD COLUMN id int REFERENCES app.records(id)",
		"ADD FOREIGN KEY (id) REFERENCES app.records(id) NOT VALID",
	} {
		plan, err := planMigration("ALTER TABLE archive " + change + "; INSERT INTO archive SELECT id FROM app.records;")
		if err != nil || !reflect.DeepEqual(plan.BackfillLocks, [][]string{{"archive"}, {"app", "records"}}) {
			t.Errorf("expected locks on both tables for %q, got %+v, %v", change, plan, err)
		}
	}
	for _, sql := range []string{
		"CREATE TABLE archive (id int REFERENCES app.records(id));",
		"INSERT INTO archive SELECT id FROM app.records; " +
			"ALTER TABLE archive ADD FOREIGN KEY (id) REFERENCES app.records(id) NOT VALID;",
		"UPDATE app.records SET id = 2; " + alter,
		alter + "INSERT INTO settings VALUES (1);",
		alter + "CREATE TABLE archive AS SELECT id FROM app.records WITH NO DATA;",
		"ALTER TABLE app.records VALIDATE CONSTRAINT ck; UPDATE app.records SET id = 2;",
		"ALTER TABLE app.records ALTER COLUMN id SET STATISTICS 100; UPDATE app.records SET id = 2;",
		"ALTER TABLE app.records ALTER COLUMN id RESET (n_distinct); UPDATE app.records SET id = 2;",
		"ALTER TABLE app.records CLUSTER ON by_id; UPDATE app.records SET id = 2;",
		"LOCK TABLE app.records IN ACCESS SHARE MODE; DELETE FROM app.records;",
	} {
		if plan, err := planMigration(sql); err != nil || len(plan.BackfillLocks) != 0 {
			t.Errorf("unexpected backfill lock for %q: %+v, %v", sql, plan, err)
		}
	}
}

func TestConstraintAfterLoad(t *testing.T) {
	const fk = "ALTER TABLE app.archive ADD FOREIGN KEY (id) REFERENCES records(id);"
	for _, tc := range []struct {
		load string
		want bool
	}{
		{"INSERT INTO archive SELECT id FROM records;", true},
		{"CREATE TABLE app.archive AS SELECT id FROM records;", true},
		{"SELECT id INTO app.archive FROM records;", true},
		{"MERGE INTO archive a USING records r ON a.id=r.id WHEN NOT MATCHED THEN INSERT VALUES (r.id);", true},
		{"MERGE INTO archive a USING records r ON a.id=r.id WHEN MATCHED THEN DELETE;", false},
		{"WITH copied AS (INSERT INTO app.archive SELECT id FROM records RETURNING id) SELECT id FROM copied;", true},
		{"CREATE TABLE app.archive AS SELECT id FROM records WITH NO DATA;", false},
		{"INSERT INTO other.archive SELECT id FROM records;", false},
		{"INSERT INTO other_table SELECT id FROM app.archive;", false},
	} {
		plan, err := planMigration(tc.load + " " + fk)
		if err != nil || len(plan.Constraints) != 1 || plan.Constraints[0].AfterLoad != tc.want {
			t.Errorf("unexpected constraint plan after %q: %+v, %v", tc.load, plan, err)
		}
	}
}

func TestValidationOrder(t *testing.T) {
	const validate = "ALTER TABLE records VALIDATE CONSTRAINT a;"
	const create = "CREATE TRIGGER tr BEFORE INSERT ON records FOR EACH ROW EXECUTE FUNCTION sync_x();"
	for _, stmt := range []string{
		create,
		"DROP TRIGGER tr ON records;",
		"ALTER TRIGGER tr ON records RENAME TO renamed;",
		"-- +goose StatementBegin\nDO $$ BEGIN " + create + " END $$;\n-- +goose StatementEnd",
		"SELECT install_trigger();",
	} {
		_, err := planMigration(stmt + "\n" + validate)
		if err == nil || !strings.Contains(err.Error(), "separate transaction") {
			t.Errorf("expected rejection before validation for %q, got %v", stmt, err)
		}
		if _, err := planMigration(validate + "\n" + stmt); err != nil {
			t.Errorf("unexpected rejection after validation for %q: %v", stmt, err)
		}
	}
}

func TestRejectUnsafePostgresMigrations(t *testing.T) {
	const drop = "DROP INDEX CONCURRENTLY IF EXISTS idx;\n"
	const build = drop + "CREATE INDEX CONCURRENTLY idx ON records(id);\n"
	for _, tc := range []struct{ sql, want string }{
		{"BEGIN; SELECT 1; COMMIT;", "Goose"},
		{"CREATE INDEX CONCURRENTLY idx ON records(id);", "NO TRANSACTION"},
		{"DROP INDEX CONCURRENTLY idx;", "NO TRANSACTION"},
		{"ALTER TABLE records ADD CONSTRAINT a CHECK (id > 0) NOT VALID; ALTER TABLE records VALIDATE CONSTRAINT a;",
			"separate transaction"},
		{"ALTER TABLE records VALIDATE CONSTRAINT a; DROP TRIGGER tr ON records; " +
			"ALTER TABLE records VALIDATE CONSTRAINT b;", "separate transaction"},
		{"LOCK TABLE records; ALTER TABLE records VALIDATE CONSTRAINT a;", "separate transaction"},
		{"LOCK TABLE records IN SHARE MODE; ALTER TABLE records VALIDATE CONSTRAINT a;", "separate transaction"},
		{"LOCK TABLE records IN ACCESS EXCLUSIVE MODE; ALTER TABLE records VALIDATE CONSTRAINT a;",
			"separate transaction"},
		{"ALTER TABLE records RENAME TO moved; ALTER TABLE moved VALIDATE CONSTRAINT a;", "separate transaction"},
		{"ALTER TABLE records RENAME COLUMN v TO w; ALTER TABLE records VALIDATE CONSTRAINT a;",
			"separate transaction"},
		{autocommitSQL + "DROP INDEX idx;", "DROP INDEX CONCURRENTLY IF EXISTS"},
		{autocommitSQL + "DROP INDEX CONCURRENTLY idx;", "IF EXISTS"},
		{autocommitSQL + drop + drop, "one DROP INDEX"},
		{autocommitSQL + "CREATE INDEX CONCURRENTLY idx ON records(id);", "same name"},
		{autocommitSQL + drop + "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx ON records(id);", "without IF NOT EXISTS"},
		{autocommitSQL + drop + "CREATE INDEX CONCURRENTLY idx ON other.records(id);", "same name"},
		{autocommitSQL + build + build, "one new index"},
		{autocommitSQL + "UPDATE records SET value=value+1;\n" + build, "NO TRANSACTION"},
		{autocommitSQL + "CALL migrate_records();", "NO TRANSACTION"},
		{autocommitSQL + "ALTER TABLE records ADD COLUMN v int;", "NO TRANSACTION"},
	} {
		if _, err := planMigration(tc.sql); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("plan for %q got %v, want %q", tc.sql, err, tc.want)
		}
	}
}
