//go:build integration

package agentexecution_test

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func TestCaptureOpeningPlanWithStaleInputStatistics(t *testing.T) {
	f, agent, _ := commandFixture(t)
	other := f.create(t, uuid.New(), uuid.Nil)
	u, h := f.handle(t, agent)
	ctx := t.Context()
	// Capture statistics before the project starts receiving content.
	_, err := u.DB().Exec(ctx, `ALTER TABLE agent_inputs SET (autovacuum_enabled = false)`)
	require.NoError(t, err)
	_, err = u.DB().Exec(ctx, `INSERT INTO agent_inputs
 (id,project_id,agent_id,state,input_kind,control_type,delivery_mode,queued_at,canceled_at)
 SELECT gen_random_uuid(),$1,$2,'canceled','control','cancel_current','immediate',
        statement_timestamp(),statement_timestamp()
 FROM generate_series(1,2000)`, f.project, other)
	require.NoError(t, err)
	_, err = u.DB().Exec(ctx, `ANALYZE agent_inputs`)
	require.NoError(t, err)
	_, err = u.DB().Exec(ctx, `INSERT INTO agent_inputs
 (id,project_id,agent_id,state,input_kind,delivery_mode,queued_at)
 SELECT gen_random_uuid(),$1,$2,'received','content','queued',statement_timestamp()
 FROM generate_series(1,20000)`, f.project, other)
	require.NoError(t, err)
	// An empty backlog must not walk another agent's burst of content,
	// even before automatic analysis sees the new distribution.
	count := integrationdb.GeneratedQuery(t, "internal/executiondb/commands_inputs.sql.go", "CountPendingExecutionContent")
	var rawPlan []byte
	require.NoError(t, u.DB().QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+count,
		agent, int64(100)).Scan(&rawPlan))
	backlog := integrationdb.ReadPlan(t, rawPlan)
	require.LessOrEqual(t, backlog.Hit+backlog.Read, 32, "%s", rawPlan)

	received := receiveCommand(t, h, "steering", "opening")
	admitted, err := h.AdmitInputs(ctx)
	require.NoError(t, err)
	require.Len(t, admitted.Inputs, 1)
	raw, err := os.ReadFile("queries/inputs.sql")
	require.NoError(t, err)
	query := strings.NewReplacer(
		"sqlc.arg(agent_id)", "$1::uuid",
		"sqlc.narg(watermark)", "$2::bigint",
		"sqlc.arg(stop_sequence)", "$3::bigint",
		"sqlc.arg(turn_id)", "$4::uuid",
		"sqlc.arg(project_id)", "$5::uuid",
	).Replace(string(raw))
	_, err = u.DB().Exec(ctx, "PREPARE opening_plan(uuid,bigint,bigint,uuid,uuid) AS "+query)
	require.NoError(t, err)
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		_, err = u.DB().Exec(ctx, "SET LOCAL plan_cache_mode="+mode)
		require.NoError(t, err)
		for _, stop := range []int64{0, admitted.Inputs[0].Event.Sequence} {
			var plan []byte
			require.NoError(t, u.DB().QueryRow(ctx,
				"EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) EXECUTE opening_plan('"+agent.String()+"',"+
					strconv.FormatInt(admitted.Inputs[0].Event.Sequence, 10)+","+strconv.FormatInt(stop, 10)+
					",'"+admitted.TurnID.String()+"','"+f.project.String()+"')").Scan(&plan))
			opening := integrationdb.ReadPlan(t, plan)
			require.LessOrEqual(t, opening.Hit+opening.Read, 128, "%s", plan)
			require.Contains(t, string(plan), "agent_inputs_agent_id_id_key", "%s", plan)
			var id uuid.UUID
			var sequence int64
			var created any
			require.NoError(t, u.DB().QueryRow(ctx, query, agent, admitted.Inputs[0].Event.Sequence,
				stop, admitted.TurnID, f.project).Scan(&id, &sequence, &created))
			require.Equal(t, received.ID, id)
		}
	}
}

func TestExecutionQueueAutovacuumSettings(t *testing.T) {
	f := migratedExecutionFixture(t)
	for table, want := range map[string][]string{
		"agent_inputs":        {"autovacuum_analyze_threshold=1000", "autovacuum_analyze_scale_factor=0.01"},
		"agent_wakeups":       {"autovacuum_vacuum_threshold=1000", "autovacuum_vacuum_scale_factor=0.01"},
		"agent_runtime_locks": {"autovacuum_vacuum_threshold=1000", "autovacuum_vacuum_scale_factor=0.01"},
	} {
		var options []string
		require.NoError(t, f.pool.QueryRow(t.Context(),
			`SELECT reloptions FROM pg_class WHERE oid=$1::regclass`, table).Scan(&options))
		require.ElementsMatch(t, want, options)
	}
}
