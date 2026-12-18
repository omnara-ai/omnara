package modelcontext

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/omnara-ai/omnara/internal/modelenvelope"
	"github.com/stretchr/testify/require"
)

func TestReasoningAccountingRejectsOverflow(t *testing.T) {
	for _, count := range []int{1, 2} {
		var items []any
		for range count {
			items = append(items, AccountedValue{Value: "reasoning", Tokens: math.MaxInt})
		}
		_, _, err := MarshalRequest(items)
		require.ErrorContains(t, err, "overflows")
	}
}

func TestReasoningAccountingPreservesUnknownUsage(t *testing.T) {
	for _, usage := range []modelenvelope.Usage{
		{}, {OutputTokens: modelenvelope.Reported(1), ReasoningTokens: modelenvelope.Reported(2)},
	} {
		require.Zero(t, ReplayOutput(usage))
	}
	tokens := ReplayOutput(modelenvelope.Usage{OutputTokens: modelenvelope.Reported(500)})
	require.Equal(t, 500, tokens)
	for _, value := range []any{"<opaque>&你好", json.RawMessage(`{"encrypted_content":"你好"}`)} {
		items := []any{"before", AccountedValue{Value: value, Tokens: tokens}, "after"}
		body, estimate, err := MarshalRequest(items)
		require.NoError(t, err)
		expected, err := json.Marshal([]any{"before", value, "after"})
		require.NoError(t, err)
		require.Equal(t, expected, []byte(body))
		require.Equal(t, 500+EstimateSerializedTextTokens([]byte(`["before","after"]`)), estimate)
	}
}

func TestAccountedValueOnWireAndInsideAnotherValue(t *testing.T) {
	items := map[string]any{
		"content": AccountedValue{Tokens: 120, Value: []any{
			AccountedValue{Value: "opaque", Tokens: math.MaxInt}, "你好",
		}},
		"other": "text",
	}
	body, estimate, err := MarshalRequest(items)
	require.NoError(t, err)
	plain, err := json.Marshal(items)
	require.NoError(t, err)
	require.Equal(t, plain, []byte(body))
	require.JSONEq(t, `{"content":["opaque","你好"],"other":"text"}`, string(body))
	require.Equal(t, 120+EstimateSerializedTextTokens([]byte(`{"content","other":"text"}`)), estimate)
}
