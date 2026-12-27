//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	integrationruntime "github.com/omnara-ai/omnara/internal/integration"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestAgentExecutorRetriesTransientProviderResponse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/transient-retry-model", now)
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "hello", now.Add(time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "transient-retry-model",
		errs: []error{
			model.ProviderError{
				Kind:     model.ErrorKindTransient,
				Source:   "test-provider",
				Message:  "stream ended without terminal event",
				Metadata: json.RawMessage(`{"event":"response.error","raw_event_bytes":9}`),
			},
			model.ProviderError{
				Kind:    model.ErrorKindTransient,
				Source:  "test-provider",
				Message: "stream ended without terminal event again",
			},
		},
		responses: []model.Response{{
			ID:                      "resp-transient-retry",
			ProviderReportedCostUSD: "0.000003",
			Content:                 []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "done after retry"}},
			StopReason:              model.StopReasonEndTurn,
		}},
		errorResponses: []model.Response{
			{ID: "resp-transient-error-1", ProviderReportedCostUSD: "0.000001"},
			{ID: "resp-transient-error-2", ProviderReportedCostUSD: "0.000001"},
		},
	}
	currentNow := now.Add(2 * time.Millisecond)
	executor := AgentExecutor{
		Store:           fixture.Store,
		ModelResolver:   liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:    tools.Executor{Store: fixture.Store},
		StreamPublisher: &capturingStreamPublisher{},
		Now:             func() time.Time { return currentNow },
		ModelRetryDelay: immediateKernelModelRetryDelay,
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute first attempt")
	require.Equal(t, 1, modelClient.preparedCount(), "prepared requests after first lease")
	var operationFrontier int64
	for attemptNumber := 2; attemptNumber <= 3; attemptNumber++ {
		if err := fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
			turn.RuntimeLockID); err != nil {
			t.Fatalf("release runtime after attempt %d: %v", attemptNumber-1, err)
		}
		currentNow = now.Add(time.Duration(attemptNumber) * time.Minute)
		claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(currentNow))
		require.NoError(t, err, "claim work for attempt %d", attemptNumber)
		require.True(t, found, "attempt %d claim = %+v", attemptNumber, claim)
		require.Equal(t, executionstore.AgentWorkModel, claim.Kind, "attempt %d claim = %+v", attemptNumber, claim)
		require.NotEqual(t, uuid.Nil, claim.Model.ModelCallContextID, "attempt %d claim = %+v", attemptNumber, claim)
		predecessor, found, err := fixture.Store.Execution().GetModelCallContext(ctx, kernelTestProjectID, agentID,
			claim.Model.ModelCallContextID)
		require.NoError(t, err, "load predecessor for attempt %d", attemptNumber)
		require.True(t, found, "load predecessor for attempt %d", attemptNumber)
		require.Equal(t, attemptNumber-1, predecessor.AttemptNumber, "attempt %d", attemptNumber)
		if operationFrontier == 0 {
			operationFrontier = predecessor.InputEventSequence
		} else if predecessor.InputEventSequence != operationFrontier {
			t.Fatalf("attempt %d frontier = %d, want %d", attemptNumber, predecessor.InputEventSequence,
				operationFrontier)
		}
		turn = modelWorkExecutionFromClaimForKernelTest(claim, currentNow)
		require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute attempt %d", attemptNumber)
		require.Equal(t, attemptNumber, modelClient.preparedCount(), "prepared requests after attempt")
	}
	if got, want := modelClient.respondHadSink, []bool{true, false, false}; len(got) != len(want) ||
		got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("respond stream sink flags = %v, want %v", got, want)
	}
	firstRequest := string(modelClient.prepared[0].ProviderRequest)
	for index := 1; index < len(modelClient.prepared); index++ {
		if got := string(modelClient.prepared[index].ProviderRequest); got != firstRequest {
			t.Fatalf("retry request %d changed bytes:\nfirst=%s\nretry=%s", index+1, firstRequest, got)
		}
	}
	var failedContexts, contextsWithProviderMetadata, succeededContexts, contextsWithCost, contexts, operationFrontiers int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
			SELECT count(*) FILTER (
			         WHERE context.state = 'failed'
			           AND context.recovery_kind = 'retry'
			           AND context.error_kind = 'transient'
			       ),
			       count(*) FILTER (
			         WHERE context.error_details->'provider_metadata'->>'event' = 'response.error'
			           AND (context.error_details->'provider_metadata'->>'raw_event_bytes')::integer = 9
			       ),
			       count(*) FILTER (
			         WHERE context.state = 'succeeded'
			           AND context.provider_response_id = 'resp-transient-retry'
			       ),
			       count(*) FILTER (
			         WHERE (context.state = 'failed' AND context.provider_reported_cost_usd = 0.000001)
			            OR (context.state = 'succeeded' AND context.provider_reported_cost_usd = 0.000003)
			       ),
			       count(*),
			       count(DISTINCT context.input_event_sequence)
		FROM model_call_contexts context
		WHERE context.project_id = $1
		  AND context.agent_id = $2
		  AND context.input_event_sequence = $3
		  AND context.operation_kind = 'normal'
	`, kernelTestProjectID, agentID, operationFrontier).Scan(&failedContexts, &contextsWithProviderMetadata,
		&succeededContexts, &contextsWithCost, &contexts,
		&operationFrontiers), "count durable model call retry contexts")
	require.Equal(t, 2, failedContexts, "model contexts failed/with-metadata/succeeded/with-cost/total/frontiers")
	require.Equal(t, 1, contextsWithProviderMetadata,
		"model contexts failed/with-metadata/succeeded/with-cost/total/frontiers")
	require.Equal(t, 1, succeededContexts, "model contexts failed/with-metadata/succeeded/with-cost/total/frontiers")
	require.Equal(t, 3, contextsWithCost, "model contexts failed/with-metadata/succeeded/with-cost/total/frontiers")
	require.Equal(t, 3, contexts, "model contexts failed/with-metadata/succeeded/with-cost/total/frontiers")
	require.Equal(t, 1, operationFrontiers, "model contexts failed/with-metadata/succeeded/with-cost/total/frontiers")
}

func TestManagedModelRetryStopsAfterAdmissionCloses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	fixture.provisionClusterModel(t, ctx, "managed-retry-prod", "managed-retry-model")
	agentID, _ := fixture.createNamedAgentWithModelOptions(t, ctx, "Managed Retry Admission",
		"managed-retry/managed-retry-model", now, kernelConfiguredModelOptions{})
	handler := attachKernelSlackHandler(t, ctx, fixture, agentID, "managed-retry", "CMANAGEDRETRY:1.0")
	work := fixture.admitSlackContentInputTurn(t, ctx, handler, "continue an admitted model call",
		now.Add(time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "managed-retry-model",
		errs: []error{model.ProviderError{
			Kind:    model.ErrorKindTransient,
			Source:  "test-provider",
			Message: "retry this request",
		}},
	}
	currentNow := now.Add(2 * time.Millisecond)
	postCount := 0
	integrationHTTPClient := kernelSlackRuntimeHTTPClient(t, "managed-retry",
		func(req *http.Request) (*http.Response, error) {
			postCount++
			require.Equal(t, "/api/chat.postMessage", req.URL.Path, "Slack runtime message path")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"channel":"CMANAGEDRETRY","ts":"2.0"}`)),
				Request:    req,
			}, nil
		},
	)
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor: tools.Executor{
			Store:                 fixture.Store,
			IntegrationHTTPClient: integrationHTTPClient,
		},
		OnModelFailure: integrationruntime.RuntimeFailureNotifier{
			Store: fixture.Store, HTTPClient: integrationHTTPClient,
		}.Notify,
		StreamPublisher: &capturingStreamPublisher{},
		Now:             func() time.Time { return currentNow },
		ModelRetryDelay: immediateKernelModelRetryDelay,
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, work), "execute admitted model attempt")
	require.Equal(t, 1, modelClient.preparedCount(), "prepared requests after admitted attempt")
	require.Equal(t, 0, postCount, "Slack runtime message post count after retryable failure")
	fixture.setManagedWorkAdmission(t, ctx, false)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		work.RuntimeLockID), "release admitted model attempt")
	currentNow = now.Add(time.Minute)
	retry, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(currentNow))
	require.NoError(t, err, "claim admitted model retry")
	require.True(t, found, "retry claim = %+v", retry)
	require.Equal(t, executionstore.AgentWorkModel, retry.Kind, "retry claim = %+v", retry)
	require.NotEqual(t, uuid.Nil, retry.Model.ModelCallContextID, "retry claim = %+v", retry)
	retryInput := modelWorkExecutionFromClaimForKernelTest(retry, currentNow)
	require.NoError(t, executor.ExecuteModelWork(ctx, retryInput), "deny managed model retry after admission closes")
	require.Equal(t, 1, postCount, "Slack runtime message post count after terminal denial")
	require.NoError(t, executor.ExecuteModelWork(ctx, retryInput), "replay denied managed model retry")
	require.Equal(t, 1, postCount, "Slack runtime message post count after replay")
	require.Equal(t, 1, modelClient.preparedCount(), "prepared/responded requests after denied retry")
	require.Equal(t, 1, modelClient.respondedCount(), "prepared/responded requests after denied retry")
	assertDurableModelErrorForKernelTest(t, ctx, fixture, agentID, work.TurnID, string(modelprotocol.ErrorKindRuntime),
		storeerr.ManagedWorkAdmissionDeniedCode)
	var contexts, retryableContexts, admissionDeniedContexts int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*),
       count(*) FILTER (WHERE state = 'failed' AND recovery_kind = 'retry'),
       count(*) FILTER (
           WHERE state = 'failed'
             AND recovery_kind IS NULL
             AND error_code = $4
       )
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND input_event_sequence = $3
  AND operation_kind = 'normal'
