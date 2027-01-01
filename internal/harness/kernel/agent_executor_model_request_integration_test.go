//go:build integration

package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/harness/tools"
	integrationruntime "github.com/omnara-ai/omnara/internal/integration"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/modelcontext"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestAgentExecutorAppliesManagedWorkAdmissionAtModelClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	fixture.provisionClusterModel(t, ctx, "managed-prod", "managed-model")
	fixture.setManagedWorkAdmission(t, ctx, false)

	agentID, _ := fixture.createNamedAgentWithModelOptions(t, ctx, "Managed Admission Denied", "managed/managed-model",
		now, kernelConfiguredModelOptions{})
	handler := attachKernelSlackHandler(t, ctx, fixture, agentID, "managed-admission", "CMANAGEDADMISSION:1.0")
	turn := fixture.admitSlackContentInputTurn(t, ctx, handler, "exercise managed model admission",
		now.Add(time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "managed-model",
		responses: []model.Response{{
			ID:         "resp-managed-model",
			Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "done"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	resolver := &selectionRecordingResolver{client: modelClient}
	postCount := 0
	integrationHTTPClient := kernelSlackRuntimeHTTPClient(t, "managed-admission",
		func(req *http.Request) (*http.Response, error) {
			postCount++
			require.Equal(t, "/api/chat.postMessage", req.URL.Path, "Slack runtime message path")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"channel":"CMANAGEDADMISSION","ts":"2.0"}`)),
				Request:    req,
			}, nil
		},
	)
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: resolver,
		ToolExecutor: tools.Executor{
			Store:                 fixture.Store,
			IntegrationHTTPClient: integrationHTTPClient,
		},
		OnModelFailure: integrationruntime.RuntimeFailureNotifier{
			Store: fixture.Store, HTTPClient: integrationHTTPClient,
		}.Notify,
		Now: func() time.Time { return now.Add(2 * time.Millisecond) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute denied managed model work")
	require.Equal(t, 1, postCount, "Slack runtime message post count")
	require.Len(t, resolver.selections, 0, "denied model resolver/prepared/responded")
	require.Equal(t, 0, modelClient.preparedCount(), "denied model resolver/prepared/responded")
	require.Equal(t, 0, modelClient.respondedCount(), "denied model resolver/prepared/responded")
	assertDurableModelErrorForKernelTest(t, ctx, fixture, agentID, turn.TurnID, string(modelprotocol.ErrorKindRuntime),
		storeerr.ManagedWorkAdmissionDeniedCode)
	var state, recoveryKind, errorKind, errorCode, errorMessage, apiFormat, requestID, responseID string
	var retryAbsent bool
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.state,
       coalesce(context.recovery_kind, ''),
       context.error_kind,
       context.error_code,
       context.error_message,
       context.api_format,
       context.provider_request_id,
       context.provider_response_id,
       context.retry_at IS NULL
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
`, kernelTestProjectID, agentID, turn.OpeningEventSequence).Scan(&state, &recoveryKind, &errorKind, &errorCode,
		&errorMessage, &apiFormat, &requestID, &responseID, &retryAbsent), "load denied managed model context")
	require.Equal(t, string(executionstore.ModelCallContextFailed), state, "denied context")
	require.Empty(t, recoveryKind, "denied context")
	require.Equal(t, string(modelprotocol.ErrorKindRuntime), errorKind, "denied context")
	require.Equal(t, storeerr.ManagedWorkAdmissionDeniedCode, errorCode, "denied context")
	require.Equal(t, "Insufficient Omnara credits.", errorMessage, "denied context")
	require.Empty(t, apiFormat, "denied context")
	require.Empty(t, requestID, "denied context")
	require.Empty(t, responseID, "denied context")
	require.True(t, retryAbsent, "denied context")
	var contexts int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM model_call_contexts
WHERE project_id = $1 AND agent_id = $2 AND input_event_sequence = $3
	`, kernelTestProjectID, agentID, turn.OpeningEventSequence).Scan(&contexts), "count denied managed model contexts")
	require.Equal(t, 1, contexts, "denied managed model contexts/resolver calls")
	require.Len(t, resolver.selections, 0, "denied managed model contexts/resolver calls")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		turn.RuntimeLockID), "release denied model runtime lock")
	claim, found, err := fixture.Store.Execution().ClaimNextAgentWork(ctx, kernelTestClaimInput(now.Add(time.Minute)))
	if err != nil && !errors.Is(err, storeerr.ErrNoClaimableAgentWakeup) {
		t.Fatalf("claim after denied managed model work: %v", err)
	}
	require.False(t, found, "claim after denied managed model work = %+v, want no work", claim)
	var wakeups int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)::integer
FROM agent_wakeups wake
JOIN agents agent ON agent.id = wake.agent_id
WHERE agent.project_id = $1 AND wake.agent_id = $2
`, kernelTestProjectID, agentID).Scan(&wakeups), "count wakeups after denied managed model work")
	require.Equal(t, 0, wakeups, "wakeups after denied managed model work")

	tenantAgentID, tenantUserID := fixture.createNamedAgentWithModelOptions(t, ctx, "Tenant Admission Allowed",
		"openai/tenant-admission-model", now.Add(10*time.Millisecond), kernelConfiguredModelOptions{})
	tenantTurn := fixture.admitContentInputTurn(t, ctx, tenantAgentID, tenantUserID, "exercise tenant model admission",
		now.Add(11*time.Millisecond))
	tenantModel := &sequenceKernelModel{
		providerModelSlug: "tenant-admission-model",
		responses: []model.Response{{
			ID:         "resp-tenant-admission-model",
			Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "done"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	tenantExecutor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, tenantModel),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return now.Add(12 * time.Millisecond) },
	}
	require.NoError(t, tenantExecutor.ExecuteModelWork(ctx, tenantTurn),
		"execute tenant model while managed admission is closed")
	require.Equal(t, 1, tenantModel.respondedCount(), "tenant model responses")

	fixture.setManagedWorkAdmission(t, ctx, true)
	reopenedAgentID, reopenedUserID := fixture.createNamedAgentWithModelOptions(t, ctx, "Managed Admission Reopened",
		"managed/managed-model", now.Add(20*time.Millisecond), kernelConfiguredModelOptions{})
	reopenedTurn := fixture.admitContentInputTurn(t, ctx, reopenedAgentID, reopenedUserID,
		"exercise reopened managed model admission", now.Add(21*time.Millisecond))
	require.NoError(t, executor.ExecuteModelWork(ctx, reopenedTurn), "execute reopened managed model work")
	require.Len(t, resolver.selections, 1, "reopened model resolver/responses")
	require.Equal(t, 1, modelClient.respondedCount(), "reopened model resolver/responses")
}

