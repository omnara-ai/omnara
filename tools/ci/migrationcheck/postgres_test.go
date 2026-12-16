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
		if _, err := planIndexes(sql); err == nil || !strings.Contains(err.Error(), "Goose directive") {
			t.Errorf("expected to reject %q, got %v", directive, err)
		}
	}
	const canonical = "-- +goose Up\r\n-- +goose StatementBegin\r\nSELECT 1;\r\n-- +goose StatementEnd\r\n"
	if _, err := planIndexes(canonical); err != nil {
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
		{"INSERT INTO items (a) SELECT 1 EXCEPT SELECT NULL::int", "a IS NOT NULL", false, false},
		{"INSERT INTO items (a) SELECT 1 INTERSECT SELECT NULL::int", "a IS NOT NULL", false, false},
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

func TestPostgresIndexPlan(t *testing.T) {
	for _, tc := range []struct {
		sql  string
		want indexPlan
	}{
		{
			`CREATE INDEX idx ON app.records(id); DROP INDEX app.old, "old.two";`,
			indexPlan{CreateOn: [][]string{{"app", "records"}}, Drop: [][]string{{"app", "old"}, {"old.two"}}},
		},
		{
			autocommitSQL + `DROP INDEX CONCURRENTLY IF EXISTS app."By Key";
CREATE UNIQUE INDEX CONCURRENTLY "By Key" ON app.records(id) WHERE active;`,
			indexPlan{Build: []string{"app", "By Key"}},
		},
		{
			autocommitSQL + `ALTER TABLE records VALIDATE CONSTRAINT a, VALIDATE CONSTRAINT b;
DROP INDEX CONCURRENTLY IF EXISTS old_idx;`,
			indexPlan{Retire: []string{"old_idx"}},
		},
		{"ALTER TABLE records ADD CONSTRAINT a CHECK (id > 0) NOT VALID;", indexPlan{}},
		{"ALTER TABLE records ADD UNIQUE (id);", indexPlan{CreateOn: [][]string{{"records"}}}},
		{"ALTER TABLE records ADD COLUMN id integer PRIMARY KEY;", indexPlan{CreateOn: [][]string{{"records"}}}},
		{"ALTER TABLE records ADD CONSTRAINT uniq UNIQUE USING INDEX previous_idx;", indexPlan{}},
		{"ALTER TABLE records VALIDATE CONSTRAINT a; ALTER TABLE records VALIDATE CONSTRAINT b;", indexPlan{}},
		{"SET LOCAL lock_timeout = '1s'; ALTER TABLE records VALIDATE CONSTRAINT a;", indexPlan{}},
		{"LOCK TABLE records IN ACCESS SHARE MODE; ALTER TABLE records VALIDATE CONSTRAINT a;", indexPlan{}},
		{"LOCK TABLE records IN SHARE UPDATE EXCLUSIVE MODE; ALTER TABLE records VALIDATE CONSTRAINT a;", indexPlan{}},
		{"ALTER TABLE records VALIDATE CONSTRAINT a; LOCK TABLE records;", indexPlan{}},
	} {
		got, err := planIndexes(tc.sql)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("plan for %q = %+v, %v, want %+v", tc.sql, got, err, tc.want)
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
		_, err := planIndexes(stmt + "\n" + validate)
		if err == nil || !strings.Contains(err.Error(), "separate transaction") {
			t.Errorf("expected rejection before validation for %q, got %v", stmt, err)
		}
		if _, err := planIndexes(validate + "\n" + stmt); err != nil {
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
		if _, err := planIndexes(tc.sql); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("plan for %q got %v, want %q", tc.sql, err, tc.want)
		}
	}
}
