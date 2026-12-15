package executionstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/internal/storeutil"
)

type UsageInterval string

const (
	UsageIntervalHour  UsageInterval = "hour"
	UsageIntervalDay   UsageInterval = "day"
	UsageIntervalWeek  UsageInterval = "week"
	UsageIntervalMonth UsageInterval = "month"
)

type UsageSeriesFilter struct {
	OrgID      uuid.UUID
	ProjectIDs []uuid.UUID
	// AllProjects reads every project in OrgID, deleted ones included, in place
	// of ProjectIDs.
	AllProjects             bool
	AgentProfileIDs         []uuid.UUID
	IncludeProfileSubagents bool
	IncludeMachineRows      bool
	GroupBy                 string
	Since                   *time.Time
	Until                   time.Time
}

type UsageSeries struct {
	BucketStarts []time.Time
	Rows         []ModelUsageSeriesRow
	MachineRows  []MachineUsageSeriesRow
	Totals       UsageTotals
	ActiveAgents int64
}

type ModelUsageSeriesRow struct {
	Bucket       int
	ModelID      uuid.UUID
	ModelName    string
	ProviderName string
	ProfileID    uuid.UUID
	ProfileName  string
	ProjectName  string
	Totals       ModelUsageTotals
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

// UsageBucketStarts returns the start of every interval in location from the
// one containing since up to until. It reports false when there would be more
// than limit buckets.
func UsageBucketStarts(
	since, until time.Time,
	interval UsageInterval,
	location *time.Location,
	limit int,
) ([]time.Time, bool) {
	local := since.In(location)
	year, month, day := local.Date()
	switch interval {
	case UsageIntervalHour:
		return usageHourStarts(local, until, limit)
	case UsageIntervalDay:
	case UsageIntervalWeek:
		day -= (int(local.Weekday()) + 6) % 7
	case UsageIntervalMonth:
		day = 1
	}
	starts := []time.Time{}
	for {
		start := usageDayStart(year, month, day, location)
		if len(starts) > 0 && !start.Before(until) {
			return starts, true
		}
		if len(starts) == limit {
			return nil, false
		}
		starts = append(starts, start)
		switch interval {
		case UsageIntervalWeek:
			day += 7
		case UsageIntervalMonth:
			month++
		default:
			day++
		}
	}
}

// usageHourStarts steps whole elapsed hours from the UTC hour containing
// since, so repeated and skipped daylight-saving hours stay one hour wide.
func usageHourStarts(since, until time.Time, limit int) ([]time.Time, bool) {
	start := since.Truncate(time.Hour)
	starts := []time.Time{}
	for len(starts) == 0 || start.Before(until) {
		if len(starts) == limit {
			return nil, false
		}
		starts = append(starts, start)
		start = start.Add(time.Hour)
	}
	return starts, true
}

func usageDayStart(year int, month time.Month, day int, location *time.Location) time.Time {
	year, month, day = time.Date(year, month, day, 12, 0, 0, 0, time.UTC).Date()
	start := time.Date(year, month, day, 0, 0, 0, 0, location)
	if startYear, startMonth, startDay := start.Date(); startYear != year || startMonth != month || startDay != day {
		return time.Date(year, month, day, 1, 0, 0, 0, location)
	}
	return start
}

func (filter UsageSeriesFilter) validate() error {
	if !filter.empty() && filter.OrgID == uuid.Nil {
		return errors.New("org is required")
	}
	if filter.AllProjects && len(filter.ProjectIDs) > 0 {
		return errors.New("usage series cannot combine all projects with project ids")
	}
	if filter.Until.IsZero() {
		return errors.New("usage series until is required")
	}
	return UsageWindow{Since: filter.Since, Until: &filter.Until}.Validate()
}

// empty reports whether the filter can match nothing, so the store skips the query.
func (filter UsageSeriesFilter) empty() bool {
	return !filter.AllProjects && len(filter.ProjectIDs) == 0
}

// projectIDs is the query's project filter, where nil reads every project.
func (filter UsageSeriesFilter) projectIDs() []uuid.UUID {
	if filter.AllProjects {
		return nil
	}
	return filter.ProjectIDs
}

// FirstUsageAt returns the hour of the earliest model or machine usage in
// filter's scope before filter.Until, or false when there is none.
func (s *Store) FirstUsageAt(ctx context.Context, filter UsageSeriesFilter) (time.Time, bool, error) {
	if err := filter.validate(); err != nil {
		return time.Time{}, false, err
	}
	if filter.empty() {
		return time.Time{}, false, nil
	}
	var model time.Time
	var err error
	switch {
	case filter.AgentProfileIDs != nil:
		params := dbsqlc.FirstModelUsageAtForProfilesParams{
			OrgID: filter.OrgID, Until: filter.Until,
			AgentProfileIds: filter.AgentProfileIDs, ProjectIds: filter.projectIDs(),
		}
		if filter.IncludeProfileSubagents {
			model, err = s.q.FirstModelUsageAtForProfiles(ctx, params)
		} else {
			model, err = s.q.FirstModelUsageAtForProfileRoots(ctx, dbsqlc.FirstModelUsageAtForProfileRootsParams(params))
		}
	case filter.AllProjects:
		model, err = s.q.FirstModelUsageAtForOrg(ctx, dbsqlc.FirstModelUsageAtForOrgParams{
			OrgID: filter.OrgID, Until: filter.Until,
		})
	default:
		model, err = s.q.FirstModelUsageAtForProjects(ctx, dbsqlc.FirstModelUsageAtForProjectsParams{
			OrgID: filter.OrgID, Until: filter.Until, ProjectIds: filter.ProjectIDs,
		})
	}
	modelFound := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, fmt.Errorf("first model usage: %w", err)
	}
	machine, err := s.machineReports.FirstMachineUsageAt(ctx, dbsqlc.FirstMachineUsageAtParams{
		OrgID:                   filter.OrgID,
		ProjectIds:              filter.projectIDs(),
		Until:                   filter.Until,
		AgentProfileIds:         filter.AgentProfileIDs,
		IncludeProfileSubagents: filter.IncludeProfileSubagents,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return model, modelFound, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("first machine usage: %w", err)
	}
	if modelFound && model.Before(machine) {
		return model, true, nil
	}
	return machine, true, nil
}

func (s *Store) SumUsageSeries(
	ctx context.Context,
	filter UsageSeriesFilter,
	bucketStarts []time.Time,
) (UsageSeries, error) {
	if err := filter.validate(); err != nil {
		return UsageSeries{}, err
	}
	if len(bucketStarts) == 0 {
		return UsageSeries{}, errors.New("usage series buckets are required")
	}
	if !slices.IsSortedFunc(bucketStarts, time.Time.Compare) || !bucketStarts[len(bucketStarts)-1].Before(filter.Until) {
		return UsageSeries{}, errors.New("usage series buckets must ascend and start before until")
	}
	since := bucketStarts[0]
	if filter.Since != nil {
		since = *filter.Since
	}
	series := UsageSeries{
		BucketStarts: bucketStarts, Rows: []ModelUsageSeriesRow{}, MachineRows: []MachineUsageSeriesRow{},
	}
	if filter.empty() {
		totals, err := noUsageTotals()
		series.Totals = totals
		return series, err
	}
	modelParams := dbsqlc.SumModelCallUsageByBucketParams{
		OrgID:                   filter.OrgID,
		ProjectIds:              filter.projectIDs(),
		Since:                   since,
		Until:                   filter.Until,
		AgentProfileIds:         filter.AgentProfileIDs,
		IncludeProfileSubagents: filter.IncludeProfileSubagents,
	}
	if !filter.IncludeMachineRows {
		modelParams.BucketStarts = bucketStarts
		modelParams.GroupBy = filter.GroupBy
	}
	rows, err := s.q.SumModelCallUsageByBucket(ctx, modelParams)
	if err != nil {
		return UsageSeries{}, fmt.Errorf("sum model usage by bucket: %w", err)
	}
	modelRows := make([]ModelUsageSeriesRow, len(rows))
	for i, row := range rows {
		bucket := int(row.BucketNumber) - 1
		if bucket < 0 || bucket >= len(bucketStarts) {
			return UsageSeries{}, fmt.Errorf("sum model usage by bucket: bucket %d out of range", row.BucketNumber)
		}
		cost, effective, ok := usageCosts(row.ProviderReportedCostUsd, row.EffectiveCostUsd)
		if !ok {
			return UsageSeries{}, fmt.Errorf(
				"sum model usage by bucket: invalid cost totals %q, %q", row.ProviderReportedCostUsd, row.EffectiveCostUsd,
			)
		}
		totals := ModelUsageTotals{
			ModelCalls:                  row.ModelCalls,
			ModelCallsWithReportedCost:  row.ModelCallsWithReportedCost,
			ModelCallsWithEffectiveCost: row.ModelCallsWithEffectiveCost,
			InputTokensTotal:            row.InputTokensTotal,
			UncachedInputTokens:         row.UncachedInputTokens,
			CacheReadInputTokens:        row.CacheReadInputTokens,
			CacheWriteInputTokens:       row.CacheWriteInputTokens,
			OutputTokensTotal:           row.OutputTokensTotal,
			ReasoningOutputTokens:       row.ReasoningOutputTokens,
			ProviderReportedCostUSD:     cost,
			EffectiveCostUSD:            effective,
		}
		modelRows[i] = ModelUsageSeriesRow{
			Bucket:       bucket,
			ModelID:      storeutil.IDFromPtr(row.ConfiguredModelID),
			ModelName:    row.ConfiguredModelName,
			ProviderName: row.ModelProviderConfigName,
			ProfileID:    storeutil.IDFromPtr(row.AgentProfileID),
			ProfileName:  row.AgentProfileName,
			ProjectName:  row.ProjectName,
			Totals:       totals,
		}
	}
	if len(rows) > 0 {
		series.ActiveAgents = rows[0].ActiveAgents
	}
	if len(modelRows) == 1 {
		series.Totals.ModelUsageTotals = modelRows[0].Totals
	} else {
		series.Totals.ModelUsageTotals, err = sumModelUsageTotals(modelRows,
			func(row ModelUsageSeriesRow) ModelUsageTotals { return row.Totals })
		if err != nil {
			return UsageSeries{}, err
		}
	}
	if !filter.IncludeMachineRows {
		series.Rows = modelRows
		totals, err := s.machineReports.SumMachineUsageTotals(ctx, dbsqlc.SumMachineUsageTotalsParams{
			OrgID: filter.OrgID, ProjectIds: filter.projectIDs(), Since: since, Until: filter.Until,
			AgentProfileIds: filter.AgentProfileIDs, IncludeProfileSubagents: filter.IncludeProfileSubagents,
		})
		if err != nil {
			return UsageSeries{}, fmt.Errorf("sum machine usage totals: %w", err)
		}
		series.Totals.Machines = MachineUsageTotals{ActiveMs: totals.ActiveMs, AsleepMs: totals.AsleepMs}
		return series, nil
	}
	machineRows, err := s.machineReports.SumMachineUsageByBucket(ctx, dbsqlc.SumMachineUsageByBucketParams{
		OrgID: filter.OrgID, ProjectIds: filter.projectIDs(), Since: since, Until: filter.Until,
		AgentProfileIds: filter.AgentProfileIDs, IncludeProfileSubagents: filter.IncludeProfileSubagents,
		GroupBy: filter.GroupBy, BucketStarts: bucketStarts,
	})
	if err != nil {
		return UsageSeries{}, fmt.Errorf("sum machine usage by bucket: %w", err)
	}
	series.MachineRows = make([]MachineUsageSeriesRow, len(machineRows))
	for i, row := range machineRows {
		bucket := int(row.BucketNumber) - 1
		if bucket < 0 || bucket >= len(bucketStarts) {
			return UsageSeries{}, fmt.Errorf("sum machine usage by bucket: bucket %d out of range", row.BucketNumber)
		}
		rowTotals := MachineUsageTotals{ActiveMs: row.ActiveMs, AsleepMs: row.AsleepMs}
		series.Totals.Machines = series.Totals.Machines.add(rowTotals)
		series.MachineRows[i] = MachineUsageSeriesRow{
			Bucket:          bucket,
			MachinePoolID:   storeutil.IDFromPtr(row.MachinePoolID),
			MachinePoolName: row.MachinePoolName,
			ProfileID:       storeutil.IDFromPtr(row.AgentProfileID),
			ProfileName:     row.AgentProfileName,
			ProjectName:     row.ProjectName,
			Totals:          rowTotals,
		}
	}
	return series, nil
}