func TestAgentExecutorDoesNotReuseCumulativeInputTokens(t *testing.T) {
	t.Parallel()
	for _, cumulative := range []bool{false, true} {
		t.Run(fmt.Sprintf("cumulative=%t", cumulative), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newKernelFixture(t, ctx)
			now := fixture.Now
			agentID, userID := fixture.createAgent(t, ctx, "openai/cumulative-input", now)
			turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "hello", now.Add(time.Millisecond))
			usage := model.Usage{
				InputTokens:  modelenvelope.Reported(5000),
				OutputTokens: modelenvelope.Reported(10),
			}
			executor := AgentExecutor{
				Store: fixture.Store,
				ModelResolver: liveTestModelResolver(fixture.Store, &sequenceKernelModel{
					providerModelSlug: "cumulative-input",
					responses: []model.Response{{
						ID:                    "resp-cumulative",
						Content:               []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "done"}},
						StopReason:            model.StopReasonEndTurn,
						Usage:                 usage,
						InputTokensCumulative: cumulative,
					}},
				}),
				ToolExecutor: tools.Executor{Store: fixture.Store},
				Now:          func() time.Time { return now.Add(2 * time.Millisecond) },
			}
			require.NoError(t, executor.ExecuteModelWork(ctx, turn))

			var inputTokens int
			var measured bool
			require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT input_tokens_total, coalesce(input_fingerprint, '') <> ''
