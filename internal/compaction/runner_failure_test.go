package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/omnara-ai/omnara/internal/events"
	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/anthropicmessages"
	"github.com/omnara-ai/omnara/internal/model/openairesponses"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestCompactionResponseOutcomePrecedesSummaryContent(t *testing.T) {
	tests := []struct {
		reason    model.StopReason
		tools     bool
		kind      model.ErrorKind
		code      string
		ambiguous bool
	}{
		{model.StopReasonMaxTokens, false, model.ErrorKindTransient, compactionErrorCodeSummaryTruncated, false},
		{model.StopReasonMaxTokens, true, model.ErrorKindTransient, compactionErrorCodeSummaryTruncated, false},
		{model.StopReasonContextWindow, false, model.ErrorKindContextWindow, "context_window", false},
		{model.StopReasonContextWindow, true, model.ErrorKindContextWindow, "context_window", false},
		{model.StopReasonRefusal, false, model.ErrorKindInvalidRequest, "refusal", false},
		{model.StopReasonRefusal, true, model.ErrorKindInvalidRequest, "refusal", false},
		{model.StopReasonContentFilter, false, model.ErrorKindInvalidRequest, "content_filter", false},
		{model.StopReasonContentFilter, true, model.ErrorKindInvalidRequest, "content_filter", false},
		{model.StopReasonPause, false, model.ErrorKindInvalidRequest, "pause", false},
		{model.StopReasonPause, true, model.ErrorKindInvalidRequest, "pause", false},
		{model.StopReasonError, false, model.ErrorKindUnknown, "error", true},
		{model.StopReasonError, true, model.ErrorKindUnknown, "error", true},
		{model.StopReasonUnknown, false, model.ErrorKindUnknown, "unknown", true},
		{model.StopReasonUnknown, true, model.ErrorKindUnknown, "unknown", true},
		{model.StopReasonToolUse, false, model.ErrorKindUnknown, "tool_use", true},
		{model.StopReasonToolUse, true, model.ErrorKindTransient, "tool_use", false},
		{model.StopReasonEndTurn, true, model.ErrorKindTransient, "tool_use", false},
		{model.StopReasonEndTurn, false, "", "", false},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%s/tools=%t", tc.reason, tc.tools), func(t *testing.T) {
			response := model.Response{
				StopReason: tc.reason,
				Content:    []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: " summary "}},
			}
			if tc.tools {
				response.Content = append(response.Content, model.ResponsePart{
					Type: model.ResponsePartTypeToolCall, ProviderCallID: "call_1",
					ToolName: "unexpected", ToolInput: json.RawMessage(`{}`),
				})
			}
			summary, err := validateCompactionResponse("test-provider", response)
			if tc.code == "" {
				require.NoError(t, err, "completed summary")
				require.Equal(t, "summary", summary, "completed summary")
				return
			}
			providerErr, ok := model.ClassifyError(err)
			if summary != "" || !ok || providerErr.Kind != tc.kind || providerErr.Code != tc.code ||
				model.IsAmbiguousProviderOutcome(err) != tc.ambiguous {
				t.Fatalf("summary=%q error=%+v, want kind=%s code=%s ambiguous=%t", summary, err, tc.kind, tc.code, tc.ambiguous)
			}
		})
	}
}

func TestCompactionModelHonorsOutputLimits(t *testing.T) {
	supportsTools := false
	tests := []struct {
		name       string
		caps       model.Capabilities
		wantOutput int
	}{
		{
			name: "explicit default wins with a known maximum",
			caps: model.Capabilities{
				ContextWindowTokens:       200000,
				MaxOutputTokens:           new(64_000),
				DefaultMaxOutputTokens:    2_048,
				DefaultCacheRetention:     model.CacheRetentionShort,
				SupportsTools:             &supportsTools,
				SupportsReasoning:         true,
				DefaultReasoningEffort:    "high",
				SupportedReasoningEfforts: []string{"low", "medium", "high"},
			},
			wantOutput: 2_048,
		},
		{
			name: "model output limit below summary cap is retained",
			caps: model.Capabilities{
				ContextWindowTokens:       200000,
				MaxOutputTokens:           new(8_192),
				SupportsReasoning:         true,
				DefaultReasoningEffort:    "low",
				SupportedReasoningEfforts: []string{"low", "high"},
			},
			wantOutput: 8_192,
		},
		{
			name: "default output limit is used when model maximum is unavailable",
			caps: model.Capabilities{
				ContextWindowTokens:       200000,
				DefaultMaxOutputTokens:    2_048,
				SupportsReasoning:         true,
				DefaultReasoningEffort:    "vendor-deep",
				SupportedReasoningEfforts: []string{"vendor-deep"},
			},
			wantOutput: 2_048,
		},
		{
			name:       "runtime allowance with unknown capacity retains preferred summary size",
			caps:       model.Capabilities{ContextWindowTokens: 200000, DefaultMaxOutputTokens: 64000},
			wantOutput: preferredSummaryOutputTokens,
		},
		{
			name:       "unknown allowance retains summary cap",
			caps:       model.Capabilities{ContextWindowTokens: 200_000},
			wantOutput: preferredSummaryOutputTokens,
		},
		{
			name:       "small context reserves at most half for output",
			caps:       model.Capabilities{ContextWindowTokens: 8_192},
			wantOutput: 4_096,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := openairesponses.Client{ProviderModelSlug: "policy-test", ModelCapabilities: test.caps}
			_, got, err := compactionModel(client, "test")
			require.NoError(t, err, "compaction request policy")
			want := model.RequestPolicyFromCapabilities(test.caps)
			want.MaxOutputTokens = test.wantOutput
			want.CacheRetention = model.CacheRetentionNone
			require.Equal(t, "", cmp.Diff(want, got), "compaction request policy mismatch (-want +got)")
		})
	}
}

