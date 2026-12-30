//go:build integration

package integrationdb

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

type SQLCQuery struct {
	Name string
	SQL  string
}

func GeneratedQueries(t testing.TB, path string) []SQLCQuery {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	require.NoError(t, err)
	var queries []SQLCQuery
	ast.Inspect(file, func(node ast.Node) bool {
		literal, ok := node.(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			return true
		}
		text, err := strconv.Unquote(literal.Value)
		require.NoError(t, err)
		if header, ok := strings.CutPrefix(text, "-- name: "); ok {
			name, _, found := strings.Cut(header, " ")
			require.True(t, found && name != "", "invalid sqlc query header in %s", path)
			queries = append(queries, SQLCQuery{Name: name, SQL: text})
		}
		return true
	})
	return queries
}

func GeneratedQuery(t testing.TB, path, name string) string {
	t.Helper()
	for _, query := range GeneratedQueries(t, path) {
		if query.Name == name {
			return query.SQL
		}
	}
	t.Fatalf("missing generated query %s in %s", name, path)
	return ""
}

func PreparedPlans(t testing.TB, tx pgx.Tx, query string, args ...any) map[string][]byte {
	t.Helper()
	require.NotEmpty(t, args, "custom plan coverage requires a parameterized query")
	ctx := t.Context()
	_, err := tx.Exec(ctx, "PREPARE plan_probe AS "+query)
	require.NoError(t, err)
	defer func() { _, _ = tx.Exec(ctx, "DEALLOCATE plan_probe") }()

	params := make([]string, len(args))
	for i := range args {
		params[i] = "$" + strconv.Itoa(i+1)
	}
	explain := "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE plan_probe(" + strings.Join(params, ",") + ")"
	values := append([]any{pgx.QueryExecModeSimpleProtocol}, args...)
	measure := func(mode string) []byte {
		t.Helper()
		probe, err := tx.Begin(ctx)
		require.NoError(t, err)
		defer func() { require.NoError(t, probe.Rollback(ctx)) }()

		_, err = probe.Exec(ctx, "SET LOCAL plan_cache_mode = "+mode)
		require.NoError(t, err)
		var raw []byte
		require.NoError(t, probe.QueryRow(ctx, explain, values...).Scan(&raw), mode)
		return raw
	}
	plans := make(map[string][]byte, 2)
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		plans[mode] = measure(mode)
	}
	return plans
}

type PlanNode struct {
	Relation    string     `json:"Relation Name"`
	Index       string     `json:"Index Name"`
	Type        string     `json:"Node Type"`
	Parallel    bool       `json:"Parallel Aware"`
	PlanRows    float64    `json:"Plan Rows"`
	Rows        float64    `json:"Actual Rows"`
	Removed     float64    `json:"Rows Removed by Filter"`
	JoinRemoved float64    `json:"Rows Removed by Join Filter"`
	Loops       float64    `json:"Actual Loops"`
	Hit         int        `json:"Shared Hit Blocks"`
	Read        int        `json:"Shared Read Blocks"`
	Plans       []PlanNode `json:"Plans"`
}

func ReadPlan(t testing.TB, raw []byte) PlanNode {
	t.Helper()
	var plans []struct{ Plan PlanNode }
	require.NoError(t, json.Unmarshal(raw, &plans))
	require.Len(t, plans, 1)
	return plans[0].Plan
}

func (p PlanNode) Walk(visit func(PlanNode)) {
	visit(p)
	for _, child := range p.Plans {
		child.Walk(visit)
	}
}

func PlanBuffers(t testing.TB, raw []byte) int {
	t.Helper()
	plan := ReadPlan(t, raw)
	return plan.Hit + plan.Read
}
