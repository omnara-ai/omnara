package httpapi

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
)

func TestProgramToolLogNameLeavesOutUnresolvedNames(t *testing.T) {
	require.Equal(t, toolcatalog.ToolNameWebFetch, programToolLogName(toolcatalog.ToolNameWebFetch, false))
	mcpName := toolcatalog.MCPRuntimeToolName("acme", "search")
	require.Equal(t, mcpName, programToolLogName(mcpName, true), "the agent's configuration resolved it")
	require.Empty(t, programToolLogName(mcpName, false))
	require.Empty(t, programToolLogName("sk-live.secret:token", false))
	require.Empty(t, programToolLogName("other", false), "a metric bucket's name isn't a tool's")
}

func TestProgramToolMetricNameKeepsLabelsBounded(t *testing.T) {
	for name, want := range map[string]string{
		toolcatalog.ToolNameWebFetch:                             toolcatalog.ToolNameWebFetch,
		toolcatalog.MCPRuntimeToolName("acme", "search"):         "mcp",
		toolcatalog.IntegrationToolName("slack", "post_message"): "integration",
		"customer_lookup": "other",
		"":                "other",
	} {
		require.Equal(t, want, programToolMetricName(name), name)
	}
}

func TestProgramToolExecutionResult(t *testing.T) {
	failure := errors.New("boom")
	for _, tc := range []struct {
		name        string
		committed   string
		ok          bool
		failure     error
		lost        bool
		interrupted bool
		want        string
	}{
		{name: "completed", committed: "succeeded", ok: true, want: "succeeded"},
		{name: "awaiting approval", committed: tools.ProgramPhaseAwaitingApproval, ok: true,
			want: "awaiting_approval"},
		{name: "committed before its claim was lost", committed: "failed", ok: true, lost: true, interrupted: true,
			want: "failed"},
		{name: "omnara failure", committed: "failed", ok: true, failure: failure, want: "error"},
		{name: "claim lost", lost: true, interrupted: true, want: "claim_lost"},
		{name: "shutdown", interrupted: true, want: "interrupted"},
		{name: "nothing committed", want: "unchanged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want,
				programToolExecutionResult(tc.committed, tc.ok, tc.failure, tc.lost, tc.interrupted))
		})
	}
}

func TestProgramToolAuthorityLost(t *testing.T) {
	require.True(t, programToolAuthorityLost(fmt.Errorf("%w: %w", storeerr.ErrRuntimeLockInactive,
		storeerr.ErrProgramToolCallClaimLost)))
	require.True(t, programToolAuthorityLost(storeerr.ErrProcessTerminal))
	require.False(t, programToolAuthorityLost(context.Canceled))
	require.False(t, programToolAuthorityLost(errors.New("boom")))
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
