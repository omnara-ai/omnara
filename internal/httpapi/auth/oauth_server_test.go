package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/ratelimit"
	"github.com/stretchr/testify/require"
)

type oauthTestLimiter struct {
	err error
}

func (l oauthTestLimiter) Take(context.Context, string, ratelimit.Limit) (time.Duration, error) {
	return 0, l.err
}

func TestOAuthLimiterUnavailable(t *testing.T) {
	handler := &Handler{limiter: oauthTestLimiter{err: errors.New("redis unavailable")}}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/auth/device/token", nil)
	require.False(t, handler.requireOAuthRateLimits(recorder, request, "device_token", "device-code", 1, 1, 1,
		time.Minute, true))
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
	require.Empty(t, recorder.Header().Get("Retry-After"))
	var response oauthErrorResponse
	require.NoError(t, json.NewDecoder(recorder.Body).Decode(&response))
	require.Equal(t, "temporarily_unavailable", response.Error)
}
