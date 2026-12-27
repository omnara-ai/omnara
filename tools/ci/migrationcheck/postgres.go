package main

import (
	"cmp"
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

type constraintStep struct {
	Schema, Table, SetNotNull, DropConstraint string
	MissingDefault                            string
	Statement                                 int
	Immediate, AfterLoad                      bool
}

type migrationPlan struct {
	BackfillLocks [][]string
	Constraints   []constraintStep
	Build         []string
	Retire        []string
	CreateOn      [][]string
	Drop          [][]string
}

func postgresPlan(files []string, out io.Writer) error {
	plans := make(map[string]migrationPlan)
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		plan, err := planMigration(string(data))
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

const shareLock = 5

func planMigration(sql string) (migrationPlan, error) {
	var plan migrationPlan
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
	for i, raw := range tree.Stmts {
		stmt := raw.Stmt
		if alter := stmt.GetAlterTableStmt(); alter != nil {
			table := alter.Relation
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
					plan.CreateOn = append(plan.CreateOn, relationName(table.Schemaname, table.Relname))
				}
				plan.addConstraint(table, change, tree.Stmts[:i])
			}
		} else if !autocommit && !stmt.GetVariableSetStmt().GetIsLocal() {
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
				name := dropObjectName(obj)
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
	if !autocommit {
		plan.BackfillLocks = locksBeforeBackfill(tree.Stmts)
	}
	if plan.Build == nil {
		plan.Retire = cleanup
	}
	return plan, nil
}

func (plan *migrationPlan) addConstraint(table *pg.RangeVar, change *pg.AlterTableCmd, prior []*pg.RawStmt) {
	step := constraintStep{Schema: table.Schemaname, Table: table.Relname, Statement: len(prior) + 1}
	def := change.GetDef()
	switch {
	case change.GetSubtype() == pg.AlterTableType_AT_SetNotNull:
		step.SetNotNull = change.Name
	case change.GetSubtype() == pg.AlterTableType_AT_DropConstraint:
		step.DropConstraint = change.Name
	case change.GetSubtype() == pg.AlterTableType_AT_AddColumn && needsInlineDefault(def.GetColumnDef()):
		step.MissingDefault = def.GetColumnDef().Colname
	case validatesImmediately(def):
		step.Immediate = true
	default:
		return
	}
	if step.MissingDefault != "" || slices.ContainsFunc(constraintNodes(def), func(node *pg.Node) bool {
		return node.GetConstraint().GetPktable() != nil
	}) {
		step.AfterLoad = slices.ContainsFunc(prior, func(prev *pg.RawStmt) bool { return bulkWrite(prev.Stmt, table) })
	}
	plan.Constraints = append(plan.Constraints, step)
}

func dropObjectName(obj *pg.Node) []string {
	var name []string
	for _, part := range obj.GetList().GetItems() {
		name = append(name, part.GetString_().GetSval())
	}
	return name
}

func locksBeforeBackfill(statements []*pg.RawStmt) [][]string {
	var tables [][]string
	add := func(table *pg.RangeVar) {
		tables = append(tables, relationName(table.Schemaname, table.Relname))
	}
	addReferences := func(def *pg.Node) {
		for _, node := range constraintNodes(def) {
			if parent := node.GetConstraint().GetPktable(); parent != nil {
				add(parent)
			}
		}
	}
	var laterWrite bool
	for _, raw := range slices.Backward(statements) {
		stmt := raw.Stmt
		if !laterWrite {
			laterWrite = bulkWrite(stmt, nil)
			continue
		}
		switch {
		case stmt.GetCreateStmt() != nil:
			for _, def := range stmt.GetCreateStmt().TableElts {
				addReferences(def)
			}
		case stmt.GetAlterTableStmt() != nil:
			alter := stmt.GetAlterTableStmt()
			if slices.ContainsFunc(alter.Cmds, blocksWrites) {
				add(alter.Relation)
			}
			for _, cmd := range alter.Cmds {
				addReferences(cmd.GetAlterTableCmd().GetDef())
			}
		case stmt.GetRenameStmt().GetRelation() != nil:
			add(stmt.GetRenameStmt().Relation)
		case stmt.GetCreateTrigStmt() != nil:
			add(stmt.GetCreateTrigStmt().Relation)
		case stmt.GetDropStmt().GetRemoveType() == pg.ObjectType_OBJECT_TRIGGER:
			for _, obj := range stmt.GetDropStmt().Objects {
				if name := dropObjectName(obj); len(name) >= 2 {
					tables = append(tables, name[:len(name)-1])
				}
			}
		case stmt.GetLockStmt().GetMode() >= shareLock:
			for _, target := range stmt.GetLockStmt().Relations {
				add(target.GetRangeVar())
			}
		}
	}
	return tables
}

func blocksWrites(cmd *pg.Node) bool {
	switch cmd.GetAlterTableCmd().GetSubtype() {
	case pg.AlterTableType_AT_ValidateConstraint, pg.AlterTableType_AT_SetStatistics,
		pg.AlterTableType_AT_SetOptions, pg.AlterTableType_AT_ResetOptions,
		pg.AlterTableType_AT_ClusterOn, pg.AlterTableType_AT_DropCluster:
		return false
	default:
		return true
	}
}

func bulkWrite(stmt *pg.Node, loadTarget *pg.RangeVar) bool {
	matches := func(dst *pg.RangeVar) bool {
		return loadTarget == nil || dst.Relname == loadTarget.Relname &&
			(dst.Schemaname == "" || loadTarget.Schemaname == "" || dst.Schemaname == loadTarget.Schemaname)
	}
	if loadTarget == nil && (stmt.GetUpdateStmt() != nil || stmt.GetDeleteStmt() != nil || stmt.GetMergeStmt() != nil) {
		return true
	}
	if into := stmt.GetCreateTableAsStmt().GetInto(); into != nil {
		return !into.SkipData && matches(into.Rel)
	}
	if into := stmt.GetSelectStmt().GetIntoClause(); into != nil && matches(into.Rel) {
		return true
	}
	with := stmt.GetSelectStmt().GetWithClause()
	if merge := stmt.GetMergeStmt(); merge != nil {
		if matches(merge.Relation) && slices.ContainsFunc(merge.MergeWhenClauses, func(when *pg.Node) bool {
			return when.GetMergeWhenClause().GetCommandType() == pg.CmdType_CMD_INSERT
		}) {
			return true
		}
		with = merge.WithClause
	} else if insert := stmt.GetInsertStmt(); insert != nil {
		selection := insert.SelectStmt.GetSelectStmt()
		if selection != nil && len(selection.ValuesLists) == 0 && matches(insert.Relation) {
			return true
		}
		with = insert.WithClause
	} else if update := stmt.GetUpdateStmt(); update != nil {
		with = update.WithClause
	} else if del := stmt.GetDeleteStmt(); del != nil {
		with = del.WithClause
	}
	return slices.ContainsFunc(with.GetCtes(), func(cte *pg.Node) bool {
		return bulkWrite(cte.GetCommonTableExpr().GetCtequery(), loadTarget)
	})
}

func needsInlineDefault(column *pg.ColumnDef) bool {
	if names := column.GetTypeName().GetNames(); len(names) == 1 {
		switch names[0].GetString_().GetSval() {
		case "smallserial", "serial", "bigserial", "serial2", "serial4", "serial8":
			return false
		}
	}
	required := false
	for _, node := range column.GetConstraints() {
		c := node.GetConstraint()
		switch c.GetContype() {
		case pg.ConstrType_CONSTR_NOTNULL:
			required = true
		case pg.ConstrType_CONSTR_IDENTITY, pg.ConstrType_CONSTR_GENERATED:
			return false
		case pg.ConstrType_CONSTR_DEFAULT:
			if !assignmentValue(c.GetRawExpr()).GetAConst().GetIsnull() {
				return false
			}
		default:
			continue
		}
	}
	return required
}

func constraintNodes(def *pg.Node) []*pg.Node {
	if col := def.GetColumnDef(); col != nil {
		return col.Constraints
	}
	return []*pg.Node{def}
}

func validatesImmediately(def *pg.Node) bool {
	if column := def.GetColumnDef(); column != nil {
		return slices.ContainsFunc(column.Constraints, validatesImmediately)
	}
	c := def.GetConstraint()
	return !c.GetSkipValidation() &&
		(c.GetContype() == pg.ConstrType_CONSTR_CHECK || c.GetContype() == pg.ConstrType_CONSTR_FOREIGN)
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
	NoDefault, New, ChangedDefaults            []string
	ProofFor, ViaView                          string
	Recheck, DefaultsOnly                      bool
	Nullable                                   map[string]bool
}

type releasedWrite struct {
	query, schema, operation                string
	targets, defaults, nulls, possibleNulls []string
	setOperation                            bool
}

func checkPostgresConstraints(in io.Reader, out io.Writer) error {
	var request struct {
		Queries []struct{ Name, SQL string }
		Checks  []writeCheck
	}
	decoder := json.NewDecoder(in)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("expected a single PostgreSQL check request")
	}
	if len(request.Checks) == 0 {
		return fmt.Errorf("missing PostgreSQL checks")
	}
	writes := make(map[string][]releasedWrite)
	for _, q := range request.Queries {
		if q.Name == "" || q.SQL == "" {
			return fmt.Errorf("released query requires Name and SQL")
		}
		if err := collectWrites(writes, q.Name, q.SQL); err != nil {
			return fmt.Errorf("parse released query %s: %w", q.Name, err)
		}
	}
	var warnings []string
	for _, check := range request.Checks {
		if check.Table == "" || check.Name == "" || check.Expression == "" {
			return fmt.Errorf("constraint check requires Table, Name and Expression")
		}
		tree, err := pgquery.Parse("SELECT " + check.Expression)
		if err != nil {
			return fmt.Errorf("parse CHECK %s.%s: %w", check.Table, check.Name, err)
		}
		if len(tree.Stmts) != 1 || len(tree.Stmts[0].Stmt.GetSelectStmt().GetTargetList()) != 1 {
			return fmt.Errorf("expected one CHECK expression for %s.%s", check.Table, check.Name)
		}
		expr := tree.Stmts[0].Stmt.GetSelectStmt().GetTargetList()[0].GetResTarget().GetVal()
		if check.ProofFor != "" {
			if rejects, _ := nullRejection(expr, []string{check.ProofFor}); !rejects {
				return fmt.Errorf("%s: validate a CHECK proving %s.%s IS NOT NULL before SET NOT NULL",
					check.Migration, check.Table, check.ProofFor)
			}
			continue
		}
		rejects, understood := nullRejection(expr, check.New)
		if rejects {
			return fmt.Errorf("%s: constraint %s.%s rejects inserts omitting new columns %s. "+
				"Provide a compatible default or defer the constraint", check.Migration, check.Table, check.Name,
				strings.Join(check.New, ", "))
		}
		review := !understood && !check.Recheck
		for _, w := range writes[cmp.Or(check.ViaView, check.Table)] {
			if w.schema != "" && w.schema != check.Schema {
				continue
			}
			if review {
				warnings = append(warnings, fmt.Sprintf("%s: review CHECK %s.%s against released writes such as %s",
					check.Migration, check.Table, check.Name, w.query))
				review = false
			}
			for _, col := range check.ChangedDefaults {
				if w.usesDefault(col) {
					warnings = append(warnings, fmt.Sprintf("%s: released query %s uses the changed default "+
						"for %s.%s. Review CHECK %s (%s)", check.Migration, w.query,
						check.Table, col, check.Name, check.Expression))
				}
			}
			if check.DefaultsOnly {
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
	for value.GetTypeCast() != nil {
		value = value.GetTypeCast().GetArg()
	}
	return value
}

func nullableInput(value *pg.Node) bool {
	if c := value.GetCaseExpr(); c != nil {
		if c.Defresult == nil || nullableInput(assignmentValue(c.Defresult)) {
			return true
		}
		return slices.ContainsFunc(c.Args, func(arm *pg.Node) bool {
			return nullableInput(assignmentValue(arm.GetCaseWhen().GetResult()))
		})
	}
	return value.GetParamRef() != nil || value.GetAConst().GetIsnull() ||
		value.GetAExpr().GetKind() == pg.A_Expr_Kind_AEXPR_NULLIF
}

func insertRows(selection *pg.SelectStmt, visit func([]*pg.Node, bool)) {
	if selection.GetOp() == pg.SetOperation_SETOP_UNION {
		insertRows(selection.GetLarg(), visit)
		insertRows(selection.GetRarg(), visit)
		return
	}
	if len(selection.GetValuesLists()) == 0 {
		visit(selection.GetTargetList(), selection.GetOp() == pg.SetOperation_SETOP_EXCEPT ||
			selection.GetOp() == pg.SetOperation_SETOP_INTERSECT)
	}
	for _, row := range selection.GetValuesLists() {
		visit(row.GetList().GetItems(), false)
	}
}

func collectWrites(writes map[string][]releasedWrite, name, sql string) error {
	tree, err := pgquery.Parse(sql)
	if err != nil {
		return err
	}
	record := func(rel *pg.RangeVar, operation string, cols, values []*pg.Node, setOp bool) {
		w := releasedWrite{query: name, schema: rel.Schemaname, operation: operation, setOperation: setOp}
		for i, col := range cols {
			column := col.GetResTarget().GetName()
			w.targets = append(w.targets, column)
			if i >= len(values) {
				continue
			}
			value := assignmentValue(values[i])
			switch {
			case value.GetSetToDefault() != nil:
				w.defaults = append(w.defaults, column)
			case value.GetAConst().GetIsnull():
				w.nulls = append(w.nulls, column)
			case nullableInput(value):
				w.possibleNulls = append(w.possibleNulls, column)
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
			insertRows(s.GetSelectStmt().GetSelectStmt(), func(values []*pg.Node, setOp bool) {
				record(s.Relation, "INSERT", s.Cols, values, setOp)
			})
			if targets := s.GetOnConflictClause().GetTargetList(); len(targets) > 0 {
				record(s.Relation, "ON CONFLICT DO UPDATE", targets, targets, false)
			}
		case *pg.UpdateStmt:
			record(s.Relation, "UPDATE", s.TargetList, s.TargetList, false)
		}
		return nil
	})
}

func (w releasedWrite) usesDefault(col string) bool {
	return (w.operation == "INSERT" && !slices.Contains(w.targets, col)) || slices.Contains(w.defaults, col)
}

func (w releasedWrite) check(c writeCheck, expr *pg.Node) (string, error) {
	nulls := slices.Clone(w.nulls)
	for _, col := range c.NoDefault {
		if w.usesDefault(col) {
			nulls = append(nulls, col)
		}
	}
	if rejects, _ := nullRejection(expr, nulls); rejects {
		if c.ViaView != "" {
			return fmt.Sprintf("%s: verify released query %s (%s) through view %s satisfies %s.%s (%s)",
				c.Migration, w.query, w.operation, c.ViaView, c.Table, c.Name, c.Expression), nil
		}
		return "", fmt.Errorf("%s: released query %s (%s) would violate %s.%s (%s) without a trigger. "+
			"Defer this change until released writes satisfy the constraint directly",
			c.Migration, w.query, w.operation, c.Table, c.Name, c.Expression)
	}
	if w.setOperation {
		return fmt.Sprintf("%s: review EXCEPT or INTERSECT output in released query %s against %s.%s",
			c.Migration, w.query, c.Table, c.Name), nil
	}
	for _, col := range w.possibleNulls {
		if c.Nullable[col] {
			nulls = append(nulls, col)
		}
	}
	if rejects, _ := nullRejection(expr, nulls); rejects {
		return fmt.Sprintf("%s: verify released query %s (%s) cannot write NULL in violation of %s.%s (%s)",
			c.Migration, w.query, w.operation, c.Table, c.Name, c.Expression), nil
	}
	return "", nil
}

func nullRejection(expr *pg.Node, nulls []string) (rejects, understood bool) {
	b := expr.GetBoolExpr()
	if b != nil && (b.Boolop == pg.BoolExprType_AND_EXPR || b.Boolop == pg.BoolExprType_OR_EXPR) {
		all := b.Boolop == pg.BoolExprType_OR_EXPR
		rejects, understood = all, true
		for _, arg := range b.Args {
			reject, known := nullRejection(arg, nulls)
			understood = understood && known
			if all {
				rejects = rejects && reject
			} else {
				rejects = rejects || reject
			}
		}
		return rejects, understood
	}
	test, want := expr.GetNullTest(), pg.NullTestType_IS_NOT_NULL
	if b != nil && b.Boolop == pg.BoolExprType_NOT_EXPR {
		test, want = b.Args[0].GetNullTest(), pg.NullTestType_IS_NULL
	}
	if test == nil || test.Nulltesttype != want {
		return false, false
	}
	fields := test.Arg.GetColumnRef().GetFields()
	if len(fields) != 1 {
		return false, false
	}
	return slices.Contains(nulls, fields[0].GetString_().GetSval()), true
}