`, kernelTestProjectID, agentID, work.OpeningEventSequence, storeerr.ManagedWorkAdmissionDeniedCode).Scan(&contexts,
		&retryableContexts, &admissionDeniedContexts), "count denied model retry contexts")
	require.Equal(t, 2, contexts, "model retry contexts total/retryable/admission-denied")
	require.Equal(t, 1, retryableContexts, "model retry contexts total/retryable/admission-denied")
	require.Equal(t, 1, admissionDeniedContexts, "model retry contexts total/retryable/admission-denied")
}

func TestManagedModelRetryReplayReturnsExistingAttemptAfterAdmissionCloses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	fixture.provisionClusterModel(t, ctx, "managed-replay-prod", "managed-replay-model")
	agentID, userID := fixture.createNamedAgentWithModelOptions(t, ctx, "Managed Retry Replay",
		"managed-replay/managed-replay-model", fixture.Now, kernelConfiguredModelOptions{})
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "create one retry attempt",
		fixture.Now.Add(time.Millisecond))

	prepared1, err := fixture.Store.Execution().PrepareNormalModelCall(ctx, executionstore.PrepareNormalModelCallInput{
		ProjectID:       kernelTestProjectID,
		AgentID:         agentID,
		RuntimeLockID:   turn.RuntimeLockID,
		OpeningInputIDs: turn.InputIDs,
	})
	initial := prepared1.Claim

	require.NoError(t, err, "claim initial managed replay attempt")
	_, err = fixture.Store.Execution().RecordRetryableModelCallFailure(
		ctx,
		executionstore.RecordRecoverableModelCallFailureInput{
			ProjectID:          kernelTestProjectID,
			AgentID:            agentID,
			ModelCallContextID: initial.Context.ID,
			RuntimeLockID:      turn.RuntimeLockID,
			ErrorKind:          model.ErrorKindTransient,
			ErrorCode:          "provider_unavailable",
			ErrorMessage:       "retry this request",
			RetryDelay:         0,
		},
	)
	require.NoError(t, err, "record managed replay predecessor")
	retryInput := executionstore.ClaimNextModelCallContextInput{
		ProjectID:                     kernelTestProjectID,
		AgentID:                       agentID,
		PredecessorModelCallContextID: initial.Context.ID,
		RuntimeLockID:                 turn.RuntimeLockID,
	}
	retry, err := fixture.Store.Execution().ClaimNextModelCallContext(ctx, retryInput)
	require.NoError(t, err, "create managed retry attempt")
	if !retry.Created || !retry.Claimed || retry.Context.State != executionstore.ModelCallContextStarted {
		t.Fatalf("managed retry = %+v, want newly started attempt", retry)
	}

	fixture.setManagedWorkAdmission(t, ctx, false)
	replayed, err := fixture.Store.Execution().ClaimNextModelCallContext(ctx, retryInput)
	require.NoError(t, err, "replay existing managed retry after admission closes")
	if replayed.Context.ID != retry.Context.ID || replayed.Created || replayed.Claimed ||
		replayed.Context.State != executionstore.ModelCallContextStarted ||
		replayed.Context.ErrorCode != "" {
		t.Fatalf("replayed managed retry = %+v, want unchanged existing attempt", replayed)
	}
}

func TestAgentExecutorStopsRepeatedReplayRejectionAtSameFrontier(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/repeated-replay-rejection-model", now)
	work := fixture.admitContentInputTurn(t, ctx, agentID, userID, "continue", now.Add(time.Millisecond))
	retry := true
	doNotRetry := false
	modelClient := &sequenceKernelModel{
		providerModelSlug: "repeated-replay-rejection-model",
		errs: []error{
			model.ProviderError{
				Kind:      model.ErrorKindReplayRejected,
				Source:    "test-provider",
				Code:      "invalid_replay_first",
				Message:   "provider replay could not be decrypted",
				Retryable: &doNotRetry,
			},
			model.ProviderError{
				Kind:      model.ErrorKindReplayRejected,
				Source:    "test-provider",
				Code:      "invalid_replay_canonical",
				Message:   "canonical request was also labeled as rejected replay",
				Retryable: &retry,
			},
		},
	}
	currentNow := now.Add(2 * time.Millisecond)
	executor := AgentExecutor{
		Store:           fixture.Store,
		ModelResolver:   liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:    tools.Executor{Store: fixture.Store},
		Now:             func() time.Time { return currentNow },
		ModelRetryDelay: immediateKernelModelRetryDelay,
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, work), "execute initial replay-rejected attempt")
	currentNow = now.Add(time.Minute)
	canonical := continueTurnOnNewLeaseForKernelTest(t, ctx, fixture, work, currentNow)
	require.NoError(t, executor.ExecuteModelWork(ctx, canonical), "execute canonical retry")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		canonical.RuntimeLockID), "release canonical retry")
	require.Equal(t, 2, modelClient.respondedCount(), "prepared/responded requests")
	require.Equal(t, 2, modelClient.preparedCount(), "prepared/responded requests")
	require.Equal(t, int64(0), modelClient.prepared[0].Policy.ProviderReplayCutoffEventSequence, "provider replay cutoffs")
	require.Equal(t, work.OpeningEventSequence, modelClient.prepared[1].Policy.ProviderReplayCutoffEventSequence,
		"provider replay cutoffs")
	assertDurableModelErrorForKernelTest(t, ctx, fixture, agentID, work.TurnID,
		string(modelprotocol.ErrorKindReplayRejected), "invalid_replay_canonical")

	var contexts, retrying, stopped, frontiers, wakeups, locks int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)::integer,
       count(*) FILTER (WHERE state = 'failed' AND recovery_kind = 'retry')::integer,
       count(*) FILTER (WHERE state = 'failed' AND recovery_kind IS NULL)::integer,
       count(DISTINCT input_event_sequence)::integer,
       (SELECT count(*)::integer FROM agent_wakeups wake
        JOIN agents agent ON agent.id = wake.agent_id
        WHERE agent.project_id = $1 AND wake.agent_id = $2),
       (SELECT count(*)::integer FROM agent_runtime_locks runtime_lock
        JOIN agents agent ON agent.id = runtime_lock.agent_id
        WHERE agent.project_id = $1 AND runtime_lock.agent_id = $2)
FROM model_call_contexts
WHERE project_id = $1
  AND agent_id = $2
  AND operation_kind = 'normal'
  AND input_event_sequence = $3
`, kernelTestProjectID, agentID, work.OpeningEventSequence).Scan(&contexts, &retrying, &stopped, &frontiers, &wakeups,
		&locks), "load bounded replay recovery")
	require.Equal(t, 2, contexts, "bounded recovery contexts/retry/stop/frontiers/wakeups/locks")
	require.Equal(t, 1, retrying, "bounded recovery contexts/retry/stop/frontiers/wakeups/locks")
	require.Equal(t, 1, stopped, "bounded recovery contexts/retry/stop/frontiers/wakeups/locks")
	require.Equal(t, 1, frontiers, "bounded recovery contexts/retry/stop/frontiers/wakeups/locks")
	require.Equal(t, 0, wakeups, "bounded recovery contexts/retry/stop/frontiers/wakeups/locks")
	require.Equal(t, 0, locks, "bounded recovery contexts/retry/stop/frontiers/wakeups/locks")
}

