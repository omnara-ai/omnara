//go:build integration

package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/observability/metrics"
	"github.com/stretchr/testify/require"
)

func TestDaemonSocketProgramToolCallMetrics(t *testing.T) {
	t.Parallel()
	set := metrics.New()
	f := newDaemonProgramToolCallFixture(t,
		func(*storage.Store) Option { return WithProgramToolCallMetrics(set) },
		func(*storage.Store) Option { return WithProgramToolCapacity(3) },
		func(*storage.Store) Option { return WithProgramToolPendingLimit(5) })
	f.acceptProcess(t)
	ctx := t.Context()
	socket := f.socket()
	offer := func(key, name string) daemonprotocol.ToolCallReport {
		t.Helper()
		offer := programToolOffer(f.process.ProcessID, key, name, `{}`)
		require.NoError(t, socket.handleToolCallOffer(ctx, daemonprotocol.Message{ToolCallOffer: &offer}))
		return nextToolCallReport(t, socket)
	}
	scrape := func() string {
		response := httptest.NewRecorder()
		set.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
		return response.Body.String()
	}

	listed := offer("listed", toolcatalog.ToolNameStorageList)
	require.Equal(t, daemonprotocol.ProgramToolCallStateCompleted, listed.State)
	require.NotEmpty(t, listed.Outcome)
	rejected := offer("unknown", "not_configured")
	require.Equal(t, daemonprotocol.ErrorCodeToolCallUnavailable, rejected.ErrorCode)
	socket.toolCallsDone.Wait()

	body := scrape()
	require.Contains(t, body, "omnara_program_tool_call_run_capacity 3\n")
	require.Contains(t, body, "omnara_program_tool_call_pending_offer_limit 5\n")
	require.Contains(t, body, "omnara_program_tool_call_pending_offers 0\n")
	require.Contains(t, body, `omnara_program_tool_call_offers_total{result="created",tool="storage_list"} 1`+"\n")
	require.Contains(t, body, `omnara_program_tool_call_offers_total{result="unknown_tool",tool="other"} 1`+"\n")
	require.NotContains(t, body, "not_configured", "configured tool names stay out of labels")
	require.Contains(t, body, "omnara_program_tool_call_start_delay_seconds_count 1\n")
	// The run records its execution, under the outcome the daemon was told, after saving it.
	require.Eventually(t, func() bool {
		return strings.Contains(scrape(), `omnara_program_tool_call_executions_total{phase="authorize",result="`+
			listed.Outcome+`",tool="storage_list"} 1`)
	}, 10*time.Second, 20*time.Millisecond, "%s", grepLines(scrape(), "executions_total"))
	body = scrape()
	require.Contains(t, body,
		`omnara_program_tool_call_call_duration_seconds_count{outcome="`+listed.Outcome+`",tool_type="built_in"} 1`+"\n")
	require.Contains(t, body,
		`omnara_program_tool_call_execution_duration_seconds_count{phase="authorize",tool_type="built_in"} 1`+"\n")
	require.Contains(t, body, "omnara_program_tool_call_waiting_runs 0\n")
}

func grepLines(body, substr string) string {
	var lines []string
	for line := range strings.SplitSeq(body, "\n") {
		if strings.Contains(line, substr) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}
