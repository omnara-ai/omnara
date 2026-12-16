//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/internal/dbsqlc"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationdb"
	"github.com/stretchr/testify/require"
)

type programCommandFixture struct {
	processDaemonFixture
	process uuid.UUID
}

// newProgramCommandFixture starts a run_command call whose command is live and may call tools.
func newProgramCommandFixture(t *testing.T, name string) programCommandFixture {
	t.Helper()
	ctx := t.Context()
	f := newProcessDaemonFixture(t, ctx, name)
	_, process, _ := startProgramToolCommand(t, f)
	f.mustAcceptProcess(t, ctx, process.ID)
	f.mustMarkProcessStarted(t, ctx, process.ID, f.Now.Add(time.Second))
	return programCommandFixture{processDaemonFixture: f, process: process.ID}
}

func (f programCommandFixture) create(t *testing.T, key string) executionstore.ProgramToolCallRecord {
	t.Helper()
	record, err := f.Store.Execution().CreateProgramToolCall(t.Context(), executionstore.CreateProgramToolCallInput{
		ProjectID: testProjectID, AgentID: f.AgentID, ProcessID: f.process, Key: programKey(key),
		Name: "storage_read", Type: "built_in", Input: json.RawMessage(`{"path":"notes.md"}`)})
	require.NoError(t, err)
	return record
}

func (f programCommandFixture) ref(id uuid.UUID) executionstore.ProgramToolCallRef {
	return executionstore.ProgramToolCallRef{ProjectID: testProjectID, AgentID: f.AgentID, ProcessID: f.process,
		ToolCallID: id, ClaimID: uuid.New()}
}

func (f programCommandFixture) openCalls(t *testing.T) int {
	t.Helper()
	var open int
	require.NoError(t, f.Store.pool.QueryRow(t.Context(), `SELECT count(*) FROM tool_calls
 WHERE agent_id=$1 AND caller='program' AND state<>'completed'`, f.AgentID).Scan(&open))
	return open
}

// runProgramToolCall claims a call, authorizes and starts it in one transaction as an allowed
// async call does, and completes it.
func runProgramToolCall(
	ctx context.Context, store *executionstore.Store, ref executionstore.ProgramToolCallRef, result string,
) error {
	if _, found, err := store.ClaimProgramToolCall(ctx, ref, time.Minute); err != nil || !found {
		return errors.Join(err, fmt.Errorf("claim program tool call: found=%t", found))
	}
	started, err := store.AuthorizeAndExecuteProgramToolCall(ctx, ref, time.Minute,
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.StartToolCallAsync(), nil
		})
	if err != nil {
		return err
	}
	if started.Disposition != executionstore.ToolCallDispositionRunning || !started.Applied {
		return fmt.Errorf("unexpected start %+v", started)
	}
	_, err = store.CompleteProgramToolCall(ctx, executionstore.CompleteProgramToolCallInput{
		ProgramToolCallRef: ref, Outcome: executionstore.ToolResultOutcomeSucceeded,
		ResultContentParts: json.RawMessage(fmt.Sprintf(`[{"type":"text","text":%q}]`, result))})
	return err
}

var statementName = regexp.MustCompile(`-- name: (\w+)`)

// traceStatements records each statement's query name, or its SQL when it has none.
func traceStatements(t *testing.T, pool *pgxpool.Pool) (*executionstore.Store, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var names []string
	store, trace := traceAgentWrites(t, pool)
	trace.OnQuery = func(sql string) {
		name := sql
		if match := statementName.FindStringSubmatch(sql); match != nil {
			name = match[1]
		}
		mu.Lock()
		defer mu.Unlock()
		names = append(names, name)
	}
	return store, func() []string {
		mu.Lock()
		defer mu.Unlock()
		taken := names
		names = nil
		return taken
	}
}

