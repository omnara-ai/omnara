package httpapi

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/cronschedule"
	"github.com/omnara-ai/omnara/internal/httpapi/apierror"
	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
)

const (
	usageTimeseriesMaxBuckets        = 400
	usageTimeseriesDefaultGroupLimit = 8
	usageTimeseriesDailyMaxSpan      = 92 * 24 * time.Hour
	usageTimeseriesWeeklyMaxSpan     = 730 * 24 * time.Hour
)

func (s strictOpenAPIServer) GetOrgUsageTimeseries(
	ctx context.Context, request openapi.GetOrgUsageTimeseriesRequestObject,
) (openapi.GetOrgUsageTimeseriesResponseObject, error) {
	p := request.Params
	metric := cmp.Or(valueOrZero(p.Metric), openapi.UsageTimeseriesMetricSumTokens)
	if !metric.Valid() || (p.GroupBy != nil && !p.GroupBy.Valid()) {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid metric or group_by")
	}
	chart, err := s.usageChart(ctx, p.Since, p.Until, p.Timezone, p.Interval, p.ProjectIds, p.AgentProfileIds,
		valueOrZero(p.IncludeSubagents), string(valueOrZero(p.GroupBy)), s.server.store.Execution().FirstModelUsageAt)
	if err != nil {
		return nil, err
	}
	series, err := s.server.store.Execution().SumModelUsageSeries(ctx, chart.filter, chart.starts)
	if err != nil {
		return nil, apierror.OrgScoped(err)
	}
	limit := cmp.Or(valueOrZero(p.GroupLimit), usageTimeseriesDefaultGroupLimit)
	response, err := modelTimeseriesResponse(series, metric, p.GroupBy, limit)
	if err != nil {
		return nil, err
	}
	response.Interval = chart.interval
	response.Timezone = chart.timezone
	response.Until = chart.filter.Until.UTC()
	return openapi.GetOrgUsageTimeseries200JSONResponse(response), nil
}

func (s strictOpenAPIServer) GetOrgMachineUsageTimeseries(
	ctx context.Context, request openapi.GetOrgMachineUsageTimeseriesRequestObject,
) (openapi.GetOrgMachineUsageTimeseriesResponseObject, error) {
	p := request.Params
	metric := cmp.Or(valueOrZero(p.Metric), openapi.MachineUsageTimeseriesMetricSumMachineAwakeMs)
	if !metric.Valid() || (p.GroupBy != nil && !p.GroupBy.Valid()) {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid metric or group_by")
	}
	chart, err := s.usageChart(ctx, p.Since, p.Until, p.Timezone, p.Interval, p.ProjectIds, p.AgentProfileIds,
		valueOrZero(p.IncludeSubagents), string(valueOrZero(p.GroupBy)), s.server.store.Execution().FirstMachineUsageAt)
	if err != nil {
		return nil, err
	}
	series, err := s.server.store.Execution().SumMachineUsageSeries(ctx, chart.filter, chart.starts)
	if err != nil {
		return nil, apierror.OrgScoped(err)
	}
	limit := cmp.Or(valueOrZero(p.GroupLimit), usageTimeseriesDefaultGroupLimit)
	response, err := machineTimeseriesResponse(series, metric, p.GroupBy, limit)
	if err != nil {
		return nil, err
	}
	response.Interval = chart.interval
	response.Timezone = chart.timezone
	response.Until = chart.filter.Until.UTC()
	return openapi.GetOrgMachineUsageTimeseries200JSONResponse(response), nil
}

type usageChartWindow struct {
	filter   executionstore.UsageSeriesFilter
	starts   []time.Time
	interval openapi.UsageTimeseriesInterval
	timezone string
}

