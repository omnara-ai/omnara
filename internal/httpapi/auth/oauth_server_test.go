package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type oauthTestLimiter struct {
	err error
}

func (l oauthTestLimiter) Allow(context.Context, string, int, time.Duration) error {
	return l.err
}

func TestOAuthRateLimitErrors(t *testing.T) {
	for _, tc := range []struct {
		name          string
		tokenEndpoint bool
		limiter       RateLimiter
		wantStatus    int
		wantCode      string
	}{
		{
			name:          "device authorization rate limit",
			tokenEndpoint: false,
			limiter:       oauthTestLimiter{err: ErrRateLimited},
			wantStatus:    http.StatusTooManyRequests,
			wantCode:      "temporarily_unavailable",
		},
		{
			name:          "token polling rate limit",
			tokenEndpoint: true,
			limiter:       oauthTestLimiter{err: ErrRateLimited},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "slow_down",
		},
		{
			name:          "limiter unavailable",
			tokenEndpoint: true,
			limiter:       oauthTestLimiter{err: errors.New("redis unavailable")},
			wantStatus:    http.StatusServiceUnavailable,
			wantCode:      "temporarily_unavailable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := &Handler{limiter: tc.limiter}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/api/auth/device/token", nil)

			require.False(t, handler.requireOAuthRateLimits(recorder, request, "device_token", "device-code", 1, 1, 1,
				time.Minute, tc.tokenEndpoint), "rate-limited request was allowed")
			var response oauthErrorResponse
			require.NoError(t, json.NewDecoder(recorder.Body).Decode(&response), "decode OAuth error")
			require.Equal(t, tc.wantStatus, recorder.Code, "OAuth rate limit response status body=%s", recorder.Body.String())
			require.Equal(t, tc.wantCode, response.Error, "OAuth rate limit response status body=%s", recorder.Body.String())
			require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"), "Cache-Control")
		})
	}
}
