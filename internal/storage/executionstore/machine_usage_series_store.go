package executionstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
)

type MachineUsageSeries struct {
	BucketStarts []time.Time
	Rows         []MachineUsageSeriesRow
	Totals       MachineUsageTotals
}

type MachineUsageSeriesRow struct {
	Bucket          int
	MachinePoolID   uuid.UUID
	MachinePoolName string
	ProfileID       uuid.UUID
	ProfileName     string
	ProjectName     string
	Totals          MachineUsageTotals
}

func (s *Store) FirstMachineUsageAt(ctx context.Context, filter UsageSeriesFilter) (time.Time, bool, error) {
	if err := filter.validate(); err != nil {
		return time.Time{}, false, err
	}
	if filter.empty() {
		return time.Time{}, false, nil
	}
	machine, err := s.machineReports.FirstMachineUsageAt(ctx, dbsqlc.FirstMachineUsageAtParams{
		OrgID:                   filter.OrgID,
		ProjectIds:              filter.projectIDs(),
		Until:                   filter.Until,
		AgentProfileIds:         filter.AgentProfileIDs,
		IncludeProfileSubagents: filter.IncludeProfileSubagents,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("first machine usage: %w", err)
	}
	return machine, true, nil
}

func (s *Store) SumMachineUsageSeries(
	ctx context.Context, filter UsageSeriesFilter, bucketStarts []time.Time,
) (MachineUsageSeries, error) {
	since, err := filter.bucketSince(bucketStarts)
	if err != nil {
		return MachineUsageSeries{}, err
	}
	series := MachineUsageSeries{BucketStarts: bucketStarts}
	if filter.empty() {
		return series, nil
	}
	if filter.GroupBy == "profile" {
		rows, err := s.machineReports.SumMachineUsageByProfileBucket(ctx, dbsqlc.SumMachineUsageByProfileBucketParams{
			OrgID: filter.OrgID, ProjectIds: filter.projectIDs(), Since: since, Until: filter.Until,
			AgentProfileIds: filter.AgentProfileIDs, IncludeProfileSubagents: filter.IncludeProfileSubagents,
			BucketStarts: bucketStarts,
		})
		if err != nil {
			return MachineUsageSeries{}, fmt.Errorf("sum machine usage by profile bucket: %w", err)
		}
		series.Rows = make([]MachineUsageSeriesRow, len(rows))
		for i, row := range rows {
			series.Rows[i] = MachineUsageSeriesRow{
				Bucket:    int(row.BucketNumber) - 1,
				ProfileID: storeutil.IDFromPtr(row.AgentProfileID), ProfileName: row.AgentProfileName,
				ProjectName: row.ProjectName,
				Totals:      MachineUsageTotals{ActiveMs: row.ActiveMs, AsleepMs: row.AsleepMs},
			}
		}
	} else {
		rows, err := s.machineReports.SumMachineUsageByBucket(ctx, dbsqlc.SumMachineUsageByBucketParams{
			OrgID: filter.OrgID, ProjectIds: filter.projectIDs(), Since: since, Until: filter.Until,
			AgentProfileIds: filter.AgentProfileIDs, IncludeProfileSubagents: filter.IncludeProfileSubagents,
			BucketStarts: bucketStarts, ByPool: filter.GroupBy == "machine_pool",
		})
		if err != nil {
			return MachineUsageSeries{}, fmt.Errorf("sum machine usage by bucket: %w", err)
		}
		series.Rows = make([]MachineUsageSeriesRow, len(rows))
		for i, row := range rows {
			series.Rows[i] = MachineUsageSeriesRow{
				Bucket:        int(row.BucketNumber) - 1,
				MachinePoolID: storeutil.IDFromPtr(row.MachinePoolID), MachinePoolName: row.MachinePoolName,
				Totals: MachineUsageTotals{ActiveMs: row.ActiveMs, AsleepMs: row.AsleepMs},
			}
		}
	}
	for _, row := range series.Rows {
		if row.Bucket < 0 || row.Bucket >= len(bucketStarts) {
			return MachineUsageSeries{}, fmt.Errorf("machine usage bucket %d out of range", row.Bucket+1)
		}
		series.Totals = series.Totals.add(row.Totals)
	}
	return series, nil
}
