package auth

import (
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/ratelimit"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
)

type authLimit struct {
	scope   string
	subject string
	limit   int
}

func (h *Handler) requireAuthRateLimits(
	w http.ResponseWriter,
	r *http.Request,
	action, subject string,
	pairLimit, subjectLimit, clientLimit int,
	window time.Duration,
) bool {
	delay, err := h.checkAuthRateLimits(
		r,
		action,
		subject,
		pairLimit,
		subjectLimit,
		clientLimit,
		window,
	)
	if err != nil {
		apierror.Write(w, openapi.ErrorCodeAuthenticationUnavailable)
		return false
	}
	return allowAuthRequest(w, delay)
}

func (h *Handler) requireOAuthLoginRateLimits(w http.ResponseWriter, r *http.Request, connectorSlug string) bool {
	client := h.clientBucket(r)
	delay, err := h.checkAuthLimitBuckets(r, "oauth_login", []authLimit{
		{scope: "pair", subject: connectorSlug + ":" + client, limit: h.clientRateLimits.OAuthLoginConnector},
		{scope: "client", subject: client, limit: h.clientRateLimits.OAuthLogin},
	}, authShortWindow)
	if err != nil {
		h.redirectAuthServerError(w, r, connectorSlug, r.URL.Query().Get("return_to"), err)
		return false
	}
	return allowAuthRequest(w, delay)
}

func allowAuthRequest(w http.ResponseWriter, delay time.Duration) bool {
	if delay <= 0 {
		return true
	}
	apierror.WriteError(w, apierror.FromCode(openapi.ErrorCodeRateLimited, "").WithRetryAfter(delay))
	return false
}

func (h *Handler) checkAuthRateLimits(
	r *http.Request,
	action, subject string,
	pairLimit, subjectLimit, clientLimit int,
	window time.Duration,
) (time.Duration, error) {
	client := h.clientBucket(r)
	return h.checkAuthLimitBuckets(r, action, []authLimit{
		{scope: "pair", subject: subject + ":" + client, limit: pairLimit},
		{scope: "subject", subject: subject, limit: subjectLimit},
		{scope: "client", subject: client, limit: clientLimit},
	}, window)
}

func (h *Handler) checkAuthLimitBuckets(
	r *http.Request,
	action string,
	limits []authLimit,
	window time.Duration,
) (time.Duration, error) {
	if h.limiter == nil {
		return 0, errors.New("auth limiter unavailable")
	}
	for _, authLimit := range limits {
		if authLimit.limit <= 0 {
			return 0, errors.New("invalid auth rate limit")
		}
		key := "auth:" + action + ":" + authLimit.scope + ":" + identitystore.HashBearerToken(authLimit.subject)
		limit := ratelimit.Limit{Rate: authLimit.limit, Period: window, Burst: authLimit.limit}
		delay, err := h.limiter.Take(r.Context(), key, limit)
		if err != nil || delay > 0 {
			return delay, err
		}
	}
	return 0, nil
}

func (h *Handler) clientBucket(r *http.Request) string {
	host := remoteHost(r.RemoteAddr)
	if ip := net.ParseIP(host); ip != nil && h.trustsProxy(ip) {
		if forwarded := h.forwardedClientIP(r.Header.Get("X-Forwarded-For")); forwarded != "" {
			return forwarded
		}
		if realIP := headerIP(r.Header.Get("X-Real-IP")); realIP != "" {
			return realIP
		}
	}
	if host != "" {
		return host
	}
	if r.RemoteAddr != "" {
		return r.RemoteAddr
	}
	return strings.ToLower(r.Host)
}

func (h *Handler) trustsProxy(ip net.IP) bool {
	for _, network := range h.trustedProxyNets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func remoteHost(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil && host != "" {
		return host
	}
	return remoteAddr
}

func (h *Handler) forwardedClientIP(header string) string {
	var fallback string
	parts := strings.Split(header, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		ip := parseHeaderIP(parts[i])
		if ip == nil {
			continue
		}
		raw := ip.String()
		if fallback == "" {
			fallback = raw
		}
		if !h.trustsProxy(ip) {
			return raw
		}
	}
	return fallback
}

func headerIP(header string) string {
	ip := parseHeaderIP(header)
	if ip == nil {
		return ""
	}
	return ip.String()
}

func parseHeaderIP(header string) net.IP {
	return net.ParseIP(strings.TrimSpace(header))
}
