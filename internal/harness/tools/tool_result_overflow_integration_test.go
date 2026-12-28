//go:build integration

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/blobstore"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/storage"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/omnara-ai/omnara/internal/testutil/integrationblob"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/webaccess"
	log "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

func TestWebFetchOverflowRetrieval(t *testing.T) {
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "fetch-overflow", false,
		storage.WithBlobStore(integrationblob.MustOpen(t, ctx)))
	var page strings.Builder
	for index := range 1000 {
		fmt.Fprintf(&page, "TARGET %04d %s\n", index, strings.Repeat("é", 30))
	}
	page.WriteString(strings.Repeat("extra line\n", 180000))
	page.WriteString(strings.Repeat("x", webaccess.MaxExtractedBytes-page.Len()-len("LATE_EVIDENCE")))
	page.WriteString("LATE_EVIDENCE")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(page.String()))
	}))
	defer server.Close()
	input, err := json.Marshal(map[string]string{"url": server.URL})
	require.NoError(t, err)
	call := startOverflowTestCall(t, &fixture, "web_fetch", string(input))
	call.Executor.Web.Fetcher = webaccess.NewFetcher(webaccess.FetcherOptions{AllowLoopback: true})
	require.NoError(t, call.Executor.executeAsyncTool(ctx, call, toolHandler{Async: runWebFetch}))
	result, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, call.ToolCallID)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolResultOutcomeSucceeded, result.Outcome, "fetch result: %+v", result)
	require.LessOrEqual(t, len(result.ResultContentParts), executionstore.ToolResultInlineBudgetBytes, "fetch result: %+v",
		result)
	var parts []struct {
		Value struct {
			Path       string `json:"path"`
			StatusCode int    `json:"status_code"`
		} `json:"value"`
	}
	require.NoError(t, json.Unmarshal(result.ResultContentParts, &parts))
	if len(parts) != 3 || parts[0].Value.Path == "" || parts[2].Value.StatusCode != http.StatusOK {
		t.Fatalf("missing path or inline metadata: %s", result.ResultContentParts)
	}
	path := parts[0].Value.Path
	t.Run("late evidence", func(t *testing.T) {
		setupSandbox(t)
		call.Call = model.ToolCall{Name: "storage_search", Input: json.RawMessage(
			`{"path":"` + path + `","args":["-F","-e","LATE_EVIDENCE"]}`)}
		result, err := runStorageSearchAsync(ctx, call)
		require.NoError(t, err)
		require.Contains(t, string(asyncCompletionContent(t, result)), "LATE_EVIDENCE")
	})
	for _, test := range []struct {
		name, input string
		run         asyncToolHandler
		offsetLine  int
	}{
		{"storage_search", `{"path":"` + path + `","args":["-e","^TARGET"],"limit":20}`, runStorageSearchAsync, 1},
		{"storage_search", `{"path":"` + path + `","args":["-e","^TARGET"],"offset_line":21,"limit":20}`,
			runStorageSearchAsync, 21},
		{"storage_read", `{"path":"` + path + `","offset_line":2,"limit_lines":1}`, runStorageReadAsync, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "storage_search" {
				setupSandbox(t)
			}
			call.Call = model.ToolCall{Name: test.name, Input: json.RawMessage(test.input)}
			dispatch, err := test.run(ctx, call)
			require.NoError(t, err)
			raw := asyncCompletionContent(t, dispatch)
			var content []struct {
				Value struct {
					MatchCount int    `json:"match_count"`
					Truncated  bool   `json:"truncated"`
					Content    string `json:"content"`
					Lines      []struct {
						LineNumber int `json:"line_number"`
					} `json:"lines"`
				} `json:"value"`
			}
			require.NoError(t, json.Unmarshal(raw, &content))
			if test.name == "storage_search" && (content[0].Value.MatchCount < 1 || content[0].Value.MatchCount > 20 ||
				!content[0].Value.Truncated ||
				len(content[0].Value.Lines) != content[0].Value.MatchCount ||
				content[0].Value.Lines[0].LineNumber != test.offsetLine) {
				t.Fatalf("search did not find separate original lines: %s", raw)
			}
			for index, match := range content[0].Value.Lines {
				require.Equal(t, test.offsetLine+index, match.LineNumber, "search skipped or duplicated a line: %s", raw)
			}
			if test.name == "storage_read" && content[0].Value.Content != "TARGET 0001 "+strings.Repeat("é", 30)+"\n" {
				t.Fatalf("read did not preserve original lines: %s", raw)
			}
		})
	}
}

type failingOverflowBlobStore struct {
	blobstore.Store
	cancel    context.CancelFunc
	beforePut func()
	puts      int
}

func (s *failingOverflowBlobStore) PutBlob(_ context.Context, _ string, _ []byte) (blobstore.Metadata, error) {
	s.puts++
	if s.beforePut != nil {
		s.beforePut()
	}
	if s.cancel != nil {
		s.cancel()
	}
	return blobstore.Metadata{}, errors.New("private blob backend failure")
}

