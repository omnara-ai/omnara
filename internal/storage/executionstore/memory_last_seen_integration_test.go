//go:build integration

package executionstore_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestMemoryFileLastSeen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := newProcessDaemonFixture(t, ctx, "memory_last_seen")
	parentID, _, _ := startProgramToolCommand(t, fixture)
	outputID := modelOutputIDForToolCall(t, ctx, fixture.Store, fixture.AgentID, parentID)
	tx := integrationdb.BeginTx(t, ctx, fixture.Store.pool)
	_, err := tx.Exec(ctx, `ALTER TABLE tool_calls ALTER COLUMN agent_id SET (n_distinct = -1);
		ALTER TABLE tool_call_results ALTER COLUMN agent_id SET (n_distinct = -1)`)
	require.NoError(t, err)
	seed := `WITH access AS (
		SELECT n, md5($1::uuid || ':call:' || n)::uuid AS call_id, md5($1::uuid || ':result:' || n)::uuid AS result_id,
			CASE WHEN n <= 0 OR n = 151 THEN 'rare.md' WHEN n % 2 = 0 OR n = 399 THEN 'hot.md'
				WHEN n < 100 THEN 'cold.md' WHEN n IN (395, 401) THEN 'big.md'
				WHEN n BETWEEN 101 AND 393 THEN 'warm.md' END AS path,
			CASE WHEN n IN (393, 401) THEN repeat('x', 4096)
				WHEN n = 395 THEN (SELECT string_agg(md5(g::text), '') FROM generate_series(1, 16384) g) END AS content
		FROM generate_series($5::int, $6::int) n
	), calls AS (
		INSERT INTO tool_calls(
			id, project_id, agent_id, model_output_id, parent_tool_call_id, caller, provider_call_id, name, input, type,
			state, created_at
		)
		SELECT call_id, $2::uuid, $1::uuid, CASE WHEN n > 0 THEN $3::uuid END, CASE WHEN n <= 0 THEN $4::uuid END,
			CASE WHEN n > 0 THEN 'model' ELSE 'program' END, 'last-seen-' || n,
			CASE WHEN path IS NULL OR n = 399 THEN 'run_command' WHEN content IS NULL THEN 'storage_read'
				ELSE 'storage_write' END,
			jsonb_strip_nulls(jsonb_build_object('path', path, 'content', content)), 'built_in', 'awaiting_authorization', now()
		FROM access
	), results AS (
		INSERT INTO tool_call_results(id, agent_id, tool_call_id, outcome, completed_at)
		SELECT result_id, $1::uuid, call_id, CASE WHEN n = 400 THEN 'failed' ELSE 'succeeded' END,
			timestamptz '2026-12-01 00:00:00+00' + n * interval '1 second'
		FROM access
	)
	INSERT INTO content_blocks(
		agent_id, owner_kind, owner_tool_call_result_id, ordinal, block_kind, structured_data, created_at
	)
	SELECT $1::uuid, 'tool_call_result', result_id, ordinal, 'structured_data',
		CASE ordinal WHEN 0 THEN jsonb_build_object('path', path) ELSE jsonb_build_object('digest', 'd' || n) END, now()
	FROM access CROSS JOIN generate_series(0, 1) ordinal WHERE path IS NOT NULL AND n > 0 AND n <> 398`
	_, err = tx.Exec(ctx, seed, fixture.AgentID, testProjectID, outputID, parentID, -299, 400)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `ANALYZE tool_calls, tool_call_results, content_blocks`)
	require.NoError(t, err)

	query := integrationdb.GeneratedQuery(t, "../internal/dbsqlc/memories.sql.go", "GetAgentMemoryFileLastSeen")
	check := func(values map[string]int, plans map[string][2]bool) {
		for path, want := range values {
			var digest string
			var completedAt time.Time
			err := tx.QueryRow(ctx, query, fixture.AgentID, path).Scan(&digest, &completedAt)
			if want == 0 {
				require.ErrorIs(t, err, pgx.ErrNoRows, path)
				continue
			}
			require.NoError(t, err, path)
			require.Equal(t, "d"+strconv.Itoa(want), digest, path)
			require.True(t, completedAt.Equal(time.Date(2026, 12, 1, 0, 0, want, 0, time.UTC)), path)
		}
		for path, want := range plans {
			for mode, raw := range integrationdb.PreparedPlans(t, tx, query, fixture.AgentID, path) {
				var branches []integrationdb.PlanNode
				probed := false
				integrationdb.ReadPlan(t, raw).Walk(func(node integrationdb.PlanNode) {
					if node.Relation == "tool_calls" {
						require.Zero(t, node.Removed, "%s %s: %s", path, mode, raw)
					}
					switch {
					case node.Type == "Append":
						branches = node.Plans
					case node.Index == "tool_call_results_agent_succeeded_idx":
						probed = node.Loops > 0
					}
				})
				require.Len(t, branches, 2, "%s %s: %s", path, mode, raw)
				require.Equal(t, want, [2]bool{probed, branches[1].Loops > 0}, "%s %s: %s", path, mode, raw)
				require.LessOrEqual(t, branches[0].Hit+branches[0].Read, 64, "%s %s: %s", path, mode, raw)
			}
		}
	}
	check(map[string]int{"hot.md": 396, "warm.md": 393, "cold.md": 99, "rare.md": 151, "missing.md": 0},
		map[string][2]bool{"hot.md": {true, false}, "warm.md": {true, true}, "rare.md": {false, true}})
	_, err = tx.Exec(ctx, seed, fixture.AgentID, testProjectID, outputID, parentID, 401, 401)
	require.NoError(t, err)
	check(map[string]int{"hot.md": 396}, map[string][2]bool{"hot.md": {true, true}})
}
