//go:build integration

package executionstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/interactionform"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/stretchr/testify/require"
)

type overflowBlobs struct {
	mu       sync.Mutex
	content  map[string][]byte
	puts     int
	fail     bool
	beforeIO func()
}

func (b *overflowBlobs) PutBlob(_ context.Context, key string, content []byte) (blobstore.Metadata, error) {
	if b.beforeIO != nil {
		b.beforeIO()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail {
		return blobstore.Metadata{}, errors.New("injected blob failure")
	}
	b.puts++
	b.content[key] = append([]byte(nil), content...)
	return blobstore.Metadata{Digest: blobstore.ContentDigest(content), SizeBytes: int64(len(content))}, nil
}

func (b *overflowBlobs) GetBlob(_ context.Context, key string) ([]byte, blobstore.Metadata, error) {
	if b.beforeIO != nil {
		b.beforeIO()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	content, ok := b.content[key]
	if !ok {
		return nil, blobstore.Metadata{}, blobstore.ErrNotFound
	}
	return content, blobstore.Metadata{Digest: blobstore.ContentDigest(content), SizeBytes: int64(len(content))}, nil
}

func (b *overflowBlobs) DeleteBlob(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.content, key)
	return nil
}

func TestToolOverflowMissingToolCall(t *testing.T) {
	ctx := t.Context()
	pool, store := newSeededIntegrationStore(t, ctx)
	agentID, callID := uuid.New(), uuid.New()
	_, err := store.Execution().GetToolCall(ctx, testProjectID, agentID, callID)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "missing tool call: %v", err)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx)
	_, err = executionstore.IntegrationGetToolCallTx(ctx, tx, testProjectID, agentID, callID)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "missing tool call in transaction")
}

func TestToolOverflowConcurrentCompletions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	const count = 12
	started := make(chan struct{}, count)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	blobs := &overflowBlobs{content: map[string][]byte{}, beforeIO: func() {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	store := newIntegrationStore(pool, storage.WithBlobStore(blobs))
	user := mustCreateProjectOperatorUser(t, ctx, store, "overflow-concurrent@example.com", "Overflow")
	fixture := newProcessDaemonFixtureInStore(t, ctx, store, user.ID, "overflow-concurrent", time.Now())
	items := make([]processToolCallBatchItem, count)
	for i := range items {
		items[i] = processToolCallBatchItem{
			TestName: fmt.Sprintf("overflow-%d", i), ToolName: "mcp__docs__search",
			ToolType: toolcatalog.ToolTypeMCP, Allowed: true,
		}
	}
	ids := createToolCallBatchForProcessTest(t, ctx, fixture, "overflow-concurrent", items)
	for _, id := range ids {
		claimToolCallForTest(t, ctx, store, fixture.AgentID, id, fixture.Lock.ID, true)
	}
	parts, err := json.Marshal([]map[string]any{{"type": "text", "text": strings.Repeat("x", 64*1024)}})
	require.NoError(t, err)
	results := make(chan error, count)
	var workers sync.WaitGroup
	defer func() {
		unblock()
		workers.Wait()
	}()
	for _, id := range ids {
		workers.Add(1)
		go func() {
			defer workers.Done()
			_, err := store.Execution().CompleteRuntimeToolCall(ctx, executionstore.CompleteRuntimeToolCallInput{
				ProjectID: testProjectID, AgentID: fixture.AgentID, ID: id, RuntimeLockID: fixture.Lock.ID,
				Outcome: executionstore.ToolResultOutcomeSucceeded, ResultContentParts: parts,
			})
			results <- err
		}()
	}
	for range count {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("uploads did not all start concurrently")
		}
	}
	require.Equal(t, int32(0), pool.Stat().AcquiredConns(), "uploads retained")
	probe, stopProbe := context.WithTimeout(ctx, time.Second)
	defer stopProbe()
	_, err = store.Execution().RenewAgentRuntimeLock(probe, testProjectID, fixture.AgentID, fixture.Lock.ID,
		90*time.Second)
	require.NoError(t, err, "uploads blocked lease renewal")
	unblock()
	for range count {
		require.NoError(t, <-results, "complete concurrent tool result")
	}
	require.Equal(t, count, blobs.puts, "got")
}