func TestCompactionRequestPolicyRejectsIncompatibleNormalAllowance(t *testing.T) {
	tests := []struct {
		name         string
		normalOutput int
		options      json.RawMessage
	}{
		{
			name:         "preferred and normal allowances conflict",
			normalOutput: 16_384,
			options:      json.RawMessage(`{"thinking":{"type":"enabled","budget_tokens":24576}}`),
		},
		{
			name:         "normal allowance conflicts even though preferred fits",
			normalOutput: 8_192,
			options:      json.RawMessage(`{"thinking":{"type":"enabled","budget_tokens":9999}}`),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := anthropicmessages.Client{
				ProviderModelSlug: "claude-sonnet-4",
				ModelCapabilities: model.Capabilities{
					ContextWindowTokens:    200_000,
					MaxOutputTokens:        new(64_000),
					DefaultMaxOutputTokens: test.normalOutput,
				},
				APIVariantOptions: test.options,
			}
			_, _, err := compactionModel(client, "anthropic_messages")
			var providerErr model.ProviderError
			require.ErrorIs(t, err, model.ErrOutputTokenLimitIncompatible, "compaction policy error")
			require.ErrorAs(t, err, &providerErr, "compaction policy error")
			require.Equal(t, model.OutputTokenLimitIncompatibleCode, providerErr.Code, "compaction policy error")
		})
	}
}

func TestRunnerReturnsSuppliedTerminalClaimBeforeCompactionPreflight(t *testing.T) {
	input := runInput(testPlan(2, 2, 2))
	claim := newCompactionClaim(input, 0, time.Time{})
	claim.Claimed = false
	claim.Context.State = executionstore.ModelCallContextFailed
	claim.Context.ErrorCode = storeerr.ManagedWorkAdmissionDeniedCode
	store := &fakeStore{}
	client := &summaryModel{}
	result, err := testRunner(store, client).RunClaimed(context.Background(), input, claim)
	require.NoError(t, err)
	require.Equal(t, RunTerminal, result.State)
	require.Equal(t, claim.Context.ID, result.ModelCallContextID)
	require.Empty(t, client.requests)
}

func TestRunnerRetriesDatabaseUnsafeSummaryAsMalformedProviderResponse(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("closed source context ", 20)),
	}}
	client := &summaryModel{results: []summaryResult{{response: model.Response{
		ID:                      "resp_malformed",
		ProviderReportedCostUSD: "0.0000015",
		StopReason:              model.StopReasonEndTurn,
		Content:                 []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "unsafe\x00summary"}},
	}}}}
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := testRunner(store, client).RunClaimed(context.Background(), compactionInput,
		store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run malformed compaction response")
	require.Equal(t, RunRetryScheduled, result.State, "malformed compaction outcome result=%+v", result)
	require.Len(t, store.retryFailures, 1, "malformed compaction outcome result=%+v", result)
	require.Equal(t, "malformed_success_response", store.retryFailures[0].ErrorCode,
		"malformed compaction outcome result=%+v", result)
	require.Contains(t, string(store.retryFailures[0].ErrorDetails), `"outcome_ambiguous":true`,
		"malformed compaction outcome result=%+v", result)
	require.Len(t, store.publishInputs, 0, "malformed compaction outcome result=%+v", result)
	retryFailure := store.retryFailures[0]
	if retryFailure.ProviderResponseID != "resp_malformed" ||
		retryFailure.ProviderReportedCostUSD != "0.0000015" ||
		strings.Contains(retryFailure.ErrorMessage, "\x00") {
		t.Fatalf("malformed response evidence was not safely retained: %+v", retryFailure)
	}
}

