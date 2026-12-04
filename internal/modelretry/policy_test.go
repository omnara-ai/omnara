package modelretry

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/omnara-ai/omnara/internal/executionpolicy"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/stretchr/testify/require"
)

func attempt(number int) Attempt {
	return Attempt{Number: number}
}

func TestDecideStopsDeterministicInputFailures(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.July, 13, 12, 0, 0, 0, time.FixedZone("test", -7*60*60))
	for _, kind := range []model.ErrorKind{model.ErrorKindContextWindow, model.ErrorKindPayloadTooLarge} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			err := model.ProviderError{Kind: kind}
			_, decision := Decide(err, attempt(1), "context-1", now)
			require.Equal(t, ActionStop, decision.Action, "action")
			require.Equal(t, time.Duration(0), decision.RetryDelay, "retry delay")
		})
	}
}

func TestDecideStopsDeterministicInputDespiteProviderRetryDirective(t *testing.T) {
	t.Parallel()

	retry := true
	err := model.ProviderError{Kind: model.ErrorKindContextWindow, Retryable: &retry}
	_, decision := Decide(err, attempt(1), "context-provider-no-retry-overflow",
		time.Date(2026, time.July, 13, 19, 0, 0, 0, time.UTC))

	require.Equal(t, ActionStop, decision.Action, "overflow action")
}

func TestDecideRetryBuckets(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.July, 13, 19, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		err  error
		want Action
	}{
		{name: "transient", err: model.ProviderError{Kind: model.ErrorKindTransient}, want: ActionRetry},
		{name: "rate limit", err: model.ProviderError{Kind: model.ErrorKindRateLimit}, want: ActionRetry},
		{name: "provider unavailable", err: model.ProviderError{Kind: model.ErrorKindProviderUnavailable}, want: ActionRetry},
		{
			name: "provider replay rejected without recovery",
			err:  model.ProviderError{Kind: model.ErrorKindReplayRejected},
			want: ActionStop,
		},
		{name: "unknown classified", err: model.ProviderError{Kind: model.ErrorKindUnknown}, want: ActionRetry},
		{name: "unknown unclassified", err: errors.New("connection reset"), want: ActionRetry},
		{name: "auth", err: model.ProviderError{Kind: model.ErrorKindAuth}, want: ActionStop},
		{name: "billing", err: model.ProviderError{Kind: model.ErrorKindBillingAccount}, want: ActionStop},
		{name: "invalid request", err: model.ProviderError{Kind: model.ErrorKindInvalidRequest}, want: ActionStop},
		{name: "inner cancellation", err: context.Canceled, want: ActionRetry},
		{name: "inner deadline exceeded", err: context.DeadlineExceeded, want: ActionRetry},
		{
			name: "classified cancellation",
			err:  model.ProviderError{Kind: model.ErrorKindUnknown, Cause: context.Canceled},
			want: ActionRetry,
		},
		{
			name: "ambiguous invalid request",
			err:  model.AmbiguousProviderOutcome(model.ProviderError{Kind: model.ErrorKindInvalidRequest}),
			want: ActionRetry,
		},
		{
			name: "ambiguous cancellation after send",
			err:  model.AmbiguousProviderOutcome(context.Canceled),
			want: ActionRetry,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, decision := Decide(test.err, attempt(1), "context-1", now)
			require.Equal(t, test.want, decision.Action, "action")
			if test.want == ActionRetry && decision.RetryDelay <= 0 {
				t.Fatalf("retry delay = %s, want positive delay", decision.RetryDelay)
			}
		})
	}
}

