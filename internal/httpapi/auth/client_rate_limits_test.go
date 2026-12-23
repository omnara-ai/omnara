package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/authn"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/ratelimit"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/stretchr/testify/require"
)

func TestRoutesUseClientRateLimits(t *testing.T) {
	for _, config := range []struct {
		name   string
		limits authn.ClientRateLimits
	}{
		{name: "defaults"},
		{name: "partial", limits: authn.ClientRateLimits{Signup: 301}},
		{name: "custom", limits: authn.ClientRateLimits{
			Signup: 301, Login: 302, PasswordReset: 303, Token: 304,
			OAuthLogin: 305, OAuthLoginConnector: 306, DeviceAuthorization: 307, DevicePoll: 308,
		}},
	} {
		t.Run(config.name, func(t *testing.T) {
			limits := config.limits.WithDefaults()
			for _, tt := range []struct {
				path   string
				body   string
				limits []int
				window time.Duration
			}{
				{"/api/auth/signup", `{"email":"person@example.com"}`,
					[]int{5, 5, limits.Signup}, time.Hour},
				{"/api/auth/email/verify/request", `{"email":"person@example.com"}`,
					[]int{5, 5, limits.Signup}, time.Hour},
				{"/api/auth/login", `{"email":"person@example.com","password":"test"}`,
					[]int{10, 25, limits.Login}, 15 * time.Minute},
				{"/api/auth/password/reset/request", `{"email":"person@example.com"}`,
					[]int{5, 5, limits.PasswordReset}, time.Hour},
				{"/api/auth/password/reset", `{"token":"test","password":"test"}`,
					[]int{10, 10, limits.Token}, 15 * time.Minute},
				{"/api/auth/email/verify", `{"token":"test","password":"test"}`,
					[]int{10, 10, limits.Token}, 15 * time.Minute},
				{"/api/auth/connectors/example/login", "",
					[]int{limits.OAuthLoginConnector, limits.OAuthLogin}, 15 * time.Minute},
				{"/api/auth/device/code", "client_id=" + OmnaraCLIClientID,
					[]int{limits.DeviceAuthorization, limits.DeviceAuthorization, limits.DeviceAuthorization}, 15 * time.Minute},
				{"/api/auth/device/token",
					"client_id=https://client.example.com/client.json&grant_type=authorization_code" +
						"&code=test&redirect_uri=https://client.example.com/callback&code_verifier=test",
					[]int{10, 10, limits.Token}, 15 * time.Minute},
				{"/api/auth/device/token",
					"client_id=https://client.example.com/client.json&grant_type=refresh_token&refresh_token=test",
					[]int{10, 10, limits.Token}, 15 * time.Minute},
				{"/api/auth/device/token",
					"client_id=" + OmnaraCLIClientID + "&device_code=test&grant_type=" + OAuthDeviceGrantType,
					[]int{240, 240, limits.DevicePoll}, 15 * time.Minute},
			} {
				t.Run(tt.path, func(t *testing.T) {
					limiter := &recordingClientLimiter{t: t, window: tt.window}
					handler := New(Config{
						ClientRateLimits: config.limits, Limiter: limiter,
						Store: rateLimitConnectorStore{}, OAuthStates: struct{ OAuthStateStore }{},
						Email: struct{ EmailSender }{}, SignupEnabled: true, ResetEnabled: true,
						PublicURL: "https://example.com",
					})
					mux := http.NewServeMux()
					handler.RegisterRoutes(mux)
					method, contentType := http.MethodPost, "application/json"
					if tt.body == "" {
						method = http.MethodGet
					} else if strings.HasPrefix(tt.body, "client_id=") {
						contentType = "application/x-www-form-urlencoded"
					}
					req := httptest.NewRequest(method, "https://example.com"+tt.path, strings.NewReader(tt.body))
					req.Header.Set("Content-Type", contentType)
					req.Header.Set("Origin", "https://example.com")
					response := httptest.NewRecorder()
					mux.ServeHTTP(response, req)
					require.Equal(t, tt.limits, limiter.limits)
					if contentType == "application/x-www-form-urlencoded" {
						require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
						var body oauthErrorResponse
						require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
						if strings.Contains(tt.body, "grant_type="+OAuthDeviceGrantType) {
							require.Equal(t, http.StatusBadRequest, response.Code)
							require.Empty(t, response.Header().Get("Retry-After"))
							require.Equal(t, "slow_down", body.Error)
							return
						}
						require.Equal(t, "temporarily_unavailable", body.Error)
					} else {
						var body openapi.Error
						require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
						require.Equal(t, openapi.ErrorCodeRateLimited, body.Code)
					}
					require.Equal(t, http.StatusTooManyRequests, response.Code)
					require.Equal(t, "2", response.Header().Get("Retry-After"))
				})
			}
		})
	}
}

type recordingClientLimiter struct {
	t      *testing.T
	window time.Duration
	limits []int
}

func (l *recordingClientLimiter) Take(_ context.Context, key string, limit ratelimit.Limit) (time.Duration, error) {
	l.t.Helper()
	if limit.Period != l.window || limit.Burst != limit.Rate {
		l.t.Fatalf("limit=%v, want window %s and a full burst", limit, l.window)
	}
	l.limits = append(l.limits, limit.Rate)
	if strings.Contains(key, ":client:") {
		return 1500 * time.Millisecond, nil
	}
	return 0, nil
}

type rateLimitConnectorStore struct{ Store }

func (rateLimitConnectorStore) GetEnabledAuthConnectorBySlug(
	_ context.Context, slug string,
) (identitystore.AuthConnectorRecord, error) {
	return identitystore.AuthConnectorRecord{Slug: slug}, nil
}
