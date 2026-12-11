//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/storage/artifactstore"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

func mustOrgAPIKeyActorParams(
	t *testing.T, ctx context.Context, store *Store, userID uuid.UUID, name string,
) *executionstore.ActorParams {
	t.Helper()
	key, err := store.Identity().CreateOrgAPIKeyWithPlaintext(ctx, identitystore.CreateOrgAPIKeyInput{
		OrgID: testOrgID, Name: name, CreatedByUserID: userID, OrgRole: "member",
	})
	require.NoError(t, err)
	params, err := executionstore.OmnaraActorParams(testOrgID, identitystore.PrincipalRecord{
		Type: identitystore.PrincipalTypeOrgAPIKey, ID: key.Record.ID,
	})
	require.NoError(t, err)
	return params
}

func TestCreateAgentContentInputFullBacklogAndReplaySkipAgentLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)
	user := mustCreateProjectOperatorUser(t, ctx, store, "input-lock-skip@example.com", "Input Lock Skip")
	actor := mustOrgAPIKeyActorParams(t, ctx, store, user.ID, "capto-burst-key")
	send := func(callCtx context.Context, in executionstore.CreateAgentContentInputInput) (
		executionstore.AgentInputRecord, json.RawMessage, bool, error,
	) {
		return store.Execution().CreateAgentContentInput(callCtx, in)
	}

	var last executionstore.AgentInputRecord
	var lastContent json.RawMessage
	for i := range executionpolicy.MaxPendingAgentContentInputs {
		rec, content, created, err := send(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID: testProjectID, AgentID: agentID, Actor: actor,
			ContentBlocks:  json.RawMessage(fmt.Sprintf(`[{"type":"text","text":"pending-%d"}]`, i)),
			IdempotencyKey: fmt.Sprintf("preflight-pending-%d", i),
		})
		require.NoError(t, err)
		require.True(t, created)
		last, lastContent = rec, content
	}
	lastKey := fmt.Sprintf("preflight-pending-%d", executionpolicy.MaxPendingAgentContentInputs-1)

	blocker := integrationdb.BeginTx(t, ctx, pool)
	_, err := dbsqlc.New(blocker).LockAgentInProject(ctx, dbsqlc.LockAgentInProjectParams{
		ProjectID: testProjectID, ID: agentID,
	})
	require.NoError(t, err)

	burstCtx, cancelBurst := context.WithTimeout(ctx, 3*time.Second)
	defer cancelBurst()
	const burstSize = 14
	var wg sync.WaitGroup
	errs := make(chan error, burstSize)
	for i := range burstSize {
		wg.Go(func() {
			_, _, _, callErr := send(burstCtx, executionstore.CreateAgentContentInputInput{
				ProjectID: testProjectID, AgentID: agentID, Actor: actor,
				ContentBlocks:  json.RawMessage(`[{"type":"text","text":"overflow"}]`),
				IdempotencyKey: fmt.Sprintf("preflight-overflow-%d", i),
			})
			errs <- callErr
		})
	}
	wg.Wait()
	close(errs)
	for callErr := range errs {
		require.ErrorIs(t, callErr, storeerr.ErrAgentBacklogFull)
	}

	replay, replayContent, created, err := send(burstCtx, executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID, AgentID: agentID, Actor: actor,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"different"}]`), IdempotencyKey: lastKey,
	})
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, last, replay)
	require.JSONEq(t, string(lastContent), string(replayContent))

	invalidActor := &executionstore.ActorParams{
		Provider: executionstore.ActorProviderExternal, ProviderTenantID: "bad\x00tenant", ProviderUserID: "user",
	}
	replayBadActor, _, created, err := send(burstCtx, executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID, AgentID: agentID, Actor: invalidActor,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"replay"}]`), IdempotencyKey: lastKey,
	})
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, last, replayBadActor)

	_, _, _, err = send(burstCtx, executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID, AgentID: agentID, Actor: invalidActor,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"x"}]`), IdempotencyKey: "preflight-invalid-actor",
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidActorRequest)

	_, _, _, err = send(burstCtx, executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID, AgentID: agentID, Actor: actor,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"x"}]`), Metadata: json.RawMessage(`["bad"]`),
		IdempotencyKey: "preflight-invalid-metadata",
	})
	require.Error(t, err)
	require.NotErrorIs(t, err, storeerr.ErrAgentBacklogFull)

	_, _, _, err = send(burstCtx, executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID, AgentID: agentID, Actor: actor,
		ContentBlocks:     json.RawMessage(`[{"type":"text","text":"x"}]`),
		PreparedArtifacts: []artifactstore.PreparedArtifact{{ID: uuid.Nil}},
		IdempotencyKey:    "preflight-invalid-artifact",
	})
	require.ErrorIs(t, err, storeerr.ErrInvalidRequest)

	_, _, _, err = send(burstCtx, executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID, AgentID: uuid.New(), Actor: actor,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"x"}]`), IdempotencyKey: "preflight-missing-agent",
	})
	require.ErrorIs(t, err, storeerr.ErrNotFound)
	require.NoError(t, blocker.Commit(ctx))

	_, _, err = store.Execution().ArchiveAgent(ctx, testProjectID, agentID, userPrincipal(user.ID))
	require.NoError(t, err)

	archivedBlocker := integrationdb.BeginTx(t, ctx, pool)
	_, err = dbsqlc.New(archivedBlocker).LockAgentInProject(ctx, dbsqlc.LockAgentInProjectParams{
		ProjectID: testProjectID, ID: agentID,
	})
	require.NoError(t, err)
	archivedCtx, cancelArchived := context.WithTimeout(ctx, 3*time.Second)
	defer cancelArchived()
	_, _, _, err = send(archivedCtx, executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID, AgentID: agentID, Actor: actor,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"after"}]`), IdempotencyKey: "preflight-after-archive",
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict)
	archivedReplay, _, created, err := send(archivedCtx, executionstore.CreateAgentContentInputInput{
		ProjectID: testProjectID, AgentID: agentID, Actor: actor,
		ContentBlocks: json.RawMessage(`[{"type":"text","text":"replay"}]`), IdempotencyKey: lastKey,
	})
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, last.ID, archivedReplay.ID)
	require.Equal(t, "canceled", archivedReplay.State)
	require.NoError(t, archivedBlocker.Commit(ctx))
}