func TestToolOverflowCompletionAndReplay(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	blobs := &overflowBlobs{content: map[string][]byte{}}
	store := newIntegrationStore(pool, storage.WithBlobStore(blobs))
	blobs.beforeIO = func() {
		require.Equal(t, int32(0), pool.Stat().AcquiredConns(), "blob I/O retained")
	}
	user := mustCreateProjectOperatorUser(t, ctx, store, "overflow@example.com", "Overflow")
	fixture := newProcessDaemonFixtureInStore(t, ctx, store, user.ID, "overflow",
		time.Date(2026, 5, 17, 10, 0, 0, 0, time.UTC))
	callID := createToolCallForProcessTest(t, ctx, fixture, "overflow_call", "web_fetch")
	text := strings.Repeat("line é\n", 15000)
	parts, err := json.Marshal([]map[string]any{{"type": "text", "text": text}})
	require.NoError(t, err)
	input := executionstore.CompleteToolCallInput{
		ProjectID:          testProjectID,
		AgentID:            fixture.AgentID,
		ID:                 callID,
		Outcome:            executionstore.ToolResultOutcomeSucceeded,
		RuntimeLockID:      fixture.Lock.ID,
		ResultContentParts: parts,
	}
	blobs.fail = true
	_, err = store.Execution().CompleteToolCall(ctx, input)
	require.Error(t, err, "expected blob failure")
	blobs.fail = false
	invalidParts, err := json.Marshal([]map[string]any{
		{"type": "text", "text": text},
		{"type": "media_ref", "artifact_id": uuid.NewString()},
	})
	require.NoError(t, err)
	invalidInput := input
	invalidInput.ResultContentParts = invalidParts
	_, err = store.Execution().CompleteToolCall(ctx, invalidInput)
	require.Error(t, err, "expected attachment admission failure")
	require.Equal(t, 1, len(blobs.content), "failed completion should retain its independently committed artifact")
	completed, err := store.Execution().CompleteToolCall(ctx, input)
	require.NoError(t, err)
	var blocks []struct {
		Value struct {
			Path string `json:"path"`
		} `json:"value"`
	}
	require.NoError(t, json.Unmarshal(completed.ResultContentParts, &blocks))
	require.NotEqual(t, 0, len(blocks), "missing overflow marker")
	id, err := publicid.Decode(publicid.KindArtifact, strings.TrimPrefix(blocks[0].Value.Path, "/artifacts/"))
	require.NoError(t, err)
	content, _, err := store.Artifacts().GetArtifactBlob(ctx, testProjectID, fixture.AgentID, id)
	require.NoError(t, err, "retained content mismatch")
	require.Equal(t, text, string(content), "retained content mismatch")
	_, err = store.Execution().CompleteToolCall(ctx, input)
	require.NoError(t, err, "replay")
	require.Equal(t, 2, blobs.puts, "duplicate uploads")
	input.ResultContentParts, err = json.Marshal([]map[string]any{{"type": "text", "text": text + "changed"}})
	require.NoError(t, err)
	_, err = store.Execution().CompleteToolCall(ctx, input)
	require.NoError(t, err)

	_, _, err = store.Artifacts().GetArtifactBlob(ctx, testProjectID, callID, id)
	require.Error(t, err, "cross-agent artifact access succeeded")
	for _, kind := range []string{toolcatalog.ToolTypeMCP, toolcatalog.ToolTypeCustom, toolcatalog.ToolTypeBuiltIn} {
		name := "read_process"
		if kind == toolcatalog.ToolTypeMCP {
			name = "mcp__docs__search"
		} else if kind == toolcatalog.ToolTypeBuiltIn {
			name = "int__reviews__read"
		}
		id := createTypedToolCallForProcessTest(t, ctx, fixture, "overflow_"+kind, name, kind, true)
		var completedParts json.RawMessage
		if kind != toolcatalog.ToolTypeCustom {
			claimToolCallForTest(t, ctx, store, fixture.AgentID, id, fixture.Lock.ID, true)
			completion := executionstore.CompleteRuntimeToolCallInput{
				ProjectID:          testProjectID,
				AgentID:            fixture.AgentID,
				ID:                 id,
				RuntimeLockID:      fixture.Lock.ID,
				Outcome:            executionstore.ToolResultOutcomeSucceeded,
				ResultContentParts: parts,
			}
			result, err := store.Execution().CompleteRuntimeToolCall(ctx, completion)
			require.NoError(t, err)
			completedParts = result.ResultContentParts
			_, err = store.Execution().CompleteRuntimeToolCall(ctx, completion)
			require.NoError(t, err)
		} else {
			result, err := store.Execution().CompleteCustomToolCall(ctx, executionstore.CompleteCustomToolCallInput{
				ProjectID:     testProjectID,
				AgentID:       fixture.AgentID,
				ID:            id,
				Caller:        "model",
				Outcome:       executionstore.ToolResultOutcomeSucceeded,
				ContentBlocks: parts,
			})
			require.NoError(t, err)
			completedParts = result.ContentBlocks
		}
		if !strings.Contains(string(completedParts), "/artifacts/") || len(completedParts) > 50*1024 {
			t.Fatalf("%s result was not offloaded", kind)
		}
	}
}