func TestAgentExecutorBoundsProviderEvidenceAttachedToError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/error-evidence-model", now)
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "hello", now.Add(time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "error-evidence-model",
		errs: []error{model.ProviderError{
			Kind: model.ErrorKindTransient, Source: "test-provider", Code: "provider_unavailable", Message: "try later",
		}},
		errorResponses: []model.Response{{
			ID:                      strings.Repeat("r", model.MaxProviderIdentityBytes+1),
			ServedProviderModelSlug: "served-error-model",
			Usage: model.Usage{
				InputTokens:  modelenvelope.Reported(19),
				OutputTokens: modelenvelope.Reported(3),
			},
		}},
	}
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return now.Add(2 * time.Millisecond) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute provider error with unsafe evidence")

	var state executionstore.ModelCallState
	var recoveryKind executionstore.ModelCallRecoveryKind
	var responseID string
	var inputTokens, outputTokens int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.state,
	       context.recovery_kind,
	       context.provider_response_id,
	       coalesce(context.input_tokens_total, 0),
	       coalesce(context.output_tokens_total, 0)
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
`, kernelTestProjectID, agentID, turn.OpeningEventSequence).Scan(&state, &recoveryKind, &responseID, &inputTokens,
		&outputTokens), "load bounded provider error evidence")
	require.Equal(t, executionstore.ModelCallContextFailed, state, "provider error evidence")
	require.Equal(t, executionstore.ModelCallRecoveryRetry, recoveryKind, "provider error evidence")
	require.Empty(t, responseID, "provider error evidence")
	require.Equal(t, 0, inputTokens, "bounded provider error usage")
	require.Equal(t, 0, outputTokens, "bounded provider error usage")
}

func TestAgentExecutorPreservesRetryAfterEvidenceWhenAttemptsAreExhausted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/exhausted-rate-limit-model", now)
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "hello", now.Add(time.Millisecond))
	openingEventSequence := turn.OpeningEventSequence
	retryAfterSeconds := int64(3_000_000_000)
	maxAttempts := executionpolicy.MaxModelCallRetriesPerOperation + 1
	errs := make([]error, maxAttempts)
	for i := range errs {
		errs[i] = model.ProviderError{
			Kind:       model.ErrorKindRateLimit,
			Source:     "test-provider",
			Code:       "rate_limited",
			Message:    "retry later",
			RetryAfter: &model.RetryAfter{DeltaSeconds: &retryAfterSeconds},
		}
	}
	modelClient := &sequenceKernelModel{providerModelSlug: "exhausted-rate-limit-model", errs: errs}
	currentNow := now.Add(2 * time.Millisecond)
	executor := AgentExecutor{
		Store:           fixture.Store,
		ModelResolver:   liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:    tools.Executor{Store: fixture.Store},
		Now:             func() time.Time { return currentNow },
		ModelRetryDelay: immediateKernelModelRetryDelay,
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute first rate-limited attempt")

	for attemptNumber := 2; attemptNumber <= maxAttempts; attemptNumber++ {
		if err := fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
			turn.RuntimeLockID); err != nil {
			t.Fatalf("release runtime after attempt %d: %v", attemptNumber-1, err)
		}
		currentNow = now.Add(time.Duration(attemptNumber) * 2 * time.Hour)
		claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(currentNow))
		require.NoError(t, err, "claim work for attempt %d", attemptNumber)
		if !found || claim.Kind != executionstore.AgentWorkModel || claim.Model.ModelCallContextID == uuid.Nil {
			t.Fatalf("attempt %d claim = %+v found=%v, want retry continuation", attemptNumber, claim, found)
		}
		turn = modelWorkExecutionFromClaimForKernelTest(claim, currentNow)
		require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute attempt %d", attemptNumber)
	}

	var (
		contextState     executionstore.ModelCallState
		recoveryKind     executionstore.ModelCallRecoveryKind
		retryAfterStored int64
		retryAt          *time.Time
		stopReason       string
	)
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.state, coalesce(context.recovery_kind, ''),
       (context.error_details #>> '{retry_after,delta_seconds}')::bigint,
       context.retry_at, output.stop_reason
FROM model_call_contexts context
JOIN model_outputs output
	  ON output.agent_id = context.agent_id
 AND output.model_call_context_id = context.id
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
  AND context.attempt_number = $4
`, kernelTestProjectID, agentID, openingEventSequence, maxAttempts).Scan(&contextState, &recoveryKind,
		&retryAfterStored, &retryAt, &stopReason), "load exhausted rate-limit outcome")
	require.Equal(t, executionstore.ModelCallContextFailed, contextState, "exhausted outcome")
	require.Empty(t, recoveryKind, "exhausted outcome")
	require.Equal(t, retryAfterSeconds, retryAfterStored, "exhausted outcome")
	require.Nil(t, retryAt, "exhausted outcome")
	require.Equal(t, "error", stopReason, "exhausted outcome")
}

