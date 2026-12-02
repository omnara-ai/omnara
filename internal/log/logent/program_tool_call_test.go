package logent

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	log "github.com/omnara-ai/omnara/observability/wideevent"
)

func TestProgramToolCallOffer(t *testing.T) {
	orgID, machineID, projectID, agentID, toolCallID := testID(1), testID(2), testID(3), testID(4), testID(5)
	for _, tc := range []struct {
		result string
		ref    executionstore.ProgramToolCallRef
		err    error
		level  string
	}{
		{result: "created", level: "debug",
			ref: executionstore.ProgramToolCallRef{ProjectID: projectID, AgentID: agentID, ToolCallID: toolCallID}},
		{result: "not_callable", level: "info", err: errors.New(`tool "x" cannot be called from commands`)},
		{result: "server_limit", level: "warn"},
		{result: "storage_error", level: "error", err: errors.New("db down")},
	} {
		t.Run(tc.result, func(t *testing.T) {
			var buf bytes.Buffer
			ctx := log.WithLogger(context.Background(), testLoggerAtLevel(&buf, -4))
			ProgramToolCallOffer(ctx, orgID, machineID, "prc_1", "web_fetch", tc.result, tc.ref, tc.err)
			record := oneRecord(t, &buf)
			require.Equal(t, "program_tool_call.offer", record["event.name"])
			require.Equal(t, tc.level, record["level"])
			require.Equal(t, tc.result, record["program_tool_call.result"])
			require.Equal(t, "web_fetch", record["tool_call.name"])
			require.Equal(t, "program", record["tool_call.caller"])
			require.Equal(t, orgID.String(), record["org.id"])
			require.Equal(t, machineID.String(), record["machine.id"])
			require.Equal(t, "prc_1", record["process.id"])
			if tc.ref.ToolCallID != [16]byte{} {
				require.Equal(t, toolCallID.String(), record["tool_call.id"])
				require.Equal(t, agentID.String(), record["agent.id"])
			} else {
				require.NotContains(t, record, "tool_call.id")
			}
			if tc.err != nil {
				require.Equal(t, tc.err.Error(), record["error.message"])
			}
			require.NotContains(t, record, "tool_call.input")
		})
	}
}

func TestProgramToolCallExecution(t *testing.T) {
	created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	completed := created.Add(4 * time.Second)
	claim := executionstore.ProgramToolCallClaim{ProgramToolCallRecord: executionstore.ProgramToolCallRecord{
		ToolCallRecord: executionstore.ToolCallRecord{
			ID: testID(1), ProjectID: testID(2), AgentID: testID(3), Name: "web_fetch", Type: "built_in",
			Input: []byte(`{"url":"https://secret.example"}`), CreatedAt: created, ParentToolCallID: testID(4),
		},
		ProcessID: testID(5), ClaimID: testID(6),
	}}

	var buf bytes.Buffer
	ctx, event := ProgramToolCallExecution(log.WithLogger(context.Background(), testLogger(&buf)), claim,
		"execute", 1500*time.Millisecond)
	record := claim.ToolCallRecord
	record.State, record.Outcome, record.CompletedAt = executionstore.ToolCallStateCompleted,
		executionstore.ToolResultOutcomeFailed, &completed
	ProgramToolCallExecutionResult(ctx, "outcome_unknown", record, "outcome_unknown", nil)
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
	require.Equal(t, "completed", got["tool_call.state"])
	require.Equal(t, "failed", got["tool_call.outcome"])
	require.Equal(t, "outcome_unknown", got["tool_call.error_code"])
	require.InDelta(t, 4.0, got["program_tool_call.call_duration_seconds"], 1e-9)
	require.NotContains(t, buf.String(), "secret.example")
}
