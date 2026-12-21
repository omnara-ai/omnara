//go:build integration

package executionstore_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/processcmd"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/require"
)

func TestAgentProcessLimitSerializesConcurrentStartsAndPreservesReplay(
	t *testing.T,
) {
	t.Parallel()
	ctx := context.Background()
	fixture := newProcessDaemonFixture(t, ctx, "agent_process_limit")
	const processLimit = 2
	if _, err := fixture.Store.pool.Exec(
		ctx,
		`INSERT INTO org_resource_limit_overrides (
    org_id,
    max_non_terminal_processes_per_agent
) VALUES ($1, $2)`,
		fixture.OrgID,
		processLimit,
	); err != nil {
		t.Fatalf("set process limit override: %v", err)
	}

	toolCallItems := make([]processToolCallBatchItem, processLimit+1)
	for index := range toolCallItems {
		toolCallItems[index] = builtInProcessToolCallBatchItem(fmt.Sprintf("agent_process_limit_%d", index),
			"run_command")
	}
	toolCallIDs := createToolCallBatchForProcessTest(t, ctx, fixture, "agent_process_limit", toolCallItems)
	var err error

	startProcess := func(index int) (executionstore.ProcessRecord, error) {
		return startProcessForTest(
			ctx,
			fixture.Store,
			executionstore.ExecuteToolCallInput{
				ProjectID:     testProjectID,
				AgentID:       fixture.AgentID,
				ToolCallID:    toolCallIDs[index],
				RuntimeLockID: fixture.Lock.ID,
			},
			executionstore.CreateProcessInput{
				ExecutionSpec:         processcmd.ForShell("sleep 3600", "sh", ""),
				AgentMachineBindingID: fixture.BindingID,
				Cwd:                   "/work",
			},
		)
	}
	processes := make([]executionstore.ProcessRecord, processLimit-1)
	for index := range processes {
		processes[index], err = startProcess(index)
		require.NoError(t, err, "start seed process %d", index)
	}

	type startResult struct {
		index   int
		process executionstore.ProcessRecord
		err     error
	}
	results := make(chan startResult, 2)
	start := make(chan struct{})
	var ready sync.WaitGroup
	ready.Add(2)
	for index := processLimit - 1; index <= processLimit; index++ {
		go func() {
			ready.Done()
			<-start
			process, startErr := startProcess(index)
			results <- startResult{index: index, process: process, err: startErr}
		}()
	}
	ready.Wait()
	close(start)

	var winner, loser startResult
	var started, limited int
	for range 2 {
		result := <-results
		switch {
		case result.err == nil:
			winner = result
			started++
		case errors.Is(result.err, storeerr.ErrAgentProcessLimitReached):
			loser = result
			limited++
		default:
			t.Fatalf("concurrent start error = %v", result.err)
		}
	}
	require.Equal(t, 1, started, "concurrent starts succeeded")
	require.Equal(t, 1, limited, "concurrent starts succeeded")

	replayed, err := startProcess(winner.index)
	require.NoError(t, err, "replay process at limit")
	require.Equal(t, winner.process.ID, replayed.ID, "replayed process")

	accepted := fixture.mustAcceptProcess(t, ctx, processes[0].ID)
	markProcessStartedForTest(t, ctx, fixture, accepted.Process, fixture.Now.Add(41*time.Second))
	exitCode := 0
	fixture.mustCompleteProcess(t, ctx, accepted.Process.ID, executionstore.ProcessStateExited, &exitCode, nil,
		fixture.Now.Add(42*time.Second))

	_, err = startProcess(loser.index)
	require.NoError(t, err, "start process after terminal completion")
}