func TestAgentExecutorSteeringStartsFreshFrontierWithFreshRetryBudget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/steering-retry-model", now)
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "original request", now.Add(time.Millisecond))
	retryAfterSeconds := int64(3600)
	modelClient := &sequenceKernelModel{
		providerModelSlug: "steering-retry-model",
		errs: []error{model.ProviderError{
			Kind:       model.ErrorKindRateLimit,
			Source:     "test-provider",
			Code:       "rate_limited",
			Message:    "retry later",
			RetryAfter: &model.RetryAfter{DeltaSeconds: &retryAfterSeconds},
		}},
		responses: []model.Response{{
			ID:         "resp_after_steering",
			Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "handled steering"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	currentNow := now.Add(2 * time.Millisecond)
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return currentNow },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute rate-limited attempt")
	var oldContextID uuid.UUID
	var oldRetryAt time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.id, context.retry_at
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
  AND context.attempt_number = 1
`, kernelTestProjectID, agentID, turn.OpeningEventSequence).Scan(&oldContextID, &oldRetryAt), "load retrying context")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		turn.RuntimeLockID), "release retrying turn runtime")

	steeringAt := now.Add(3 * time.Millisecond)
	steering, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      kernelTestProjectID,
			AgentID:        agentID,
			Actor:          kernelTestOmnaraActorParams(t, userID),
			ContentBlocks:  mustKernelJSON([]map[string]string{{"type": "text", "text": "steer to the new request"}}),
			DeliveryMode:   executionstore.DeliveryModeSteering,
			IdempotencyKey: "steering-supersedes-retry",
		},
	)
	require.NoError(t, err, "create steering input during retry")
	var readyAt time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT wake.ready_at
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2
`, kernelTestProjectID, agentID).Scan(&readyAt), "load steering wakeup")
	require.True(t, readyAt.Before(oldRetryAt), "steering wakeup ready_at = %s, want before retry deadline %s", readyAt,
		oldRetryAt)

	currentNow = steeringAt.Add(time.Millisecond)
	steeredWork, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(currentNow))
	require.NoError(t, err, "claim steering work")
	if !found || steeredWork.Kind != executionstore.AgentWorkModel ||
		steeredWork.Model.ModelCallContextID != uuid.Nil ||
		len(steeredWork.Model.InputIDs) != 2 || steeredWork.Model.InputIDs[0] != turn.InputIDs[0] ||
		steeredWork.Model.InputIDs[1] != steering.ID ||
		steeredWork.Model.TurnID == turn.TurnID {
		t.Fatalf("steering work = %+v found=%v, want a fresh turn with both unanswered inputs", steeredWork, found)
	}
	steeredTurn := modelWorkExecutionFromClaimForKernelTest(steeredWork, currentNow)
	require.NoError(t, executor.ExecuteModelWork(ctx, steeredTurn), "execute steering turn")
	var oldState executionstore.ModelCallState
	var oldRecoveryKind executionstore.ModelCallRecoveryKind
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT state, recovery_kind FROM model_call_contexts
WHERE project_id = $1 AND agent_id = $2 AND id = $3
`, kernelTestProjectID, agentID, oldContextID).Scan(&oldState, &oldRecoveryKind), "load original retrying context")
	require.Equal(t, executionstore.ModelCallContextFailed, oldState, "original retrying context")
	require.Equal(t, executionstore.ModelCallRecoveryRetry, oldRecoveryKind, "original retrying context")
	var freshState executionstore.ModelCallState
	var freshAttemptNumber int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.state, context.attempt_number
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = (
    SELECT event.sequence
    FROM agent_events event
    JOIN agents agent ON agent.id = event.agent_id
    WHERE agent.project_id = $1
      AND event.agent_id = $2
      AND event.agent_input_id = $3
  )
`, kernelTestProjectID, agentID, steering.ID).Scan(&freshState, &freshAttemptNumber), "load steering model attempt")
	require.Equal(t, executionstore.ModelCallContextSucceeded, freshState, "steering context")
	require.Equal(t, 1, freshAttemptNumber, "steering context")
}