func TestRunnerClearsDatabaseUnsafeResponseEvidenceWhenRetriesAreExhausted(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("closed source context ", 20)),
	}}
	client := &summaryModel{results: []summaryResult{{response: model.Response{
		ID:                      "resp\x00malformed",
		ServedProviderModelSlug: "served\x00malformed",
		ProviderReportedCostUSD: "0.0000015",
		StopReason:              model.StopReasonEndTurn,
		Content:                 []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "complete summary"}},
	}}}}
	store.compactionRetryCount = executionpolicy.MaxModelCallRetriesPerOperation
	compactionInput := runInput(testPlan(1, 1, 1))
	terminalResult, err := testRunner(store, client).RunClaimed(context.Background(), compactionInput,
		store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run exhausted malformed compaction response")
	require.Equal(t, RunTerminal, terminalResult.State, "terminal result=%+v", terminalResult)
	require.Len(t, store.terminalFailures, 1, "terminal result=%+v", terminalResult)
	terminalFailure := store.terminalFailures[0]
	if terminalFailure.ServedProviderModelSlug != "" || terminalFailure.ProviderResponseID != "" ||
		terminalFailure.ProviderReportedCostUSD != "" ||
		terminalFailure.ErrorCode != "malformed_success_response" ||
		strings.Contains(terminalFailure.ErrorMessage, "\x00") {
		t.Fatalf("terminal malformed response evidence was not cleared: %+v", terminalFailure)
	}
}

func TestRunnerRetriesToolUsingCompactionResponseWithDatabaseSafeEvidence(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("closed source context ", 20)),
	}}
	client := &summaryModel{results: []summaryResult{{response: model.Response{
		ID:                      "resp_tool_use",
		ServedProviderModelSlug: "served-summary-model",
		StopReason:              model.StopReasonToolUse,
		Usage: model.Usage{
			InputTokens:  modelenvelope.Reported(31),
			OutputTokens: modelenvelope.Reported(7),
		},
		Content: []model.ResponsePart{{
			Type:           model.ResponsePartTypeToolCall,
			ProviderCallID: "call_1",
			ToolName:       "unexpected_tool",
			ToolInput:      json.RawMessage(`{}`),
		}},
	}}}}
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := testRunner(store, client).RunClaimed(context.Background(), compactionInput,
		store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run semantic compaction failure")
	require.Equal(t, RunRetryScheduled, result.State, "semantic result=%+v", result)
	require.Len(t, store.retryFailures, 1, "semantic result=%+v", result)
	failure := store.retryFailures[0]
	if failure.ErrorCode != "tool_use" || failure.ProviderResponseID != "resp_tool_use" ||
		failure.Usage.InputTokens.Count != 31 || failure.Usage.OutputTokens.Count != 7 {
		t.Fatalf("semantic response evidence was not retained: %+v", failure)
	}
}

func TestRunnerRetriesEmptyCompactionSummary(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("closed source context ", 20)),
	}}
	client := &summaryModel{results: []summaryResult{{response: model.Response{
		ID:         "resp_empty_summary",
		StopReason: model.StopReasonEndTurn,
	}}}}
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := testRunner(store, client).RunClaimed(context.Background(), compactionInput,
		store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run empty compaction summary")
	require.Equal(t, RunRetryScheduled, result.State, "empty summary result=%+v", result)
	require.Len(t, store.retryFailures, 1, "empty summary result=%+v", result)
	require.Equal(t, "empty_summary", store.retryFailures[0].ErrorCode, "empty summary result=%+v", result)
}

func TestRunnerRetriesAmbiguousCompactionStopReasons(t *testing.T) {
	for _, stopReason := range []model.StopReason{model.StopReasonUnknown, model.StopReasonError} {
		t.Run(string(stopReason), func(t *testing.T) {
			store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
				textCompactionEvent(1, strings.Repeat("closed source context ", 20)),
			}}
			client := &summaryModel{results: []summaryResult{{response: model.Response{
				ID:         "resp_ambiguous_stop",
				StopReason: stopReason,
			}}}}
			compactionInput := runInput(testPlan(1, 1, 1))
			result, err := testRunner(store, client).RunClaimed(context.Background(), compactionInput,
				store.addStartedClaim(compactionInput))
			require.NoError(t, err, "run ambiguous compaction response")
			if result.State != RunRetryScheduled || len(store.retryFailures) != 1 ||
				!strings.Contains(string(store.retryFailures[0].ErrorDetails), `"outcome_ambiguous":true`) ||
				store.retryFailures[0].ErrorCode != string(stopReason) {
				t.Fatalf("ambiguous stop result=%+v failures=%+v", result, store.retryFailures)
			}
		})
	}
}

func TestRunnerDurablyRetriesUnclassifiedResolverFailureBeforeProviderSend(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{textCompactionEvent(1, "closed source")}}
	wantErr := errors.New("database connection unavailable")
	runner := Runner{Store: store, Resolver: errorResolver{err: wantErr}}
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := runner.RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run unclassified resolver failure: result=%+v", result)
	require.Equal(t, RunRetryScheduled, result.State, "run unclassified resolver failure: result=%+v", result)
	require.Len(t, store.claims, 1, "unclassified resolver evidence claims")
	require.Len(t, store.retryFailures, 1, "unclassified resolver evidence claims")
	require.Len(t, store.terminalFailures, 0, "unclassified resolver evidence claims")
	require.Equal(t, model.ErrorKindTransient, store.retryFailures[0].ErrorKind, "unclassified resolver evidence claims")
	require.Equal(t, "resolve_compaction_model_failed", store.retryFailures[0].ErrorCode,
		"unclassified resolver evidence claims")
	require.Contains(t, string(store.retryFailures[0].ErrorDetails), wantErr.Error(),
		"unclassified resolver evidence claims")
}

