package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	pg "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
	"google.golang.org/protobuf/reflect/protopath"
	"google.golang.org/protobuf/reflect/protorange"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type indexPlan struct {
	Build    []string
	Retire   []string
	CreateOn [][]string
	Drop     [][]string
}

func postgresPlan(files []string, out io.Writer) error {
	plans := make(map[string]indexPlan)
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		plan, err := planIndexes(string(data))
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(path), err)
		}
		plans[filepath.Base(path)] = plan
	}
	return json.NewEncoder(out).Encode(plans)
}

func gooseAutocommit(sql string) (bool, error) {
	autocommit := false
	for line := range strings.Lines(sql) {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") || !strings.Contains(strings.ToLower(line), "+goose") {
			continue
		}
		line = strings.TrimRight(line, "\r\n")
		switch line {
		case "-- +goose Up", "-- +goose StatementBegin", "-- +goose StatementEnd":
		case "-- +goose NO TRANSACTION":
			autocommit = true
		default:
			return false, fmt.Errorf("unsupported Goose directive %q. Use canonical Goose annotations", line)
		}
	}
	return autocommit, nil
}

func planIndexes(sql string) (indexPlan, error) {
	var plan indexPlan
	autocommit, err := gooseAutocommit(sql)
	if err != nil {
		return plan, err
	}
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return plan, err
	}
	var cleanup []string
	var validates, changes, otherWork bool
	for _, raw := range tree.Stmts {
		stmt := raw.Stmt
		if alter := stmt.GetAlterTableStmt(); alter != nil {
			for _, cmd := range alter.Cmds {
				change := cmd.GetAlterTableCmd()
				if change.GetSubtype() == pg.AlterTableType_AT_ValidateConstraint {
					if otherWork {
						return plan, fmt.Errorf("run VALIDATE CONSTRAINT before other work or in a separate transaction")
					}
					validates = true
				} else {
					changes = true
				}
				if buildsUniqueIndex(change.GetDef()) {
					table := alter.Relation
					plan.CreateOn = append(plan.CreateOn, relationName(table.Schemaname, table.Relname))
				}
			}
		} else if !autocommit && !stmt.GetVariableSetStmt().GetIsLocal() {
			const shareLock = 5
			if lock := stmt.GetLockStmt(); lock == nil || lock.Mode >= shareLock {
				otherWork = true
			}
		}
		switch {
		case stmt.GetTransactionStmt() != nil:
			return plan, fmt.Errorf("let Goose control transaction boundaries")
		case stmt.GetIndexStmt() != nil:
			idx := stmt.GetIndexStmt()
			table := idx.Relation
			if !autocommit {
				if idx.Concurrent {
					return plan, fmt.Errorf("CREATE INDEX CONCURRENTLY requires a NO TRANSACTION migration")
				}
				plan.CreateOn = append(plan.CreateOn, relationName(table.Schemaname, table.Relname))
				continue
			}
			name := relationName(table.Schemaname, idx.Idxname)
			if !idx.Concurrent || idx.IfNotExists || idx.Idxname == "" || len(tree.Stmts) != 2 ||
				!slices.Equal(cleanup, name) {
				return plan, fmt.Errorf("use one new index per file: DROP INDEX CONCURRENTLY IF EXISTS " +
					"followed by CREATE INDEX CONCURRENTLY with the same name, without IF NOT EXISTS")
			}
			plan.Build = name
		case stmt.GetDropStmt().GetRemoveType() == pg.ObjectType_OBJECT_INDEX:
			drop := stmt.GetDropStmt()
			if drop.Concurrent && !autocommit {
				return plan, fmt.Errorf("DROP INDEX CONCURRENTLY requires a NO TRANSACTION migration")
			}
			if autocommit && (!drop.Concurrent || !drop.MissingOk || len(drop.Objects) != 1 || cleanup != nil) {
				return plan, fmt.Errorf("use one DROP INDEX CONCURRENTLY IF EXISTS per NO TRANSACTION migration")
			}
			for _, obj := range drop.Objects {
				var name []string
				for _, part := range obj.GetList().GetItems() {
					name = append(name, part.GetString_().GetSval())
				}
				if autocommit {
					cleanup = name
				} else {
					plan.Drop = append(plan.Drop, name)
				}
			}
		case autocommit && (stmt.GetAlterTableStmt() == nil || changes || cleanup != nil):
			return plan, fmt.Errorf("NO TRANSACTION allows a concurrent index build or constraint " +
				"validations followed by an optional concurrent index drop")
		}
	}
	if validates && changes {
		return plan, fmt.Errorf("run VALIDATE CONSTRAINT in a separate transaction from other table changes")
	}
	if plan.Build == nil {
		plan.Retire = cleanup
	}
	return plan, nil
}