func TestAdmitAgentContentInputTxMinimalLockedQueries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)
	user := mustCreateProjectOperatorUser(t, ctx, store, "input-minimal-queries@example.com", "Input Minimal Queries")
	actor := mustOrgAPIKeyActorParams(t, ctx, store, user.ID, "capto-traced-key")

	for i := range executionpolicy.MaxPendingAgentContentInputs - 1 {
		_, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID: testProjectID, AgentID: agentID, Actor: actor,
			ContentBlocks:  json.RawMessage(fmt.Sprintf(`[{"type":"text","text":"seed-%d"}]`, i)),
			IdempotencyKey: fmt.Sprintf("traced-seed-%d", i),
		})
		require.NoError(t, err)
	}

	var mu sync.Mutex
	var queryNames []string
	tracedConfig := pool.Config()
	tracedConfig.ConnConfig.Tracer = &integrationdb.QueryTrace{OnQuery: func(sql string) {
		if firstLine, _, _ := strings.Cut(sql, "\n"); strings.HasPrefix(firstLine, "-- name: ") {
			mu.Lock()
			queryNames = append(queryNames, strings.Fields(strings.TrimPrefix(firstLine, "-- name: "))[0])
			mu.Unlock()
		}
	}}
	tracedPool, err := pgxpool.NewWithConfig(ctx, tracedConfig)
	require.NoError(t, err)
	defer tracedPool.Close()
	tracedStore := newIntegrationStore(tracedPool)

	admitWithArtifact := func(key string) ([]string, error) {
		artifactID, idErr := uuid.NewV7()
		require.NoError(t, idErr)
		raw := json.RawMessage(fmt.Sprintf(`[{"type":"media_ref","artifact_id":"%s"}]`, artifactID))
		blocks, parseErr := executionstore.IntegrationParseAgentInputContentBlocks(raw)
		require.NoError(t, parseErr)
		mu.Lock()
		queryNames = nil
		mu.Unlock()
		unit, beginErr := tracedStore.Execution().IntegrationBeginUnit(ctx)
		require.NoError(t, beginErr)
		defer func() { _ = unit.Rollback(ctx) }()
		_, admitErr := executionstore.IntegrationCreateAgentContentInputTx(
			ctx, unit, dbsqlc.New(unit.DB()),
			executionstore.CreateAgentContentInputInput{
				ProjectID: testProjectID, AgentID: agentID, Actor: actor,
				ContentBlocks: raw, IdempotencyKey: key,
				PreparedArtifacts: []artifactstore.PreparedArtifact{{
					ID: artifactID, ContentType: "text/plain", Filename: "note.txt",
					Digest: blobstore.ContentDigest([]byte("hello")), SizeBytes: 5,
				}},
			},
			blocks,
		)
		if admitErr == nil {
			require.NoError(t, unit.Commit(ctx, key))
		}
		mu.Lock()
		out := append([]string(nil), queryNames...)
		mu.Unlock()
		return out, admitErr
	}

	insertQueries, err := admitWithArtifact("traced-slot-50")
	require.NoError(t, err)
	countQuery := func(names []string, target string) int {
		n := 0
		for _, name := range names {
			if name == target {
				n++
			}
		}
		return n
	}
	require.Equal(t, 1, countQuery(insertQueries, "LockAgentInProject"), "queries=%v", insertQueries)
	require.Equal(t, 1, countQuery(insertQueries, "GetAgentInputByIdempotency"), "queries=%v", insertQueries)
	require.Equal(t, 0, countQuery(insertQueries, "FindExecutionInput"), "queries=%v", insertQueries)
	require.Equal(t, 1, countQuery(insertQueries, "CountPendingExecutionContent"), "queries=%v", insertQueries)
	require.Equal(t, 0, countQuery(insertQueries, "GetAgentInProject"), "queries=%v", insertQueries)

	rejectedQueries, err := admitWithArtifact("traced-slot-51-overflow")
	require.ErrorIs(t, err, storeerr.ErrAgentBacklogFull)
	require.Equal(t, []string{
		"LoadExecutionScope",
		"LockAgentInProject",
		"GetAgentInputByIdempotency",
		"CountPendingExecutionContent",
	}, rejectedQueries)
}

