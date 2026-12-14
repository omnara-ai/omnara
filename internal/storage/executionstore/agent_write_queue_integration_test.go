//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/omnara-ai/omnara/observability/metrics"
	"github.com/stretchr/testify/require"
)

func TestAgentWriteQueueKeepsPoolAvailableAcrossAgents(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool, seed := newSeededIntegrationStore(t, ctx)
	busy, other := mustCreateAgent(t, ctx, seed), mustCreateAgent(t, ctx, seed)
	user := mustCreateProjectOperatorUser(t, ctx, seed, "queue@example.com", "Queue")
	actor := mustOmnaraActorParams(t, user.ID)
	blocker := integrationdb.BeginTx(t, ctx, pool)
	_, err := dbsqlc.New(blocker).LockAgentInProject(ctx, dbsqlc.LockAgentInProjectParams{
		ProjectID: testProjectID, ID: busy,
	})
	require.NoError(t, err)

	cfg := pool.Config()
	cfg.MaxConns = 2
	appPool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(appPool.Close)
	set := metrics.New()
	store := newIntegrationStore(appPool, storage.WithAgentWriteQueueRecorder(metrics.NewAgentWriteQueueRecorder(set)))
	scrape := func() string {
		w := httptest.NewRecorder()
		set.Handler().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, metrics.ScrapePath, nil))
		return w.Body.String()
	}
	blocks := json.RawMessage(`[{"type":"text","text":"test"}]`)
	write := func(id uuid.UUID, key string) error {
		_, _, _, err := store.Execution().CreateAgentContentInput(ctx, executionstore.CreateAgentContentInputInput{
			ProjectID: testProjectID, AgentID: id, Actor: actor, ContentBlocks: blocks, IdempotencyKey: key,
		})
		return err
	}
	first := integrationdb.RunAsyncError(func() error { return write(busy, "first") })
	integrationdb.WaitForNamedLockWaiters(t, ctx, pool, "LockAgentInProject", 1)
	second := integrationdb.RunAsyncError(func() error { return write(busy, "second") })
	toolCtx, cancelTool := context.WithCancel(ctx)
	defer cancelTool()
	tool := integrationdb.RunAsyncError(func() error {
		_, err := store.Execution().CompleteCustomToolCall(toolCtx, executionstore.CompleteCustomToolCallInput{
			ProjectID: testProjectID, AgentID: busy, ID: uuid.New(), ContentBlocks: blocks,
			Outcome: executionstore.ToolResultOutcomeSucceeded,
		})
		return err
	})
	require.Eventually(t, func() bool {
		return strings.Contains(scrape(), "omnara_agent_write_queue_waiting 2\n")
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, int32(1), appPool.Stat().AcquiredConns())
	require.NoError(t, write(other, "other"))
	cancelTool()
	require.ErrorIs(t, integrationdb.Await(t, tool, "queued tool result"), context.Canceled)
	require.NoError(t, blocker.Commit(ctx))
	require.NoError(t, integrationdb.Await(t, first, "first input"))
	require.NoError(t, integrationdb.Await(t, second, "second input"))
	stats := scrape()
	require.Contains(t, stats, "omnara_agent_write_queue_waiting 0\n")
	require.Contains(t, stats, `omnara_agent_write_queue_wait_seconds_count{outcome="acquired"} 3`)
	require.Contains(t, stats, `omnara_agent_write_queue_wait_seconds_count{outcome="canceled"} 1`)
}