func (s strictOpenAPIServer) usageChart(
	ctx context.Context, since *openapi.UsageSince, end *openapi.UsageUntil,
	zone *string, requested *openapi.UsageTimeseriesInterval,
	projectsParam, profilesParam *[]string, includeSubagents bool, groupBy string,
	firstUsage func(context.Context, executionstore.UsageSeriesFilter) (time.Time, bool, error),
) (usageChartWindow, error) {
	until := time.Now().Truncate(time.Hour).Add(time.Hour)
	if end != nil {
		until = *end
	}
	if _, err := usageWindowFromParams(since, &until); err != nil {
		return usageChartWindow{}, err
	}
	location, err := timezoneLocation(zone)
	if err != nil {
		return usageChartWindow{}, err
	}
	if requested != nil && !requested.Valid() {
		return usageChartWindow{}, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid interval")
	}
	projectIDs, err := usagePublicIDsFromParams(publicid.KindProject, "project_ids", projectsParam)
	if err != nil {
		return usageChartWindow{}, err
	}
	profileIDs, err := usagePublicIDsFromParams(publicid.KindAgentProfile, "agent_profile_ids", profilesParam)
	if err != nil {
		return usageChartWindow{}, err
	}
	org, err := orgScopeFromContext(ctx)
	if err != nil {
		return usageChartWindow{}, err
	}
	projects, err := s.usageProjects(ctx, org, projectIDs)
	if err != nil {
		return usageChartWindow{}, err
	}
	filter := executionstore.UsageSeriesFilter{
		OrgID:                   org.ID,
		ProjectIDs:              projects.projectIDs,
		AllProjects:             projects.all,
		AgentProfileIDs:         profileIDs,
		IncludeProfileSubagents: profileIDs != nil && includeSubagents,

		GroupBy: groupBy,
		Since:   since,
		Until:   until,
	}
	start := until.Add(-time.Nanosecond)
	if since != nil {
		start = *since
	} else {
		first, ok, err := firstUsage(ctx, filter)
		if err != nil {
			return usageChartWindow{}, apierror.OrgScoped(err)
		}
		if ok {
			start = first
		}
	}
	interval := usageTimeseriesInterval(requested, until.Sub(start))
	bucketStarts, ok := executionstore.UsageBucketStarts(
		start, until, executionstore.UsageInterval(interval), location, usageTimeseriesMaxBuckets,
	)
	if !ok {
		return usageChartWindow{}, apierror.FromCode(
			openapi.ErrorCodeInvalidRequest,
			fmt.Sprintf("window spans more than %d %s buckets", usageTimeseriesMaxBuckets, interval),
		)
	}
	if slices.ContainsFunc(bucketStarts, func(start time.Time) bool {
		_, offset := start.In(location).Zone()
		return offset%3600 != 0
	}) {
		return usageChartWindow{}, apierror.FromCode(
			openapi.ErrorCodeInvalidRequest, "timezone must be a whole number of hours from UTC",
		)
	}
	return usageChartWindow{filter: filter, starts: bucketStarts, interval: interval, timezone: location.String()}, nil
}

// usageProjectScope is the projects an org usage report covers.
type usageProjectScope struct {
	// all covers every project in the org, deleted ones included.
	all        bool
	projectIDs []uuid.UUID
}

// usageProjects scopes an org usage report, narrowed to projectIDs when given.
// Org admins see the whole org, so a deleted project's past usage still counts;
// other members see only the projects they can read.
func (s strictOpenAPIServer) usageProjects(
	ctx context.Context,
	org identitystore.OrgRecord,
	projectIDs []uuid.UUID,
) (usageProjectScope, error) {
	principal, _ := principalFromContext(ctx)
	admin, err := s.server.store.Identity().AuthorizeOrg(ctx, identitystore.AuthorizeOrgInput{
		Principal: principal, OrgID: org.ID, Action: identitystore.OrgActionManage,
	})
	if err != nil {
		return usageProjectScope{}, authorizationAPIError(ctx, err)
	}
	if admin {
		return usageProjectScope{all: projectIDs == nil, projectIDs: projectIDs}, nil
	}
	readable, err := s.usageReadableProjects(ctx, projectIDs)
	if err != nil {
		return usageProjectScope{}, err
	}
	return usageProjectScope{projectIDs: readable}, nil
}

// usageReadableProjects returns the projects the caller can read in the
// scoped org, narrowed to projectIDs when given; an unreadable one is not found.
func (s strictOpenAPIServer) usageReadableProjects(
	ctx context.Context,
	projectIDs []uuid.UUID,
) ([]uuid.UUID, error) {
	scope, err := s.orgListScope(ctx, identitystore.ProjectActionRead)
	if err != nil {
		return nil, err
	}
	if projectIDs == nil {
		return scope.projectIDs, nil
	}
	for _, id := range projectIDs {
		if !slices.Contains(scope.projectIDs, id) {
			return nil, apierror.FromCode(openapi.ErrorCodeNotFound, "not found")
		}
	}
	return projectIDs, nil
}

func usageTimeseriesInterval(
	requested *openapi.UsageTimeseriesInterval,
	span time.Duration,
) openapi.UsageTimeseriesInterval {
	switch {
	case requested != nil:
		return *requested
	case span <= usageTimeseriesDailyMaxSpan:
		return openapi.UsageTimeseriesIntervalDay
	case span <= usageTimeseriesWeeklyMaxSpan:
		return openapi.UsageTimeseriesIntervalWeek
	default:
		return openapi.UsageTimeseriesIntervalMonth
	}
}