FROM model_call_contexts
WHERE project_id = $1 AND agent_id = $2 AND state = 'succeeded'
`, kernelTestProjectID, agentID).Scan(&inputTokens, &measured))
			require.Equal(t, 5000, inputTokens, "billed input tokens")
			require.Equal(t, !cumulative, measured, "input count reusable as a request measurement")
		})
	}
}

func TestAgentExecutorDurablyRetriesUnclassifiedModelResolverFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		prepareErr error
		code       string
	}{
		{name: "resolver", code: "resolve_model_failed"},
		{name: "prepare", prepareErr: errors.New("artifact store unavailable"), code: "prepare_model_request_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixture := newKernelFixture(t, ctx)
			now := fixture.Now
			agentID, userID := fixture.createAgent(t, ctx, "openai/pre-send-infrastructure-failure", now)
			turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "exercise pre-send infrastructure failure",
				now.Add(time.Millisecond))
			var resolver model.Resolver = staticTestModelResolver{}
			if tc.prepareErr != nil {
				resolver = liveTestModelResolver(fixture.Store, &sequenceKernelModel{
					providerModelSlug: "pre-send-infrastructure-failure",
					prepareErr:        tc.prepareErr,
				})
			}
			executor := AgentExecutor{
				Store:         fixture.Store,
				ModelResolver: resolver,
				ToolExecutor:  tools.Executor{Store: fixture.Store},
				Now:           func() time.Time { return now.Add(2 * time.Millisecond) },
			}
			require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute turn with unclassified pre-send failure")
			var retryingContexts, providerErrorOutputs int
			if err := fixture.Pool.QueryRow(ctx, `
			SELECT count(*) FILTER (
			         WHERE context.state = 'failed'
			           AND context.recovery_kind = 'retry'
			           AND context.error_kind = 'transient'
			           AND context.error_code = $3
			           AND context.retry_at IS NOT NULL
			       ),
			       count(DISTINCT output.id)
				FROM model_call_contexts context
				LEFT JOIN model_outputs output
				  ON output.agent_id = context.agent_id
			 AND output.model_call_context_id = context.id
			WHERE context.project_id = $1
			  AND context.agent_id = $2
		`, kernelTestProjectID, agentID, tc.code).Scan(&retryingContexts, &providerErrorOutputs); err != nil {
				t.Fatalf("inspect model context after infrastructure failure: %v", err)
			}
			require.Equal(t, 1, retryingContexts, "retrying contexts/provider outputs")
			require.Equal(t, 0, providerErrorOutputs, "retrying contexts/provider outputs")
		})
	}
}

func TestAgentExecutorRecordsOutputLimitConflictBeforeProviderPreparation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/output-limit-conflict", now)
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "exercise deterministic output policy validation",
		now.Add(time.Millisecond))
	baseClient := &sequenceKernelModel{providerModelSlug: "output-limit-conflict"}
	modelClient := &outputLimitKernelModel{
		sequenceKernelModel: baseClient,
		minimumOutputTokens: *baseClient.Capabilities().MaxOutputTokens + 1,
	}
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return now.Add(2 * time.Millisecond) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute turn with output-limit conflict")

	var contextState executionstore.ModelCallState
	var recoveryKind executionstore.ModelCallRecoveryKind
	var errorKind, errorCode, outputStopReason, blockKind, blockText string
	var outputCount, blockCount int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.state, COALESCE(context.recovery_kind::text, ''), context.error_kind, context.error_code,
       output.stop_reason, count(DISTINCT output.id)::integer,
       count(block.id)::integer, min(block.block_kind), min(block.text_content)
FROM model_call_contexts context
JOIN model_outputs output ON output.agent_id = context.agent_id
  AND output.model_call_context_id = context.id
JOIN content_blocks block ON block.agent_id = output.agent_id
  AND block.owner_model_output_id = output.id
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
GROUP BY context.id, output.stop_reason
ORDER BY context.attempt_number DESC
LIMIT 1
`, kernelTestProjectID, agentID, turn.OpeningEventSequence).Scan(&contextState, &recoveryKind, &errorKind, &errorCode,
		&outputStopReason, &outputCount, &blockCount, &blockKind, &blockText), "inspect output-limit conflict")
	require.Equal(t, executionstore.ModelCallContextFailed, contextState, "output-limit state")
	require.Empty(t, recoveryKind, "output-limit state")
	require.Equal(t, string(model.ErrorKindInvalidRequest), errorKind, "output-limit state")
	require.Equal(t, model.OutputTokenLimitIncompatibleCode, errorCode, "output-limit state")
	require.Equal(t, "error", outputStopReason, "output-limit state")
	require.Equal(t, 1, outputCount, "output-limit state")
	require.Equal(t, 1, blockCount, "output-limit state")
	require.Equal(t, "error", blockKind, "output-limit state")
	require.Contains(t, blockText, model.ErrOutputTokenLimitIncompatible.Error(), "output-limit state")
	require.Contains(t, blockText, "must be at least", "output-limit state")
	require.Equal(t, 1, modelClient.validationCalls, "output-limit state")
	require.Equal(t, 0, baseClient.preparedCount(), "output-limit state")
	require.Equal(t, 0, baseClient.respondedCount(), "output-limit state")
}

