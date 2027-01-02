package geminiinteractions

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/providererrors"
	"github.com/omnara-ai/omnara/internal/model/route"
	"github.com/omnara-ai/omnara/internal/modelretry"
)

func TestClassifyHTTPError(t *testing.T) {
	t.Run("short window quota exhaustion classifies as rate limit with retry delay", func(t *testing.T) {
		body := []byte(`{
			"error": {
				"code": 429,
				"status": "RESOURCE_EXHAUSTED",
				"message": "You exceeded your current quota, please check your plan and billing details.",
				"details": [
					{
						"@type": "type.googleapis.com/google.rpc.QuotaFailure",
						"violations": [{"quotaId": "GenerateRequestsPerMinutePerProjectPerModel"}]
					},
					{
						"@type": "type.googleapis.com/google.rpc.RetryInfo",
						"retryDelay": "4.5s"
					}
				]
			}
		}`)
		err := classifyHTTPError("gemini", http.StatusTooManyRequests, http.Header{}, body)
		require.Equal(t, model.ErrorKindRateLimit, err.Kind)
		require.NotNil(t, err.RetryAfter)
		require.NotNil(t, err.RetryAfter.DelayMilliseconds)
		require.Equal(t, int64(4500), *err.RetryAfter.DelayMilliseconds)
	})

	t.Run("thought signature error classifies as replay rejected", func(t *testing.T) {
		body := []byte(`{
			"error": {
				"code": 400,
				"status": "INVALID_ARGUMENT",
				"message": "Function call is missing a thought_signature."
			}
		}`)
		err := classifyHTTPError("gemini", http.StatusBadRequest, http.Header{}, body)
		require.Equal(t, model.ErrorKindReplayRejected, err.Kind)
	})

	t.Run("model not found maps to model_not_found code", func(t *testing.T) {
		body := []byte(`{
			"error": {
				"code": 404,
				"status": "NOT_FOUND",
				"message": "Publisher Model projects/p/locations/global/publishers/google/models/gemini-missing was not found."
			}
		}`)
		err := classifyHTTPError("gemini", http.StatusNotFound, http.Header{}, body)
		require.Equal(t, providererrors.ModelNotFoundCode, err.Code)
	})

	t.Run("array-wrapped error envelope is decoded", func(t *testing.T) {
		body := []byte(`[{"error":{"code":401,"status":"UNAUTHENTICATED","message":"API key not valid."}}]`)
		err := classifyHTTPError("gemini", http.StatusUnauthorized, http.Header{}, body)
		require.Equal(t, model.ErrorKindAuth, err.Kind)
	})
}

func TestInteractionsErrorCodes(t *testing.T) {
	const transient = model.ErrorKindTransient
	for _, tc := range []struct {
		code      string
		status    int
		kind      model.ErrorKind
		userCode  string
		retryable bool
	}{
		{code: "parameter_unknown", status: http.StatusBadRequest, kind: model.ErrorKindInvalidRequest},
		{code: "already_exists", status: http.StatusConflict, kind: model.ErrorKindInvalidRequest},
		{code: "unimplemented", status: http.StatusNotImplemented, kind: model.ErrorKindInvalidRequest},
		{code: "quota_exceeded", status: http.StatusTooManyRequests, kind: model.ErrorKindBillingAccount},
		{
			code:     "model_not_found",
			status:   http.StatusNotFound,
			kind:     model.ErrorKindInvalidRequest,
			userCode: providererrors.ModelNotFoundCode,
		},
		{code: "cancelled", status: 499, kind: transient, retryable: true},
		{code: "too_many_requests", status: http.StatusTooManyRequests, kind: model.ErrorKindRateLimit, retryable: true},
		{code: "rate_limit_exceeded", status: http.StatusTooManyRequests, kind: model.ErrorKindRateLimit, retryable: true},
		{
			code:      "api_error",
			status:    http.StatusInternalServerError,
			kind:      model.ErrorKindProviderUnavailable,
			retryable: true,
		},
		{code: "gateway_timeout", status: http.StatusGatewayTimeout, kind: model.ErrorKindTransient, retryable: true},
		{code: "safety", status: http.StatusBadRequest, kind: model.ErrorKindInvalidRequest},
		{code: "recitation", status: http.StatusBadRequest, kind: model.ErrorKindInvalidRequest},
		{code: "language", status: http.StatusBadRequest, kind: model.ErrorKindInvalidRequest},
		{code: "prohibited_content", status: http.StatusBadRequest, kind: model.ErrorKindInvalidRequest},
		{code: "spii", status: http.StatusBadRequest, kind: model.ErrorKindInvalidRequest},
		{code: "blocklist", status: http.StatusBadRequest, kind: model.ErrorKindInvalidRequest},
		{code: "content_blocked", status: http.StatusBadRequest, kind: model.ErrorKindInvalidRequest},
		{code: "image_safety", status: http.StatusBadRequest, kind: model.ErrorKindInvalidRequest},
		{code: "image_prohibited_content", status: http.StatusBadRequest, kind: model.ErrorKindInvalidRequest},
		{code: "image_recitation", status: http.StatusBadRequest, kind: model.ErrorKindInvalidRequest},
		{code: "image_other", status: http.StatusBadRequest, kind: model.ErrorKindInvalidRequest},
		{code: "malformed_function_call", status: http.StatusInternalServerError, kind: transient, retryable: true},
		{code: "malformed_tool_call", status: http.StatusInternalServerError, kind: transient, retryable: true},
		{code: "unexpected_tool_call", status: http.StatusInternalServerError, kind: transient, retryable: true},
		{code: "too_many_tool_calls", status: http.StatusInternalServerError, kind: transient, retryable: true},
		{code: "missing_thought_signature", status: http.StatusBadRequest, kind: model.ErrorKindReplayRejected},
	} {
		t.Run(tc.code, func(t *testing.T) {
			errorBody := `{"code":"` + tc.code + `","message":"The interaction failed."}`
			check := func(t *testing.T, err error) {
				t.Helper()
				var providerErr model.ProviderError
				require.ErrorAs(t, err, &providerErr)
				require.Equal(t, tc.kind, providerErr.Kind)
				require.Equal(t, tc.status, providerErr.StatusCode)
				require.False(t, model.IsAmbiguousProviderOutcome(err))
				if tc.userCode != "" {
					require.Equal(t, tc.userCode, providerErr.Code)
				}
				_, decision := modelretry.Decide(err, modelretry.Attempt{Number: 1}, "ctx", time.Now())
				if tc.retryable {
					require.Equal(t, modelretry.ActionRetry, decision.Action)
				} else {
					require.Equal(t, modelretry.ActionStop, decision.Action)
				}
			}

			t.Run("sse error event", func(t *testing.T) {
				stream := "event: error\ndata: {\"event_type\":\"error\",\"error\":" + errorBody + "}\n\n"
				_, err := protocol{client: Client{}}.ConsumeStream(
					context.Background(),
					strings.NewReader(stream),
					http.StatusOK,
					http.Header{},
					nil,
				)
				check(t, err)
			})

			t.Run("http error body", func(t *testing.T) {
				check(t, classifyHTTPError("gemini", tc.status, http.Header{}, []byte(`{"error":`+errorBody+`}`)))
			})
		})
	}
}

