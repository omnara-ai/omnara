package maintenance

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/omnara-ai/omnara/observability/metrics"
)

const (
	mergeBacklogInterval      = 15 * time.Second
	mergeBacklogSampleTimeout = 5 * time.Second
	mergeBacklogCeiling       = 100_000
)

func recordMergeBacklog(
	log *slog.Logger,
	backlog string,
	count func(context.Context, int32) (int64, error),
	recorder *metrics.MergeBacklogRecorder,
) func(context.Context) maintenanceResult {
	return func(ctx context.Context) maintenanceResult {
		pending, err := sampleMergeBacklog(ctx, log, backlog, count)
		recorder.Record(pending, err)
		if err != nil && ctx.Err() == nil {
			log.Warn("sample merge backlog", "backlog", backlog, "error", err)
			return maintenanceResult{err: err}
		}
		return maintenanceResult{}
	}
}

func sampleMergeBacklog(
	ctx context.Context,
	log *slog.Logger,
	backlog string,
	count func(context.Context, int32) (int64, error),
) (pending int64, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%s merge backlog sample panicked: %v", backlog, recovered)
			log.Error("merge backlog sample panicked", "backlog", backlog, "error", recovered, "stack", string(debug.Stack()))
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, mergeBacklogSampleTimeout)
	defer cancel()
	return count(ctx, mergeBacklogCeiling)
}
