//go:build integration

package kernel

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/stretchr/testify/require"
)

var sqlcQueryName = regexp.MustCompile(`^-- name: (\w+)`)

// queryCounter counts sqlc queries by name.
type queryCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func (c *queryCounter) TraceQueryStart(
	ctx context.Context,
	_ *pgx.Conn,
	data pgx.TraceQueryStartData,
) context.Context {
	if match := sqlcQueryName.FindStringSubmatch(data.SQL); match != nil {
		c.mu.Lock()
		c.counts[match[1]]++
		c.mu.Unlock()
	}
	return ctx
}

func (*queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *queryCounter) snapshot() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int, len(c.counts))
	for name, count := range c.counts {
		out[name] = count
	}
	return out
}

func newQueryCountingStore(t *testing.T, ctx context.Context, fixture kernelFixture) (*storage.Store, *queryCounter) {
	t.Helper()
	counter := &queryCounter{counts: map[string]int{}}
	config := fixture.Pool.Config()
	config.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err, "open query-counting pool")
	t.Cleanup(pool.Close)
	return storage.NewStore(pool,
		storage.WithSecretKeyWrapper(kernelTestKeyWrapper(t)),
		storage.WithBlobStore(integrationblob.MustOpen(t, ctx)),
		storage.WithMachinePoolProviders(kernelTestMachinePoolProviders{}),
		storage.WithModelCallRetryBackoff(func(int, string) time.Duration { return 0 }),
	), counter
}

func seedKernelProjectSkill(t *testing.T, ctx context.Context, fixture kernelFixture, name string) string {
	t.Helper()
	tx, err := fixture.Pool.Begin(ctx)
	require.NoError(t, err, "begin skill seed")
	defer func() { _ = tx.Rollback(ctx) }()
	var id uuid.UUID
	require.NoError(t, tx.QueryRow(ctx, `
INSERT INTO skills(org_id, owner_kind, owner_project_id, name, created_at)
VALUES ($1, 'project', $2, $3, $4) RETURNING id`, kernelTestOrgID, kernelTestProjectID, name, fixture.Now).Scan(&id),
		"insert skill %s", name)
	_, err = tx.Exec(ctx, `
INSERT INTO skill_revisions(skill_id, revision, description, skill_md, archive_digest, created_at)
VALUES ($1, 1, $2, '# Skill', 'sha256:kernel-test', $3)`, id, "Guidance for "+name+".", fixture.Now)
	require.NoError(t, err, "insert skill revision %s", name)
	require.NoError(t, tx.Commit(ctx), "commit skill seed")
	publicID, err := publicid.Encode(publicid.KindSkill, id)
	require.NoError(t, err, "encode skill id")
	return publicID
}

func TestAgentExecutorCompactionStepDoesNotRepeatContextReadsPerProbe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	const modelName = "kernel-step-queries"
	yaml := "instruction: Keep the user's history.\nmodel:\n  provider_config: openai-prod\n  name: " +
		modelName + "\nskills:\n"
	for index := range 3 {
		yaml += "  - " + seedKernelProjectSkill(t, ctx, fixture, fmt.Sprintf("step-query-skill-%d", index)) + "\n"
	}
	profile := fixture.createConfigAndProfileBookmarkWithModelOptions(
		t, ctx, "Kernel Step Queries", "kernel-step-queries", yaml,
		kernelConfiguredModelOptions{ContextWindowTokens: new(10000), MaxOutputTokens: new(1024)})
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID: kernelTestProjectID, ProfileID: profile.ID, AgentConfigID: profile.CurrentConfigID,
		LaunchedBy: kernelTestUserPrincipal(kernelTestUserID), IdempotencyKey: "kernel-step-queries-launch",
	})
	require.NoError(t, err, "launch agent")
	agentID := launch.Agent.ID
	capabilities := model.Capabilities{ContextWindowTokens: 10000, MaxOutputTokens: new(1024)}

	const priorTurns = 6
	seedModel := &sequenceKernelModel{providerModelSlug: modelName, capabilities: capabilities}
	for index := range priorTurns {
		seedModel.responses = append(seedModel.responses, model.Response{
			ID:         fmt.Sprintf("resp_step_queries_%d", index),
			Content:    []model.ResponsePart{{Type: "text", Text: strings.Repeat("assistant history detail ", 60)}},
			StopReason: model.StopReasonEndTurn,
		})
	}
	seedExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, seedModel),
		Now:           func() time.Time { return fixture.Now.Add(time.Minute) },
	}
	for index := range priorTurns {
		turn := fixture.admitContentInputTurn(t, ctx, agentID, kernelTestUserID,
			fmt.Sprintf("turn %d ", index)+strings.Repeat("user history detail ", 60),
			fixture.Now.Add(time.Duration(index+1)*time.Second))
		require.NoError(t, seedExecutor.ExecuteModelWork(ctx, turn), "execute prior turn %d", index)
		require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
			turn.RuntimeLockID), "release prior turn %d", index)
	}

	var probeMu sync.Mutex
	probes := 0
	overflowModel := &sequenceKernelModel{
		providerModelSlug: modelName,
		capabilities:      capabilities,
		preparedInputTokenEstimator: func(bundle modelcontext.Bundle) int {
			if isCompactionRequestBundle(bundle) {
				return 500
			}
			if bundle.ContextCheckpoint == nil {
				return 9_500
			}
			probeMu.Lock()
			probes++
			probeMu.Unlock()
			// Only the smallest retained tails fit, so the search probes
			// several candidates.
			if len(bundle.Messages) <= 3 {
				return 500
			}
			return 9_500
		},
		responses: []model.Response{completeProgressiveSummaryResponse("Earlier history was summarized.")},
	}
	countingStore, counter := newQueryCountingStore(t, ctx, fixture)
	executor := AgentExecutor{
		Store:         countingStore,
		ModelResolver: liveTestModelResolver(fixture.Store, overflowModel),
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Minute) },
	}
	finalTurn := fixture.admitContentInputTurn(t, ctx, agentID, kernelTestUserID,
		"final "+strings.Repeat("pressure ", 40), fixture.Now.Add(time.Minute+30*time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, finalTurn), "execute compaction-triggering turn")

	var checkpoints int
	require.NoError(t, fixture.Pool.QueryRow(ctx,
		`SELECT count(*) FROM context_checkpoints WHERE agent_id = $1`, agentID).Scan(&checkpoints))
	require.Equal(t, 1, checkpoints, "compaction published a checkpoint")
	require.Equal(t, 1, overflowModel.respondedCount(), "only the compaction request reached the provider")
	require.GreaterOrEqual(t, probes, 2, "budget search probed several candidates")

	counts := counter.snapshot()
	t.Logf("budget probes=%d query counts=%v", probes, counts)
	for name, want := range map[string]int{
		"ListContextEvents":                    1,
		"ListCompletedToolCallsAtWatermark":    1,
		"ListCompactionSourceEvents":           1,
		"ListCompactionAtomicGroups":           2,
		"ListSkillsForDispatch":                1,
		"GetSkillForDispatch":                  0,
		"GetLatestApplicableContextCheckpoint": 1,
		"CaptureAgentConfigForEventWatermark":  1,
		"ListProviderReplayRejectionCutoffs":   1,
	} {
		require.Equal(t, want, counts[name], "%s queries", name)
	}
}