func TestRunnerStopsAfterEighthRetryableResolverFailure(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{textCompactionEvent(1, "closed source")}}
	providerErr := model.ProviderError{
		Kind:    model.ErrorKindTransient,
		Source:  "test-resolver",
		Code:    "resolver_temporarily_unavailable",
		Message: "the model resolver is temporarily unavailable",
	}
	runner := Runner{Store: store, Resolver: errorResolver{err: providerErr}}
	input := runInput(testPlan(1, 1, 1))
	store.compactionRetryCount = executionpolicy.MaxModelCallRetriesPerOperation
	terminal, err := runner.RunClaimed(context.Background(), input, store.addStartedClaim(input))
	require.NoError(t, err, "ninth pre-send compaction failure")
	require.Equal(t, RunTerminal, terminal.State, "ninth attempt result=%+v", terminal)
	require.Len(t, store.retryFailures, 0, "ninth attempt result=%+v", terminal)
	require.Len(t, store.terminalFailures, 1, "ninth attempt result=%+v", terminal)
	failure := store.terminalFailures[0]
	require.Equal(t, model.ErrorKindTransient, failure.ErrorKind, "ninth pre-send terminal failure = %+v", failure)
	require.Equal(t, "resolver_temporarily_unavailable", failure.ErrorCode, "ninth pre-send terminal failure = %+v",
		failure)
}

func TestRunnerDurablyRetriesUnclassifiedPrepareFailureBeforeProviderSend(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{textCompactionEvent(1, "closed source")}}
	wantErr := errors.New("artifact store unavailable")
	client := &summaryModel{prepareErrs: []error{wantErr}}
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := testRunner(store, client).RunClaimed(context.Background(), compactionInput,
		store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run unclassified prepare failure: result=%+v", result)
	require.Equal(t, RunRetryScheduled, result.State, "run unclassified prepare failure: result=%+v", result)
	require.Len(t, store.claims, 1, "unclassified prepare evidence claims")
	require.Len(t, store.retryFailures, 1, "unclassified prepare evidence claims")
	require.Len(t, store.terminalFailures, 0, "unclassified prepare evidence claims")
	require.Equal(t, model.ErrorKindTransient, store.retryFailures[0].ErrorKind, "unclassified prepare evidence claims")
	require.Equal(t, "prepare_compaction_request_failed", store.retryFailures[0].ErrorCode,
		"unclassified prepare evidence claims")
	require.Contains(t, string(store.retryFailures[0].ErrorDetails), wantErr.Error(),
		"unclassified prepare evidence claims")
}

func TestRunnerRecordsClassifiedPrepareFailureBeforeProviderSend(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{textCompactionEvent(1, "closed source")}}
	client := &summaryModel{prepareErrs: []error{model.ProviderError{
		Kind:    model.ErrorKindInvalidRequest,
		Source:  "test-provider",
		Code:    "unsupported_input_modality",
		Message: "the selected model does not accept this input modality",
	}}}
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := testRunner(store, client).RunClaimed(context.Background(), compactionInput,
		store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run classified prepare failure")
	require.Equal(t, RunTerminal, result.State, "classified prepare result=%+v", result)
	require.Len(t, store.terminalFailures, 1, "classified prepare result=%+v", result)
	require.Equal(t, model.ErrorKindInvalidRequest, store.terminalFailures[0].ErrorKind, "classified prepare result=%+v",
		result)
	require.Equal(t, "unsupported_input_modality", store.terminalFailures[0].ErrorCode, "classified prepare result=%+v",
		result)
	require.Len(t, store.retryFailures, 0, "classified prepare result=%+v", result)
}

