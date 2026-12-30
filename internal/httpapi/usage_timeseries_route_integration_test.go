//go:build integration

package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/identitystore"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/stretchr/testify/require"
)

func TestGetOrgUsageTimeseries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	store := integrationStoreForHandler(t, handler)
	project := bootstrapPublicHTTPProject(t, handler, "usage-series")
	firstProjectID := testPublicID(t, publicid.KindProject, project.ProjectUUID)

	secondCreated := requestJSONWithHeaders(t, handler, http.MethodPost, "/api/v1/orgs/"+project.OrgID+"/projects",
		`{"name":"Usage Series Second"}`, "idem-usage-series-second", http.StatusCreated,
		authHeaders(project.AdminToken))
	secondProjectID := testutil.RequireType[string](t, secondCreated["id"])
	secondProjectUUID := mustPublicHTTPID(t, publicid.KindProject, secondProjectID)

	first := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		"usage-series-first")
	recordHTTPModelUsageForAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		first.Agent,
		modelenvelope.Usage{
			UncachedInputTokens: modelenvelope.Reported(60),
			CacheReadTokens:     modelenvelope.Reported(40),
			OutputTokens:        modelenvelope.Reported(20),
		}, "0.0125")
	second := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, secondProjectUUID, project.AdminUserUUID,
		"usage-series-second")
	recordHTTPModelUsageForAgent(t, ctx, store, project.OrgUUID, secondProjectUUID, project.AdminUserUUID, second.Agent,
		modeltest.UncachedUsage(50, 10), "")
	child := spawnHTTPSubagentForTest(t, ctx, store, first.Agent, first.AgentConfig.ID, "usage-series-child", "worker")
	recordHTTPModelUsageForAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID, child,
		modeltest.UncachedUsage(10, 2), "")
	require.NoError(t, store.Execution().DeleteAgentProfile(ctx, secondProjectUUID, second.Agent.AgentProfileID, true),
		"delete second profile")

	firstOnly := expectedUsage{
		modelCalls: 1, withCost: 1, cost: "0.0125", input: 100, uncached: 60, cacheRead: 40, output: 20,
	}
	secondOnly := expectedUsage{modelCalls: 1, cost: "0", input: 50, uncached: 50, output: 10}
	childOnly := expectedUsage{modelCalls: 1, cost: "0", input: 10, uncached: 10, output: 2}
	all := addExpectedUsage(addExpectedUsage(firstOnly, secondOnly), childOnly)
	nothing := expectedUsage{cost: "0"}
	firstProfileID := testPublicID(t, publicid.KindAgentProfile, first.Agent.AgentProfileID)
	secondProfileID := testPublicID(t, publicid.KindAgentProfile, second.Agent.AgentProfileID)

	zone := overviewNoonTimezone(time.Now())
	location, err := time.LoadLocation(zone)
	require.NoError(t, err, "load location")
	now := time.Now().In(location)
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, location)
	since := todayStart.AddDate(0, 0, -29)
	window := func(extra url.Values) url.Values {
		query := url.Values{"timezone": {zone}, "since": {since.Format(time.RFC3339)}}
		for key, values := range extra {
			query[key] = values
		}
		return query
	}
	getIn := func(orgID, token string, query url.Values, status int) map[string]any {
		t.Helper()
		return requestJSONWithHeaders(t, handler, http.MethodGet, orgUsageTimeseriesPath(orgID, query), "", "", status,
			authHeaders(token))
	}
	get := func(token string, query url.Values, status int) map[string]any {
		t.Helper()
		return getIn(project.OrgID, token, query, status)
	}

	byModel := get(project.AdminToken, window(url.Values{"group_by": {"model"}}), http.StatusOK)
	if byModel["metric"] != "sum_tokens" || byModel["interval"] != "day" || byModel["timezone"] != zone {
		t.Fatalf("timeseries = %+v, want daily sum_tokens in %s", byModel, zone)
	}
	assertUsageTotals(t, "totals", overviewUsageObject(t, byModel, "totals"), all)
	assertOverviewActiveAgents(t, byModel, 2)
	machineChart := requestJSONWithHeaders(t, handler, http.MethodGet,
		"/api/v1/orgs/"+project.OrgID+"/machine-usage/timeseries?group_by=machine_pool",
		"", "", http.StatusOK, authHeaders(project.AdminToken))
	require.Empty(t, machineChart["series"])
	require.NotContains(t, machineChart, "active_agents")
	assertMachineUsageTotals(t, "empty chart", machineChart["totals"], expectedUsage{})
	bucketStarts := testutil.RequireType[[]any](t, byModel["bucket_starts"])
	require.Equal(t, 30, len(bucketStarts), "bucket_starts")
	for index, raw := range bucketStarts {
		start := parseOverviewUsageTime(t, raw).In(location)
		want := since.AddDate(0, 0, index)
		require.True(t, start.Equal(want), "bucket_starts[%d] = %v, want %v", index, start, want)
	}
	models := testutil.RequireType[[]any](t, byModel["series"])
	require.Len(t, models, 1, "model series")
	model := testutil.RequireType[map[string]any](t, models[0])
	if _, err := publicid.Decode(publicid.KindConfiguredModel, testutil.RequireType[string](t, model["id"])); err != nil ||
		model["kind"] != "model" || model["name"] != "http-test" ||
		model["model_provider_config_name"] != "openai-prod" {
		t.Fatalf("model series = %+v (%v), want http-test", model, err)
	}
	assertUsageSeriesValues(t, model, 30, expectedTokens(all))

	merged, err := store.Identity().MergeHourlyModelCosts(ctx, 10_000)
	require.NoError(t, err)
	require.Equal(t, int64(3), merged)

	byProfile := get(project.AdminToken, window(url.Values{"group_by": {"profile"}}), http.StatusOK)
	assertUsageSeries(t, byProfile["series"], []usageSeriesExpectation{
		{kind: "profile", id: firstProfileID, name: "usage-series-first",
			total: expectedTokens(firstOnly) + expectedTokens(childOnly)},
		{kind: "profile", id: secondProfileID, name: "usage-series-second", total: expectedTokens(secondOnly)},
	})
	profileSeries := testutil.RequireType[[]any](t, byProfile["series"])
	for index, want := range []string{"Default", "Usage Series Second"} {
		item := testutil.RequireType[map[string]any](t, profileSeries[index])
		if projectName, ok := item["project_name"]; want == "" && ok || want != "" && projectName != want {
			t.Fatalf("profile series[%d] project_name = %v, want %q", index, projectName, want)
		}
	}
	limited := get(project.AdminToken, window(url.Values{"group_by": {"profile"}, "group_limit": {"1"}}), http.StatusOK)
	assertUsageSeries(t, limited["series"], []usageSeriesExpectation{
		{kind: "profile", id: firstProfileID, name: "usage-series-first",
			total: expectedTokens(firstOnly) + expectedTokens(childOnly)},
		{kind: "other", total: expectedTokens(secondOnly)},
	})
	cost := get(project.AdminToken, window(url.Values{"metric": {"sum_cost"}, "group_by": {"profile"}}), http.StatusOK)
	assertUsageSeries(t, cost["series"], []usageSeriesExpectation{
		{kind: "profile", id: firstProfileID, name: "usage-series-first", total: 0.0125},
	})

	scopedToFirst := get(project.AdminToken, window(url.Values{"project_ids": {firstProjectID}}), http.StatusOK)
	assertUsageTotals(t, "first project", overviewUsageObject(t, scopedToFirst, "totals"),
		addExpectedUsage(firstOnly, childOnly))
	assertUsageSeries(t, scopedToFirst["series"], []usageSeriesExpectation{
		{kind: "all", total: expectedTokens(firstOnly) + expectedTokens(childOnly)},
	})
	profileOnly := get(project.AdminToken, window(url.Values{"agent_profile_ids": {firstProfileID}}), http.StatusOK)
	assertUsageTotals(t, "profile", overviewUsageObject(t, profileOnly, "totals"), firstOnly)
	assertOverviewActiveAgents(t, profileOnly, 1)
	withSubagents := get(project.AdminToken, window(url.Values{
		"agent_profile_ids": {firstProfileID}, "include_subagents": {"true"},
	}), http.StatusOK)
	assertUsageTotals(t, "profile with subagents", overviewUsageObject(t, withSubagents, "totals"),
		addExpectedUsage(firstOnly, childOnly))
	assertOverviewActiveAgents(t, withSubagents, 1)
	allTime := get(project.AdminToken, url.Values{"timezone": {zone}}, http.StatusOK)
	allTimeStarts := testutil.RequireType[[]any](t, allTime["bucket_starts"])
	if allTime["interval"] != "day" || len(allTimeStarts) != 1 ||
		!parseOverviewUsageTime(t, allTimeStarts[0]).Equal(todayStart) {
		t.Fatalf("all-time timeseries = %+v, want one bucket starting %v", allTime, todayStart)
	}
	assertUsageTotals(t, "all time", overviewUsageObject(t, allTime, "totals"), all)
	yearly := get(project.AdminToken, url.Values{
		"since": {todayStart.AddDate(-1, 0, 0).Format(time.RFC3339)},
	}, http.StatusOK)
	if yearly["interval"] != "week" || yearly["timezone"] != "UTC" {
		t.Fatalf("yearly timeseries interval %v timezone %v, want weekly UTC", yearly["interval"], yearly["timezone"])
	}
	for index, raw := range testutil.RequireType[[]any](t, yearly["bucket_starts"]) {
		start := parseOverviewUsageTime(t, raw).UTC()
		if start.Weekday() != time.Monday || start.Hour() != 0 {
			t.Fatalf("weekly bucket_starts[%d] = %v, want a UTC Monday midnight", index, start)
		}
	}
	hourStart := now.Truncate(time.Hour)
	hourly := get(project.AdminToken, url.Values{
		"timezone": {zone},
		"since":    {hourStart.Add(-23 * time.Hour).Format(time.RFC3339)},
		"until":    {hourStart.Add(time.Hour).Format(time.RFC3339)},
		"interval": {"hour"},
	}, http.StatusOK)
	hourlyStarts := testutil.RequireType[[]any](t, hourly["bucket_starts"])
	if hourly["interval"] != "hour" || len(hourlyStarts) != 24 ||
		!parseOverviewUsageTime(t, hourlyStarts[23]).Equal(hourStart) {
		t.Fatalf("hourly timeseries = %+v, want 24 buckets ending at %v", hourly, hourStart)
	}
	assertUsageTotals(t, "last 24 hours", overviewUsageObject(t, hourly, "totals"), all)

	viewer, err := storagetest.CreateVerifiedUser(ctx, pool, storagetest.CreateVerifiedUserInput{
		Email: "usage-series-viewer@example.com", DisplayName: "Usage Series Viewer",
	})
	require.NoError(t, err, "create viewer")
	viewerPAT, err := store.Identity().CreatePersonalAccessTokenWithPlaintext(ctx,
		identitystore.CreatePersonalAccessTokenInput{UserID: viewer.ID, Name: "viewer"})
	require.NoError(t, err, "create viewer token")
	_, err = store.Identity().AddOrgMembership(ctx, identitystore.AddOrgMembershipInput{
		OrgID: project.OrgUUID, UserID: viewer.ID, Role: "member",
	})
	require.NoError(t, err, "add viewer org membership")
	unscoped := get(viewerPAT.Token, window(nil), http.StatusOK)
	assertUsageTotals(t, "viewer without projects", overviewUsageObject(t, unscoped, "totals"), nothing)
	assertOverviewActiveAgents(t, unscoped, 0)
	assertUsageSeries(t, unscoped["series"], []usageSeriesExpectation{{kind: "all"}})
	get(viewerPAT.Token, window(url.Values{"project_ids": {secondProjectID}}), http.StatusNotFound)
	_, err = store.Identity().AddProjectMembership(ctx, identitystore.AddProjectMembershipInput{
		OrgID: project.OrgUUID, ProjectID: secondProjectUUID, UserID: viewer.ID, Role: "viewer",
	})
	require.NoError(t, err, "add viewer project membership")
	scoped := get(viewerPAT.Token, window(url.Values{"group_by": {"profile"}}), http.StatusOK)
	assertUsageTotals(t, "viewer usage", overviewUsageObject(t, scoped, "totals"), secondOnly)
	assertOverviewActiveAgents(t, scoped, 1)
	assertUsageSeries(t, scoped["series"], []usageSeriesExpectation{
		{kind: "profile", id: secondProfileID, name: "usage-series-second", total: expectedTokens(secondOnly)},
	})

	// A deleted project's past usage still counts for org admins, but no longer
	// for members who could read it.
	_, err = store.Organizations().DeleteProject(ctx, project.OrgUUID, secondProjectUUID,
		httpUserPrincipal(project.AdminUserUUID))
	require.NoError(t, err, "delete second project")
	afterDelete := get(project.AdminToken, window(nil), http.StatusOK)
	assertUsageTotals(t, "admin after delete", overviewUsageObject(t, afterDelete, "totals"), all)
	viewerAfterDelete := get(viewerPAT.Token, window(nil), http.StatusOK)
	assertUsageTotals(t, "viewer after delete", overviewUsageObject(t, viewerAfterDelete, "totals"), nothing)

	for _, query := range []url.Values{
		{"timezone": {"Mars/Olympus_Mons"}},
		{"metric": {"sum_everything"}},
		{"interval": {"minute"}},
		{"since": {since.Format(time.RFC3339)}, "interval": {"hour"}},
		{"since": {hourStart.Add(-30 * time.Minute).Format(time.RFC3339)}},
		{"since": {hourStart.Format(time.RFC3339)}, "until": {hourStart.Add(-time.Hour).Format(time.RFC3339)}},
		{"since": {hourStart.Add(24 * time.Hour).Format(time.RFC3339)}},
		{"since": {hourStart.AddDate(-2, 0, 0).Format(time.RFC3339)}, "interval": {"day"}},
		{"project_ids": {"not-a-project"}},
	} {
		get(project.AdminToken, query, http.StatusBadRequest)
	}
	otherOrg := bootstrapPublicHTTPProject(t, handler, "usage-series-other")
	get(otherOrg.AdminToken, window(nil), http.StatusNotFound)
	otherUsage := getIn(otherOrg.OrgID, otherOrg.AdminToken, window(nil), http.StatusOK)
	assertUsageTotals(t, "other org", overviewUsageObject(t, otherUsage, "totals"), nothing)
	assertOverviewActiveAgents(t, otherUsage, 0)
}

