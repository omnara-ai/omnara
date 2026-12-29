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
	GroupBy                 string
	Since                   *time.Time
	Until                   time.Time
}

type ModelUsageSeries struct {
	BucketStarts []time.Time
	Rows         []ModelUsageSeriesRow
	Totals       ModelUsageTotals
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

// FirstModelUsageAt returns the hour of the earliest model call in filter's
// scope before filter.Until, or false when there is none.
func (s *Store) FirstModelUsageAt(ctx context.Context, filter UsageSeriesFilter) (time.Time, bool, error) {
	if err := filter.validate(); err != nil {
		return time.Time{}, false, err
	}
	if filter.empty() {
		return time.Time{}, false, nil
	}
	var first time.Time
	var err error
	switch {
	case filter.AgentProfileIDs != nil:
		params := dbsqlc.FirstModelUsageAtForProfilesParams{
			OrgID: filter.OrgID, Until: filter.Until,
			AgentProfileIds: filter.AgentProfileIDs, ProjectIds: filter.projectIDs(),
		}
		if filter.IncludeProfileSubagents {
			first, err = s.q.FirstModelUsageAtForProfiles(ctx, params)
		} else {
			first, err = s.q.FirstModelUsageAtForProfileRoots(ctx, dbsqlc.FirstModelUsageAtForProfileRootsParams(params))
		}
	case filter.AllProjects:
		first, err = s.q.FirstModelUsageAtForOrg(ctx, dbsqlc.FirstModelUsageAtForOrgParams{
			OrgID: filter.OrgID, Until: filter.Until,
		})
	default:
		first, err = s.q.FirstModelUsageAtForProjects(ctx, dbsqlc.FirstModelUsageAtForProjectsParams{
			OrgID: filter.OrgID, Until: filter.Until, ProjectIds: filter.ProjectIDs,
		})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("first model usage: %w", err)
	}
	return first, true, nil
}

func (filter UsageSeriesFilter) bucketSince(bucketStarts []time.Time) (time.Time, error) {
	if err := filter.validate(); err != nil {
		return time.Time{}, err
	}
	if len(bucketStarts) == 0 {
		return time.Time{}, errors.New("usage series buckets are required")
	}
	if !slices.IsSortedFunc(bucketStarts, time.Time.Compare) || !bucketStarts[len(bucketStarts)-1].Before(filter.Until) {
		return time.Time{}, errors.New("usage series buckets must ascend and start before until")
	}
	since := bucketStarts[0]
	if filter.Since != nil {
		since = *filter.Since
	}
	return since, nil
}

func (s *Store) SumModelUsageSeries(
	ctx context.Context,
	filter UsageSeriesFilter,
	bucketStarts []time.Time,
) (ModelUsageSeries, error) {
	since, err := filter.bucketSince(bucketStarts)
	if err != nil {
		return ModelUsageSeries{}, err
	}
	series := ModelUsageSeries{BucketStarts: bucketStarts, Rows: []ModelUsageSeriesRow{}}
	if filter.empty() {
		totals, err := SumModelUsageTotals(nil)
		series.Totals = totals
		return series, err
	}
	rows, err := s.q.SumModelCallUsageByBucket(ctx, dbsqlc.SumModelCallUsageByBucketParams{
		BucketStarts:            bucketStarts,
		GroupBy:                 filter.GroupBy,
		OrgID:                   filter.OrgID,
		ProjectIds:              filter.projectIDs(),
		Since:                   since,
		Until:                   filter.Until,
		AgentProfileIds:         filter.AgentProfileIDs,
		IncludeProfileSubagents: filter.IncludeProfileSubagents,
	})
	if err != nil {
		return ModelUsageSeries{}, fmt.Errorf("sum model usage by bucket: %w", err)
	}
	for _, row := range rows {
		bucket := int(row.BucketNumber) - 1
		if bucket < 0 || bucket >= len(bucketStarts) {
			return ModelUsageSeries{}, fmt.Errorf("sum model usage by bucket: bucket %d out of range", row.BucketNumber)
		}
		cost, effective, ok := usageCosts(row.ProviderReportedCostUsd, row.EffectiveCostUsd)
		if !ok {
			return ModelUsageSeries{}, fmt.Errorf(
				"sum model usage by bucket: invalid cost totals %q, %q", row.ProviderReportedCostUsd, row.EffectiveCostUsd,
			)
		}
		series.Rows = append(series.Rows, ModelUsageSeriesRow{
			Bucket:       bucket,
			ModelID:      storeutil.IDFromPtr(row.ConfiguredModelID),
			ModelName:    row.ConfiguredModelName,
			ProviderName: row.ModelProviderConfigName,
			ProfileID:    storeutil.IDFromPtr(row.AgentProfileID),
			ProfileName:  row.AgentProfileName,
			ProjectName:  row.ProjectName,
			Totals: ModelUsageTotals{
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
			},
		})
	}
	series.Totals, err = sumModelUsageTotals(series.Rows,
		func(row ModelUsageSeriesRow) ModelUsageTotals { return row.Totals })
	if err != nil {
		return ModelUsageSeries{}, err
	}
	if len(rows) > 0 {
		series.ActiveAgents = rows[0].ActiveAgents
	}
	return series, nil
}
