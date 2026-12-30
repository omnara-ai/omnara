package httpapi

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/apimcp"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/ratelimit"
	"github.com/omnara-ai/omnara/internal/redistore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	logpkg "github.com/omnara-ai/omnara/observability/wideevent"
)

type apiRateLimit struct {
	limiter       ratelimit.Limiter
	readsPerHour  int
	writesPerHour int
	burst         int
}

func WithAPIRateLimit(client *redistore.Client, readsPerHour, writesPerHour, burst int) Option {
	return func(s *Server) {
		s.apiRateLimit = &apiRateLimit{
			limiter:       ratelimit.Redis{Client: client},
			readsPerHour:  readsPerHour,
			writesPerHour: writesPerHour,
			burst:         burst,
		}
	}
}

func (s *Server) limitAPIRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != apimcp.Path && !strings.HasPrefix(r.URL.Path, "/api/auth/") {
			if delay := s.apiRateLimit.retryAfter(r); delay > 0 {
				apierror.WriteError(w, apierror.FromCode(openapi.ErrorCodeRateLimited, "").WithRetryAfter(delay))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (l *apiRateLimit) retryAfter(r *http.Request) time.Duration {
	if l == nil {
		return 0
	}
	principal, ok := principalFromContext(r.Context())
	if !ok {
		return 0
	}
	account, ok := rateLimitAccount(principal)
	if !ok {
		return 0
	}
	bucket, perHour := "write", l.writesPerHour
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		bucket, perHour = "read", l.readsPerHour
	}
	if perHour == 0 {
		return 0
	}
	key := "api:" + strconv.Itoa(perHour) + ":" + strconv.Itoa(l.burst) + ":" + account + ":" + bucket
	limit := ratelimit.Limit{Rate: perHour, Period: time.Hour, Burst: l.burst}
	delay, err := l.limiter.Take(context.WithoutCancel(r.Context()), key, limit)
	if err != nil {
		logpkg.Attach(r.Context(), logpkg.Fields{
			"rate_limit.result":  "error",
			"rate_limit.account": account,
			"rate_limit.error":   err.Error(),
		})
		return 0
	}
	if delay > 0 {
		logpkg.Attach(r.Context(), logpkg.Fields{"rate_limit.result": "limited", "rate_limit.account": account})
	}
	return delay
}

func rateLimitAccount(principal identitystore.PrincipalRecord) (string, bool) {
	switch principal.Type {
	case identitystore.PrincipalTypeUser:
		return "user:" + principal.ID.String(), true
	case identitystore.PrincipalTypeOrgAPIKey:
		return "org:" + principal.OrgID.String(), true
	case identitystore.PrincipalTypeMachineDaemon:
		return "machine:" + principal.ID.String(), true
	default:
		return "", false
	}
}
