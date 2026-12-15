package executionstore

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
)

// MachineUsageTotals is pool machine time while active. ActiveMs includes
// AsleepMs, so awake time is their difference.
type MachineUsageTotals struct {
	ActiveMs int64
	AsleepMs int64
}

func (totals MachineUsageTotals) add(other MachineUsageTotals) MachineUsageTotals {
	return MachineUsageTotals{ActiveMs: totals.ActiveMs + other.ActiveMs, AsleepMs: totals.AsleepMs + other.AsleepMs}
}

func (totals MachineUsageTotals) AwakeMs() int64 {
	return max(totals.ActiveMs-totals.AsleepMs, 0)
}

type MachineUsageRecord struct {
	MachinePoolID   uuid.UUID
	MachinePoolName string
	Totals          MachineUsageTotals
}

type UsageReport struct {
	Models       []ModelUsageRecord
	MachinePools []MachineUsageRecord
}

type UsageTotals struct {
	ModelUsageTotals
	Machines MachineUsageTotals
}

// Totals adds up every model and machine pool in the report.
func (report UsageReport) Totals() (UsageTotals, error) {
	models, err := sumModelUsageTotals(report.Models,
		func(record ModelUsageRecord) ModelUsageTotals { return record.Totals })
	if err != nil {
		return UsageTotals{}, err
	}
	totals := UsageTotals{ModelUsageTotals: models}
	for _, pool := range report.MachinePools {
		totals.Machines = totals.Machines.add(pool.Totals)
	}
	return totals, nil
}

func noUsageTotals() (UsageTotals, error) {
	return UsageReport{}.Totals()
}

func (s *Store) MergeHourlyMachineUsage(ctx context.Context, hourLimit int32) (int64, error) {
	return s.q.MergeHourlyMachineUsage(ctx, dbsqlc.MergeHourlyMachineUsageParams{HourLimit: hourLimit})
}

func (s *Store) CountPendingMachineUsage(ctx context.Context, limit int32) (int64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return 0, fmt.Errorf("count pending machine usage: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, "SET LOCAL statement_timeout = '3s'"); err != nil {
		return 0, fmt.Errorf("count pending machine usage: %w", err)
	}
	count, err := dbsqlc.New(tx).CountPendingMachineUsage(ctx, dbsqlc.CountPendingMachineUsageParams{RowLimit: limit})
	if err != nil {
		return 0, fmt.Errorf("count pending machine usage: %w", err)
	}
	return count, nil
}