func TestAgentExecutorConfigChangeRebuildsRetryingContextAtNewFrontier(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/config-change-during-retry", now)
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "use the active configuration",
		now.Add(time.Millisecond))
	retryAfterSeconds := int64(3600)
	modelClient := &sequenceKernelModel{
		providerModelSlug: "config-change-during-retry",
		errs: []error{model.ProviderError{
			Kind:       model.ErrorKindRateLimit,
			Source:     "test-provider",
			Code:       "rate_limited",
			Message:    "retry later",
			RetryAfter: &model.RetryAfter{DeltaSeconds: &retryAfterSeconds},
		}},
		responses: []model.Response{{
			ID: "resp_after_config_change",
			Content: []model.ResponsePart{
				{Type: model.ResponsePartTypeText, Text: "continued with the new configuration"},
			},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	currentNow := now.Add(2 * time.Millisecond)
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return currentNow },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute rate-limited attempt")

	var oldContextID uuid.UUID
	var oldRetryAt time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.id, context.retry_at
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
  AND context.attempt_number = 1
`, kernelTestProjectID, agentID, turn.OpeningEventSequence).Scan(&oldContextID, &oldRetryAt), "load retrying context")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		turn.RuntimeLockID), "release retrying turn runtime")

	queuedInput, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      kernelTestProjectID,
			AgentID:        agentID,
			Actor:          kernelTestOmnaraActorParams(t, userID),
			ContentBlocks:  mustKernelJSON([]map[string]string{{"type": "text", "text": "wait for the active turn"}}),
			DeliveryMode:   executionstore.DeliveryModeQueued,
			IdempotencyKey: "queued-behind-config-change-retry",
		},
	)
	require.NoError(t, err, "create queued input during retry backoff")

	var configChangeStartedAt time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&configChangeStartedAt),
		"read database time before config change")
	nextConfig := fixture.kernelAgentConfigInput(t, ctx, "Kernel Config Changed During Retry",
		"config-change-during-retry")
	changed, err := fixture.Store.Execution().ChangeAgentConfig(ctx, executionstore.ChangeAgentConfigInput{
		CreateAgentConfigInput: nextConfig,
		AgentID:                agentID,
		ActorType:              identitystore.PrincipalTypeSystem,
		Reason:                 "test_config_change_during_retry",
		IdempotencyKey:         "config-change-during-retry",
	})
	require.NoError(t, err, "change config during retry backoff")
	var configChangeCompletedAt time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `SELECT statement_timestamp()`).Scan(&configChangeCompletedAt),
		"read database time after config change")
	var readyAt time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT wake.ready_at
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2
`, kernelTestProjectID, agentID).Scan(&readyAt), "load wakeup after config change")
	if readyAt.Before(configChangeStartedAt) || readyAt.After(configChangeCompletedAt) || !readyAt.Before(oldRetryAt) {
		t.Fatalf("config-change wakeup ready_at = %s, want within [%s, %s] before old retry %s", readyAt,
			configChangeStartedAt, configChangeCompletedAt, oldRetryAt)
	}

	currentNow = configChangeCompletedAt
	freshWork, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(currentNow))
	require.NoError(t, err, "claim config-change continuation")
	if !found || freshWork.Kind != executionstore.AgentWorkModel || freshWork.Model.ModelCallContextID != uuid.Nil ||
		freshWork.Model.TurnID != turn.TurnID || len(freshWork.Model.InputIDs) != 1 ||
		freshWork.Model.InputIDs[0] != turn.InputIDs[0] {
		t.Fatalf("config-change work = %+v found=%v, want a fresh context for the active turn", freshWork, found)
	}

	oldRetry, err := fixture.Store.Execution().ClaimNextModelCallContext(
		ctx,
		executionstore.ClaimNextModelCallContextInput{
			ProjectID:                     kernelTestProjectID,
			AgentID:                       agentID,
			PredecessorModelCallContextID: oldContextID,
			RuntimeLockID:                 freshWork.RuntimeLock.ID,
		},
	)
	require.NoError(t, err, "probe stale context retry")
	if oldRetry.Claimed || oldRetry.Context.AttemptNumber != 1 {
		t.Fatalf("stale context retry = %+v, want the original unclaimed context", oldRetry)
	}

	freshTurn := modelWorkExecutionFromClaimForKernelTest(freshWork, currentNow)
	require.NoError(t, executor.ExecuteModelWork(ctx, freshTurn), "execute config-change continuation")
	require.Equal(t, 2, modelClient.preparedCount(), "prepared requests")

	var oldState, newState executionstore.ModelCallState
	var queuedState string
	var oldContextCount, newAttemptNumber int
	var newContextID, newConfigID uuid.UUID
	if err := fixture.Pool.QueryRow(ctx, `
SELECT predecessor.state, count(context.id)
FROM model_call_contexts predecessor
JOIN model_call_contexts context
  ON context.project_id = predecessor.project_id
 AND context.agent_id = predecessor.agent_id
 AND context.input_event_sequence = predecessor.input_event_sequence
 AND context.operation_kind = predecessor.operation_kind
WHERE predecessor.project_id = $1
  AND predecessor.agent_id = $2
  AND predecessor.id = $3
GROUP BY predecessor.state
`, kernelTestProjectID, agentID, oldContextID).Scan(&oldState, &oldContextCount); err != nil {
		t.Fatalf("load old context after config change: %v", err)
	}
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.id, context.state, context.agent_config_id, context.attempt_number
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
`, kernelTestProjectID, agentID, changed.ConfigChange.Event.Sequence).Scan(&newContextID, &newState, &newConfigID,
		&newAttemptNumber), "load fresh context after config change")
	if err := fixture.Pool.QueryRow(ctx, `
