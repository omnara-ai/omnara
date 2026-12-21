package providers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/observability/metrics"
	"github.com/stretchr/testify/require"
)

func TestHTTPClientBlocksInternalAddresses(t *testing.T) {
	for _, target := range []string{
		"https://10.0.0.1",
		"http://169.254.170.2",
		"http://127.0.0.1",
		"http://localhost",
	} {
		t.Run(target, func(t *testing.T) {
			set := metrics.New()
			client := NewHTTPClient(metrics.NewHTTPClientRecorder(set, metrics.SubsystemHTTPClient), E2B)
			_, err := client.Get(target)
			require.ErrorIs(t, err, ssrf.ErrBlockedAddress, "request error = %v, want ErrBlockedAddress", err)
			scrape := httptest.NewRecorder()
			set.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
			want := `omnara_http_client_requests_total{code="none",error_kind="transport",host="e2b",` +
				`method="GET",path="/*",result="error"} 1`
			require.Contains(t, scrape.Body.String(), want, "metrics missing")
		})
	}
}

func TestDoHTTPResponsePreservesHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	response, err := DoHTTPResponse(context.Background(), server.Client(), "test provider", http.MethodGet, server.URL,
		nil, nil)
	require.NoError(t, err, "request")
	if response.StatusCode != http.StatusTooManyRequests || response.Header.Get("Retry-After") != "17" {
		t.Fatalf("response = %+v, want status and Retry-After", response)
	}
}

func TestResponseErrorPreservesCauseStatusAndRetryAfter(t *testing.T) {
	cause := errors.New("rate limited")
	err := WithResponse(cause, HTTPResponse{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": []string{"3"}},
	})
	require.ErrorIs(t, err, cause, "wrapped error = %v, want original cause", err)
	if status, ok := HTTPStatus(err); !ok || status != http.StatusTooManyRequests {
		t.Fatalf("status = (%d, %t), want (429, true)", status, ok)
	}
	delay, ok := RetryAfter(err)
	if !ok || delay != 3*time.Second {
		t.Fatalf("retry delay = (%s, %t), want (3s, true)", delay, ok)
	}
	_, ok = RetryAfter(WithResponse(cause, HTTPResponse{StatusCode: http.StatusBadGateway}))
	require.False(t, ok, "retry delay was reported without a Retry-After header")
}

func TestRetryAfterDelayParsesHTTPDateAndRejectsMalformedValues(t *testing.T) {
	now := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
	delay, ok := retryAfterDelay(now.Add(45*time.Second).Format(http.TimeFormat), now)
	if !ok || delay != 45*time.Second {
		t.Fatalf("HTTP-date delay = (%s, %t), want (45s, true)", delay, ok)
	}
	_, ok = retryAfterDelay("eventually", now)
	require.False(t, ok, "malformed Retry-After was accepted")
	for _, value := range []string{"-1", "2.5", "Inf", "1e300", "18446744073709551615"} {
		_, ok := retryAfterDelay(value, now)
		require.False(t, ok, "invalid Retry-After %q was accepted", value)
	}
}

func TestHTTPClientBlocksRedirects(t *testing.T) {
	client := NewHTTPClient(metrics.NewHTTPClientRecorder(metrics.New(), metrics.SubsystemHTTPClient), E2B)
	request, err := http.NewRequest(http.MethodGet, "https://api.example.com/next", nil)
	require.NoError(t, err, "build request")
	require.ErrorIs(t, client.CheckRedirect(request, nil), http.ErrUseLastResponse, "redirect error")
}

func TestHTTPClientsShareTransport(t *testing.T) {
	first := NewHTTPClient(nil, "")
	second := NewHTTPClient(nil, "")
	if first == second {
		t.Fatal("clients must be isolated")
	}
	if first.Transport != second.Transport {
		t.Fatal("clients must share a transport")
	}
}

func TestDoHTTPRequestRejectsOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", providerMaxResponseBytes+1)))
	}))
	defer server.Close()

	_, err := DoHTTPResponse(context.Background(), server.Client(), "test provider", http.MethodGet, server.URL, nil,
		nil)
	require.ErrorIs(t, err, ErrResponseTooLarge, "request error = %v, want response limit error", err)
}