type outputLimitKernelModel struct {
	*sequenceKernelModel
	minimumOutputTokens int
	validationCalls     int
}

func (m *outputLimitKernelModel) OutputTokenLimits() (model.OutputTokenLimits, error) {
	m.validationCalls++
	return model.OutputTokenLimits{Minimum: m.minimumOutputTokens}, nil
}

func TestAgentExecutorAppliesCompiledModelOverridesToRequestPolicy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	sourceYAML := `
instruction: Apply saved model request options.
model:
  provider_config: openai-prod
  name: request-options-model
  context_window_tokens: 64000
  default_max_output_tokens: 1234
  cache_retention: short
`
	profile := fixture.createConfigAndProfileBookmark(t, ctx, "Kernel Model Options", "kernel-model-options-agent",
		sourceYAML)
	launch, err := fixture.Store.Execution().LaunchAgent(ctx, executionstore.LaunchAgentInput{
		ProjectID:      kernelTestProjectID,
		ProfileID:      profile.ID,
		AgentConfigID:  profile.CurrentConfigID,
		LaunchedBy:     kernelTestUserPrincipal(kernelTestUserID),
		IdempotencyKey: "kernel-model-options-agent",
	})
	require.NoError(t, err, "launch agent")
	turn := fixture.admitContentInputTurn(t, ctx, launch.Agent.ID, kernelTestUserID, "hello",
		now.Add(2*time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "request-options-model",
		responses: []model.Response{
			{
				ID:         "resp-options",
				Content:    []model.ResponsePart{{Type: "text", Text: "done"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	resolver := &selectionRecordingResolver{client: modelClient}
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: resolver,
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return now.Add(3 * time.Millisecond) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute turn")
	require.Equal(t, 1, len(resolver.selections), "resolver selections")
	selection := resolver.selections[0]
	if selection.Overrides.DefaultMaxOutputTokens == nil || *selection.Overrides.DefaultMaxOutputTokens != 1234 ||
		selection.Overrides.CacheRetention != string(model.CacheRetentionShort) {
		t.Fatalf("selection overrides = %+v", selection.Overrides)
	}
	if selection.Overrides.ContextWindowTokens == nil || *selection.Overrides.ContextWindowTokens != 64000 {
		t.Fatalf("selection token overrides = %+v", selection.Overrides)
	}
	require.Equal(t, 1, modelClient.preparedCount(), "prepared requests")
	policy := modelClient.prepared[0].Policy
	require.Equal(t, 1234, policy.MaxOutputTokens, "prepared policy = %+v", policy)
	require.Equal(t, model.CacheRetentionShort, policy.CacheRetention, "prepared policy = %+v", policy)
}

func TestAgentExecutorCarriesDurableProviderReplayIntoNextTurn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/durable-provider-replay", now)
	config := fixture.currentAgentConfig(t, ctx, agentID)
	providerConfigID := currentConfiguredModelForKernelConfig(t, ctx, fixture.Store, config).
		ModelProviderConfigID.String()
	const replayMarker = "encrypted_durable_replay_marker"
	replay := json.RawMessage(`[{"type":"reasoning","id":"rs_durable","encrypted_content":"` + replayMarker + `"},` +
		`{"type":"message","id":"msg_durable","role":"assistant","content":` +
		`[{"type":"output_text","text":"first response"}]}]`)
	modelClient := &sequenceKernelModel{
		providerModelSlug: "durable-provider-replay",
		responses: []model.Response{
			{
				ID:             "resp-durable-provider-replay-first",
				Content:        []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "first response"}},
				StopReason:     model.StopReasonEndTurn,
				ProviderReplay: replay,
			},
			{
				ID:         "resp-durable-provider-replay-second",
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "second response"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return now.Add(2 * time.Millisecond) },
	}

	firstTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "persist provider replay",
		now.Add(time.Millisecond))
	require.NoError(t, executor.ExecuteModelWork(ctx, firstTurn), "execute replay-producing turn")
	require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, kernelTestProjectID, agentID,
		firstTurn.RuntimeLockID), "release replay-producing turn")

	bundle, err := (modelcontext.Builder{
		Store: modelcontext.NewStore(fixture.Store.Execution(), fixture.Store.Artifacts(), fixture.Store.Integrations()),
	}).Build(ctx, modelcontext.BuildInput{
		ProjectID:       kernelTestProjectID,
		AgentID:         agentID,
		TurnID:          firstTurn.TurnID,
		OpeningInputIDs: firstTurn.InputIDs,
		Now:             now.Add(9 * time.Millisecond),
	})
	require.NoError(t, err, "rebuild canonical history with provider replay")
	history, err := modelcontext.CanonicalHistory(bundle)
	require.NoError(t, err, "assemble canonical history with provider replay")
	require.Equal(t, 2, len(history), "canonical history entries")
	assistant := history[1]
	require.Equal(t, modelprotocol.RoleAssistant, assistant.Message.Role, "canonical assistant history = %+v", assistant)
	require.Len(t, assistant.AssistantContent, 1, "canonical assistant history = %+v", assistant)
	textBlock, ok := assistant.AssistantContent[0].(modelcontext.AssistantBlockEntry)
	if !ok || !strings.Contains(textBlock.Text, "first response") {
		t.Fatalf("canonical assistant content = %#v, want first response text", assistant.AssistantContent)
	}
	require.Contains(t, string(assistant.Message.ProviderReplay), replayMarker, "durable provider replay = %s",
		assistant.Message.ProviderReplay)
	replaySource := assistant.Message.ProviderReplaySource
	if replaySource.ModelProviderConfigID != providerConfigID ||
		replaySource.RequestedProviderModelSlug != "durable-provider-replay" ||
		replaySource.APIFormat != modelprotocol.APIFormatOpenAIResponses ||
		replaySource.APIVariant != modelprotocol.APIVariantDefault {
		t.Fatalf("provider replay source = %+v", replaySource)
	}

	secondTurn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "rebuild provider replay",
		now.Add(10*time.Millisecond))
	require.NoError(t, executor.ExecuteModelWork(ctx, secondTurn), "execute replay-consuming turn")
	require.Equal(t, 2, modelClient.preparedCount(), "prepared requests")
	require.Len(t, modelClient.prepared[0].ProviderReplays, 0, "first request provider replay")
	secondReplays := modelClient.prepared[1].ProviderReplays
	require.Len(t, secondReplays, 1, "second request provider replay")
	require.Contains(t, string(secondReplays[0]), replayMarker, "second request provider replay")
}