func TestGetOrgUsageTimeseriesMachineMetrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	store := integrationStoreForHandler(t, handler)
	project := bootstrapPublicHTTPProject(t, handler, "usage-series-machines")
	launch := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		"usage-series-machines")
	zone := overviewNoonTimezone(time.Now())
	location, err := time.LoadLocation(zone)
	require.NoError(t, err, "load location")
	hourStart := time.Now().In(location).Truncate(time.Hour)
	machinePool := createHTTPUsageMachinePool(t, ctx, store, project.OrgUUID, project.AdminUserUUID)
	seedHTTPMachineUsageForAgent(t, ctx, pool, machinePool, launch.Agent, hourStart.Add(-80*time.Minute),
		40*time.Minute, 10*time.Minute)
	child := spawnHTTPProfiledSubagentForTest(t, ctx, store, launch, "usage-series-machines-child")
	seedHTTPMachineUsageForAgent(t, ctx, pool, machinePool, child, hourStart.Add(-50*time.Minute), 20*time.Minute,
		5*time.Minute)
	poolID := testPublicID(t, publicid.KindMachinePool, machinePool.ID)
	profileID := testPublicID(t, publicid.KindAgentProfile, launch.Agent.AgentProfileID)
	machines := expectedUsage{cost: "0", awakeMs: 45 * 60_000, asleepMs: 15 * 60_000}
	hourly := func(metric, groupBy string) url.Values {
		return url.Values{
			"timezone": {zone}, "metric": {metric}, "group_by": {groupBy}, "interval": {"hour"},
			"since": {hourStart.Add(-23 * time.Hour).Format(time.RFC3339)},
			"until": {hourStart.Add(time.Hour).Format(time.RFC3339)},
		}
	}
	get := func(query url.Values, status int) map[string]any {
		t.Helper()
		path := "/api/v1/orgs/" + project.OrgID + "/machine-usage/timeseries?" + query.Encode()
		return requestJSONWithHeaders(t, handler, http.MethodGet, path, "", "",
			status, authHeaders(project.AdminToken))
	}
	seriesValues := func(series map[string]any) []any {
		t.Helper()
		return testutil.RequireType[[]any](t, series["values"])[20:]
	}

	awake := get(hourly("sum_machine_awake_ms", "machine_pool"), http.StatusOK)
	assertMachineUsageTotals(t, "totals", overviewUsageObject(t, awake, "totals"), machines)
	require.NotContains(t, awake, "active_agents")
	modelPath := orgUsageTimeseriesPath(project.OrgID, url.Values{
		"interval": {"hour"}, "group_by": {"model"}, "until": {hourStart.Add(time.Hour).Format(time.RFC3339)},
	})
	tokens := requestJSONWithHeaders(t, handler, http.MethodGet, modelPath, "", "", http.StatusOK,
		authHeaders(project.AdminToken))
	require.Empty(t, tokens["series"])
	require.Len(t, tokens["bucket_starts"], 1)
	require.NotContains(t, overviewUsageObject(t, tokens, "totals"), "machines")
	ungrouped := hourly("sum_machine_awake_ms", "machine_pool")
	ungrouped.Del("group_by")
	ungrouped.Del("since")
	ungrouped.Del("metric")
	first := get(ungrouped, http.StatusOK)
	require.Equal(t, awake["totals"], first["totals"])
	require.Equal(t, "sum_machine_awake_ms", first["metric"])
	require.Len(t, first["bucket_starts"], 3)
	require.Len(t, first["series"], 1)
	pools := testutil.RequireType[[]any](t, awake["series"])
	require.Len(t, pools, 1, "machine pool series")
	poolSeries := testutil.RequireType[map[string]any](t, pools[0])
	require.Equal(t, []any{"machine_pool", poolID, "Usage Pool", float64(45 * 60_000)},
		[]any{poolSeries["kind"], poolSeries["id"], poolSeries["name"], poolSeries["total"]})
	require.Equal(t, []any{0.0, float64(10 * 60_000), float64(35 * 60_000), 0.0}, seriesValues(poolSeries),
		"awake time lands in the hours it was spent")

	asleep := get(hourly("sum_machine_asleep_ms", "profile"), http.StatusOK)
	profiles := testutil.RequireType[[]any](t, asleep["series"])
	require.Len(t, profiles, 1, "a subagent's machine time counts toward its top-level agent's profile")
	profileSeries := testutil.RequireType[map[string]any](t, profiles[0])
	require.Equal(t, []any{"profile", profileID, float64(15 * 60_000)},
		[]any{profileSeries["kind"], profileSeries["id"], profileSeries["total"]})
	require.Equal(t, []any{0.0, float64(10 * 60_000), float64(5 * 60_000), 0.0}, seriesValues(profileSeries))

	checkProfileFilter := func() {
		t.Helper()
		query := hourly("sum_machine_awake_ms", "profile")
		query.Set("agent_profile_ids", profileID)
		query.Set("include_subagents", "false")
		parentOnly := get(query, http.StatusOK)
		assertMachineUsageTotals(t, "parent only", overviewUsageObject(t, parentOnly, "totals"),
			expectedUsage{cost: "0", awakeMs: 30 * 60_000, asleepMs: 10 * 60_000})
		query.Set("include_subagents", "true")
		family := get(query, http.StatusOK)
		assertMachineUsageTotals(t, "with subagents", overviewUsageObject(t, family, "totals"), machines)
		query.Set("agent_profile_ids", testPublicID(t, publicid.KindAgentProfile, child.AgentProfileID))
		childOnly := get(query, http.StatusOK)
		assertMachineUsageTotals(t, "child profile", overviewUsageObject(t, childOnly, "totals"), expectedUsage{cost: "0"})
		require.Empty(t, childOnly["series"])
	}
	checkProfileFilter()
	merged, err := store.Execution().MergeHourlyMachineUsage(ctx, 10_000)
	require.NoError(t, err)
	require.Equal(t, int64(5), merged)
	require.Equal(t, awake, get(hourly("sum_machine_awake_ms", "machine_pool"), http.StatusOK),
		"merging leaves the series unchanged")
	require.Equal(t, asleep, get(hourly("sum_machine_asleep_ms", "profile"), http.StatusOK),
		"merging leaves the profile series unchanged")
	checkProfileFilter()

	get(hourly("sum_machine_awake_ms", "model"), http.StatusBadRequest)
	get(hourly("sum_tokens", "machine_pool"), http.StatusBadRequest)
	for _, query := range []url.Values{hourly("sum_tokens", "machine_pool"), hourly("sum_machine_awake_ms", "profile")} {
		requestJSONWithHeaders(t, handler, http.MethodGet, orgUsageTimeseriesPath(project.OrgID, query),
			"", "", http.StatusBadRequest, authHeaders(project.AdminToken))
	}
}