func TestProgramToolCallTransitionStatements(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newProgramCommandFixture(t, t.Name())
	store, statements := traceStatements(t, f.Store.pool)
	untraced := f.Store.Execution()
	shared := func(middle ...string) []string {
		return append(append([]string{"begin", "LockAgentKeyShareInProject", "ReadProgramTool"}, middle...), "commit")
	}
	// Records built from the call read under lock match what reading the call returns.
	requireRecord := func(record executionstore.ToolCallRecord) {
		t.Helper()
		stored, err := untraced.GetToolCall(ctx, testProjectID, f.AgentID, record.ID)
		require.NoError(t, err)
		require.Equal(t, stored, record)
	}

	synchronous := f.ref(f.create(t, "synchronous").ID)
	claimed, found, err := store.ClaimProgramToolCall(ctx, synchronous, time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, shared("TransitionProgramTool"), statements())
	requireRecord(claimed.ToolCallRecord)
	result := `[{"type":"structured_data","value":{"z":[1,2.50,null],"a":{"b":"c"}}},` +
		`{"type":"structured_data","value":null},{"type":"text","text":"done"}]`
	executed, err := store.AuthorizeAndExecuteProgramToolCall(ctx, synchronous, time.Minute,
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.CompleteToolCallInExecution(executionstore.ToolCallCompletionInput{
				Outcome: executionstore.ToolResultOutcomeSucceeded, ResultContentParts: json.RawMessage(result)}), nil
		})
	require.NoError(t, err)
	require.Equal(t, shared("TransitionProgramTool", "CompleteProgramToolWrite", "EnqueueMatchingEventWebhooks"),
		statements(), "an allowed synchronous call is authorized and completed in one transaction")
	require.True(t, executed.Applied)
	require.Equal(t, executionstore.ToolCallDispositionCompleted, executed.Disposition)
	requireRecord(*executed.Completed)
	require.JSONEq(t, result, string(executed.Completed.ResultContentParts))

	asynchronous := f.ref(f.create(t, "asynchronous").ID)
	_, found, err = store.ClaimProgramToolCall(ctx, asynchronous, time.Minute)
	require.NoError(t, err)
	require.True(t, found)
	statements()
	authorized, err := store.AuthorizeProgramToolCall(ctx, asynchronous, time.Minute)
	require.NoError(t, err)
	require.True(t, authorized.Applied)
	require.Equal(t, shared("TransitionProgramTool", "EnqueueMatchingEventWebhooks"), statements())
	requireRecord(authorized.ToolCallRecord)
	started, err := store.ExecuteProgramToolCall(ctx, asynchronous,
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.StartToolCallAsync(), nil
		})
	require.NoError(t, err)
	require.True(t, started.Applied)
	require.Equal(t, shared("TransitionProgramTool", "EnqueueMatchingEventWebhooks"), statements())
	require.NoError(t, store.RenewProgramToolCallClaim(ctx, asynchronous, time.Minute))
	require.Equal(t, []string{"RenewProgramToolClaim"}, statements(), "renewing a claim needs no transaction")
	completion := executionstore.CompleteProgramToolCallInput{ProgramToolCallRef: asynchronous,
		Outcome: executionstore.ToolResultOutcomeSucceeded, ResultContentParts: json.RawMessage(`[{"type":"text","text":"ok"}]`)}
	completed, err := store.CompleteProgramToolCall(ctx, completion)
	require.NoError(t, err)
	require.True(t, completed.Applied)
	require.Equal(t, shared("CompleteProgramToolWrite", "EnqueueMatchingEventWebhooks"), statements())
	requireRecord(completed.ToolCallRecord)
	replayed, err := store.CompleteProgramToolCall(ctx, completion)
	require.NoError(t, err)
	require.False(t, replayed.Applied)
	require.Equal(t, shared("GetToolCall"), statements(), "a replay reads the stored result")
	require.Equal(t, completed.ToolCallRecord, replayed.ToolCallRecord)

	_, err = store.ListRunnableProgramToolCalls(ctx, 10)
	require.NoError(t, err)
	_, err = store.ReapProgramToolCalls(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, []string{"ListProgramToolRunnable", "ListProgramToolReapable"}, statements())
}

