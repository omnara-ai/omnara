package maintenance

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/observability/metrics"
)

func TestHourlyUsageMergeJobReportsBatchesAndCounts(t *testing.T) {
	const job, limit = "merge_hourly_test", 1000
	set := metrics.New()
	var next int64
	var nextErr error
	run := mergeHourlyUsage(slog.New(slog.DiscardHandler), job, limit, func(_ context.Context, got int32) (int64, error) {
		require.Equal(t, int32(limit), got)
		return next, nextErr
	}, metrics.NewJobRecorder(set, metrics.SubsystemMaintenance))
	items := func() string {
		response := httptest.NewRecorder()
		set.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return response.Body.String()
	}
	require.Contains(t, items(), `omnara_maintenance_job_items_total{job="merge_hourly_test",outcome="merged"} 0`)

	next, nextErr = limit, nil
	require.Equal(t, maintenanceResult{worked: true, more: true}, run(t.Context()), "a full batch drains again")
	next = limit + 4
	require.Equal(t, maintenanceResult{worked: true, more: true}, run(t.Context()), "an overfull batch drains again")
	next = 3
	require.Equal(t, maintenanceResult{worked: true}, run(t.Context()))
	next = 0
	require.Equal(t, maintenanceResult{}, run(t.Context()))
	require.Contains(t, items(), `omnara_maintenance_job_items_total{job="merge_hourly_test",outcome="merged"} 2007`)

	failure := errors.New("store failed")
	next, nextErr = limit, failure
	result := run(t.Context())
	require.ErrorIs(t, result.err, failure)
	require.False(t, result.worked || result.more, "a failed batch rolled back")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	next, nextErr = limit, context.Canceled
	require.Equal(t, maintenanceResult{}, run(canceled), "an interrupted batch is neither counted nor a failure")
	require.Contains(t, items(), `omnara_maintenance_job_items_total{job="merge_hourly_test",outcome="merged"} 2007`)
}