func TestDecideRetriesReplayRejectionOnlyWhenRecoveryIsAvailable(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.July, 13, 19, 0, 0, 0, time.UTC)
	retry := true
	doNotRetry := false
	for _, test := range []struct {
		name      string
		err       error
		available bool
		want      Action
	}{
		{
			name:      "first rejection",
			err:       model.ProviderError{Kind: model.ErrorKindReplayRejected},
			available: true,
			want:      ActionRetry,
		},
		{
			name:      "provider retry false cannot block changed request",
			err:       model.ProviderError{Kind: model.ErrorKindReplayRejected, Retryable: &doNotRetry},
			available: true,
			want:      ActionRetry,
		},
		{
			name: "same frontier stops despite provider retry true",
			err:  model.ProviderError{Kind: model.ErrorKindReplayRejected, Retryable: &retry},
			want: ActionStop,
		},
		{
			name: "same frontier stops despite ambiguous wrapper",
			err:  model.AmbiguousProviderOutcome(model.ProviderError{Kind: model.ErrorKindReplayRejected}),
			want: ActionStop,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, decision := Decide(test.err, Attempt{Number: 1, ProviderReplayCutoffCanAdvance: test.available},
				"context-replay-recovery", now)
			require.Equal(t, test.want, decision.Action, "action")
		})
	}

	_, decision := Decide(
		model.ProviderError{Kind: model.ErrorKindReplayRejected},
		Attempt{
			Number:                         executionpolicy.MaxModelCallRetriesPerOperation + 1,
			ProviderReplayCutoffCanAdvance: true,
		},
		"context-replay-recovery-exhausted",
		now,
	)
	require.Equal(t, ActionStop, decision.Action, "exhausted replay recovery action")
}

func TestDecideStopsAfterEightRetries(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.July, 13, 19, 0, 0, 0, time.UTC)
	delta := int64(7_200)
	httpDate := now.Add(3 * time.Hour)
	err := model.ProviderError{
		Kind:       model.ErrorKindTransient,
		RetryAfter: &model.RetryAfter{DeltaSeconds: &delta, HTTPDate: &httpDate},
	}
	_, decision := Decide(err, attempt(executionpolicy.MaxModelCallRetriesPerOperation), "context-1", now)
	require.Equal(t, ActionRetry, decision.Action, "attempt %d", executionpolicy.MaxModelCallRetriesPerOperation)
	_, decision = Decide(err, attempt(executionpolicy.MaxModelCallRetriesPerOperation+1), "context-1", now)
	if decision.Action != ActionStop {
		t.Fatalf("attempt %d action = %q, want %q", executionpolicy.MaxModelCallRetriesPerOperation+1, decision.Action,
			ActionStop)
	}
	require.Equal(t, time.Duration(0), decision.RetryDelay, "stopped retry delay")
}

func TestBackoffIsDeterministicJitteredAndAttemptIndexed(t *testing.T) {
	t.Parallel()

	got := backoff(1, "context-1")
	require.Equal(t, backoff(1, "context-1"), got, "backoff changed for the same durable context and attempt number")
	if got < 800*time.Millisecond || got > 1200*time.Millisecond {
		t.Fatalf("first-attempt backoff = %s, want within 80-120%% of 1s", got)
	}

	values := make(map[time.Duration]struct{})
	for i := range 20 {
		values[backoff(1, "context-"+string(rune('a'+i)))] = struct{}{}
	}
	require.NotEqual(t, 1, len(values), "durable context identity did not vary retry jitter")

	for _, test := range []struct {
		attemptNumber int
		baseDelay     time.Duration
	}{
		{attemptNumber: 0, baseDelay: time.Second},
		{attemptNumber: 1, baseDelay: time.Second},
		{attemptNumber: 2, baseDelay: 2 * time.Second},
		{attemptNumber: 3, baseDelay: 4 * time.Second},
		{attemptNumber: 5, baseDelay: 16 * time.Second},
	} {
		delay := backoff(test.attemptNumber, "context-1")
		minimum := test.baseDelay * 80 / 100
		maximum := test.baseDelay * 120 / 100
		require.GreaterOrEqual(t, delay, minimum, "attempt %d", test.attemptNumber)
		require.LessOrEqual(t, delay, maximum, "attempt %d", test.attemptNumber)
	}
	if got := backoff(6, "context-1"); got < 25_600*time.Millisecond || got > 30*time.Second {
		t.Fatalf("reachable capped backoff = %s, want 25.6s..30s", got)
	} else if got != 30*time.Second {
		t.Fatalf("deterministic capped backoff = %s, want 30s", got)
	}
}

