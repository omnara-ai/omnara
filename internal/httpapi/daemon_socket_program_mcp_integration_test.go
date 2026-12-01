//go:build integration

package httpapi

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/daemonprotocol"
	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

// unreadyMCPExecutor fails to prepare MCP servers while unready is set, as a server that
// is still starting or cooling down after a failed connection does.
type unreadyMCPExecutor struct {
	tools.Executor
	unready  atomic.Bool
	prepared atomic.Int32
}

func (e *unreadyMCPExecutor) PrepareProgramMCPConnections(
	ctx context.Context, orgID, projectID, agentID, agentConfigID uuid.UUID,
) error {
	e.prepared.Add(1)
	if e.unready.Load() {
		return errors.New(`mcp server "docs" failed to connect recently`)
	}
	return e.Executor.PrepareProgramMCPConnections(ctx, orgID, projectID, agentID, agentConfigID)
}

func TestDaemonSocketProgramToolCallsRetryWhileMCPServersAreNotReady(t *testing.T) {
	t.Parallel()
	executor := &unreadyMCPExecutor{}
	executor.unready.Store(true)
	f := newDaemonProgramToolCallFixture(t, func(store *storage.Store) Option {
		executor.Executor = tools.Executor{Store: store}
		return WithProgramToolExecutor(executor)
	})
	f.acceptProcess(t)
	notReady := func(key, name, input string) {
		t.Helper()
		report := f.offer(t, key, name, input)
		require.Equal(t, daemonprotocol.AckStatusTransientError, report.AckStatus, "%+v", report)
		require.Equal(t, daemonprotocol.ErrorCodeToolCallNotReady, report.ErrorCode, report.Error)
		require.Contains(t, report.Error, "failed to connect recently")
		require.Empty(t, report.State)
	}
	countCalls := func() int {
		t.Helper()
		var count int
		require.NoError(t, f.pool.QueryRow(t.Context(),
			`SELECT count(*) FROM tool_calls WHERE agent_id=$1 AND caller='program'`, f.process.AgentUUID).Scan(&count))
		return count
	}

	notReady("search", toolcatalog.ToolNameToolSearch, `{"pattern":".*"}`)
	notReady("mcp", "mcp__docs__search", `{}`)
	require.Zero(t, countCalls(), "a call refused while servers start is never recorded")
	require.Positive(t, executor.prepared.Load())

	executor.unready.Store(false)
	search := f.offer(t, "search", toolcatalog.ToolNameToolSearch, `{"pattern":".*"}`)
	require.Equal(t, daemonprotocol.ProgramToolCallStateCompleted, search.State, "%+v", search)
	f.rejected(t, "mcp", "mcp__docs__search", `{}`, daemonprotocol.ErrorCodeToolCallUnavailable)
	f.rejected(t, "built-in", "no_such_tool", `{}`, daemonprotocol.ErrorCodeToolCallUnavailable)
	require.Zero(t, countCalls())
}