func TestAgentExecutorStopsSerializedProviderRequestOverflowWhenOpeningIsIrreducible(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, _ := fixture.createAgent(t, ctx, "openai/serialized-overflow-model", now)
	handler := attachKernelSlackHandler(t, ctx, fixture, agentID, "irreducible-overflow", "CIRREDUCIBLEOVERFLOW:1.0")
	turn := fixture.admitSlackContentInputTurn(t, ctx, handler, "hello", now.Add(time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug:          "serialized-overflow-model",
		preparedInputTokenEstimate: 200_000,
		responses: []model.Response{{
			ID:         "must-not-be-sent",
			Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "unexpected"}},
			StopReason: model.StopReasonEndTurn,
		}},
	}
	postCount := 0
	postedText := ""
	var postedDecodeErr error
	integrationHTTPClient := kernelSlackRuntimeHTTPClient(t, "irreducible-overflow",
		func(req *http.Request) (*http.Response, error) {
			postCount++
			require.Equal(t, "/api/chat.postMessage", req.URL.Path, "Slack runtime message path")
			var postedMessage struct {
				Text string `json:"text"`
			}
			postedDecodeErr = json.NewDecoder(req.Body).Decode(&postedMessage)
			postedText = postedMessage.Text
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"ok":true,"channel":"CIRREDUCIBLEOVERFLOW","ts":"2.0"}`)),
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
		Now: func() time.Time { return now.Add(2 * time.Millisecond) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute turn")
	require.NoError(t, postedDecodeErr, "decode Slack runtime message")
	require.Equal(t, 1, postCount, "Slack runtime message post count")
	require.Equal(t, integrationruntime.AgentRequestFailureMessage, postedText, "Slack runtime message text")
	require.Equal(t, 0, len(modelClient.respondHadSink), "provider respond calls")
	var state executionstore.ModelCallState
	var recoveryKind executionstore.ModelCallRecoveryKind
	var errorKind, errorCode string
	var errorDetails json.RawMessage
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.state, coalesce(context.recovery_kind, ''), context.error_kind, context.error_code,
       context.error_details
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
`, kernelTestProjectID, agentID, turn.OpeningEventSequence).Scan(&state, &recoveryKind, &errorKind, &errorCode,
		&errorDetails), "load serialized overflow attempt")
	require.Equal(t, executionstore.ModelCallContextFailed, state, "serialized overflow attempt")
	require.Empty(t, recoveryKind, "serialized overflow attempt")
	require.Equal(t, string(model.ErrorKindContextWindow), errorKind, "serialized overflow attempt")
	require.Equal(t, "context_cannot_be_compacted", errorCode, "serialized overflow attempt")
	var details struct {
		CompactionTrigger struct {
			Kind    string          `json:"kind"`
			Code    string          `json:"code"`
			Message string          `json:"message"`
			Details json.RawMessage `json:"details"`
		} `json:"compaction_trigger"`
	}
	require.NoError(t, json.Unmarshal(errorDetails, &details), "decode serialized overflow details")
	trigger := details.CompactionTrigger
	var triggerDetails struct {
		Source           string                      `json:"source"`
		RequestAdmission model.InputBudgetAssessment `json:"request_admission"`
	}
	require.NoError(t, json.Unmarshal(trigger.Details, &triggerDetails), "decode serialized overflow trigger details")
	if trigger.Kind != string(model.ErrorKindContextWindow) ||
		trigger.Code != "configured_input_budget_exceeded" ||
		!strings.Contains(trigger.Message, "exceeding the configured budget") ||
		triggerDetails.Source != "openai-responses" ||
		triggerDetails.RequestAdmission.EstimatedInputTokens <=
			triggerDetails.RequestAdmission.UsableInputTokens {
		t.Fatalf("serialized overflow compaction trigger = %+v source=%q", trigger, triggerDetails.Source)
	}
	var compactionDependencies int
	if err := fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
  AND context.operation_kind = 'compaction'