func TestRunnerTerminatesInvalidCompactionOutputPolicyBeforeProviderPreparation(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{textCompactionEvent(1, "closed source")}}
	providerClient := anthropicmessages.Client{
		ProviderModelSlug: "claude-sonnet-4",
		ModelCapabilities: model.Capabilities{
			ContextWindowTokens:    200_000,
			MaxOutputTokens:        new(64_000),
			DefaultMaxOutputTokens: 16_384,
		},
		APIVariantOptions: json.RawMessage(`{"thinking":{"type":"enabled","budget_tokens":24576}}`),
	}
	client := &trackedOutputLimitClient{Client: providerClient, provider: providerClient}
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := testRunner(store, client).RunClaimed(context.Background(), compactionInput,
		store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run invalid compaction output policy")
	require.Equal(t, RunTerminal, result.State, "invalid output policy result=%+v", result)
	require.Len(t, store.terminalFailures, 1, "invalid output policy result=%+v", result)
	require.Equal(t, model.ErrorKindInvalidRequest, store.terminalFailures[0].ErrorKind,
		"invalid output policy result=%+v", result)
	require.Equal(t, model.OutputTokenLimitIncompatibleCode, store.terminalFailures[0].ErrorCode,
		"invalid output policy result=%+v", result)
	require.Len(t, store.retryFailures, 0, "invalid output policy result=%+v", result)
	require.Len(t, store.replacements, 0, "invalid output policy result=%+v", result)
	require.Len(t, store.publishInputs, 0, "invalid output policy result=%+v", result)
	require.Equal(t, 0, client.prepareCalls, "provider boundary calls")
	require.Equal(t, 0, client.respondCalls, "provider boundary calls")
	require.GreaterOrEqual(t, client.validationCalls, 1, "provider boundary calls")
}

type trackedOutputLimitClient struct {
	model.Client
	provider        model.OutputTokenLimitProvider
	validationCalls int
	prepareCalls    int
	respondCalls    int
}

func (c *trackedOutputLimitClient) OutputTokenLimits() (model.OutputTokenLimits, error) {
	c.validationCalls++
	return c.provider.OutputTokenLimits()
}

func (c *trackedOutputLimitClient) Prepare(
	ctx context.Context,
	input model.PrepareInput,
) (model.PreparedRequest, error) {
	c.prepareCalls++
	return c.Client.Prepare(ctx, input)
}

func (c *trackedOutputLimitClient) Respond(
	ctx context.Context,
	input model.Request,
) (model.Response, error) {
	c.respondCalls++
	return c.Client.Respond(ctx, input)
}

func TestRunnerClassifiesMissingLiveGrantAsAuthFailure(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{textCompactionEvent(1, "closed source")}}
	runner := Runner{Store: store, Resolver: errorResolver{err: storeerr.ErrModelGrantUnavailable}}
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := runner.RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run without live grant")
	require.Equal(t, RunTerminal, result.State, "missing grant result=%+v", result)
	require.Len(t, store.terminalFailures, 1, "missing grant result=%+v", result)
	require.Equal(t, model.ErrorKindAuth, store.terminalFailures[0].ErrorKind, "missing grant result=%+v", result)
	require.Equal(t, "model_grant_unavailable", store.terminalFailures[0].ErrorCode, "missing grant result=%+v", result)
}

func TestRunnerSchedulesExplicitRateLimitFailureDurably(t *testing.T) {
	seconds := int64(17)
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("retry source ", 50)),
	}}
	client := &summaryModel{results: []summaryResult{{err: model.ProviderError{
		Kind: model.ErrorKindRateLimit, Source: "openai-responses", Code: "rate_limit_exceeded",
		Message: "try later", RequestID: "req_rate", RetryAfter: &model.RetryAfter{DeltaSeconds: &seconds},
	}}}}
	now := time.Unix(1_000, 0).UTC()
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := testRunner(store, client, func() time.Time { return now }).
		RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run rate-limited compaction")
	require.Equal(t, RunRetryScheduled, result.State, "retry result = %+v", result)
	require.NotNil(t, result.RetryAt, "retry result = %+v", result)
	require.True(t, result.RetryAt.Equal(now.Add(17*time.Second)), "retry result = %+v", result)
	require.Len(t, store.retryFailures, 1, "durable retry evidence")
	require.Equal(t, client.APIFormat(), store.retryFailures[0].APIFormat, "durable retry evidence")
	require.Equal(t, client.ModelAPIVariant(), store.retryFailures[0].APIVariant, "durable retry evidence")
	require.Equal(t, "req_rate", store.retryFailures[0].ProviderRequestID, "durable retry evidence")
	require.Len(t, client.requests, 1)
	require.Empty(t, store.replacements)
	require.Empty(t, store.publishInputs)
}

func TestRunnerRecordsAmbiguousPostSendFailureInEvidence(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("ambiguous source ", 50)),
	}}
	client := &summaryModel{results: []summaryResult{{err: model.AmbiguousProviderOutcome(
		model.ProviderError{Kind: model.ErrorKindTransient, Code: "connection_reset", Message: "connection reset"},
	)}}}
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := testRunner(store, client).
		RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run ambiguous compaction")
	if result.State != RunRetryScheduled || len(store.retryFailures) != 1 ||
		!strings.Contains(string(store.retryFailures[0].ErrorDetails), `"outcome_ambiguous":true`) {
		t.Fatalf("ambiguous failure result=%+v evidence=%+v", result, store.retryFailures)
	}
}