func TestAsyncToolOverflowPersistenceFailure(t *testing.T) {
	t.Parallel()
	for _, outcome := range []executionstore.ToolResultOutcome{
		executionstore.ToolResultOutcomeSucceeded, executionstore.ToolResultOutcomeFailed,
	} {
		t.Run(string(outcome), func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			completionCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			blobs := &failingOverflowBlobStore{cancel: cancel}
			fixture := newIntegrationToolFixtureWithMCP(t, ctx, "overflow-failure", false, storage.WithBlobStore(blobs))
			call := startOverflowTestCall(t, &fixture, "web_fetch", `{"url":"https://example.com"}`)
			var events bytes.Buffer
			completionCtx = log.WithLogger(completionCtx, slog.New(slog.NewJSONHandler(&events, nil)))
			completionCtx = observeWebCall(completionCtx, call.ToolCallID, "web_fetch", call.Turn)
			content := newToolResultContent(textToolResultPart(strings.Repeat("x", 60000)))
			var err error
			if outcome == executionstore.ToolResultOutcomeSucceeded {
				err = call.Executor.completeAsyncToolResult(completionCtx, call.Turn, call.ToolCallID, content, outcome)
			} else {
				err = call.Executor.completeAsyncToolFailure(completionCtx, call.Turn, call.ToolCallID, content,
					errors.New("tool failed"))
			}
			require.NoError(t, err)
			result, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, call.ToolCallID)
			require.NoError(t, err)
			require.Equal(t, 1, strings.Count(events.String(), `"event.name":"web_tool.result"`))
			require.Contains(t, events.String(), "tool_result_persistence_failed")
			require.Contains(t, events.String(), `"web.failure_stage":"persistence"`)
			expected := "The tool ran successfully, but its result could not be stored."
			if outcome == executionstore.ToolResultOutcomeFailed {
				expected = "The tool failed, but its error result could not be stored."
			}
			if result.Outcome != executionstore.ToolResultOutcomeFailed ||
				!strings.Contains(string(result.ResultContentParts), expected) ||
				strings.Contains(string(result.ResultContentParts), "private blob") || blobs.puts != 1 {
				t.Fatalf("unexpected fallback: puts=%d result=%s", blobs.puts, result.ResultContentParts)
			}
			require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, toolsTestProjectID,
				fixture.Agent.ID, fixture.Lock.ID))
			after, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, call.ToolCallID)
			if err != nil || string(after.ResultContentParts) != string(result.ResultContentParts) {
				t.Fatalf("runtime cleanup changed the fallback: %v", err)
			}
		})
	}
}

func TestAsyncToolOverflowMissingCall(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	blobs := &failingOverflowBlobStore{}
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "missing-call", false, storage.WithBlobStore(blobs))
	missingID := fixture.Agent.ID
	_, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, missingID)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "missing tool call should not be retried")
	require.False(t, retryableAsyncToolPersistenceError(ctx, err), "missing tool call should not be retried")
	executor := Executor{Store: fixture.Store}
	content := newToolResultContent(textToolResultPart(strings.Repeat("x", 60000)))
	err = executor.completeAsyncToolResult(ctx, fixture.turn(), missingID, content,
		executionstore.ToolResultOutcomeSucceeded)
	require.ErrorIs(t, err, storeerr.ErrNotFound, "missing tool completion")
	require.Equal(t, 0, blobs.puts, "missing tool completion")
}

func TestAsyncToolInvalidResult(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		part    toolResultPart
		outcome executionstore.ToolResultOutcome
	}{
		{"nul", textToolResultPart("private\x00output"), executionstore.ToolResultOutcomeSucceeded},
		{"oversized", textToolResultPart(strings.Repeat("x", toolcatalog.MaxReadableArtifactBytes+1)),
			executionstore.ToolResultOutcomeFailed},
		{"invalid artifact ID", toolResultMediaPart{}, executionstore.ToolResultOutcomeSucceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()
			blobs := &failingOverflowBlobStore{}
			fixture := newIntegrationToolFixtureWithMCP(t, ctx, "invalid-result", false, storage.WithBlobStore(blobs))
			call := startOverflowTestCall(t, &fixture, "web_fetch", `{"url":"https://example.com"}`)
			content := newToolResultContent(test.part)
			require.NoError(t, call.Executor.completeAsyncToolResult(ctx, call.Turn, call.ToolCallID, content, test.outcome))
			result, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, call.ToolCallID)
			require.NoError(t, err)
			var parts []struct {
				Value struct {
					Code    string `json:"error_code"`
					Message string `json:"message"`
				} `json:"value"`
			}
			require.NoError(t, json.Unmarshal(result.ResultContentParts, &parts))
			if result.State != executionstore.ToolCallStateCompleted ||
				result.Outcome != executionstore.ToolResultOutcomeFailed ||
				len(result.ResultContentParts) > executionstore.ToolResultInlineBudgetBytes || len(parts) != 1 ||
				parts[0].Value.Code != "tool_result_invalid" ||
				parts[0].Value.Message != "The tool returned an invalid result." ||
				blobs.puts != 0 {
				t.Fatalf("unexpected invalid-result fallback: puts=%d result=%+v", blobs.puts, result)
			}
		})
	}
}

