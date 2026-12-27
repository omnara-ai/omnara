package logent

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	log "github.com/omnara-ai/omnara/observability/wideevent"
)

func TestProgramToolCallOffer(t *testing.T) {
	orgID, machineID, projectID, agentID, toolCallID := testID(1), testID(2), testID(3), testID(4), testID(5)
	for _, tc := range []struct {
		result, code, name string
		ref                executionstore.ProgramToolCallRef
		level              string
	}{
		{result: "created", level: "debug", name: "web_fetch",
			ref: executionstore.ProgramToolCallRef{ProjectID: projectID, AgentID: agentID, ToolCallID: toolCallID}},
		{result: "not_callable", code: "tool_call_unavailable", level: "info", name: "web_fetch"},
		{result: "server_limit", code: "tool_call_limit_reached", level: "warn", name: "web_fetch"},
		{result: "storage_error", code: "storage_unavailable", level: "warn"},
	} {
		t.Run(tc.result, func(t *testing.T) {
			var buf bytes.Buffer
			ctx := log.WithLogger(context.Background(), testLoggerAtLevel(&buf, -4))
			ProgramToolCallOffer(ctx, ProgramToolCallOfferFields{OrgID: orgID, MachineID: machineID,
				ProcessID: "prc_1", Name: tc.name, NameBytes: 300_000, Result: tc.result, ErrorCode: tc.code,
				Ref: tc.ref})
			record := oneRecord(t, &buf)
			require.Equal(t, "program_tool_call.offer", record["event.name"])
			require.Equal(t, tc.level, record["level"])
			require.Equal(t, tc.result, record["program_tool_call.result"])
			require.Equal(t, "program", record["tool_call.caller"])
			require.Equal(t, orgID.String(), record["org.id"])
			require.Equal(t, machineID.String(), record["machine.id"])
			require.Equal(t, "prc_1", record["process.id"])
			require.NotContains(t, record, "error.message")
			if tc.name != "" {
				require.Equal(t, tc.name, record["tool_call.name"])
			} else {
				require.NotContains(t, record, "tool_call.name")
				require.InDelta(t, 300_000, record["tool_call.name_bytes"], 0)
			}
			if tc.code != "" {
				require.Equal(t, tc.code, record["program_tool_call.error_code"])
			}
			if tc.ref.ToolCallID != uuid.Nil {
				require.Equal(t, toolCallID.String(), record["tool_call.id"])
				require.Equal(t, agentID.String(), record["agent.id"])
			} else {
				require.NotContains(t, record, "tool_call.id")
			}
		})
	}
}

func TestProgramToolCallExecution(t *testing.T) {
	claim := executionstore.ProgramToolCallClaim{ProgramToolCallRecord: executionstore.ProgramToolCallRecord{
		ToolCallRecord: executionstore.ToolCallRecord{
			ID: testID(1), ProjectID: testID(2), AgentID: testID(3), Name: "web_fetch", Type: "built_in",
			Input:     []byte(`{"url":"https://secret.example"}`),
			CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), ParentToolCallID: testID(4),
		},
		ProcessID: testID(5), ClaimID: testID(6),
	}}

	var buf bytes.Buffer
	ctx, event := ProgramToolCallExecution(log.WithLogger(context.Background(), testLogger(&buf)), claim,
		"execute", 1500*time.Millisecond)
	ProgramToolCallExecutionResult(ctx, "outcome_unknown", nil)
	event.Done(ctx)

	got := oneRecord(t, &buf)
	require.Equal(t, "program_tool_call.execution", got["event.name"])
	require.Equal(t, "warn", got["level"])
	require.Equal(t, testID(1).String(), got["tool_call.id"])
	require.Equal(t, testID(3).String(), got["agent.id"])
	require.Equal(t, testID(4).String(), got["process.tool_call_id"])
	require.Equal(t, "web_fetch", got["tool_call.name"])
	require.Equal(t, "built_in", got["tool_call.type"])
	require.Equal(t, "program", got["tool_call.caller"])
	require.Equal(t, "execute", got["program_tool_call.phase"])
	require.InDelta(t, 1.5, got["program_tool_call.start_delay_seconds"], 1e-9)
	require.Equal(t, "outcome_unknown", got["program_tool_call.result"])
	require.NotContains(t, buf.String(), "secret.example")
}