func TestAgentContentInputPreflightAndIdempotencyPlans(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pool, store := newSeededIntegrationStore(t, ctx)
	agentID := mustCreateAgent(t, ctx, store)
	otherAgentID := mustCreateAgent(t, ctx, store)

	_, err := pool.Exec(ctx, `
INSERT INTO agent_inputs(
    project_id,agent_id,state,input_kind,delivery_mode,input_rank,
    idempotency_scope,input_idempotency_key,queued_at,canceled_at
)
SELECT $1,a.id,CASE WHEN history THEN 'canceled' ELSE 'received' END,'content','queued',n*1024,
 'content_input','plan-key-' || CASE WHEN history THEN 'h-' ELSE 'p-' END || n::text,now(),
 CASE WHEN history THEN now() END
FROM (VALUES($2::uuid),($3::uuid)) a(id)
CROSS JOIN (VALUES(false),(true)) h(history)
CROSS JOIN LATERAL generate_series(1, CASE WHEN history THEN 5000 ELSE 50 END) n
`, testProjectID, agentID, otherAgentID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `ANALYZE agents; ANALYZE agent_inputs`)
	require.NoError(t, err)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SET LOCAL plan_cache_mode = force_generic_plan`)
	require.NoError(t, err)

	assertNoAgentInputsSeqScan := func(raw []byte) {
		t.Helper()
		integrationdb.ReadPlan(t, raw).Walk(func(node integrationdb.PlanNode) {
			if node.Relation == "agent_inputs" {
				require.NotEqual(t, "Seq Scan", node.Type, "unexpected seq scan on agent_inputs: %s", string(raw))
			}
		})
	}

	preflightSQL := integrationdb.GeneratedQuery(
		t, "../internal/dbsqlc/agent_inputs_ingress.sql.go", "PreflightAgentContentInput",
	)
	plans, err := tx.Conn().PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN, FORMAT JSON) "+preflightSQL).ReadAll()
	require.NoError(t, err)
	require.Len(t, plans, 1)
	preflightGeneric := plans[0].Rows[0][0]
	require.Contains(t, string(preflightGeneric), "agent_inputs_idempotency_idx")
	require.Contains(t, string(preflightGeneric), "agent_inputs_received_content_idx")
	assertNoAgentInputsSeqScan(preflightGeneric)

	var preflightAnalyze []byte
	require.NoError(t, tx.QueryRow(ctx,
		"EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+preflightSQL,
		true, int64(executionpolicy.MaxPendingAgentContentInputs), testProjectID, agentID, "content_input", "missing-key",
	).Scan(&preflightAnalyze))
	assertNoAgentInputsSeqScan(preflightAnalyze)
}