SELECT state FROM agent_inputs
WHERE project_id = $1 AND agent_id = $2 AND id = $3
`, kernelTestProjectID, agentID, queuedInput.ID).Scan(&queuedState); err != nil {
		t.Fatalf("load queued input after config-change continuation: %v", err)
	}
	require.Equal(t, executionstore.ModelCallContextFailed, oldState, "contexts old")
	require.Equal(t, 1, oldContextCount, "contexts old")
	require.NotEqual(t, oldContextID, newContextID, "contexts old")
	require.Equal(t, executionstore.ModelCallContextSucceeded, newState, "contexts old")
	require.Equal(t, changed.AgentConfig.ID, newConfigID, "contexts old")
	require.Equal(t, 1, newAttemptNumber, "contexts old")
	require.Equal(t, "received", queuedState, "contexts old")

	snapshot, err := fixture.Store.Execution().IntegrationLoadExecution(ctx, kernelTestProjectID, agentID)
	require.NoError(t, err, "check stale context continuation eligibility")
	if snapshot.Head.NormalContextID == oldContextID && snapshot.Selection.TurnContinuable {
		t.Fatalf("stale context remains continuable after a later frontier succeeded")
	}
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		freshTurn.RuntimeLockID), "release config-change continuation runtime")
	var queuedReadyAt time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT wake.ready_at
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2
`, kernelTestProjectID, agentID).Scan(&queuedReadyAt), "load queued wakeup after config-change continuation")
	currentNow = queuedReadyAt.Add(time.Millisecond)
	queuedWork, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(currentNow))
	require.NoError(t, err, "claim queued input after config-change continuation")
	require.True(t, found, "queued work = %+v", queuedWork)
	require.Equal(t, executionstore.AgentWorkModel, queuedWork.Kind, "queued work = %+v", queuedWork)
	require.Equal(t, uuid.Nil, queuedWork.Model.ModelCallContextID, "queued work = %+v", queuedWork)
	require.NotEqual(t, turn.TurnID, queuedWork.Model.TurnID, "queued work = %+v", queuedWork)
	require.Len(t, queuedWork.Model.InputIDs, 1, "queued work = %+v", queuedWork)
	require.Equal(t, queuedInput.ID, queuedWork.Model.InputIDs[0], "queued work = %+v", queuedWork)
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		queuedWork.RuntimeLock.ID), "release queued input runtime")
}