func TestDecideHonorsRetryAfterHints(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.July, 13, 19, 0, 0, 0, time.UTC)
	delta := int64(120)
	httpDate := now.Add(5 * time.Minute)
	err := model.ProviderError{
		Kind:       model.ErrorKindRateLimit,
		RetryAfter: &model.RetryAfter{DeltaSeconds: &delta, HTTPDate: &httpDate},
	}

	_, decision := Decide(err, attempt(1), "context-1", now)
	require.Equal(t, ActionRetry, decision.Action, "action")
	require.Equal(t, httpDate.Sub(now), decision.RetryDelay, "retry delay")
}

func TestDecideHonorsMillisecondRetryDelayAndExplicitRetryOverride(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.July, 13, 19, 0, 0, 0, time.UTC)
	delayMilliseconds := int64(30_001)
	retry := true
	evidence, decision := Decide(
		model.ProviderError{
			Kind:       model.ErrorKindInvalidRequest,
			RetryAfter: &model.RetryAfter{DelayMilliseconds: &delayMilliseconds},
			Retryable:  &retry,
		},
		attempt(1),
		"context-provider-override",
		now)

	if decision.Action != ActionRetry ||
		decision.RetryDelay != 30_001*time.Millisecond {
		t.Fatalf("explicit provider retry decision = %+v", decision)
	}
	var details map[string]any
	require.NoError(t, json.Unmarshal(evidence.Details, &details), "decode explicit provider retry evidence")
	if details["provider_retryable"] != true || details["retry_after"] == nil {
		t.Fatalf("explicit provider retry evidence = %s", evidence.Details)
	}

	retry = false
	_, decision = Decide(model.ProviderError{Kind: model.ErrorKindRateLimit, Retryable: &retry}, attempt(1),
		"context-provider-no-retry", now)

	require.Equal(t, ActionStop, decision.Action, "explicit provider no-retry decision = %+v", decision)

	_, decision = Decide(
		model.AmbiguousProviderOutcome(model.ProviderError{
			Kind:      model.ErrorKindInvalidRequest,
			Retryable: &retry,
		}),
		attempt(1),
		"context-ambiguous-provider-no-retry",
		now)

	require.Equal(t, ActionRetry, decision.Action,
		"ambiguous provider no-retry decision = %+v, want durable ambiguous retry", decision)

	retry = true
	_, decision = Decide(
		model.ProviderError{Kind: model.ErrorKindTransient, Retryable: &retry, Cause: context.Canceled},
		attempt(1),
		"context-canceled-provider-retry",
		now)

	require.Equal(t, ActionRetry, decision.Action,
		"inner cancellation provider retry decision = %+v, want provider advice to apply", decision)
}

func TestDecideHonorsNormalizedRetryAfter(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.July, 13, 19, 0, 0, 0, time.UTC)
	delta := int64(3_600)
	attempt := Attempt{Number: 1}
	err := model.ProviderError{
		Kind:       model.ErrorKindRateLimit,
		RetryAfter: &model.RetryAfter{DeltaSeconds: &delta},
	}

	_, decision := Decide(err, attempt, "context-pre-send", now)
	want := time.Hour
	require.Equal(t, ActionRetry, decision.Action, "retry decision = %+v", decision)
	require.Equal(t, want, decision.RetryDelay, "retry decision = %+v", decision)
}

