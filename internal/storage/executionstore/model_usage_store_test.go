package executionstore

import (
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/stretchr/testify/require"
)

func TestOrgUsageRequiresExplicitProjectScope(t *testing.T) {
	store := &Store{}
	input := UsageReportFilter{OrgID: uuid.New()}
	records, err := store.SumModelUsage(t.Context(), input)
	require.NoError(t, err)
	require.Empty(t, records)
	report, err := store.SumMachineUsage(t.Context(), input, true)
	require.NoError(t, err)
	require.Empty(t, report)

	input.ExcludeProjectIDs = []uuid.UUID{uuid.New()}
	_, err = store.SumModelUsage(t.Context(), input)
	require.Error(t, err)

	input = UsageReportFilter{OrgID: input.OrgID, AllProjects: true, ProjectIDs: []uuid.UUID{uuid.New()}}
	_, err = store.SumModelUsage(t.Context(), input)
	require.Error(t, err)
}

func TestAgentUsageRequiresOrgForNonemptyScope(t *testing.T) {
	store := &Store{}
	projects := []uuid.UUID{uuid.New()}
	profiles := AgentProfileStatsInput{AgentProfileIDs: []uuid.UUID{uuid.New()}}
	agents := AgentUsageTotalsInput{AgentIDs: []uuid.UUID{uuid.New()}}
	_, err := store.AgentProfileStats(t.Context(), profiles)
	require.NoError(t, err)
	_, err = store.AgentUsageTotals(t.Context(), agents)
	require.NoError(t, err)

	profiles.ProjectIDs, agents.ProjectIDs = projects, projects
	_, err = store.AgentProfileStats(t.Context(), profiles)
	require.ErrorContains(t, err, "org is required")
	_, err = store.AgentUsageTotals(t.Context(), agents)
	require.ErrorContains(t, err, "org is required")
}

func TestUsageTotalsExceedOneCallsRange(t *testing.T) {
	const largeTotal = "1999999999999999.999999999999998"
	reported, effective, ok := usageCosts(largeTotal, largeTotal)
	if !ok || reported != largeTotal || effective != largeTotal {
		t.Fatalf("usageCosts = %q, %q, %v; want %q", reported, effective, ok, largeTotal)
	}
	item := ModelUsageTotals{
		ProviderReportedCostUSD: modelenvelope.ProviderReportedCostUSD(largeTotal),
		EffectiveCostUSD:        modelenvelope.ProviderReportedCostUSD(largeTotal),
	}
	totals, err := SumModelUsageTotals([]ModelUsageRecord{{Totals: item}, {Totals: item}})
	require.NoError(t, err)
	const want = "3999999999999999.999999999999996"
	require.Equal(t, modelenvelope.ProviderReportedCostUSD(want), totals.ProviderReportedCostUSD, "totals")
	require.Equal(t, modelenvelope.ProviderReportedCostUSD(want), totals.EffectiveCostUSD, "totals")
}