func buildsUniqueIndex(def *pg.Node) bool {
	if column := def.GetColumnDef(); column != nil {
		return slices.ContainsFunc(column.Constraints, buildsUniqueIndex)
	}
	c := def.GetConstraint()
	return c.GetIndexname() == "" &&
		(c.GetContype() == pg.ConstrType_CONSTR_UNIQUE || c.GetContype() == pg.ConstrType_CONSTR_PRIMARY)
}

func relationName(schema, name string) []string {
	if schema == "" {
		return []string{name}
	}
	return []string{schema, name}
}

type writeCheck struct {
	Migration, Schema, Table, Name, Expression string
	NoDefault, New                             []string
	Nullable                                   map[string]bool
}

type releasedWrite struct {
	query, schema, operation         string
	targets, defaults, nulls, params []string
}

func checkPostgresConstraints(in io.Reader, out io.Writer) error {
	var request struct {
		Queries []struct{ Name, SQL string }
		Checks  []writeCheck
	}
	if err := json.NewDecoder(in).Decode(&request); err != nil {
		return err
	}
	writes := make(map[string][]releasedWrite)
	for _, q := range request.Queries {
		if err := collectWrites(writes, q.Name, q.SQL); err != nil {
			return fmt.Errorf("parse released query %s: %w", q.Name, err)
		}
	}
	var warnings []string
	for _, check := range request.Checks {
		tree, err := pgquery.Parse("SELECT " + check.Expression)
		if err != nil {
			return fmt.Errorf("parse CHECK %s.%s: %w", check.Table, check.Name, err)
		}
		if len(tree.Stmts) != 1 || len(tree.Stmts[0].Stmt.GetSelectStmt().GetTargetList()) != 1 {
			return fmt.Errorf("expected one CHECK expression for %s.%s", check.Table, check.Name)
		}
		expr := tree.Stmts[0].Stmt.GetSelectStmt().GetTargetList()[0].GetResTarget().GetVal()
		if rejectsNulls(expr, check.New) {
			return fmt.Errorf("%s: constraint %s.%s rejects inserts omitting new columns %s. "+
				"Provide a compatible default or defer the constraint", check.Migration, check.Table, check.Name,
				strings.Join(check.New, ", "))
		}
		for _, w := range writes[check.Table] {
			if w.schema != "" && w.schema != check.Schema {
				continue
			}
			warning, err := w.check(check, expr)
			if err != nil {
				return err
			}
			if warning != "" {
				warnings = append(warnings, warning)
			}
		}
	}
	slices.Sort(warnings)
	return json.NewEncoder(out).Encode(slices.Compact(warnings))
}

func assignmentValue(value *pg.Node) *pg.Node {
	if target := value.GetResTarget(); target != nil {
		value = target.GetVal()
	}
	if ref := value.GetMultiAssignRef(); ref != nil {
		source := ref.GetSource()
		fields := source.GetRowExpr().GetArgs()
		if subquery := source.GetSubLink(); subquery != nil {
			fields = subquery.GetSubselect().GetSelectStmt().GetTargetList()
		}
		if i := int(ref.GetColno()) - 1; i >= 0 && i < len(fields) {
			return assignmentValue(fields[i])
		}
	}
	return value
}

func insertRows(selection *pg.SelectStmt, visit func([]*pg.Node)) {
	if selection.GetOp() == pg.SetOperation_SETOP_UNION {
		insertRows(selection.GetLarg(), visit)
		insertRows(selection.GetRarg(), visit)
		return
	}
	if len(selection.GetValuesLists()) == 0 {
		visit(selection.GetTargetList())
	}
	for _, row := range selection.GetValuesLists() {
		visit(row.GetList().GetItems())
	}
}

