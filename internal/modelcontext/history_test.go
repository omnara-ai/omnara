package modelcontext

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/omnara-ai/omnara/internal/modelprotocol"
	"github.com/stretchr/testify/require"
)

func TestCanonicalHistoryUsesStoredContentOrder(t *testing.T) {
	history, err := CanonicalHistory(Bundle{
		Messages: []Message{{
			ID:                 "output",
			ModelCallContextID: "context",
			Role:               modelprotocol.RoleAssistant,
			Sequence:           20,
			Content: json.RawMessage(`[
				{"type":"text","text":"before"},
				{"type":"tool_call","tool_call_id":"tool-1"},
				{"type":"reasoning","text":"between"},
				{"type":"tool_call","tool_call_id":"tool-2"},
				{"type":"text","text":"after"}
			]`),
		}},
		ToolResults: []ToolResultRef{
			{ToolCallID: "tool-2", ModelCallContextID: "context", ProviderCallID: "call-2"},
			{ToolCallID: "tool-1", ModelCallContextID: "context", ProviderCallID: "call-1"},
		},
	})
	require.NoError(t, err, "canonical history")
	require.Len(t, history, 1, "history")
	require.Len(t, history[0].AssistantContent, 5, "history")
	got := make([]string, 0, len(history[0].AssistantContent))
	for _, entry := range history[0].AssistantContent {
		switch entry := entry.(type) {
		case AssistantToolCallEntry:
			got = append(got, entry.ToolCall.ProviderCallID)
		case AssistantBlockEntry:
			got = append(got, string(entry.Content))
		default:
			t.Fatalf("unexpected assistant content entry %T", entry)
		}
	}
	require.Equal(t,
		`{"type":"text","text":"before"}|call-1|{"type":"reasoning","text":"between"}|call-2|{"type":"text","text":"after"}`,
		strings.Join(got, "|"), "assistant content")
	require.Len(t, history[0].ToolResults, 2, "tool result order")
	require.Equal(t, "call-1", history[0].ToolResults[0].ProviderCallID, "tool result order")
	require.Equal(t, "call-2", history[0].ToolResults[1].ProviderCallID, "tool result order")
}

func TestCanonicalHistoryKeepsPriorTurnToolsBeforeLaterMessages(t *testing.T) {
	history, err := CanonicalHistory(Bundle{
		Messages: []Message{
			{
				ID:                 "prior-output",
				ModelCallContextID: "prior-context",
				Role:               modelprotocol.RoleAssistant,
				Sequence:           20,
				Content:            json.RawMessage(`[{"type":"tool_call","tool_call_id":"prior-tool"}]`),
			},
			{ID: "next-turn", Role: modelprotocol.RoleUser, Sequence: 50, Content: json.RawMessage(`[]`)},
		},
		ToolResults: []ToolResultRef{{
			ToolCallID:          "prior-tool",
			ModelCallContextID:  "prior-context",
			ProviderCallID:      "provider-call",
			SourceEventSequence: 20,
			ResultEventSequence: 30,
		}},
	})
	require.NoError(t, err, "canonical history")
	require.Len(t, history, 2, "prior tool exchange moved after next turn")
	require.Equal(t, int64(20), history[0].Sequence, "prior tool exchange moved after next turn")
	require.Len(t, history[0].ToolResults, 1, "prior tool exchange moved after next turn")
	require.Equal(t, "next-turn", history[1].Message.ID, "prior tool exchange moved after next turn")
}

func TestCanonicalHistoryRejectsToolResultWithoutSourceOutput(t *testing.T) {
	_, err := CanonicalHistory(Bundle{ToolResults: []ToolResultRef{{
		ToolCallID:         "tool",
		ModelCallContextID: "context",
		ProviderCallID:     "call",
	}}})
	require.Error(t, err, "tool result without its source output was accepted")
}

func TestCanonicalHistoryRejectsToolCallWithoutResult(t *testing.T) {
	_, err := CanonicalHistory(Bundle{Messages: []Message{{
		ID:                 "output",
		ModelCallContextID: "context",
		Role:               modelprotocol.RoleAssistant,
		Sequence:           1,
		Content:            json.RawMessage(`[{"type":"tool_call","tool_call_id":"tool"}]`),
	}}})
	require.Error(t, err, "tool call without a completed result was accepted")
}

func TestCanonicalHistoryRejectsMissingSequence(t *testing.T) {
	_, err := CanonicalHistory(Bundle{Messages: []Message{{
		ID:      "message",
		Role:    modelprotocol.RoleUser,
		Content: json.RawMessage(`[]`),
	}}})
	require.Error(t, err, "message without an event sequence was accepted")
}

func TestCanonicalHistoryRejectsProviderWireRole(t *testing.T) {
	_, err := CanonicalHistory(Bundle{Messages: []Message{{
		ID:       "message",
		Role:     modelprotocol.MessageRole("system"),
		Sequence: 1,
		Content:  json.RawMessage(`[{"type":"text","text":"wire-only role"}]`),
	}}})
	require.Error(t, err, "provider wire role error")
	require.Contains(t, err.Error(), "unsupported message role", "provider wire role error")
}
