//go:build integration

package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/harness/kernel"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/stretchr/testify/require"
)

func TestWorkerReplacementHonorsDurableProviderRetryDeadline(t *testing.T) {
	ctx := context.Background()
	pool := openWorkerIntegrationDB(t, ctx)
	store := storage.NewStore(pool, storage.WithSecretKeyWrapper(workerTestKeyWrapper(t)))
	testStartedAt := time.Now().UTC()
	seededAt := testStartedAt.Add(-time.Minute)
	agentID, userID := createWorkerAgentWithUser(t, ctx, store, seededAt)
	createWorkerInput(t, ctx, store, agentID, userID, "retry across worker replacement", seededAt.Add(time.Second))
	retryAfterSeconds := int64(1)
	modelClient := &retryThenSuccessModelClient{
		sequenceModelClient: &sequenceModelClient{
			providerModelSlug: "worker-kernel-test",
			responses: []model.Response{{
				ID:         "resp_worker_retry_recovered",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "replacement worker completed"}},
				StopReason: model.StopReasonEndTurn,
			}},
		},
		retryError: model.ProviderError{
			Kind:       model.ErrorKindRateLimit,
			Source:     "test-provider",
			Code:       "rate_limited",
			Message:    "retry later",
			RetryAfter: &model.RetryAfter{DeltaSeconds: &retryAfterSeconds},
		},
	}
	executor := kernel.AgentExecutor{
		Store: store,
		ContextBuilder: modelcontext.Builder{
			Store: modelcontext.NewStore(store.Execution(), store.Artifacts(), store.Integrations()),
		},
		ModelResolver: liveWorkerTestModelResolver(store, modelClient),
	}
	firstWorker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	worked, err := firstWorker.RunOnce(ctx)
	require.NoError(t, err, "first worker retryable attempt worked")
	require.True(t, worked, "first worker retryable attempt worked")
	require.Equal(t, 1, modelClient.calls, "provider calls after first worker")
	waitNoRuntimeLock(t, ctx, pool, agentID)

	var retryAt time.Time
	var storedRetryAfter int64
	require.NoError(t, pool.QueryRow(ctx, `
SELECT context.retry_at,
       (context.error_details #>> '{retry_after,delta_seconds}')::bigint
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.attempt_number = 1
  AND context.state = 'failed'
  AND context.recovery_kind = 'retry'
`, workerTestProjectID, agentID).Scan(&retryAt, &storedRetryAfter), "load durable provider retry")
	require.Equal(t, retryAfterSeconds, storedRetryAfter, "durable retry_at=%s", retryAt)
	require.True(t, retryAt.After(testStartedAt), "durable retry_at=%s", retryAt)

	replacementWorker := NewWorker(store.Execution(), executor, Options{
		RuntimeLockLeaseDuration: 15 * time.Second,
		Capacity:                 1,
	})
	worked, err = replacementWorker.RunOnce(ctx)
	require.NoError(t, err, "replacement worker before retry deadline worked")
	require.False(t, worked, "replacement worker before retry deadline worked")
	require.Equal(t, 1, modelClient.calls, "provider calls before retry deadline")

	requireWorkerClaim(t, ctx, replacementWorker, "replacement worker after retry deadline")
	require.Equal(t, 2, modelClient.calls, "provider calls after replacement")
	waitNoRuntimeLock(t, ctx, pool, agentID)
	assertAssistantEventRecorded(t, ctx, pool, agentID, "replacement worker completed")

	var contexts, operationFrontiers, firstAttempt, lastAttempt int
	require.NoError(t, pool.QueryRow(ctx, `
SELECT
	count(*),
	count(DISTINCT context.input_event_sequence),
	min(context.attempt_number),
	max(context.attempt_number)
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
`, workerTestProjectID, agentID).Scan(&contexts, &operationFrontiers, &firstAttempt,
		&lastAttempt), "load replacement-worker model lineage")
	require.Equal(t, 2, contexts, "model lineage contexts")
	require.Equal(t, 1, operationFrontiers, "model lineage contexts")
	require.Equal(t, 1, firstAttempt, "model lineage contexts")
	require.Equal(t, 2, lastAttempt, "model lineage contexts")
}

type retryThenSuccessModelClient struct {
	*sequenceModelClient
	retryError error
}

func (c *retryThenSuccessModelClient) Respond(
	_ context.Context,
	_ model.Request,
) (model.Response, error) {
	c.calls++
	switch c.calls {
	case 1:
		return model.Response{}, c.retryError
	case 2:
		return c.responses[0], nil
	default:
		return model.Response{}, errors.New("unexpected extra model call")
	}
}
