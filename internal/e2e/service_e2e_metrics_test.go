//go:build integration && servicee2e

package e2e

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestServiceE2EMetricsEndpoints(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	env := newDaemonOnlyServiceE2EEnvironment(t, ctx, "metrics-endpoints")

	env.startAPI(t, ctx)
	assertStatus(t, ctx, env.apiMetricsURL+"/readyz", http.StatusOK)
	env.requestJSON(t, ctx, http.MethodPost, "/api/v1/orgs", map[string]any{"name": "Metrics Test Org"}, "", "",
		http.StatusUnauthorized)
	assertMetrics(t, ctx, env.apiMetricsURL+"/metrics", "go_goroutines", "omnara_api_requests_total",
		"omnara_db_query_duration_seconds", `route="/api/v1/orgs"`)

	env.startWorker(t, ctx, "", serviceWorkerOptions{})
	assertStatus(t, ctx, env.workerURL+"/readyz", http.StatusOK)
	assertMetrics(t, ctx, env.workerURL+"/metrics", "go_goroutines", "omnara_db_query_duration_seconds")

	env.startMaintenance(t, ctx)
	assertStatus(t, ctx, env.maintenanceURL+"/readyz", http.StatusOK)
	assertMetrics(t, ctx, env.maintenanceURL+"/metrics", "go_goroutines", "omnara_db_query_duration_seconds",
		"omnara_memory_cleanup_duration_seconds")
}

func assertStatus(t *testing.T, ctx context.Context, url string, want int) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err, "new request")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err, "request %s", url)
	defer resp.Body.Close()
	if resp.StatusCode != want {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("request %s status=%d want=%d body=%s", url, resp.StatusCode, want, body)
	}
}

func assertMetrics(t *testing.T, ctx context.Context, url string, wants ...string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		require.NoError(t, err, "new metrics request")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err, "scrape metrics %s", url)
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		require.NoError(t, err, "read metrics response")
		require.Equal(t, http.StatusOK, resp.StatusCode, "scrape metrics %s body=%s", url, body)
		text := string(body)
		missing := ""
		for _, want := range wants {
			if !strings.Contains(text, want) {
				missing = want
				break
			}
		}
		if missing == "" {
			return
		}
		require.True(t, time.Now().Before(deadline), "metrics %s missing %q:\n%s", url, missing, text)
		select {
		case <-ctx.Done():
			t.Fatalf("wait for metrics %s: %v", url, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