func TestRunnerStopsAuthFailureWithoutRetry(t *testing.T) {
	seconds := int64(19)
	retryAt := time.Unix(5_000, 0).UTC()
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("auth source ", 50)),
	}}
	client := &summaryModel{results: []summaryResult{{err: model.ProviderError{
		Kind: model.ErrorKindAuth, Code: "invalid_api_key", Message: "invalid key",
		RetryAfter: &model.RetryAfter{DeltaSeconds: &seconds, HTTPDate: &retryAt},
	}}}}
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := testRunner(store, client).
		RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run auth failure")
	if result.State != RunTerminal || len(store.retryFailures) != 0 ||
		len(store.terminalFailures) != 1 || store.terminalFailures[0].ErrorKind != model.ErrorKindAuth ||
		!strings.Contains(string(store.terminalFailures[0].ErrorDetails), "retry_after") {
		t.Fatalf("auth failure result=%+v retries=%+v terminal=%+v", result, store.retryFailures, store.terminalFailures)
	}
}

func TestRunnerStopsReplayRejectionWithoutReplayRecovery(t *testing.T) {
	retry := true
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("canonical source ", 50)),
	}}
	client := &summaryModel{results: []summaryResult{{err: model.ProviderError{
		Kind:      model.ErrorKindReplayRejected,
		Code:      "invalid_encrypted_content",
		Message:   "provider labeled the canonical summary request as rejected replay",
		Retryable: &retry,
	}}}}
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := testRunner(store, client).
		RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run replay-rejected compaction")
	require.Equal(t, RunTerminal, result.State, "replay-rejected compaction result=%+v", result)
	require.Len(t, store.retryFailures, 0, "replay-rejected compaction result=%+v", result)
	require.Len(t, store.terminalFailures, 1, "replay-rejected compaction result=%+v", result)
	require.Equal(t, model.ErrorKindReplayRejected, store.terminalFailures[0].ErrorKind,
		"replay-rejected compaction result=%+v", result)
}

func TestRunnerReplacesTruncatedSummaryWithStrictlySmallerSafeSource(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content []model.ResponsePart
	}{
		{"text", []model.ResponsePart{{Type: model.ResponsePartTypeText, Text: "partial"}}},
		{"empty", nil},
		{"reasoning only", []model.ResponsePart{{Type: model.ResponsePartTypeReasoning, Text: "thinking"}}},
		{"tool call", []model.ResponsePart{{
			Type: model.ResponsePartTypeToolCall, ProviderCallID: "call_1",
			ToolName: "unexpected", ToolInput: json.RawMessage(`{}`),
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{
				events: []executionstore.CompactionSourceEventRecord{
					textCompactionEvent(1, strings.Repeat("first ", 100)),
					textCompactionEvent(2, strings.Repeat("tool call ", 100)),
					textCompactionEvent(3, strings.Repeat("tool result ", 100)),
					textCompactionEvent(4, strings.Repeat("fourth ", 100)),
				},
				atomicGroups: []executionstore.CompactionAtomicGroupRecord{{
					Kind: "tool_call_result", StartSequence: 2, EndSequence: 3,
				}},
			}
			client := &summaryModel{results: []summaryResult{
				{response: model.Response{
					ID:                      "resp_truncated",
					ServedProviderModelSlug: "served-summary-model",
					StopReason:              model.StopReasonMaxTokens,
					Usage: model.Usage{
						InputTokens:  modelenvelope.Reported(41),
						OutputTokens: modelenvelope.Reported(9),
					},
					Content: tc.content,
				}},
				{response: completeSummaryResponse("## Goal\nPreserve the first completed unit.\n\n## Next Steps\nContinue.")},
			}}
			compactionInput := runInput(testPlan(1, 4, 4))
			result, err := testRunner(store, client).
				RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
			require.NoError(t, err, "run truncated compaction")
			require.Equal(t, RunCompleted, result.State, "truncated result=%+v", result)
			require.Len(t, store.replacements, 1, "truncated result=%+v", result)
			nextEnd := store.replacements[0].NextSourceEventSequenceEnd
			require.Less(t, nextEnd, int64(4), "replacement source end")
			require.NotEqual(t, int64(2), nextEnd, "replacement source end")
			if store.replacements[0].ErrorCode != "summary_truncated" ||
				store.replacements[0].ProviderResponseID != "resp_truncated" ||
				store.replacements[0].APIFormat != client.APIFormat() ||
				store.replacements[0].APIVariant != client.ModelAPIVariant() ||
				store.replacements[0].Usage.InputTokens.Count != 41 ||
				store.replacements[0].Usage.OutputTokens.Count != 9 {
				t.Fatalf("replacement evidence = %+v", store.replacements[0])
			}
			if len(store.claims) != 2 || store.claims[1].Context.SourceEventSequenceEnd == nil ||
				*store.claims[1].Context.SourceEventSequenceEnd != nextEnd ||
				len(store.publishInputs) != 1 || store.publishInputs[0].ProviderRequestID != "req_complete" {
				t.Fatalf("structural retry claims=%+v publishes=%+v", store.claims, store.publishInputs)
			}
		})
	}
}