func TestToolOverflowExcludesProcessReadReplay(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	blobs := &overflowBlobs{content: map[string][]byte{}}
	store := newIntegrationStore(pool, storage.WithBlobStore(blobs))
	user := mustCreateProjectOperatorUser(t, ctx, store, "overflow-read@example.com", "Overflow")
	fixture := newProcessDaemonFixtureInStore(t, ctx, store, user.ID, "overflow_read", time.Now())
	process := startRunningProcessForReadTest(t, ctx, fixture, "overflow_read", nil)
	callID := createToolCallForProcessActionTest(t, ctx, fixture, "overflow_read_action")
	action, err := createProcessActionForTest(ctx, store, executionstore.ExecuteToolCallInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ToolCallID: callID, RuntimeLockID: fixture.Lock.ID,
	}, executionstore.CreateProcessActionInput{
		ProcessID: process.ID, ActionKind: executionstore.ProcessActionKindRead, Payload: json.RawMessage(`{"max_bytes":65536}`),
	})
	require.NoError(t, err)
	_, found, err := store.Execution().AcceptDaemonProcessAction(ctx, executionstore.AcceptDaemonProcessActionInput{
		Authority: fixture.authority(), ProcessID: process.ID, ID: action.ID,
	})
	require.NoError(t, err, "accept read")
	require.True(t, found, "accept read")
	blobs.beforeIO = func() {
		require.Equal(t, int32(0), pool.Stat().AcquiredConns(), "blob I/O retained")
	}
	output := strings.Repeat("x", 60000)
	raw, err := json.Marshal(map[string]any{
		"process_id": publicResourceID(publicid.KindProcess, process.ID), "output": output,
		"cursor": 0, "next_cursor": len(output), "truncated": false,
	})
	require.NoError(t, err)
	input := executionstore.CompleteDaemonProcessActionInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ProcessID: process.ID,
		ID: action.ID, Authority: fixture.authority(), Result: raw,
	}
	blobs.fail = true
	for range 2 {
		result, err := store.Execution().ApplyDaemonProcessAction(ctx, input)
		require.NoError(t, err, "read completion: %+v", result)
		require.True(t, result.ToolResultCommitted, "read completion: %+v", result)
		assertProcessDefaultOutputCursor(t, ctx, fixture, process.ID, 60000)
	}
	require.Equal(t, 0, blobs.puts, "uploads")
	call, err := store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, callID)
	require.NoError(t, err, "process output was not retained inline")
	require.Contains(t, string(call.ResultContentParts), output, "process output was not retained inline")
	input.Result = json.RawMessage(strings.Replace(string(raw), output, "y"+output[1:], 1))
	result, err := store.Execution().ApplyDaemonProcessAction(ctx, input)
	require.NoError(t, err, "changed read replay accepted: %+v", result)
	require.False(t, result.ToolResultCommitted, "changed read replay accepted: %+v", result)
}

