package geminiinteractions

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/model/providererrors"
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
