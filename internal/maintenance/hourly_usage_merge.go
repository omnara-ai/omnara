package maintenance

import (
	"context"
	"log/slog"

	"github.com/omnara-ai/omnara/observability/metrics"
)

const (
	modelCostMergeJob      = "merge_hourly_model_costs"
	modelCostMergeBatch    = 1000
	machineUsageMergeJob   = "merge_hourly_machine_usage"
	machineUsageMergeHours = 1000
)

func mergeHourlyUsage(
	log *slog.Logger,
	job string,
	limit int32,
	merge func(context.Context, int32) (int64, error),
	recorder *metrics.JobRecorder,
) func(context.Context) maintenanceResult {
	recorder.InitializeItems(job, "merged")
	return func(ctx context.Context) maintenanceResult {
		merged, err := merge(ctx, limit)
		if err != nil {
			merged = 0
		}
		recorder.RecordItems(job, "merged", merged)
		outcome := completedMaintenanceOutcome(ctx, err)
		if outcome.err != nil {
			log.Error("merge hourly usage", "job", job, "error", outcome.err)
		}
		return maintenanceResult{worked: merged > 0, more: merged >= int64(limit), err: outcome.err}
	}
}