func TestQuestionResponseSizeLimit(t *testing.T) {
	const limit = 50 * 1024
	for _, test := range []struct {
		name       string
		size       int
		prompt     string
		text       string
		legacy     bool
		wantFailed bool
	}{
		{name: "below limit", size: limit - 1},
		{name: "at limit", size: limit},
		{name: "above limit", size: limit + 1, wantFailed: true},
		{name: "escaped answer", text: strings.Repeat("<", 10000), wantFailed: true},
		{name: "large prompt", prompt: strings.Repeat("p", limit), wantFailed: true},
		{name: "legacy success", size: limit + 1, legacy: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			pool := openIntegrationDB(t, ctx)
			seedMigratedDB(t, ctx, pool)
			blobs := &overflowBlobs{beforeIO: func() { t.Fatal("question completion must not use blob storage") }}
			store := newIntegrationStore(pool, storage.WithBlobStore(blobs))
			user := mustCreateProjectOperatorUser(t, ctx, store, "bounded-question@example.com", "Question")
			fixture := newProcessDaemonFixtureInStore(t, ctx, store, user.ID, "bounded_question", time.Now())
			callID := createToolCallForProcessTest(t, ctx, fixture, "bounded_question_call", "ask_question")
			form := questionInteractionFormForTest(t)
			form.Questions[0].Options[0].AllowsText = true
			if test.prompt != "" {
				form.Questions[0].Prompt = test.prompt
			}
			result, err := store.Execution().ExecuteToolCall(ctx, executionstore.ExecuteToolCallInput{
				ProjectID: testProjectID, AgentID: fixture.AgentID, ToolCallID: callID, RuntimeLockID: fixture.Lock.ID,
			}, func(_ *executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
				return executionstore.CreateQuestionForToolCall(
					executionstore.CreateQuestionInteractionInput{Form: form},
				), nil
			})
			require.NoError(t, err)
			interaction, ok := result.CommandResult.(executionstore.AgentInteractionRecord)
			require.True(t, ok, "question command returned %T", result.CommandResult)
			resultParts := func(answer string) json.RawMessage {
				return mustTestRawJSON(t, []map[string]any{{"type": "structured_data", "value": map[string]any{
					"answers": []map[string]any{{
						"question_index": 0, "question": form.Questions[0].Prompt, "text": answer,
						"selected_options": []map[string]any{{"option_index": 0, "label": "Yes"}},
					}},
				}}})
			}
			answer := "answer"
			if test.size != 0 {
				answer = strings.Repeat("x", test.size-len(resultParts("")))
			} else if test.text != "" {
				answer = test.text
			}
			expectedParts := resultParts(answer)
			input := executionstore.ResolveAgentInteractionInput{
				ProjectID: testProjectID, AgentID: fixture.AgentID, ID: interaction.ID,
				Resolution: interactionform.Resolution{Answers: []interactionform.Answer{{
					OptionIndices: []int{0}, Text: answer,
				}}},
				Actor: mustOmnaraActorParams(t, fixture.UserID),
			}
			if test.legacy {
				actorID := fixture.omnaraActorID(t, ctx)
				if _, err := pool.Exec(ctx,
					`UPDATE agent_interactions SET state='resolved',resolution=$3,resolved_by_actor_id=$4,resolved_at=statement_timestamp() WHERE agent_id=$1 AND id=$2`,
					fixture.AgentID,
					interaction.ID,
					mustTestRawJSON(t, input.Resolution),
					actorID); err != nil {
					t.Fatal(err)
				}
				var blocks []struct{ Value json.RawMessage }
				require.NoError(t, json.Unmarshal(expectedParts, &blocks))
				forceToolCallResultForTest(t, ctx, store, testProjectID, fixture.AgentID, callID,
					executionstore.ToolResultOutcomeSucceeded, blocks[0].Value)
			}
			for range 2 {
				require.NoError(t, store.Execution().DeleteAgentWakeup(ctx, testProjectID, fixture.AgentID))
				resolved, err := store.Execution().ResolveAgentInteraction(ctx, input)
				require.NoError(t, err, "question resolution")
				require.Equal(t, executionstore.AgentInteractionStateResolved, resolved.State, "question resolution")
				assertJSONRawEqual(t, resolved.Resolution, string(mustTestRawJSON(t, input.Resolution)))
				require.Equal(t, 0, countAgentWakeups(t, ctx, store, fixture.AgentID), "wakeups")
				call, err := store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, callID)
				require.NoError(t, err, "question completion")
				require.Equal(t, executionstore.ToolCallStateCompleted, call.State, "question completion")
				if test.wantFailed {
					require.Equal(t, executionstore.ToolResultOutcomeFailed, call.Outcome, "outcome")
					require.LessOrEqual(t, len(call.ResultContentParts), limit, "result parts")
					require.Contains(t, string(call.ResultContentParts), "request a shorter answer",
						"missing retry instructions: %s", call.ResultContentParts)
				} else {
					require.Equal(t, executionstore.ToolResultOutcomeSucceeded, call.Outcome, "outcome")
					assertJSONRawEqual(t, call.ResultContentParts, string(expectedParts))
				}
			}
			input.Resolution.Answers[0].Text += "changed"
			_, err = store.Execution().ResolveAgentInteraction(ctx, input)
			require.ErrorIs(t, err, storeerr.ErrIdempotencyConflict)
		})
	}
}