func TestDecideStopsUnrecognizedFutureErrorKind(t *testing.T) {
	t.Parallel()

	_, decision := Decide(model.ProviderError{Kind: model.ErrorKind("future_provider_error")}, attempt(1),
		"context-future-kind", time.Date(2026, time.July, 13, 19, 0, 0, 0, time.UTC))

	if decision.Action != ActionStop || decision.RetryDelay != 0 {
		t.Fatalf("future error kind decision = %+v, want stop without retry", decision)
	}
}

func TestDecideDoesNotLetRetryAfterShortenLocalBackoff(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.July, 13, 19, 0, 0, 0, time.UTC)
	delta := int64(1)
	attempt := Attempt{Number: 5}
	err := model.ProviderError{
		Kind:       model.ErrorKindRateLimit,
		RetryAfter: &model.RetryAfter{DeltaSeconds: &delta},
	}

	_, decision := Decide(err, attempt, "context-short-retry-after", now)
	want := backoff(attempt.Number, "context-short-retry-after")
	require.Equal(t, want, decision.RetryDelay, "retry delay")
}

func TestDecideRejectsUnrepresentableRetryAfterWithoutSchedulingEarly(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.July, 13, 19, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name    string
		seconds int64
	}{{name: "negative", seconds: -1}, {name: "duration overflow", seconds: 9_223_372_036_854_775_807}} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := model.ProviderError{
				Kind:       model.ErrorKindRateLimit,
				RetryAfter: &model.RetryAfter{DeltaSeconds: &test.seconds},
			}
			_, decision := Decide(err, attempt(1), "context-1", now)
			if test.seconds < 0 {
				if decision.Action != ActionRetry || decision.RetryDelay <= 0 {
					t.Fatalf("negative retry-after decision = %+v, want local retry", decision)
				}
			} else if decision.Action != ActionStop || decision.RetryDelay != 0 {
				t.Fatalf("unrepresentable retry-after decision = %+v, want stop", decision)
			}
		})
	}
}

func TestDecideHonorsLongHTTPDateRetryAfter(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.July, 13, 19, 0, 0, 0, time.UTC)
	httpDate := now.Add(30 * 24 * time.Hour)
	err := model.ProviderError{Kind: model.ErrorKindRateLimit, RetryAfter: &model.RetryAfter{HTTPDate: &httpDate}}

	_, decision := Decide(err, attempt(1), "context-1", now)
	if decision.RetryDelay != 30*24*time.Hour {
		t.Fatalf("retry delay = %s, want provider minimum %s", decision.RetryDelay, 30*24*time.Hour)
	}
}

func TestEvidenceForPreservesPersistedProviderEvidence(t *testing.T) {
	t.Parallel()

	err := model.ProviderError{
		Kind:       model.ErrorKindRateLimit,
		Source:     "https://api.example.test/v1/responses?api_key=source-secret",
		StatusCode: 429,
		Code:       "token=code-secret",
		Message:    "Authorization: Bearer message-secret",
		RequestID:  "Authorization: Bearer request-secret",
	}
	evidence := EvidenceFor(model.AmbiguousProviderOutcome(err))
	require.True(t, evidence.Ambiguous, "ambiguous provider outcome was not preserved")
	require.Equal(t, model.ErrorKindRateLimit, evidence.Kind, "kind")
	require.Equal(t, "token=code-secret", evidence.Code, "code")
	require.Equal(t, "Authorization: Bearer message-secret", evidence.Message, "message")
	require.Equal(t, "Authorization: Bearer request-secret", evidence.RequestID, "request_id")
	require.True(t, json.Valid(evidence.Details), "details = %q, want valid JSON", evidence.Details)
	var details map[string]any
	require.NoError(t, json.Unmarshal(evidence.Details, &details), "decode details")
	if details["source"] != "https://api.example.test/v1/responses?api_key=source-secret" ||
		details["request_id"] != "Authorization: Bearer request-secret" ||
		details["status_code"] != float64(429) {
		t.Fatalf("details = %s, want canonical provider evidence", evidence.Details)
	}
}

