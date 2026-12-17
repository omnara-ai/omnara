//go:build integration

package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

// scriptedMCPExecutor reports MCP servers as the test sets them, as servers that are
// starting, cooling down after a failure, or misconfigured would be reported.
type scriptedMCPExecutor struct {
	tools.Executor
	mu       sync.Mutex
	unready  map[string]tools.ProgramMCPServerFailure
	err      error
	prepared []string
}

func (e *scriptedMCPExecutor) set(unready map[string]tools.ProgramMCPServerFailure, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.unready, e.err, e.prepared = unready, err, nil
}

func (e *scriptedMCPExecutor) preparedKeys() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.prepared...)
}

func (e *scriptedMCPExecutor) PrepareProgramMCPConnections(
	_ context.Context, _, _, _, _ uuid.UUID, serverKey string,
) (tools.ProgramMCPReadiness, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.prepared = append(e.prepared, serverKey)
	var readiness tools.ProgramMCPReadiness
	for key, failure := range e.unready {
		if serverKey == "" || key == serverKey {
			if readiness.Unready == nil {
				readiness.Unready = map[string]tools.ProgramMCPServerFailure{}
			}
			readiness.Unready[key] = failure
		}
	}
	return readiness, e.err
}

func newScriptedMCPFixture(t *testing.T) (*daemonProgramToolCallFixture, *scriptedMCPExecutor) {
	t.Helper()
	executor := &scriptedMCPExecutor{}
	f := newDaemonProgramToolCallFixture(t, func(store *storage.Store) Option {
		executor.Executor = tools.Executor{Store: store}
		return WithProgramToolExecutor(executor)
	})
	f.acceptProcess(t)
	return f, executor
}

