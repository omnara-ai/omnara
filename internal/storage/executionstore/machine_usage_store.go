package executionstore

import (
	"context"
	"errors"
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

type MachineUsageReport struct {
	Totals MachineUsageTotals
	Pools  []MachineUsageRecord
}

func (s *Store) SumMachineUsage(ctx context.Context, f UsageReportFilter, byPool bool) (MachineUsageReport, error) {
	if err := f.validate(); err != nil {
		return MachineUsageReport{}, err
	}
	if f.empty() {
		return MachineUsageReport{}, nil
	}
	params := dbsqlc.SumMachineUsageParams{
		OrgID: f.OrgID, Since: f.Window.Since, Until: f.Window.Until, ByPool: byPool,
		ExcludeProjectIds: f.ExcludeProjectIDs, AgentIds: f.AgentIDs, IncludeProfileSubagents: f.IncludeProfileSubagents,
	}
	if !f.AllProjects {
		params.ProjectIds = f.ProjectIDs
	}
	if f.AgentProfileID != nil {
		params.AgentProfileIds = []uuid.UUID{*f.AgentProfileID}
	}
	rows, err := s.machineReports.SumMachineUsage(ctx, params)
	if err != nil {
		return MachineUsageReport{}, fmt.Errorf("sum machine usage: %w", err)
	}
	var report MachineUsageReport
	for _, row := range rows {
		totals := MachineUsageTotals{ActiveMs: row.ActiveMs, AsleepMs: row.AsleepMs}
		report.Totals = report.Totals.add(totals)
		if byPool {
			if row.MachinePoolID == nil {
				return MachineUsageReport{}, errors.New("machine usage missing pool")
			}
			report.Pools = append(report.Pools, MachineUsageRecord{
				MachinePoolID: *row.MachinePoolID, MachinePoolName: row.MachinePoolName, Totals: totals,
			})
		}
	}
	return report, nil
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