func usagePublicIDsFromParams(kind publicid.Kind, name string, values *[]string) ([]uuid.UUID, error) {
	if values == nil {
		return nil, nil
	}
	ids := make([]uuid.UUID, 0, len(*values))
	for _, value := range *values {
		id, ok := parseOpenAPIPublicID(kind, value)
		if !ok {
			return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid "+name)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

type usageTimeseriesGroupKey struct {
	kind string
	id   uuid.UUID
}

type usageTimeseriesGroup struct {
	key  usageTimeseriesGroupKey
	name string
	// parent names what the group belongs to: a model's provider config or a
	// profile's project.
	parent string
	total  float64
	values []float64
}

type addUsagePoint func(bucket int, value float64, key usageTimeseriesGroupKey, name, parent string)

func rankUsageGroups(
	buckets int, grouped bool, groupLimit int, visit func(addUsagePoint) error,
) ([]*usageTimeseriesGroup, error) {
	groups := map[usageTimeseriesGroupKey]*usageTimeseriesGroup{}
	order := []*usageTimeseriesGroup{}
	addTotal := func(_ int, value float64, key usageTimeseriesGroupKey, name, parent string) {
		group := groups[key]
		if group == nil {
			group = &usageTimeseriesGroup{key: key, name: name, parent: parent}
			groups[key] = group
			order = append(order, group)
		}
		group.total += value
	}
	if err := visit(addTotal); err != nil {
		return nil, err
	}
	slices.SortStableFunc(order, func(left, right *usageTimeseriesGroup) int {
		return cmp.Or(
			cmp.Compare(right.total, left.total),
			cmp.Compare(left.name, right.name),
			cmp.Compare(left.key.id.String(), right.key.id.String()),
		)
	})
	if !grouped && len(order) == 0 {
		order = append(order, &usageTimeseriesGroup{
			key: usageTimeseriesGroupKey{kind: "all"},
		})
	}
	if grouped && len(order) > groupLimit {
		other := &usageTimeseriesGroup{
			key: usageTimeseriesGroupKey{kind: "other"},
		}
		for _, group := range order[groupLimit:] {
			other.total += group.total
			groups[group.key] = other
		}
		order = append(order[:groupLimit], other)
	}
	for _, group := range order {
		group.values = make([]float64, buckets)
	}
	addValue := func(bucket int, value float64, key usageTimeseriesGroupKey, _, _ string) {
		groups[key].values[bucket] += value
	}
	if err := visit(addValue); err != nil {
		return nil, err
	}
	return order, nil
}

func (g *usageTimeseriesGroup) identity() (id, name *string, err error) {
	kind, ok := usageTimeseriesPublicIDKind(g.key.kind)
	if !ok {
		return nil, nil, nil
	}
	value, err := publicID(kind, g.key.id)
	if err != nil {
		return nil, nil, err
	}
	return &value, &g.name, nil
}

func utcBucketStarts(starts []time.Time) []openapi.Timestamp {
	out := make([]openapi.Timestamp, len(starts))
	for i, start := range starts {
		out[i] = start.UTC()
	}
	return out
}

func modelTimeseriesResponse(
	series executionstore.ModelUsageSeries, metric openapi.UsageTimeseriesMetric,
	groupBy *openapi.UsageTimeseriesGroupBy, groupLimit int,
) (openapi.UsageTimeseries, error) {
	groups, err := rankUsageGroups(len(series.BucketStarts), groupBy != nil, groupLimit, func(add addUsagePoint) error {
		for _, row := range series.Rows {
			value, err := usageMetricValue(metric, row.Totals)
			if err != nil {
				return err
			}
			if value > 0 {
				key, name, parent := usageTimeseriesRowGroup(row, groupBy)
				add(row.Bucket, value, key, name, parent)
			}
		}
		return nil
	})
	if err != nil {
		return openapi.UsageTimeseries{}, err
	}
	response := openapi.UsageTimeseries{
		Metric:       metric,
		GroupBy:      groupBy,
		BucketStarts: utcBucketStarts(series.BucketStarts),
		Totals:       usageTotalsResponse(series.Totals),
		ActiveAgents: series.ActiveAgents,
		Series:       make([]openapi.UsageTimeseriesSeries, len(groups)),
	}
	for i, g := range groups {
		id, name, err := g.identity()
		if err != nil {
			return openapi.UsageTimeseries{}, err
		}
		item := openapi.UsageTimeseriesSeries{
			Kind: openapi.UsageTimeseriesSeriesKind(g.key.kind), Id: id, Name: name,
			Total: g.total, Values: g.values,
		}
		if g.key.kind == "profile" {
			item.ProjectName = &g.parent
		}
		if g.key.kind == "model" {
			item.ModelProviderConfigName = &g.parent
		}
		response.Series[i] = item
	}
	return response, nil
}

func machineTimeseriesResponse(
	series executionstore.MachineUsageSeries, metric openapi.MachineUsageTimeseriesMetric,
	groupBy *openapi.MachineUsageTimeseriesGroupBy, groupLimit int,
) (openapi.MachineUsageTimeseries, error) {
	groups, err := rankUsageGroups(len(series.BucketStarts), groupBy != nil, groupLimit, func(add addUsagePoint) error {
		for _, row := range series.Rows {
			value := float64(row.Totals.AsleepMs)
			if metric == openapi.MachineUsageTimeseriesMetricSumMachineAwakeMs {
				value = float64(row.Totals.AwakeMs())
			}
			if value > 0 {
				key, name, parent := usageTimeseriesMachineRowGroup(row, groupBy)
				add(row.Bucket, value, key, name, parent)
			}
		}
		return nil
	})
	if err != nil {
		return openapi.MachineUsageTimeseries{}, err
	}
	response := openapi.MachineUsageTimeseries{
		Metric:       metric,
		GroupBy:      groupBy,
		BucketStarts: utcBucketStarts(series.BucketStarts),
		Totals:       machineUsageTotalsResponse(series.Totals),
		Series:       make([]openapi.MachineUsageTimeseriesSeries, len(groups)),
	}
	for i, g := range groups {
		id, name, err := g.identity()
		if err != nil {
			return openapi.MachineUsageTimeseries{}, err
		}
		item := openapi.MachineUsageTimeseriesSeries{
			Kind: openapi.MachineUsageTimeseriesSeriesKind(g.key.kind), Id: id, Name: name,
			Total: g.total, Values: g.values,
		}
		if g.key.kind == "profile" {
			item.ProjectName = &g.parent
		}
		response.Series[i] = item
	}
	return response, nil
}

func usageTimeseriesRowGroup(
	row executionstore.ModelUsageSeriesRow,
	groupBy *openapi.UsageTimeseriesGroupBy,
) (key usageTimeseriesGroupKey, name, parent string) {
	switch {
	case groupBy == nil:
		return usageTimeseriesGroupKey{kind: "all"}, "", ""
	case *groupBy == openapi.UsageTimeseriesGroupByModel:
		return usageTimeseriesGroupKey{kind: "model", id: row.ModelID},
			row.ModelName, row.ProviderName
	default:
		return usageTimeseriesProfileGroup(row.ProfileID, row.ProfileName, row.ProjectName)
	}
}

func usageTimeseriesMachineRowGroup(
	row executionstore.MachineUsageSeriesRow,
	groupBy *openapi.MachineUsageTimeseriesGroupBy,
) (key usageTimeseriesGroupKey, name, parent string) {
	switch {
	case groupBy == nil:
		return usageTimeseriesGroupKey{kind: "all"}, "", ""
	case *groupBy == openapi.MachineUsageTimeseriesGroupByMachinePool:
		return usageTimeseriesGroupKey{kind: "machine_pool", id: row.MachinePoolID},
			row.MachinePoolName, ""
	default:
		return usageTimeseriesProfileGroup(row.ProfileID, row.ProfileName, row.ProjectName)
	}
}

func usageTimeseriesProfileGroup(
	profileID uuid.UUID,
	profileName, projectName string,
) (key usageTimeseriesGroupKey, name, parent string) {
	if profileID == uuid.Nil {
		return usageTimeseriesGroupKey{kind: "no_profile"}, "", ""
	}
	return usageTimeseriesGroupKey{kind: "profile", id: profileID}, profileName, projectName
}

func usageTimeseriesPublicIDKind(kind string) (publicid.Kind, bool) {
	switch kind {
	case "model":
		return publicid.KindConfiguredModel, true
	case "machine_pool":
		return publicid.KindMachinePool, true
	case "profile":
		return publicid.KindAgentProfile, true
	default:
		return "", false
	}
}

func usageMetricValue(metric openapi.UsageTimeseriesMetric, totals executionstore.ModelUsageTotals) (float64, error) {
	switch metric {
	case openapi.UsageTimeseriesMetricSumTokens:
		return float64(totals.InputTokensTotal + totals.OutputTokensTotal), nil
	case openapi.UsageTimeseriesMetricSumInputTokens:
		return float64(totals.InputTokensTotal), nil
	case openapi.UsageTimeseriesMetricSumOutputTokens:
		return float64(totals.OutputTokensTotal), nil
	case openapi.UsageTimeseriesMetricCountModelCalls:
		return float64(totals.ModelCalls), nil
	case openapi.UsageTimeseriesMetricSumCost:
		cost, err := strconv.ParseFloat(string(totals.EffectiveCostUSD), 64)
		if err != nil {
			return 0, fmt.Errorf("parse usage cost %q: %w", totals.EffectiveCostUSD, err)
		}
		return cost, nil
	default:
		return 0, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid metric")
	}
}

func timezoneLocation(timezone *string) (*time.Location, error) {
	if timezone == nil {
		return time.UTC, nil
	}
	location, err := cronschedule.LoadLocation(*timezone)
	if err != nil {
		return nil, apierror.FromCode(openapi.ErrorCodeInvalidRequest, "invalid timezone")
	}
	return location, nil
}