func TestAgentExecutorQueuedInputWaitsForRetryingTurn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/queued-behind-retry-model", now)
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "first request", now.Add(time.Millisecond))
	retryAfterSeconds := int64(3600)
	modelClient := &sequenceKernelModel{
		providerModelSlug: "queued-behind-retry-model",
		errs: []error{model.ProviderError{
			Kind:       model.ErrorKindRateLimit,
			Source:     "test-provider",
			Code:       "rate_limited",
			Message:    "retry later",
			RetryAfter: &model.RetryAfter{DeltaSeconds: &retryAfterSeconds},
		}},
		responses: []model.Response{
			{
				ID: "resp_after_retry",
				Content: []model.ResponsePart{
					{Type: model.ResponsePartTypeText, Text: "finished the original request"},
				},
				StopReason: model.StopReasonEndTurn,
			},
			{
				ID:         "resp_after_queued_input",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "handled the queued request"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	currentNow := now.Add(2 * time.Millisecond)
	executor := AgentExecutor{
		Store:           fixture.Store,
		ModelResolver:   liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:    tools.Executor{Store: fixture.Store},
		Now:             func() time.Time { return currentNow },
		ModelRetryDelay: immediateKernelModelRetryDelay,
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute rate-limited attempt")
	var oldContextID uuid.UUID
	var oldRetryAt time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.id, context.retry_at
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
  AND context.attempt_number = 1
`, kernelTestProjectID, agentID, turn.OpeningEventSequence).Scan(&oldContextID, &oldRetryAt), "load retrying context")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		turn.RuntimeLockID), "release retrying turn runtime")
	newInput, _, _, err := fixture.Store.Execution().CreateAgentContentInput(
		ctx,
		executionstore.CreateAgentContentInputInput{
			ProjectID:      kernelTestProjectID,
			AgentID:        agentID,
			Actor:          kernelTestOmnaraActorParams(t, userID),
			ContentBlocks:  mustKernelJSON([]map[string]string{{"type": "text", "text": "newer request"}}),
			DeliveryMode:   executionstore.DeliveryModeQueued,
			IdempotencyKey: "queued-input-waits-for-retry",
		},
	)
	require.NoError(t, err, "create queued input during retry backoff")
	var readyAt time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT wake.ready_at
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2
`, kernelTestProjectID, agentID).Scan(&readyAt), "load wakeup after queued input")
	require.True(t, readyAt.Equal(oldRetryAt), "queued input wakeup ready_at = %s, want retry deadline %s", readyAt,
		oldRetryAt)
	var queuedState string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT state FROM agent_inputs
WHERE project_id = $1 AND agent_id = $2 AND id = $3
`, kernelTestProjectID, agentID, newInput.ID).Scan(&queuedState), "load queued input before retry")
	require.Equal(t, "received", queuedState, "queued input state")

	currentNow = oldRetryAt.Add(time.Millisecond)
	retryWork, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(currentNow))
	require.NoError(t, err, "claim retry at deadline")
	if !found || retryWork.Kind != executionstore.AgentWorkModel || retryWork.Model.ModelCallContextID != oldContextID ||
		retryWork.Model.TurnID != turn.TurnID {
		t.Fatalf("retry work = %+v found=%v, want original turn/context", retryWork, found)
	}
	for _, inputID := range retryWork.Model.InputIDs {
		require.NotEqual(t, newInput.ID, inputID, "retry work admitted queued input")
	}
	retryTurn := modelWorkExecutionFromClaimForKernelTest(retryWork, currentNow)
	require.NoError(t, executor.ExecuteModelWork(ctx, retryTurn), "execute original retry")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		retryTurn.RuntimeLockID), "release completed retry turn runtime")

	var queuedReadyAt time.Time
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT wake.ready_at
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2
`, kernelTestProjectID, agentID).Scan(&queuedReadyAt), "load queued wakeup after retry turn")
	currentNow = queuedReadyAt.Add(time.Millisecond)
	queuedWork, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(currentNow))
	require.NoError(t, err, "claim queued input after retry turn")
	if !found || queuedWork.Kind != executionstore.AgentWorkModel ||
		queuedWork.Model.ModelCallContextID != uuid.Nil ||
		len(queuedWork.Model.InputIDs) != 1 || queuedWork.Model.InputIDs[0] != newInput.ID ||
		queuedWork.Model.TurnID == turn.TurnID {
		t.Fatalf("queued work = %+v found=%v, want a fresh input turn", queuedWork, found)
	}
	queuedTurn := modelWorkExecutionFromClaimForKernelTest(queuedWork, currentNow)
	require.NoError(t, executor.ExecuteModelWork(ctx, queuedTurn), "execute queued input")
	require.Equal(t, 3, modelClient.preparedCount(), "prepared requests")
	var oldState, queuedContextState executionstore.ModelCallState
	var oldContextCount, succeededRetryContexts int
	var newContextID uuid.UUID
	var newAttemptNumber int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT predecessor.state,
       count(context.id),
       count(context.id) FILTER (WHERE context.state = 'succeeded')
