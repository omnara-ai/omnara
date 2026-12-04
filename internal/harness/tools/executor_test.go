package tools

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

func TestToolCallMatchesPreservesJSONNumberIdentity(t *testing.T) {
	t.Parallel()
	require.True(t, toolCallMatches(
		executionstore.ToolCallRecord{Name: "test", Input: json.RawMessage(`{"value":9007199254740993}`)},
		model.ToolCall{Name: "test", Input: json.RawMessage(`{"value": 9007199254740993}`)},
	), "equivalent large integers did not match")
	require.False(t, toolCallMatches(
		executionstore.ToolCallRecord{Name: "test", Input: json.RawMessage(`{"value":9007199254740992}`)},
		model.ToolCall{Name: "test", Input: json.RawMessage(`{"value":9007199254740993}`)},
	), "distinct large integers matched")
}

func TestMachineUnavailableToolResultGuidesKnownResolutionFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		cause     error
		errorCode string
		message   string
	}{
		{
			name:      "no executable machine",
			cause:     ErrNoActiveAgentMachineBinding,
			errorCode: ErrNoActiveAgentMachineBinding.Error(),
			message:   "no executable machine is available",
		},
		{
			name:      "selection required",
			cause:     ErrMachineSelectionRequired,
			errorCode: ErrMachineSelectionRequired.Error(),
			message:   "machine_id is required when multiple machines are available",
		},
		{
			name:      "ref unavailable",
			cause:     ErrMachineIDUnavailable,
			errorCode: ErrMachineIDUnavailable.Error(),
			message: "machine_id is unavailable; " +
				"it may be provisioning, offline, failed, deleted, or not attached to this agent",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			result, err := machineUnavailableToolResult(test.cause)
			require.NoError(t, err, "machine unavailable result")
			body := unitStructuredResultBody(t, result.Content)
			if body["error_code"] != test.errorCode || body["error"] != test.message ||
				body["next_action"] != toolcatalog.ToolNameListMachines {
				t.Fatalf("machine unavailable result = %+v", body)
			}
		})
	}
}

func TestMachineUnavailableToolResultDoesNotGuideUnexpectedFailures(t *testing.T) {
	t.Parallel()
	cause := errors.New("database unavailable")
	result, err := machineUnavailableToolResult(cause)
	require.NoError(t, err, "machine unavailable result")
	body := unitStructuredResultBody(t, result.Content)
	if body["error_code"] != cause.Error() || body["error"] != cause.Error() {
		t.Fatalf("unexpected machine failure result = %+v", body)
	}
	_, ok := body["next_action"]
	require.False(t, ok, "unexpected machine failure includes next_action: %+v", body)
}

func unitStructuredResultBody(t *testing.T, content toolResultContent) map[string]any {
	t.Helper()
	require.Len(t, content.parts, 1, "unexpected result parts")
	part, ok := content.parts[0].(toolResultStructuredPart)
	if !ok {
		t.Fatalf("unexpected result part: %T", content.parts[0])
	}
	var body map[string]any
	require.NoError(t, json.Unmarshal(part.value, &body), "decode structured result")
	return body
}