func collectWrites(writes map[string][]releasedWrite, name, sql string) error {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return err
	}
	record := func(rel *pg.RangeVar, operation string, cols, values []*pg.Node) {
		w := releasedWrite{query: name, schema: rel.Schemaname, operation: operation}
		for i, col := range cols {
			column := col.GetResTarget().GetName()
			w.targets = append(w.targets, column)
			if i >= len(values) {
				continue
			}
			value := assignmentValue(values[i])
			for value.GetTypeCast() != nil {
				value = value.GetTypeCast().GetArg()
			}
			switch {
			case value.GetSetToDefault() != nil:
				w.defaults = append(w.defaults, column)
			case value.GetAConst().GetIsnull():
				w.nulls = append(w.nulls, column)
			case value.GetParamRef() != nil:
				w.params = append(w.params, column)
			}
		}
		writes[rel.Relname] = append(writes[rel.Relname], w)
	}
	return protorange.Range(tree.ProtoReflect(), func(path protopath.Values) error {
		msg, ok := path.Index(-1).Value.Interface().(protoreflect.Message)
		if !ok {
			return nil
		}
		switch s := msg.Interface().(type) {
		case *pg.InsertStmt:
			if len(s.Cols) == 0 && s.SelectStmt != nil {
				return fmt.Errorf("INSERT into %s needs explicit column names", s.Relation.Relname)
			}
			insertRows(s.GetSelectStmt().GetSelectStmt(), func(values []*pg.Node) {
				record(s.Relation, "INSERT", s.Cols, values)
			})
			if targets := s.GetOnConflictClause().GetTargetList(); len(targets) > 0 {
				record(s.Relation, "ON CONFLICT DO UPDATE", targets, targets)
			}
		case *pg.UpdateStmt:
			record(s.Relation, "UPDATE", s.TargetList, s.TargetList)
		}
		return nil
	})
}

func (w releasedWrite) check(c writeCheck, expr *pg.Node) (string, error) {
	insert := w.operation == "INSERT"
	nulls := slices.Clone(w.nulls)
	for _, col := range c.NoDefault {
		if (insert && !slices.Contains(w.targets, col)) || slices.Contains(w.defaults, col) {
			nulls = append(nulls, col)
		}
	}
	if rejectsNulls(expr, nulls) {
		return "", fmt.Errorf("%s: released query %s (%s) would violate %s.%s (%s) without a trigger. "+
			"Defer this change until released writes satisfy the constraint directly",
			c.Migration, w.query, w.operation, c.Table, c.Name, c.Expression)
	}
	for _, col := range w.params {
		if c.Nullable[col] {
			nulls = append(nulls, col)
		}
	}
	if rejectsNulls(expr, nulls) {
		return fmt.Sprintf("%s: verify parameters in released query %s (%s) cannot pass NULL to %s.%s (%s)",
			c.Migration, w.query, w.operation, c.Table, c.Name, c.Expression), nil
	}
	return "", nil
}

func rejectsNulls(expr *pg.Node, nulls []string) bool {
	if test := expr.GetNullTest(); test != nil {
		return test.Nulltesttype == pg.NullTestType_IS_NOT_NULL && nullColumn(test.Arg, nulls)
	}
	b := expr.GetBoolExpr()
	if b == nil {
		return false
	}
	switch b.Boolop {
	case pg.BoolExprType_AND_EXPR:
		for _, arg := range b.Args {
			if rejectsNulls(arg, nulls) {
				return true
			}
		}
	case pg.BoolExprType_OR_EXPR:
		for _, arg := range b.Args {
			if !rejectsNulls(arg, nulls) {
				return false
			}
		}
		return true
	case pg.BoolExprType_NOT_EXPR:
		test := b.Args[0].GetNullTest()
		return test != nil && test.Nulltesttype == pg.NullTestType_IS_NULL && nullColumn(test.Arg, nulls)
	default:
		return false
	}
	return false
}

func nullColumn(expr *pg.Node, nulls []string) bool {
	fields := expr.GetColumnRef().GetFields()
	return len(fields) == 1 && slices.Contains(nulls, fields[0].GetString_().GetSval())
}