func TestProgramToolCallsRunInParallelOnOneAgent(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newProgramCommandFixture(t, t.Name())
	const calls = 16
	refs := make([]executionstore.ProgramToolCallRef, calls)
	for i := range refs {
		refs[i] = f.ref(f.create(t, fmt.Sprintf("parallel-%d", i)).ID)
	}
	// A command still running on the first call holds the agent as every command does, and
	// the call itself. The other calls do not wait for it.
	inFlight := integrationdb.BeginTx(t, ctx, f.Store.pool)
	_, err := dbsqlc.New(inFlight).LockAgentKeyShareInProject(ctx, dbsqlc.LockAgentKeyShareInProjectParams{
		ProjectID: testProjectID, ID: f.AgentID})
	require.NoError(t, err)
	_, err = inFlight.Exec(ctx, `SELECT id FROM tool_calls WHERE id=$1 FOR UPDATE`, refs[0].ToolCallID)
	require.NoError(t, err)
	first := integrationdb.RunAsyncError(func() error {
		return runProgramToolCall(ctx, f.Store.Execution(), refs[0], "result-0")
	})
	var wg sync.WaitGroup
	errs := make([]error, calls)
	for i := 1; i < calls; i++ {
		wg.Go(func() { errs[i] = runProgramToolCall(ctx, f.Store.Execution(), refs[i], fmt.Sprintf("result-%d", i)) })
	}
	wg.Wait()
	require.NoError(t, errors.Join(errs...))
	require.Equal(t, 1, f.openCalls(t), "only the call held by the running command is still open")
	require.NoError(t, inFlight.Commit(ctx))
	require.NoError(t, integrationdb.Await(t, first, "first program tool call"))
	require.Zero(t, f.openCalls(t))
	for i, ref := range refs {
		record, found, err := f.Store.Execution().GetProgramToolCall(ctx, testProjectID, f.AgentID, f.process,
			ref.ToolCallID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, executionstore.ToolResultOutcomeSucceeded, record.Outcome)
		require.JSONEq(t, fmt.Sprintf(`[{"type":"text","text":"result-%d"}]`, i), string(record.ResultContentParts))
	}
	var deliveries, ordered int
	require.NoError(t, f.Store.pool.QueryRow(ctx, `SELECT count(*) FROM tool_calls WHERE agent_id=$1
 AND caller='program' AND state='completed'`, f.AgentID).Scan(&ordered))
	require.Equal(t, calls, ordered)
	require.NoError(t, f.Store.pool.QueryRow(ctx, `SELECT count(*) FROM event_webhook_deliveries
 WHERE agent_id=$1`, f.AgentID).Scan(&deliveries))
	require.Zero(t, deliveries, "no webhook subscribes to this agent")
}

