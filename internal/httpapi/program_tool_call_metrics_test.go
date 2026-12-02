package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

func TestProgramToolMetricNameKeepsLabelsBounded(t *testing.T) {
	for name, want := range map[string]string{
		toolcatalog.ToolNameWebFetch:                             toolcatalog.ToolNameWebFetch,
		toolcatalog.MCPRuntimeToolName("acme", "search"):         "mcp",
		toolcatalog.IntegrationToolName("slack", "post_message"): "integration",
		"customer_lookup":                                        "other",
		"":                                                       "other",
	} {
		require.Equal(t, want, programToolMetricName(name), name)
	}
}

func TestProgramToolExecutionResult(t *testing.T) {
	failure := func(code string) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`[{"type":"structured_data","value":{"error_code":%q,"error":"x"}}]`, code))
	}
	completed := executionstore.ToolCallStateCompleted
	for _, tc := range []struct {
		name   string
		record executionstore.ToolCallRecord
		result string
		code   string
	}{
		{"succeeded", executionstore.ToolCallRecord{State: completed,
			Outcome: executionstore.ToolResultOutcomeSucceeded}, "succeeded", ""},
		{"tool error", executionstore.ToolCallRecord{State: completed, Outcome: executionstore.ToolResultOutcomeFailed,
			ResultContentParts: failure("mcp_connection_failed")}, "failed", "mcp_connection_failed"},
		{"timeout", executionstore.ToolCallRecord{State: completed, Outcome: executionstore.ToolResultOutcomeFailed,
			ResultContentParts: failure("outcome_unknown")}, "outcome_unknown", "outcome_unknown"},
		{"unbounded code dropped", executionstore.ToolCallRecord{State: completed,
			Outcome: executionstore.ToolResultOutcomeFailed, ResultContentParts: failure("Not A Code")}, "failed", ""},
		{"text failure", executionstore.ToolCallRecord{State: completed, Outcome: executionstore.ToolResultOutcomeFailed,
			ResultContentParts: json.RawMessage(`[{"type":"text","text":"boom"}]`)}, "failed", ""},
		{"denied", executionstore.ToolCallRecord{State: completed,
			Outcome: executionstore.ToolResultOutcomeDenied}, "denied", ""},
		{"awaiting approval", executionstore.ToolCallRecord{
			State: executionstore.ToolCallStateAwaitingPermission}, "awaiting_approval", ""},
		{"custom awaiting result", executionstore.ToolCallRecord{State: executionstore.ToolCallStateReady,
			Type: toolcatalog.ToolTypeCustom}, "awaiting_result", ""},
		{"requeued", executionstore.ToolCallRecord{State: executionstore.ToolCallStateReady,
			Type: toolcatalog.ToolTypeBuiltIn}, "requeued", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, code := programToolExecutionResult(tc.record)
			require.Equal(t, tc.result, result)
			require.Equal(t, tc.code, code)
		})
	}
}

func TestClassifyProgramToolCallErrorReasons(t *testing.T) {
	for _, tc := range []struct {
		err    error
		reason string
		known  bool
	}{
		{rejectToolCall("not_callable", "tool_call_unavailable", "no"), "not_callable", true},
		{programMCPNotReady(nil), "mcp_not_ready", true},
		{errProgramToolCallsUnavailable, "disabled", true},
		{errDaemonRuntimeNotOnline, "daemon_offline", true},
		{storeerr.ErrProcessTerminal, "process_unavailable", true},
		{storeerr.ErrIdempotencyConflict, "idempotency_conflict", true},
		{storeerr.ErrProgramToolCallLimitReached, "agent_limit", true},
		{context.Canceled, "canceled", false},
		{errors.New("connection reset"), "storage_error", false},
	} {
		rejection, known := classifyProgramToolCallError(tc.err)
		require.Equal(t, tc.reason, rejection.reason, tc.err.Error())
		require.Equal(t, tc.known, known, tc.err.Error())
	}
}