func TestRunnerBoundsErrorEvidenceBeforeReplacingCompactionSource(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("first ", 100)),
		textCompactionEvent(2, strings.Repeat("second ", 100)),
	}}
	client := &summaryModel{results: []summaryResult{
		{
			response: model.Response{
				ID:                      strings.Repeat("r", model.MaxProviderIdentityBytes+1),
				ServedProviderModelSlug: "served-summary-model",
				Usage: model.Usage{
					InputTokens:  modelenvelope.Reported(23),
					OutputTokens: modelenvelope.Reported(7),
				},
			},
			err: model.ProviderError{
				Kind: model.ErrorKindContextWindow, Code: "context_length_exceeded", Message: "source is too large",
			},
		},
		{response: completeSummaryResponse("## Goal\nPreserve the first unit.\n\n## Next Steps\nContinue.")},
	}}
	compactionInput := runInput(testPlan(1, 2, 2))
	result, err := testRunner(store, client).
		RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run compaction with unsafe error evidence")
	require.Equal(t, RunCompleted, result.State, "compaction result=%+v", result)
	require.Len(t, store.replacements, 1, "compaction result=%+v", result)
	replacement := store.replacements[0]
	if replacement.ProviderResponseID != "" ||
		replacement.Usage != (model.Usage{}) {
		t.Fatalf("replacement retained unsafe provider evidence: %+v", replacement)
	}
}

func TestRunnerReplacesNonReducingSummaryWithSmallerSource(t *testing.T) {
	priorSummary := strings.Repeat("p", 16_000)
	checkpointEvent := mustCompactionEvent(2, string(events.KindContextCheckpoint), "published", nil)
	store := &fakeStore{
		priorCheckpoint: &executionstore.ContextCheckpointRecord{
			ID:                             testIDN(800),
			SummarizedThroughEventSequence: 1,
			CheckpointEventSequence:        2,
			Summary:                        priorSummary,
		},
		events: []executionstore.CompactionSourceEventRecord{
			checkpointEvent,
			textCompactionEvent(3, strings.Repeat("first new source ", 100)),
			textCompactionEvent(4, strings.Repeat("second new source ", 100)),
		},
	}
	client := &summaryModel{results: []summaryResult{
		{response: completeSummaryResponse(priorSummary + strings.Repeat("n", 4_000))},
		{response: completeSummaryResponse(priorSummary + "\n\n## Next Steps\nContinue.")},
	}}
	compactionInput := runInput(testPlan(2, 4, 4))
	result, err := testRunner(store, client).
		RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run non-reducing compaction")
	require.Equal(t, RunCompleted, result.State, "non-reducing replacement result=%+v", result)
	require.Len(t, store.retryFailures, 0, "non-reducing replacement result=%+v", result)
	require.Len(t, store.replacements, 1, "non-reducing replacement result=%+v", result)
	require.Equal(t, "summary_not_reduced", store.replacements[0].ErrorCode, "non-reducing replacement result=%+v", result)
	require.Equal(t, int64(3), store.replacements[0].NextSourceEventSequenceEnd, "non-reducing replacement result=%+v",
		result)
	require.Len(t, store.publishInputs, 1, "non-reducing replacement result=%+v", result)
	require.Len(t, store.claims, 2, "non-reducing failure did not create a structural replacement replacements=%+v",
		store.replacements)
	require.Equal(t, store.claims[0].Context.ID, store.replacements[0].ModelCallContextID,
		"non-reducing failure did not create a structural replacement replacements=%+v", store.replacements)
}

func TestRunnerReplacesContextWindowStopWithStrictlySmallerSafeSource(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("first ", 100)),
		textCompactionEvent(2, strings.Repeat("second ", 100)),
	}}
	client := &summaryModel{results: []summaryResult{
		{response: model.Response{ID: "resp_context_window", StopReason: model.StopReasonContextWindow}},
		{response: completeSummaryResponse("## Goal\nPreserve the first unit.\n\n## Next Steps\nContinue.")},
	}}
	compactionInput := runInput(testPlan(1, 2, 2))
	result, err := testRunner(store, client).
		RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run context-window compaction")
	if result.State != RunCompleted || len(store.replacements) != 1 ||
		store.replacements[0].NextSourceEventSequenceEnd != 1 ||
		store.replacements[0].ErrorKind != model.ErrorKindContextWindow ||
		store.replacements[0].ErrorCode != string(model.StopReasonContextWindow) {
		t.Fatalf("context-window result=%+v replacements=%+v", result, store.replacements)
	}
}

func TestRunnerReplacesPayloadTooLargeFailureWithStrictlySmallerSafeSource(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("first ", 100)),
		textCompactionEvent(2, strings.Repeat("second ", 100)),
	}}
	client := &summaryModel{results: []summaryResult{
		{err: model.ProviderError{Kind: model.ErrorKindPayloadTooLarge, Code: "request_too_large"}},
		{response: completeSummaryResponse("## Goal\nPreserve the first unit.\n\n## Next Steps\nContinue.")},
	}}
	compactionInput := runInput(testPlan(1, 2, 2))
	result, err := testRunner(store, client).
		RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run payload-too-large compaction")
	if result.State != RunCompleted || len(store.replacements) != 1 ||
		store.replacements[0].NextSourceEventSequenceEnd != 1 ||
		store.replacements[0].ErrorKind != model.ErrorKindPayloadTooLarge ||
		store.replacements[0].ErrorCode != "request_too_large" {
		t.Fatalf("payload-too-large result=%+v replacements=%+v", result, store.replacements)
	}
}

