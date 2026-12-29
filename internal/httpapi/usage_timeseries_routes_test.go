package httpapi

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestUsageTimeseriesRanksPoolsAcrossBuckets(t *testing.T) {
	t.Parallel()
	a, b, c := uuid.New(), uuid.New(), uuid.New()
	row := func(bucket int, pool uuid.UUID, active, asleep int64) executionstore.MachineUsageSeriesRow {
		return executionstore.MachineUsageSeriesRow{
			Bucket: bucket, MachinePoolID: pool, MachinePoolName: "Build",
			Totals: executionstore.MachineUsageTotals{ActiveMs: active, AsleepMs: asleep},
		}
	}
	series := executionstore.MachineUsageSeries{
		BucketStarts: make([]time.Time, 3),
		Rows: []executionstore.MachineUsageSeriesRow{
			row(0, a, 5, 0), row(0, b, 3, 0), row(0, c, 2, 0),
			row(1, uuid.New(), 100, 100),
			row(2, b, 4, 0), row(2, c, 1, 0),
		},
	}
	groupBy := openapi.MachineUsageTimeseriesGroupByMachinePool
	metric := openapi.MachineUsageTimeseriesMetricSumMachineAwakeMs
	result, err := machineTimeseriesResponse(series, metric, &groupBy, 1)
	require.NoError(t, err)
	require.Len(t, result.Series, 2)
	require.Equal(t, []float64{3, 0, 4}, result.Series[0].Values)
	require.Equal(t, 7.0, result.Series[0].Total)
	require.Equal(t, openapi.MachineUsageTimeseriesSeriesKindOther, result.Series[1].Kind)
	require.Equal(t, []float64{7, 0, 1}, result.Series[1].Values)
	require.Equal(t, 8.0, result.Series[1].Total)

	result, err = machineTimeseriesResponse(series, metric, &groupBy, 3)
	require.NoError(t, err)
	require.Len(t, result.Series, 3, "a pool with no awake time does not create an Other series")
}
