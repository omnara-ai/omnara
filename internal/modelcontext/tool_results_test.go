package modelcontext

import (
	"encoding/json"
	"testing"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestModelToolResultContentPartsAlwaysLeadWithOutcome(t *testing.T) {
	for _, outcome := range []executionstore.ToolResultOutcome{
		executionstore.ToolResultOutcomeSucceeded,
		executionstore.ToolResultOutcomeFailed,
		executionstore.ToolResultOutcomeDenied,
		executionstore.ToolResultOutcomeCanceled,
	} {
		t.Run(string(outcome), func(t *testing.T) {
			parts, err := modelToolResultContentParts(outcome,
				json.RawMessage(`[{"type":"text","text":"domain result"}]`))
			require.NoError(t, err, "project tool result")
			var projected []struct {
				Type  string `json:"type"`
				Text  string `json:"text"`
				Value struct {
					Outcome executionstore.ToolResultOutcome `json:"outcome"`
				} `json:"value"`
			}
			require.NoError(t, json.Unmarshal(parts, &projected), "decode projected parts")
			require.Len(t, projected, 2, "projected parts = %s", parts)
			require.Equal(t, "structured_data", projected[0].Type, "projected parts = %s", parts)
			require.Equal(t, outcome, projected[0].Value.Outcome, "projected parts = %s", parts)
			require.Equal(t, "text", projected[1].Type, "projected parts = %s", parts)
			require.Equal(t, "domain result", projected[1].Text, "projected parts = %s", parts)
		})
	}
}

func TestModelToolResultContentPartsRejectsMissingOutcome(t *testing.T) {
	_, err := modelToolResultContentParts("", json.RawMessage(`[]`))
	require.Error(t, err, "missing terminal outcome was accepted")
}

func TestModelToolResultContentPartsNeedsNoDomainContent(t *testing.T) {
	parts, err := modelToolResultContentParts(executionstore.ToolResultOutcomeDenied, json.RawMessage(`[]`))
	require.NoError(t, err, "project outcome-only tool result")
	require.Equal(t, `[{"type":"structured_data","value":{"outcome":"denied"}}]`, string(parts), "outcome-only parts = %s",
		parts)
}