func TestRunnerNeverPublishesSmallestTruncatedSummary(t *testing.T) {
	for _, content := range [][]model.ResponsePart{
		nil,
		{{Type: model.ResponsePartTypeText, Text: "partial summary"}},
		{{Type: model.ResponsePartTypeReasoning, Text: "thinking"}},
		{{Type: model.ResponsePartTypeToolCall, ProviderCallID: "call_1", ToolName: "unexpected", ToolInput: json.RawMessage(`{}`)}},
	} {
		store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
			textCompactionEvent(1, strings.Repeat("only closed unit ", 100)),
		}}
		client := &summaryModel{results: []summaryResult{{response: model.Response{
			ID: "resp_truncated", ProviderRequestID: "req_truncated", StopReason: model.StopReasonMaxTokens,
			Content: content, Usage: model.Usage{
				InputTokens:  modelenvelope.Reported(51),
				OutputTokens: modelenvelope.Reported(11),
			},
		}}}}
		compactionInput := runInput(testPlan(1, 1, 2))
		result, err := testRunner(store, client).
			RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
		require.NoError(t, err)
		require.Equal(t, RunRetryScheduled, result.State)
		require.Len(t, client.requests, 1)
		require.Empty(t, store.replacements)
		require.Empty(t, store.publishInputs)
		require.Len(t, store.retryFailures, 1)
		require.Equal(t, compactionErrorCodeSummaryTruncated, store.retryFailures[0].ErrorCode)
		require.Equal(t, model.Usage{
			InputTokens:  modelenvelope.Reported(51),
			OutputTokens: modelenvelope.Reported(11),
		}, store.retryFailures[0].Usage)
	}
}

func TestRunnerStopsSmallestNonReducingSummaryWithoutRepeatingRequest(t *testing.T) {
	store := &fakeStore{events: []executionstore.CompactionSourceEventRecord{
		textCompactionEvent(1, strings.Repeat("short closed unit ", 2_000)),
	}}
	client := &summaryModel{results: []summaryResult{{
		response: completeSummaryResponse(strings.Repeat("larger summary ", 4_000)),
	}}}
	compactionInput := runInput(testPlan(1, 1, 1))
	result, err := testRunner(store, client).
		RunClaimed(context.Background(), compactionInput, store.addStartedClaim(compactionInput))
	require.NoError(t, err, "run non-reducing compaction")
	require.Empty(t, store.replacements)
	require.Equal(t, RunTerminal, result.State, "non-reducing result=%+v", result)
	require.Len(t, store.retryFailures, 0, "non-reducing result=%+v", result)
	require.Len(t, store.publishInputs, 0, "non-reducing result=%+v", result)
	require.Len(t, store.terminalFailures, 1, "non-reducing result=%+v", result)
	require.Equal(t, "compaction_source_irreducible", store.terminalFailures[0].ErrorCode, "non-reducing result=%+v",
		result)
	require.Contains(t, store.terminalFailures[0].ErrorMessage, "smaller summary", "non-reducing result=%+v", result)
	require.Len(t, client.requests, 1, "non-reducing result=%+v", result)
}

func TestCompactionControlFlowDoesNotTrustProviderErrorCodes(t *testing.T) {
	providerError := model.ProviderError{Kind: model.ErrorKindTransient, Code: compactionErrorCodeSummaryNotReduced}
	require.False(t, shrinkableCompactionFailure(providerError),
		"provider error code must not trigger structural compaction retry")
	providerError.Code = compactionErrorCodeSourceIrreducible
	require.False(t, isIrreducibleCompactionFailure(providerError),
		"provider error code must not force terminal compaction failure")

	typedError := withCompactionFailureReason(compactionFailureSummaryNotReduced, providerError)
	require.True(t, shrinkableCompactionFailure(typedError),
		"typed non-reducing summary should trigger structural compaction retry")
	typedIrreducible := withCompactionFailureReason(compactionFailureSourceIrreducible, providerError)
	require.True(t, isIrreducibleCompactionFailure(typedIrreducible),
		"typed irreducible source should force terminal compaction failure")
}

func TestValidateSummaryReductionDoesNotRecompressPriorSummary(t *testing.T) {
	prior := strings.Repeat("p", 4_000)
	source := strings.Repeat("s", 400)
	cumulative := prior + strings.Repeat("n", 100)
	require.NoError(t, validateSummaryReduction(prior, source, cumulative), "valid cumulative reduction was rejected")
}