func TestProgramToolCallsDoNotWaitForAgentMutations(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newProgramCommandFixture(t, t.Name())
	call := f.create(t, "during-mutation")
	// An execution mutation, such as appending an agent event, holds the agent's mutation lock
	// and updates the agent row's non-key columns.
	mutation := integrationdb.BeginTx(t, ctx, f.Store.pool)
	_, err := dbsqlc.New(mutation).LockAgentInProject(ctx, dbsqlc.LockAgentInProjectParams{
		ProjectID: testProjectID, ID: f.AgentID})
	require.NoError(t, err)
	_, err = mutation.Exec(ctx, `UPDATE agents SET next_event_sequence=next_event_sequence+1 WHERE id=$1`, f.AgentID)
	require.NoError(t, err)
	require.NoError(t, runProgramToolCall(ctx, f.Store.Execution(), f.ref(call.ID), "done"))
	require.Zero(t, f.openCalls(t))

	// Creating a call still takes the mutation lock, which keeps the open call limit exact.
	created := integrationdb.RunAsync(func() (executionstore.ProgramToolCallRecord, error) {
		return f.Store.Execution().CreateProgramToolCall(ctx, executionstore.CreateProgramToolCallInput{
			ProjectID: testProjectID, AgentID: f.AgentID, ProcessID: f.process, Key: programKey("after-mutation"),
			Name: "storage_read", Type: "built_in", Input: json.RawMessage(`{"path":"notes.md"}`)})
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, f.Store.pool, "LockAgentInProject", 1)
	require.NoError(t, mutation.Commit(ctx))
	require.True(t, integrationdb.AwaitSuccess(t, created, "create after mutation").Created)
}

// deadlockTracer records every statement that Postgres aborted to break a deadlock, which
// transaction retries would otherwise hide.
type deadlockTracer struct {
	mu        sync.Mutex
	deadlocks []string
}

func (d *deadlockTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (d *deadlockTracer) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	var pgErr *pgconn.PgError
	if errors.As(data.Err, &pgErr) && pgErr.Code == "40P01" {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.deadlocks = append(d.deadlocks, pgErr.Message)
	}
}

func TestAgentArchiveExcludesProgramToolCalls(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	f := newProgramCommandFixture(t, t.Name())
	config := f.Store.pool.Config()
	tracer := &deadlockTracer{}
	config.ConnConfig.Tracer = tracer
	traced, err := pgxpool.NewWithConfig(ctx, config)
	require.NoError(t, err)
	t.Cleanup(traced.Close)
	store := newIntegrationStore(traced).Execution()
	actor := mustOmnaraActorParams(t, f.UserID)

	// A lifecycle change holding the agent FOR UPDATE, as archiving does, holds off commands.
	held := f.ref(f.create(t, "held").ID)
	lifecycle := integrationdb.BeginTx(t, ctx, f.Store.pool)
	_, err = dbsqlc.New(lifecycle).LockAgentExclusiveInProject(ctx, dbsqlc.LockAgentExclusiveInProjectParams{
		ProjectID: testProjectID, ID: f.AgentID})
	require.NoError(t, err)
	claimed := integrationdb.RunAsync(func() (executionstore.ProgramToolCallClaim, error) {
		claim, _, err := store.ClaimProgramToolCall(ctx, held, time.Minute)
		return claim, err
	})
	integrationdb.WaitForNamedLockWaiters(t, ctx, f.Store.pool, "LockAgentKeyShareInProject", 1)
	require.NoError(t, lifecycle.Rollback(ctx))
	require.Equal(t, held.ToolCallID, integrationdb.AwaitSuccess(t, claimed, "claim after lifecycle lock").ID)

	// Archiving waits for commands in progress and closes every call they left open.
	const calls = 16
	refs := make([]executionstore.ProgramToolCallRef, calls)
	for i := range refs {
		refs[i] = f.ref(f.create(t, fmt.Sprintf("archive-%d", i)).ID)
	}
	inFlight := integrationdb.BeginTx(t, ctx, f.Store.pool)
	_, err = dbsqlc.New(inFlight).LockAgentKeyShareInProject(ctx, dbsqlc.LockAgentKeyShareInProjectParams{
		ProjectID: testProjectID, ID: f.AgentID})
	require.NoError(t, err)
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, calls)
	for i := range calls {
		wg.Go(func() {
			<-start
			errs[i] = runProgramToolCall(ctx, store, refs[i], "done")
		})
	}
	archived := integrationdb.RunAsyncError(func() error {
		<-start
		_, _, err := store.IntegrationArchiveAgentOnce(ctx, testProjectID, f.AgentID, actor)
		return err
	})
	close(start)
	integrationdb.WaitForNamedLockWaiters(t, ctx, f.Store.pool, "LockAgentExclusiveInProject", 1)
	require.NoError(t, inFlight.Commit(ctx))
	require.NoError(t, integrationdb.Await(t, archived, "agent archive"))
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			require.ErrorIs(t, err, storeerr.ErrProcessTerminal, "call %d", i)
		}
	}
	tracer.mu.Lock()
	require.Empty(t, tracer.deadlocks)
	tracer.mu.Unlock()
	require.Zero(t, f.openCalls(t), "an archived agent has no open program tool calls")
	var state string
	require.NoError(t, f.Store.pool.QueryRow(ctx, `SELECT state FROM agents WHERE id=$1`, f.AgentID).Scan(&state))
	require.Equal(t, "archived", state)
	_, err = store.AuthorizeAndExecuteProgramToolCall(ctx, held, time.Minute,
		func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
			return executionstore.StartToolCallAsync(), nil
		})
	require.ErrorIs(t, err, storeerr.ErrProcessTerminal, "a call on an archived agent cannot start")
}