func TestToolOverflowRechecksArchiveDuringUpload(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	blobs := &overflowBlobs{content: map[string][]byte{}}
	store := newIntegrationStore(pool, storage.WithBlobStore(blobs))
	user := mustCreateProjectOperatorUser(t, ctx, store, "overflow-archive@example.com", "Overflow")
	fixture := newProcessDaemonFixtureInStore(t, ctx, store, user.ID, "overflow_archive", time.Now())
	callID := createToolCallForProcessTest(t, ctx, fixture, "overflow_archive_call", "web_fetch")
	blobs.beforeIO = func() {
		require.Equal(t, int32(0), pool.Stat().AcquiredConns(), "blob I/O retained")
		_, _, err := store.Execution().ArchiveAgent(ctx, testProjectID, fixture.AgentID, userPrincipal(user.ID))
		require.NoError(t, err)
	}
	parts, err := json.Marshal([]map[string]any{{"type": "text", "text": strings.Repeat("result", 10000)}})
	require.NoError(t, err)
	_, err = store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
		ProjectID: testProjectID, AgentID: fixture.AgentID, ID: callID,
		RuntimeLockID: fixture.Lock.ID, Outcome: executionstore.ToolResultOutcomeSucceeded, ResultContentParts: parts,
	})
	require.ErrorIs(t, err, storeerr.ErrStateTransitionConflict, "archived completion: %v", err)
	call, err := store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, callID)
	require.NoError(t, err, "archive outcome overwritten: %+v", call)
	require.Equal(t, executionstore.ToolResultOutcomeCanceled, call.Outcome, "archive outcome overwritten: %+v", call)
	require.Equal(t, 0, len(blobs.content), "rejected artifact upload was not cleaned up")
}