func TestAsyncToolOverflowFailureRechecksOwnership(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	completionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	blobs := &failingOverflowBlobStore{cancel: cancel}
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "overflow-owner", false, storage.WithBlobStore(blobs))
	call := startOverflowTestCall(t, &fixture, "web_fetch", `{"url":"https://example.com"}`)
	blobs.beforePut = func() {
		require.NoError(t, fixture.Store.Execution().ReleaseAgentRuntimeLock(ctx, toolsTestProjectID, fixture.Agent.ID,
			fixture.Lock.ID))
	}
	content := newToolResultContent(textToolResultPart(strings.Repeat("x", 60000)))
	require.ErrorIs(t, call.Executor.completeAsyncToolResult(completionCtx, call.Turn, call.ToolCallID, content,
		executionstore.ToolResultOutcomeSucceeded), storeerr.ErrRuntimeLockInactive, "completion after ownership loss")
	result, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, call.ToolCallID)
	if err != nil || strings.Contains(string(result.ResultContentParts), "tool_result_persistence_failed") {
		t.Fatalf("fallback replaced runtime recovery: %v", err)
	}
}

func startOverflowTestCall(t *testing.T, fixture *integrationToolFixture, name, input string) asyncToolContext {
	t.Helper()
	ctx := t.Context()
	call := fixture.recordToolCall(t, ctx, "overflow_call", name, input, fixture.Now.Add(time.Second))
	id := fixture.toolCallID(t, ctx, call.ID)
	_, err := fixture.Store.Execution().ExecuteToolCall(ctx, executionstore.ExecuteToolCallInput{
		ProjectID: toolsTestProjectID, AgentID: fixture.Agent.ID, ToolCallID: id, RuntimeLockID: fixture.Lock.ID,
	}, func(*executionstore.ToolCallReader) (executionstore.ToolCallCommand, error) {
		return executionstore.StartToolCallAsync(), nil
	})
	require.NoError(t, err)
	return asyncToolContext{Executor: Executor{Store: fixture.Store}, Turn: fixture.turn(), Call: call, ToolCallID: id}
}

func TestWebFetchAnchoredPreviewPreservesArtifact(t *testing.T) {
	ctx := t.Context()
	fixture := newIntegrationToolFixtureWithMCP(t, ctx, "anchor-preview", false,
		storage.WithBlobStore(integrationblob.MustOpen(t, ctx)))
	intro := strings.Repeat("文", 22000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<title>Résumé</title><main><h2>Pricing</h2><p>Basic $10</p><p>" + intro +
			"</p><h2 id='pro'>Pricing</h2><p>Professional plan costs $40 per month.</p></main>"))
	}))
	defer server.Close()
	input, err := json.Marshal(map[string]string{"url": server.URL + "#pro"})
	require.NoError(t, err)
	call := startOverflowTestCall(t, &fixture, "web_fetch", string(input))
	call.Executor.Web.Fetcher = webaccess.NewFetcher(webaccess.FetcherOptions{AllowLoopback: true})
	require.NoError(t, call.Executor.executeAsyncTool(ctx, call, toolHandler{Async: runWebFetch}))
	result, err := fixture.Store.Execution().GetToolCall(ctx, toolsTestProjectID, fixture.Agent.ID, call.ToolCallID)
	require.NoError(t, err)
	require.Equal(t, executionstore.ToolResultOutcomeSucceeded, result.Outcome)
	var parts []struct {
		Value struct {
			Preview, Path string
			Truncated     bool
		}
	}
	require.NoError(t, json.Unmarshal(result.ResultContentParts, &parts))
	require.Len(t, parts, 3)
	require.NotContains(t, string(result.ResultContentParts), "preview_start_byte")
	preview := parts[0].Value.Preview
	require.True(t, parts[0].Value.Truncated)
	require.False(t, parts[2].Value.Truncated)
	require.Contains(t, preview, "## Pricing")
	require.Contains(t, preview, "$40")
	require.NotContains(t, preview, "$10")
	id, err := resolveArtifactPath(parts[0].Value.Path)
	require.NoError(t, err)
	saved, _, err := loadArtifactContent(ctx, call, id)
	require.NoError(t, err)
	require.True(t, bytes.Contains(saved, []byte(preview)))
	require.True(t, bytes.Contains(saved, []byte(intro)))
	require.True(t, bytes.HasPrefix(saved, []byte("# Résumé\n\n## Pricing\n\nBasic $10")))
}
