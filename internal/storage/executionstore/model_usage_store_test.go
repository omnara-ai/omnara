package executionstore

import (
	"testing"

	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/stretchr/testify/require"
)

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