func TestUsageWindowsMustFallOnUTCHours(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	handler := newIntegrationServer(pool)
	store := integrationStoreForHandler(t, handler)
	project := bootstrapPublicHTTPProject(t, handler, "usage-utc-hours")
	agent := createHTTPRuntimeAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		"usage-utc-hours")
	recordHTTPModelUsageForAgent(t, ctx, store, project.OrgUUID, project.ProjectUUID, project.AdminUserUUID,
		agent.Agent, modeltest.UncachedUsage(10, 5), "0.5")
	admin := authHeaders(project.AdminToken)
	var hour time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT date_trunc('hour', created_at, 'UTC') FROM model_call_contexts
WHERE agent_id = $1`, agent.Agent.ID).Scan(&hour))
	hour = hour.UTC()
	window := func(since, until time.Time) url.Values {
		return url.Values{"since": {since.Format(time.RFC3339)}, "until": {until.Format(time.RFC3339)}}
	}
	for _, path := range []string{"/api/v1/orgs/" + project.OrgID + "/usage", project.ProjectPath + "/usage"} {
		report := requestJSONWithHeaders(t, handler, http.MethodGet, path+"?"+window(hour, hour.Add(time.Hour)).Encode(),
			"", "", http.StatusOK, admin)
		require.Equal(t, float64(1), overviewUsageObject(t, report, "totals")["model_calls"], path)
		for _, query := range []url.Values{
			window(hour.Add(30*time.Minute), hour.Add(2*time.Hour)),
			window(hour, hour.Add(90*time.Minute)),
		} {
			requestJSONWithHeaders(t, handler, http.MethodGet, path+"?"+query.Encode(), "", "", http.StatusBadRequest,
				admin)
		}
	}
	requestJSONWithHeaders(t, handler, http.MethodGet, project.ProjectPath+"/agent-profiles?"+url.Values{
		"include_stats": {"true"}, "stats_since": {hour.Add(time.Minute).Format(time.RFC3339)},
	}.Encode(), "", "", http.StatusBadRequest, admin)
	merged, err := store.Identity().MergeHourlyModelCosts(ctx, 10_000)
	require.NoError(t, err)
	require.Equal(t, int64(1), merged)
	hourly := url.Values{"since": {hour.Format(time.RFC3339)}, "interval": {"hour"}}
	before := time.Now()
	defaulted := requestJSONWithHeaders(t, handler, http.MethodGet, orgUsageTimeseriesPath(project.OrgID, hourly),
		"", "", http.StatusOK, admin)
	after := time.Now()
	require.Equal(t, float64(1), overviewUsageObject(t, defaulted, "totals")["model_calls"])
	until := parseOverviewUsageTime(t, defaulted["until"])
	require.True(t, until.Equal(before.Truncate(time.Hour).Add(time.Hour)) ||
		until.Equal(after.Truncate(time.Hour).Add(time.Hour)), "the default until ends the current UTC hour: %v", until)
	hourly.Set("until", until.Format(time.RFC3339))
	passedBack := requestJSONWithHeaders(t, handler, http.MethodGet, orgUsageTimeseriesPath(project.OrgID, hourly),
		"", "", http.StatusOK, admin)
	require.Equal(t, defaulted["totals"], passedBack["totals"], "the returned until can be passed back")
	for _, test := range []struct {
		timezone, interval string
		status             int
	}{
		{"America/New_York", "day", http.StatusOK},
		{"Etc/GMT-1", "hour", http.StatusOK},
		{"Asia/Kolkata", "day", http.StatusBadRequest},
		{"Asia/Kolkata", "hour", http.StatusBadRequest},
	} {
		query := window(hour.Add(-48*time.Hour), hour.Add(time.Hour))
		query.Set("timezone", test.timezone)
		query.Set("interval", test.interval)
		series := requestJSONWithHeaders(t, handler, http.MethodGet, orgUsageTimeseriesPath(project.OrgID, query),
			"", "", test.status, admin)
		if test.status == http.StatusOK {
			require.Equal(t, float64(1), overviewUsageObject(t, series, "totals")["model_calls"],
				"%s %s", test.timezone, test.interval)
		}
	}
	for until, status := range map[string]int{
		"2026-04-04T14:00:00Z": http.StatusOK,
		"2026-04-04T17:00:00Z": http.StatusBadRequest,
	} {
		query := url.Values{"since": {"2026-04-04T11:00:00Z"}, "until": {until},
			"timezone": {"Australia/Lord_Howe"}, "interval": {"hour"}}
		requestJSONWithHeaders(t, handler, http.MethodGet, orgUsageTimeseriesPath(project.OrgID, query), "", "",
			status, admin)
	}
}

func orgUsageTimeseriesPath(orgID string, query url.Values) string {
	return "/api/v1/orgs/" + orgID + "/usage/timeseries?" + query.Encode()
}

func overviewNoonTimezone(now time.Time) string {
	offset := 12 - now.UTC().Hour()
	switch {
	case offset > 0:
		return fmt.Sprintf("Etc/GMT-%d", offset)
	case offset < 0:
		return fmt.Sprintf("Etc/GMT+%d", -offset)
	default:
		return "Etc/GMT"
	}
}

type usageSeriesExpectation struct {
	kind, id, name string
	total          float64
}

func assertUsageSeries(t *testing.T, raw any, want []usageSeriesExpectation) {
	t.Helper()
	series := testutil.RequireType[[]any](t, raw)
	require.Len(t, series, len(want), "series")
	for index, expected := range want {
		item := testutil.RequireType[map[string]any](t, series[index])
		id, hasID := item["id"]
		name, hasName := item["name"]
		if item["kind"] != expected.kind ||
			expected.id == "" && (hasID || hasName) ||
			expected.id != "" && (id != expected.id || name != expected.name) {
			t.Fatalf("series[%d] = %+v, want %+v", index, item, expected)
		}
		values := testutil.RequireType[[]any](t, item["values"])
		assertUsageSeriesValues(t, item, len(values), expected.total)
	}
}

// assertUsageSeriesValues checks a series has buckets values that are zero
// except the last, which holds all of total.
func assertUsageSeriesValues(t *testing.T, item map[string]any, buckets int, total float64) {
	t.Helper()
	values := testutil.RequireType[[]any](t, item["values"])
	if len(values) != buckets || item["total"] != total {
		t.Fatalf("series %+v, want %d buckets totalling %v", item, buckets, total)
	}
	for index, raw := range values {
		want := 0.0
		if index == len(values)-1 {
			want = total
		}
		if raw != want {
			t.Fatalf("series values[%d] = %v, want %v (series %+v)", index, raw, want, item)
		}
	}
}

func expectedTokens(usage expectedUsage) float64 {
	return float64(usage.input + usage.output)
}

func assertOverviewActiveAgents(t *testing.T, timeseries map[string]any, want float64) {
	t.Helper()
	require.Equal(t, want, testutil.RequireType[float64](t, timeseries["active_agents"]), "active_agents")
}

func overviewUsageObject(t *testing.T, body map[string]any, field string) map[string]any {
	t.Helper()
	return testutil.RequireType[map[string]any](t, body[field])
}

func parseOverviewUsageTime(t *testing.T, raw any) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339Nano, testutil.RequireType[string](t, raw))
	require.NoError(t, err, "parse bucket start")
	return parsed
}

func addExpectedUsage(left, right expectedUsage) expectedUsage {
	cost := left.cost
	switch {
	case cost == "" || cost == "0":
		cost = right.cost
	case right.cost != "" && right.cost != "0":
		summed, _ := modelenvelope.SumProviderReportedCostUSD(cost, right.cost)
		cost = string(summed)
	}
	return expectedUsage{
		modelCalls: left.modelCalls + right.modelCalls,
		withCost:   left.withCost + right.withCost,
		cost:       cost,
		input:      left.input + right.input,
		uncached:   left.uncached + right.uncached,
		cacheRead:  left.cacheRead + right.cacheRead,
		cacheWrite: left.cacheWrite + right.cacheWrite,
		output:     left.output + right.output,
		reasoning:  left.reasoning + right.reasoning,
		awakeMs:    left.awakeMs + right.awakeMs,
		asleepMs:   left.asleepMs + right.asleepMs,
	}
}