func (f *daemonProgramToolCallFixture) programCallCount(t *testing.T) int {
	t.Helper()
	var count int
	require.NoError(t, f.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM tool_calls WHERE agent_id=$1 AND caller='program'`, f.process.AgentUUID).Scan(&count))
	return count
}

func (f *daemonProgramToolCallFixture) notReady(t *testing.T, key, name, input string) daemonprotocol.ToolCallReport {
	t.Helper()
	report := f.offer(t, key, name, input)
	require.Equal(t, daemonprotocol.AckStatusTransientError, report.AckStatus, "%+v", report)
	require.Equal(t, daemonprotocol.ErrorCodeToolCallNotReady, report.ErrorCode, report.Error)
	require.Empty(t, report.State)
	return report
}

type programToolSearchReport struct {
	Tools []struct {
		Name string `json:"name"`
	} `json:"tools"`
	UnavailableMCPServers []programMCPServerStatus `json:"unavailable_mcp_servers"`
}

func (f *daemonProgramToolCallFixture) search(t *testing.T, key string) programToolSearchReport {
	t.Helper()
	report := f.offer(t, key, toolcatalog.ToolNameToolSearch, `{"pattern":".*"}`)
	require.Equal(t, daemonprotocol.ProgramToolCallStateCompleted, report.State, "%+v", report)
	require.Len(t, report.Content, 1)
	var listing programToolSearchReport
	require.NoError(t, json.Unmarshal(report.Content[0].Value, &listing))
	return listing
}

func TestDaemonSocketProgramToolCallsRetryWhileMCPServersAreStarting(t *testing.T) {
	t.Parallel()
	f, executor := newScriptedMCPFixture(t)
	executor.set(map[string]tools.ProgramMCPServerFailure{
		"docs": {Retryable: true, Diagnostic: "HTTP 503: upstream starting"},
	}, nil)

	search := f.notReady(t, "search", toolcatalog.ToolNameToolSearch, `{"pattern":".*"}`)
	require.Contains(t, search.Error, `"docs": HTTP 503: upstream starting`,
		"a search waits for a server about to connect instead of leaving its tools out")
	direct := f.notReady(t, "mcp", "mcp__docs__search", `{}`)
	require.Contains(t, direct.Error, "upstream starting")
	f.rejected(t, "other", "mcp__other__search", `{}`, daemonprotocol.ErrorCodeToolCallUnavailable)
	require.Equal(t, []string{"", "docs", "other"}, executor.preparedKeys(),
		"a direct call prepares only the server its tool belongs to")
	require.Zero(t, f.programCallCount(t), "a call refused while servers start is never recorded")

	executor.set(nil, nil)
	require.NotEmpty(t, f.search(t, "search").Tools)
	f.rejected(t, "mcp", "mcp__docs__search", `{}`, daemonprotocol.ErrorCodeToolCallUnavailable)
}

func TestDaemonSocketProgramToolCallsRetryAServerCoolingDown(t *testing.T) {
	t.Parallel()
	f, executor := newScriptedMCPFixture(t)
	executor.set(map[string]tools.ProgramMCPServerFailure{
		"docs": {Retryable: true, CoolingDown: true, Diagnostic: `mcp server "docs" failed to connect recently`},
	}, nil)

	direct := f.notReady(t, "mcp", "mcp__docs__search", `{}`)
	require.Contains(t, direct.Error, "failed to connect recently",
		"a call to a server cooling down is retried, since it may reconnect")
	listing := f.search(t, "search")
	require.NotEmpty(t, listing.Tools, "a search returns the tools that are ready")
	require.Equal(t, []programMCPServerStatus{{ServerKey: "docs",
		Error: `mcp server "docs" failed to connect recently`, Retryable: true}}, listing.UnavailableMCPServers,
		"and names the server it could not wait for")
	require.Zero(t, f.programCallCount(t))
}

func TestDaemonSocketProgramToolCallsSkipAServerThatNeedsAFix(t *testing.T) {
	t.Parallel()
	f, executor := newScriptedMCPFixture(t)
	executor.set(map[string]tools.ProgramMCPServerFailure{
		"broken": {Diagnostic: "HTTP 401: invalid token"},
	}, nil)

	listing := f.search(t, "search")
	var names []string
	for _, tool := range listing.Tools {
		names = append(names, tool.Name)
	}
	require.Contains(t, names, toolcatalog.ToolNameStorageList,
		"a broken server does not stop discovery of the tools that work")
	require.Equal(t, []programMCPServerStatus{{ServerKey: "broken", Error: "HTTP 401: invalid token"}},
		listing.UnavailableMCPServers)

	report := f.offer(t, "broken", "mcp__broken__search", `{}`)
	require.Equal(t, daemonprotocol.AckStatusPermanentReject, report.AckStatus, "%+v", report)
	require.Equal(t, daemonprotocol.ErrorCodeToolCallUnavailable, report.ErrorCode)
	require.Contains(t, report.Error, `MCP server "broken" could not connect: HTTP 401: invalid token`,
		"a call to the broken server fails at once with the reason")
	f.rejected(t, "healthy", "mcp__docs__search", `{}`, daemonprotocol.ErrorCodeToolCallUnavailable)
	require.Equal(t, []string{"", "broken", "docs"}, executor.preparedKeys(),
		"a missing tool on a healthy server is not retried because another server failed")
	require.Zero(t, f.programCallCount(t))
}

func TestDaemonSocketProgramToolCallsKeepInternalMCPFailuresOpaque(t *testing.T) {
	t.Parallel()
	f, executor := newScriptedMCPFixture(t)
	const internal = `list agent mcp connections: ERROR: relation "agent_mcp_connections" is locked (SQLSTATE 55P03)`
	executor.set(map[string]tools.ProgramMCPServerFailure{
		"docs": {Retryable: true, Diagnostic: "the server is still connecting"},
	}, errors.Join(errors.New("reconcile agent mcp connections"), errors.New(internal)))

	for _, call := range []struct{ key, name, input string }{
		{"search", toolcatalog.ToolNameToolSearch, `{"pattern":".*"}`},
		{"mcp", "mcp__docs__search", `{}`},
	} {
		report := f.offer(t, call.key, call.name, call.input)
		require.Equal(t, daemonprotocol.AckStatusTransientError, report.AckStatus, "%+v", report)
		require.Equal(t, daemonprotocol.ErrorCodeStorageUnavailable, report.ErrorCode)
		require.Equal(t, "tool calls are temporarily unavailable", report.Error)
		require.NotContains(t, report.Error, "SQLSTATE", "Omnara's own failures never reach the command")
	}
	require.Zero(t, f.programCallCount(t))
}