func TestQuotaExceededFollowsQuotaWindow(t *testing.T) {
	quotaError := func(quotaID string) []byte {
		return []byte(`{"error":{"code":"quota_exceeded",` +
			`"message":"You exceeded your current quota, please check your plan and billing details.",` +
			`"details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure",` +
			`"violations":[{"quotaId":"` + quotaID + `"}]}]}}`)
	}
	err := classifyHTTPError("gemini", http.StatusTooManyRequests, http.Header{},
		quotaError("GenerateRequestsPerDayPerProjectPerModel"))
	require.Equal(t, model.ErrorKindBillingAccount, err.Kind)

	err = classifyHTTPError("gemini", http.StatusTooManyRequests, http.Header{},
		quotaError("GenerateRequestsPerMinutePerProjectPerModel"))
	require.Equal(t, model.ErrorKindRateLimit, err.Kind)

	bareDaily := []byte(`{"error":{"code":"quota_exceeded","message":"Daily request quota exceeded."}}`)
	err = classifyHTTPError("gemini", http.StatusTooManyRequests, http.Header{}, bareDaily)
	require.Equal(t, model.ErrorKindBillingAccount, err.Kind)
	_, decision := modelretry.Decide(err, modelretry.Attempt{Number: 1}, "ctx", time.Now())
	require.Equal(t, modelretry.ActionStop, decision.Action)
}

func TestAPIErrorPreservesSpecificProseClassifications(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		want    model.ErrorKind
	}{
		{
			name:    "context window overflow",
			message: "Input token count exceeds the maximum number of tokens allowed (1048576).",
			want:    model.ErrorKindContextWindow,
		},
		{
			name:    "payload too large",
			message: "Request payload size exceeds the limit: 20971520 bytes.",
			want:    model.ErrorKindPayloadTooLarge,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"error":{"code":"api_error","message":"` + tc.message + `"}}`)
			err := classifyHTTPError("gemini", http.StatusInternalServerError, http.Header{}, body)
			require.Equal(t, tc.want, err.Kind)

			stream := "event: error\ndata: {\"event_type\":\"error\",\"error\":{\"code\":\"api_error\",\"message\":\"" +
				tc.message + "\"}}\n\n"
			_, streamErr := protocol{client: Client{}}.ConsumeStream(
				context.Background(),
				strings.NewReader(stream),
				http.StatusOK,
				http.Header{},
				nil,
			)
			var providerErr model.ProviderError
			require.ErrorAs(t, streamErr, &providerErr)
			require.Equal(t, tc.want, providerErr.Kind)
		})
	}
}

func TestRateLimitCodesIgnoreBillingProse(t *testing.T) {
	const message = "You exceeded your current quota, please check your plan and billing details."
	for _, code := range []string{"too_many_requests", "rate_limit_exceeded"} {
		t.Run(code, func(t *testing.T) {
			body := []byte(`{"error":{"code":"` + code + `","message":"` + message + `"}}`)
			err := classifyHTTPError("gemini", http.StatusTooManyRequests, http.Header{}, body)
			require.Equal(t, model.ErrorKindRateLimit, err.Kind)
			_, decision := modelretry.Decide(err, modelretry.Attempt{Number: 1}, "ctx", time.Now())
			require.Equal(t, modelretry.ActionRetry, decision.Action)
		})
	}
}

func TestQuotaExceededIgnoresRetryInfoWithoutShortWindow(t *testing.T) {
	body := []byte(`{"error":{"code":"quota_exceeded","message":"Daily request quota exceeded.",` +
		`"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"4s"}]}}`)
	err := classifyHTTPError("gemini", http.StatusTooManyRequests, http.Header{}, body)
	require.Equal(t, model.ErrorKindBillingAccount, err.Kind)
}

func TestCancelledErrorPreservesCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	body := []byte(`{"error":{"code":"cancelled","message":"The request was cancelled."}}`)
	_, err := protocol{}.ParseResponse(ctx, route.Response{StatusCode: 499, Body: body})
	require.ErrorIs(t, err, context.Canceled)
	_, decision := modelretry.Decide(err, modelretry.Attempt{Number: 1}, "ctx", time.Now())
	require.Equal(t, modelretry.ActionStop, decision.Action)
}
