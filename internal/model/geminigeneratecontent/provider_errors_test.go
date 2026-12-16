package geminigeneratecontent

import (
	"net/http"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/stretchr/testify/require"
)

func TestClassifyHTTPError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		statusCode     int
		body           string
		wantKind       model.ErrorKind
		wantCode       string
		wantRetryAfter *int64
	}{
		{
			name:       "invalid api key",
			statusCode: http.StatusBadRequest,
			body: `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.",` +
				`"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID"}]}}`,
			wantKind: model.ErrorKindAuth,
			wantCode: "API_KEY_INVALID",
		},
		{
			name:       "rate limit with retry info",
			statusCode: http.StatusTooManyRequests,
			body: `{"error":{"code":429,"message":"Resource has been exhausted.",` +
				`"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"12.5s"}]}}`,
			wantKind:       model.ErrorKindRateLimit,
			wantCode:       "RESOURCE_EXHAUSTED",
			wantRetryAfter: new(int64(12500)),
		},
		{
			name:       "billing quota exceeded on 429",
			statusCode: http.StatusTooManyRequests,
			body: `{"error":{"code":429,"message":"You exceeded your current quota, ` +
				`please check your plan and billing details.","status":"RESOURCE_EXHAUSTED"}}`,
			wantKind: model.ErrorKindBillingAccount,
			wantCode: "RESOURCE_EXHAUSTED",
		},
		{
			name:       "per-minute rate limit with billing prose and retry info stays retryable rate limit",
			statusCode: http.StatusTooManyRequests,
			body: `{"error":{"code":429,"message":"You exceeded your current quota, ` +
				`please check your plan and billing details.","status":"RESOURCE_EXHAUSTED","details":[` +
				`{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerMinutePerProjectPerModel"}]},` +
				`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"4s"}]}}`,
			wantKind:       model.ErrorKindRateLimit,
			wantCode:       "RESOURCE_EXHAUSTED",
			wantRetryAfter: new(int64(4000)),
		},
		{
			name:       "daily quota failure with retry info remains billing account",
			statusCode: http.StatusTooManyRequests,
			body: `{"error":{"code":429,"message":"You exceeded your current quota, ` +
				`please check your plan and billing details.","status":"RESOURCE_EXHAUSTED","details":[` +
				`{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel"}]},` +
				`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"60s"}]}}`,
			wantKind:       model.ErrorKindBillingAccount,
			wantCode:       "RESOURCE_EXHAUSTED",
			wantRetryAfter: new(int64(60000)),
		},
		{
			name:       "context window exceeded",
			statusCode: http.StatusBadRequest,
			body: `{"error":{"code":400,"message":"The input token count (1500000) ` +
				`exceeds the maximum number of tokens allowed (1048576).","status":"INVALID_ARGUMENT"}}`,
			wantKind: model.ErrorKindContextWindow,
			wantCode: "INVALID_ARGUMENT",
		},
		{
			name:       "missing thought signature replay rejected",
			statusCode: http.StatusBadRequest,
			body: `{"error":{"code":400,"message":"Function call get_weather is missing a thought_signature.",` +
				`"status":"INVALID_ARGUMENT"}}`,
			wantKind: model.ErrorKindReplayRejected,
			wantCode: "INVALID_ARGUMENT",
		},
		{
			name:       "model not found maps to ModelNotFoundCode for credential fallback",
			statusCode: http.StatusNotFound,
			body: `{"error":{"code":404,"message":"models/gemini-4-neon is not found for API version v1beta, ` +
				`or is not supported for generateContent.","status":"NOT_FOUND"}}`,
			wantKind: model.ErrorKindInvalidRequest,
			wantCode: "model_not_found",
		},
		{
			name:       "plain gateway path 404 echoing models/ does not trigger model_not_found fallback",
			statusCode: http.StatusNotFound,
			body:       `Cannot POST /v1beta/models/gemini-2.5-flash:streamGenerateContent`,
			wantKind:   model.ErrorKindInvalidRequest,
			wantCode:   "",
		},
		{
			name:       "array wrapped streaming error",
			statusCode: http.StatusServiceUnavailable,
			body:       `[{"error":{"code":503,"message":"The model is overloaded.","status":"UNAVAILABLE"}}]`,
			wantKind:   model.ErrorKindProviderUnavailable,
			wantCode:   "UNAVAILABLE",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := classifyHTTPError(
				"https://generativelanguage.googleapis.com/v1beta",
				tc.statusCode,
				http.Header{},
				[]byte(tc.body),
			)
			require.Equal(t, tc.wantKind, got.Kind)
			require.Equal(t, tc.wantCode, got.Code)
			if tc.wantRetryAfter != nil {
				require.NotNil(t, got.RetryAfter)
				require.NotNil(t, got.RetryAfter.DelayMilliseconds)
				require.Equal(t, *tc.wantRetryAfter, *got.RetryAfter.DelayMilliseconds)
			}
		})
	}
}
