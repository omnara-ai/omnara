package metrics

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProgramToolCallMetrics(t *testing.T) {
	set := New()
	running, pending := 0, 0
	recorder := NewProgramToolCallRecorder(set, ProgramToolCallGauges{
		Capacity: 64, Running: func() int { return running },
		PendingLimit: 1024, Pending: func() int { return pending },
	})
	body := scrapeMetrics(t, set)
	require.Contains(t, body, "omnara_program_tool_call_run_capacity 64\n")
	require.Contains(t, body, "omnara_program_tool_call_pending_offer_limit 1024\n")
	require.Contains(t, body, "omnara_program_tool_call_running_runs 0\n")
	require.Contains(t, body, "omnara_program_tool_call_waiting_runs 0\n")

	running, pending = 3, 7
	recorder.RecordOffer("web_fetch", "created")
	recorder.RecordOffer("mcp", "server_limit")
	recorder.StartWaiting()
	recorder.StartWaiting()
	body = scrapeMetrics(t, set)
	require.Contains(t, body, "omnara_program_tool_call_running_runs 3\n")
	require.Contains(t, body, "omnara_program_tool_call_pending_offers 7\n")
	require.Contains(t, body, "omnara_program_tool_call_waiting_runs 2\n")

	recorder.RecordStartDelay(2 * time.Second)
	recorder.StopWaiting()
	recorder.RecordExecution("web_fetch", "built_in", "execute", "succeeded", 3*time.Second)
	recorder.RecordExecution("mcp", "mcp", "authorize", "awaiting_approval", time.Second)
	recorder.RecordCallCompleted("built_in", "succeeded", 10*time.Second)
	body = scrapeMetrics(t, set)
	require.Contains(t, body, "omnara_program_tool_call_waiting_runs 0\n")
	require.Contains(t, body, `omnara_program_tool_call_offers_total{result="created",tool="web_fetch"} 1`+"\n")
	require.Contains(t, body, `omnara_program_tool_call_offers_total{result="server_limit",tool="mcp"} 1`+"\n")
	require.Contains(t, body, "omnara_program_tool_call_start_delay_seconds_count 1\n")
	require.Contains(t, body, "omnara_program_tool_call_start_delay_seconds_sum 2\n")
	require.Contains(t, body,
		`omnara_program_tool_call_executions_total{phase="execute",result="succeeded",tool="web_fetch"} 1`+"\n")
	require.Contains(t, body,
		`omnara_program_tool_call_executions_total{phase="authorize",result="awaiting_approval",tool="mcp"} 1`+"\n")
	require.Contains(t, body,
		`omnara_program_tool_call_execution_duration_seconds_sum{phase="execute",tool_type="built_in"} 3`+"\n")
	require.Contains(t, body,
		`omnara_program_tool_call_call_duration_seconds_sum{outcome="succeeded",tool_type="built_in"} 10`+"\n")
}

func TestProgramToolCallRecorderNilIsNoop(t *testing.T) {
	var recorder *ProgramToolCallRecorder
	recorder.RecordOffer("web_fetch", "created")
	recorder.StartWaiting()
	recorder.RecordStartDelay(time.Second)
	recorder.StopWaiting()
	recorder.RecordExecution("web_fetch", "built_in", "execute", "succeeded", time.Second)
	recorder.RecordCallCompleted("built_in", "succeeded", time.Second)
}
