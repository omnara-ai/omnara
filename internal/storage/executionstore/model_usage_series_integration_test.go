//go:build integration

package executionstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestModelUsageSeriesLeavesOutCallsBeforeItsFirstBucket(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture, _, claim := newStartedNormalModelCallTestFixture(t, ctx, "series_first_bucket")
	recordGeneration(t, ctx, fixture, claim.Context.ID, "gen-1")
	cancelAgent(t, ctx, fixture)
	_, err := fixture.Store.Execution().RecordRecoveredModelCallUsage(ctx,
		executionstore.RecordRecoveredModelCallUsageInput{
			ProjectID: testProjectID, AgentID: fixture.AgentID, ModelCallContextID: claim.Context.ID,
			ProviderResponseID: "gen-1", ProviderReportedCostUSD: "0.5",
			Usage: modelenvelope.Usage{InputTokens: 10, UncachedInputTokens: 10, OutputTokens: 5},
		})
	require.NoError(t, err)
	var hour time.Time
	require.NoError(t, fixture.Store.pool.QueryRow(ctx,
		`SELECT date_trunc('hour', created_at, 'UTC') FROM model_call_contexts WHERE id = $1`,
		claim.Context.ID).Scan(&hour))
	filter := executionstore.ModelUsageSeriesFilter{OrgID: testOrgID, AllProjects: true, Until: hour.Add(2 * time.Hour)}
	for start, calls := range map[time.Time]int64{hour: 1, hour.Add(time.Hour): 0} {
		series, err := fixture.Store.Execution().SumModelUsageSeries(ctx, filter, []time.Time{start})
		require.NoError(t, err, "a call before the first bucket")
		require.Equal(t, calls, series.Totals.ModelCalls, "%s", start)
	}
}