`, kernelTestProjectID, agentID, turn.OpeningEventSequence).Scan(&compactionDependencies); err != nil {
		t.Fatalf("count serialized overflow compaction dependencies: %v", err)
	}
	require.Equal(t, 0, compactionDependencies, "irreducible serialized overflow created")
}

func TestAgentExecutorRetainsSafeEvidenceFromSemanticallyMalformedResponse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/malformed-semantic-model", now)
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "hello", now.Add(time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "malformed-semantic-model",
		responses: []model.Response{
			{
				ID:                      "resp-malformed-semantic",
				ServedProviderModelSlug: "served-malformed-semantic",
				Content: []model.ResponsePart{{
					Type:           model.ResponsePartTypeToolCall,
					ProviderCallID: "call_1",
					ToolInput:      json.RawMessage(`{}`),
				}},
				StopReason: model.StopReasonToolUse,
				Usage:      model.Usage{InputTokens: modelenvelope.Reported(17), OutputTokens: modelenvelope.Reported(5)},
				ProviderMetadata: modelenvelope.ProviderMetadata{
					OpenRouter: modelenvelope.OpenRouterMetadata{Provider: "test-provider"},
				},
			},
		},
	}
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return now.Add(2 * time.Millisecond) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute semantically malformed response")

	var state executionstore.ModelCallState
	var recoveryKind executionstore.ModelCallRecoveryKind
	var errorCode, responseID, servingProvider string
	var errorDetails json.RawMessage
	var inputTokens, outputTokens int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.state,
	       context.recovery_kind,
	       context.error_code,
	       context.provider_response_id,
	       coalesce(context.provider_metadata->'openrouter'->>'provider', ''),
	       context.error_details,
	       coalesce(context.input_tokens_total, 0),
	       coalesce(context.output_tokens_total, 0)
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
`, kernelTestProjectID, agentID, turn.OpeningEventSequence).Scan(&state, &recoveryKind, &errorCode, &responseID,
		&servingProvider, &errorDetails, &inputTokens, &outputTokens), "load semantically malformed response attempt")
	require.Equal(t, executionstore.ModelCallContextFailed, state, "semantically malformed response attempt")
	require.Equal(t, executionstore.ModelCallRecoveryRetry, recoveryKind, "semantically malformed response attempt")
	require.Equal(t, "malformed_success_response", errorCode, "semantically malformed response attempt")
	require.Equal(t, "resp-malformed-semantic", responseID, "semantically malformed response attempt")
	require.True(t, kernelModelCallOutcomeAmbiguous(t, errorDetails), "semantically malformed response attempt")
	require.Equal(t, 17, inputTokens, "malformed response usage")
	require.Equal(t, 5, outputTokens, "malformed response usage")
	require.Equal(t, "test-provider", servingProvider, "malformed response serving provider")
}