FROM model_call_contexts predecessor
JOIN model_call_contexts context
  ON context.project_id = predecessor.project_id
 AND context.agent_id = predecessor.agent_id
 AND context.input_event_sequence = predecessor.input_event_sequence
 AND context.operation_kind = predecessor.operation_kind
WHERE predecessor.project_id = $1
  AND predecessor.agent_id = $2
  AND predecessor.id = $3
GROUP BY predecessor.state
`, kernelTestProjectID, agentID, oldContextID).Scan(&oldState, &oldContextCount,
		&succeededRetryContexts), "load retried context")
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.id, context.state, context.attempt_number
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
`, kernelTestProjectID, agentID, queuedTurn.OpeningEventSequence).Scan(&newContextID, &queuedContextState,
		&newAttemptNumber), "load queued turn model context")
	require.Equal(t, executionstore.ModelCallContextFailed, oldState, "contexts old")
	require.Equal(t, 2, oldContextCount, "contexts old")
	require.Equal(t, 1, succeededRetryContexts, "contexts old")
	require.NotEqual(t, oldContextID, newContextID, "contexts old")
	require.Equal(t, executionstore.ModelCallContextSucceeded, queuedContextState, "contexts old")
	require.Equal(t, 1, newAttemptNumber, "contexts old")
}
