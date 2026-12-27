package worker

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/observability/metrics"
	"github.com/stretchr/testify/require"
)

func TestWorkerRecordsSlotAndExecutionMetrics(t *testing.T) {
	const capacity = 2
	set := metrics.New()
	executor := &holdingModelExecutor{release: make(chan struct{}), started: make(chan struct{}, capacity)}
	worker := NewWorker(&dispatchStore{}, executor, Options{
		Metrics:                  metrics.NewWorkerRecorder(set),
		Log:                      slog.New(slog.NewTextHandler(io.Discard, nil)),
		RuntimeLockLeaseDuration: time.Minute,
		Capacity:                 capacity,
		ClaimConcurrency:         1,
		ControlSubscriber:        noopControlSubscriber{},
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- worker.Run(ctx, nil) }()
	for range capacity {
		select {
		case <-executor.started:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not fill its slots")
		}
	}
	requireWorkerMetrics(t, set, "omnara_worker_capacity 2", "omnara_worker_slots_used 2",
		"omnara_worker_executions_active 2")
	cancel()
	require.ErrorIs(t, <-runDone, context.Canceled, "run error")
	requireWorkerMetrics(t, set, "omnara_worker_slots_used 0", "omnara_worker_executions_active 0")
}

func requireWorkerMetrics(t *testing.T, set *metrics.Set, want ...string) {
	t.Helper()
	response := httptest.NewRecorder()
	set.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
	body := response.Body.String()
	for _, line := range want {
		require.Contains(t, body, line, "missing %q in:\n%s", line, body)
	}
}