func TestAgentExecutorRetriesRefusalWithToolCallsAsMalformedSuccess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)
	now := fixture.Now
	agentID, userID := fixture.createAgent(t, ctx, "openai/contradictory-refusal-model", now)
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "hello", now.Add(time.Millisecond))
	modelClient := &sequenceKernelModel{
		providerModelSlug: "contradictory-refusal-model",
		responses: []model.Response{{
			ID: "resp-contradictory-refusal",
			Content: []model.ResponsePart{{
				Type:           model.ResponsePartTypeToolCall,
				ProviderCallID: "call-contradictory-refusal",
				ToolName:       "run_command",
				ToolInput:      json.RawMessage(`{"command":"true"}`),
			}},
			StopReason: model.StopReasonRefusal,
		}},
	}
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store},
		Now:           func() time.Time { return now.Add(2 * time.Millisecond) },
	}
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "execute contradictory refusal response")

	var state executionstore.ModelCallState
	var recoveryKind executionstore.ModelCallRecoveryKind
	var errorKind, errorCode string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT context.state, context.recovery_kind, context.error_kind, context.error_code
FROM model_call_contexts context
WHERE context.project_id = $1
  AND context.agent_id = $2
  AND context.input_event_sequence = $3
`, kernelTestProjectID, agentID, turn.OpeningEventSequence).Scan(&state, &recoveryKind, &errorKind,
		&errorCode), "load contradictory refusal attempt")
	if state != executionstore.ModelCallContextFailed || recoveryKind != executionstore.ModelCallRecoveryRetry ||
		errorKind != string(model.ErrorKindUnknown) || errorCode != "contradictory_stop_reason" {
		t.Fatalf("contradictory refusal attempt = %q/%q/%q/%q", state, recoveryKind, errorKind, errorCode)
	}
	var toolCalls, modelOutputs int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
	SELECT (SELECT count(*) FROM tool_calls call JOIN agents agent ON agent.id = call.agent_id WHERE agent.project_id =
	    $1 AND call.agent_id = $2),
	       (SELECT count(*) FROM model_outputs output JOIN agents agent ON agent.id = output.agent_id WHERE
	           agent.project_id = $1 AND output.agent_id = $2)
`, kernelTestProjectID, agentID).Scan(&toolCalls, &modelOutputs), "count durable output from contradictory refusal")
	require.Equal(t, 0, toolCalls, "contradictory refusal persisted tool calls/outputs")
	require.Equal(t, 0, modelOutputs, "contradictory refusal persisted tool calls/outputs")
}