func TestToolOverflowStructuredReplayPreservesJSONEquality(t *testing.T) {
	for _, name := range []string{
		"structured", "multiple large blocks", "text with metadata", "hidden text block", "runtime",
		"inline boundary", "runtime inline boundary",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			pool := openIntegrationDB(t, ctx)
			seedMigratedDB(t, ctx, pool)
			blobs := &overflowBlobs{content: map[string][]byte{}}
			store := newIntegrationStore(pool, storage.WithBlobStore(blobs))
			user := mustCreateProjectOperatorUser(t, ctx, store, "overflow-json@example.com", "Overflow")
			fixture := newProcessDaemonFixtureInStore(t, ctx, store, user.ID, "overflow_json", time.Now())
			callID := createToolCallForProcessTest(t, ctx, fixture, "overflow_json_call", "web_fetch")
			runtime := name == "runtime" || name == "runtime inline boundary"
			if runtime {
				claimToolCallForTest(t, ctx, store, fixture.AgentID, callID, fixture.Lock.ID, true)
			}
			original := []map[string]any{{
				"type": "structured_data", "value": map[string]any{"number": 1, "text": strings.Repeat("result", 10000)},
			}}
			if name == "multiple large blocks" {
				original = append(original, map[string]any{"type": "text", "text": strings.Repeat("TARGET é\n", 8000)})
			}
			if name == "text with metadata" || name == "hidden text block" {
				original = []map[string]any{
					{"type": "text", "text": strings.Repeat("TARGET é\n", 8000)},
					{"type": "structured_data", "value": map[string]any{"number": 1}},
				}
			}
			if name == "hidden text block" {
				original[0]["metadata"] = map[string]string{"source": "crm", "omnara_hidden": "true"}
			}
			parts, err := json.Marshal(original)
			require.NoError(t, err)
			numbers := []string{"1", "1.0"}
			if name == "inline boundary" || name == "runtime inline boundary" {
				const empty = `[{"type":"structured_data","value":{"number":1,"text":""}}]`
				parts = []byte(strings.Replace(empty, `"text":""`, `"text":"`+
					strings.Repeat("x", executionstore.ToolResultInlineBudgetBytes-len(empty))+`"`, 1))
				numbers = []string{"1.0", "1"}
			}
			ioCalls := 0
			blobs.beforeIO = func() {
				ioCalls++
				require.Equal(t, int32(0), pool.Stat().AcquiredConns(), "blob I/O retained")
			}
			input := executionstore.CompleteToolCallInput{
				ProjectID: testProjectID, AgentID: fixture.AgentID, ID: callID, RuntimeLockID: fixture.Lock.ID,
				Outcome: executionstore.ToolResultOutcomeSucceeded, ResultContentParts: parts,
			}
			for _, number := range numbers {
				input.ResultContentParts = json.RawMessage(
					strings.Replace(string(parts), `"number":1`, `"number":`+number, 1),
				)
				if runtime {
					_, err = store.Execution().CompleteRuntimeToolCall(ctx, executionstore.CompleteRuntimeToolCallInput{
						ProjectID: input.ProjectID, AgentID: input.AgentID, ID: input.ID, RuntimeLockID: input.RuntimeLockID,
						Outcome: input.Outcome, ResultContentParts: input.ResultContentParts,
					})
				} else {
					_, err = store.Execution().CompleteToolCall(ctx, input)
				}
				require.NoError(t, err, "completion with number=%s", number)
			}
			if name == "hidden text block" {
				var hiddenBlocks int
				require.NoError(t, pool.QueryRow(ctx, `
					SELECT count(*) FROM content_blocks block
					JOIN tool_call_results result ON result.agent_id = block.agent_id
					  AND result.id = block.owner_tool_call_result_id
					WHERE result.agent_id = $1 AND result.tool_call_id = $2
					  AND block.metadata->>'omnara_hidden' = 'true'
				`, fixture.AgentID, callID).Scan(&hiddenBlocks))
				require.Equal(t, 2, hiddenBlocks, "stored hidden blocks")
			}
			require.Equal(t, 1, ioCalls, "blob I/O calls")
			require.Equal(t, 1, blobs.puts, "uploads")
		})
	}
}

func TestToolOverflowExcludesBoundedAndControlTools(t *testing.T) {
	ctx := context.Background()
	pool := openIntegrationDB(t, ctx)
	seedMigratedDB(t, ctx, pool)
	blobs := &overflowBlobs{fail: true}
	store := newIntegrationStore(pool, storage.WithBlobStore(blobs))
	user := mustCreateProjectOperatorUser(t, ctx, store, "overflow-exclusions@example.com", "Overflow")
	fixture := newProcessDaemonFixtureInStore(t, ctx, store, user.ID, "overflow_exclusions", time.Now())
	parts, err := json.Marshal([]map[string]any{{"type": "text", "text": strings.Repeat("result", 10000)}})
	require.NoError(t, err)
	for _, name := range []string{
		"storage_read", "storage_search", "run_command", "read_process", "list_processes", "write_process", "stop_process",
		"storage_upload", "storage_download", "storage_list", "storage_write",
		"create_machine", "delete_machine", "inspect_machine", "set_interaction_handler",
	} {
		for _, outcome := range []executionstore.ToolResultOutcome{
			executionstore.ToolResultOutcomeSucceeded, executionstore.ToolResultOutcomeFailed,
		} {
			t.Run(name+"/"+string(outcome), func(t *testing.T) {
				callID := createToolCallForProcessTest(t, ctx, fixture, name+"_"+string(outcome), name)
				result, err := store.Execution().CompleteToolCall(ctx, executionstore.CompleteToolCallInput{
					ProjectID: testProjectID, AgentID: fixture.AgentID, ID: callID, RuntimeLockID: fixture.Lock.ID,
					Outcome: outcome, ResultContentParts: parts,
				})
				require.NoError(t, err, "excluded completion: %+v", result)
				require.Equal(t, executionstore.ToolCallStateCompleted, result.State, "excluded completion: %+v", result)
				call, err := store.Execution().GetToolCall(ctx, testProjectID, fixture.AgentID, callID)
				require.NoError(t, err)
				assertJSONRawEqual(t, call.ResultContentParts, string(parts))
			})
		}
	}
}