func TestEvidenceForPreservesStructuredProviderMetadata(t *testing.T) {
	t.Parallel()

	evidence := EvidenceFor(model.ProviderError{
		Kind:     model.ErrorKindUnknown,
		Metadata: json.RawMessage(`{"event":"response.error","raw_event_bytes":9,"sequence":9007199254740993}`),
	})
	var details struct {
		ProviderMetadata json.RawMessage `json:"provider_metadata"`
	}
	require.NoError(t, json.Unmarshal(evidence.Details, &details), "decode error details")
	require.Equal(t, `{"event":"response.error","raw_event_bytes":9,"sequence":9007199254740993}`,
		string(details.ProviderMetadata), "provider metadata = %s, want malformed-frame evidence", details.ProviderMetadata)
}

func TestEvidenceForOmitsUnsafeOrOversizedProviderMetadata(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		metadata json.RawMessage
	}{
		{name: "database unsafe", metadata: json.RawMessage(`{"value":"\u0000"}`)},
		{name: "out of range number", metadata: json.RawMessage(`{"value":1e1000000}`)},
		{
			name:     "oversized",
			metadata: json.RawMessage(`{"value":"` + strings.Repeat("x", maxProviderMetadataBytes) + `"}`),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			evidence := EvidenceFor(model.ProviderError{Kind: model.ErrorKindUnknown, Metadata: test.metadata})
			var details struct {
				ProviderMetadata json.RawMessage `json:"provider_metadata"`
			}
			require.NoError(t, json.Unmarshal(evidence.Details, &details), "decode error details")
			require.Len(t, details.ProviderMetadata, 0, "provider metadata")
		})
	}
}

func TestEvidenceForCanonicalizesProviderMetadataForJSONB(t *testing.T) {
	t.Parallel()

	evidence := EvidenceFor(model.ProviderError{
		Kind:     model.ErrorKindUnknown,
		Metadata: json.RawMessage(`{"value":"\uD800"}`),
	})
	var details struct {
		ProviderMetadata json.RawMessage `json:"provider_metadata"`
	}
	require.NoError(t, json.Unmarshal(evidence.Details, &details), "decode error details")
	require.NoError(t, model.ValidateProviderJSON(details.ProviderMetadata),
		"canonical provider metadata is not database-safe")
	var metadata struct {
		Value string `json:"value"`
	}
	require.NoError(t, json.Unmarshal(details.ProviderMetadata, &metadata), "decode canonical provider metadata")
	require.Equal(t, "\uFFFD", metadata.Value, "canonical provider metadata value")
}

func TestEvidenceForNormalizesUnclassifiedAndOversizedErrors(t *testing.T) {
	t.Parallel()

	evidence := EvidenceFor(nil)
	require.Equal(t, model.ErrorKindUnknown, evidence.Kind, "nil evidence = %+v", evidence)
	require.Equal(t, "request_failed", evidence.Code, "nil evidence = %+v", evidence)
	require.Equal(t, "The model provider request failed.", evidence.Message, "nil evidence = %+v", evidence)

	longMessage := strings.Repeat("x", 2_100)
	evidence = EvidenceFor(errors.New(longMessage))
	require.Equal(t, 2_000, len(evidence.Message), "oversized evidence message length")

	evidence = EvidenceFor(errors.New(strings.Repeat("x", 1_999) + "\u00e9more"))
	require.True(t, utf8.ValidString(evidence.Message), "UTF-8-truncated evidence is invalid: %q", evidence.Message)
	require.LessOrEqual(t, len(evidence.Message), 2_000, "UTF-8-truncated evidence is invalid: %q", evidence.Message)

	evidence = EvidenceFor(errors.New("bad\x00wire\xfftext"))
	if strings.ContainsRune(evidence.Message, '\x00') || !utf8.ValidString(evidence.Message) {
		t.Fatalf("database-unsafe evidence was not normalized: %q", evidence.Message)
	}
}
