//go:build integration

package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omnara-ai/omnara/internal/harness/tools"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/testutil/modeltest"
	"github.com/omnara-ai/omnara/internal/testutil/storagetest"
	"github.com/omnara-ai/omnara/internal/webaccess"
	log "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

const kernelTestExaSecret = "kernel-test-exa-secret-key"

func TestAgentExecutorWebToolsAsyncLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)

	// Fake Exa endpoint (keyed path) and a fetchable page.
	exaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != kernelTestExaSecret {
			t.Errorf("missing x-api-key header")
		}
		_, _ = w.Write(
			[]byte(`{"results":[{"url":"https://go.dev/blog/release","title":"Go Release Notes","text":"release snippet"}]}`),
		)
	}))
	defer exaServer.Close()
	pageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("fetched page body"))
	}))
	defer pageServer.Close()

	agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now, "web_search", "web_fetch")
	fetchInput, err := json.Marshal(map[string]string{"url": pageServer.URL})
	require.NoError(t, err, "marshal fetch input")
	modelClient := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		responses: []model.Response{
			{
				ID:         "resp_web_tools",
				StopReason: model.StopReasonToolUse,
				Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
					{ID: "call_web_search", Name: "web_search", Input: json.RawMessage(`{"query":"go release notes"}`)},
					{ID: "call_web_fetch", Name: "web_fetch", Input: fetchInput},
				}),
			},
			{
				ID:         "resp_web_tools_final",
				Content:    []model.ResponsePart{{Type: "text", Text: "web research finished"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor: tools.Executor{
			Store: fixture.Store,
			Web: webaccess.Clients{
				Search:  kernelTestExaProvider(t, exaServer),
				Fetcher: webaccess.NewFetcher(webaccess.FetcherOptions{AllowLoopback: true}),
			},
		},
		Now: func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "research go releases", fixture.Now.Add(time.Second))
	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "persist web tool output")
	var events bytes.Buffer
	observed := log.WithLogger(ctx, slog.New(slog.NewJSONHandler(&events, nil)))
	scope := executeNextToolWork(t, observed, fixture, executor, turn)
	select {
	case <-scope.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("web tool work did not finish")
	}
	require.NoError(t, scope.Err(), "execute web tool work")
	require.Equal(t, 2, strings.Count(events.String(), `"web.attempts":1`))
	require.Equal(t, 2, strings.Count(events.String(), `"event.name":"web_tool.result"`))
	for _, secret := range []string{kernelTestExaSecret, pageServer.URL, "go release notes", "fetched page body"} {
		require.NotContains(t, events.String(), secret)
	}
	executeNextModelWork(t, ctx, fixture, executor, turn)

	// Both tool calls completed with text content parts.
	completed, err := storagetest.ListCompletedToolCallsForTurn(ctx, fixture.Store, kernelTestProjectID, agentID,
		turn.TurnID)
	require.NoError(t, err, "list completed tool calls")
	partsByCall := map[string]string{}
	for _, call := range completed {
		partsByCall[call.ProviderCallID] = string(call.ResultContentParts)
	}
	for _, providerCallID := range []string{"call_web_search", "call_web_fetch"} {
		resultParts, ok := partsByCall[providerCallID]
		require.True(t, ok, "%s missing from completed tool calls: %v", providerCallID, partsByCall)
		require.Contains(t, resultParts, `"text"`, "%s content parts missing text: %s", providerCallID,
			resultParts)
		require.NotContains(t, resultParts, kernelTestExaSecret, "%s content parts leak the provider API key",
			providerCallID)
	}
	searchParts := partsByCall["call_web_search"]
	require.Contains(t, searchParts, "go.dev/blog/release", "search parts missing results")
	require.Contains(t, searchParts, "Go Release Notes", "search parts missing results")
	require.Contains(t, partsByCall["call_web_fetch"], "fetched page body", "fetch parts missing page content")

	// The API key never appears in durable model-visible records.
	var leaked int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT
  count(*)
FROM content_blocks block
JOIN agents agent ON agent.id = block.agent_id
WHERE agent.project_id = $1
  AND block.agent_id = $2
  AND (
    coalesce(block.text_content, '') LIKE '%' || $3 || '%'
    OR coalesce(block.structured_data, 'null'::jsonb)::text LIKE '%' || $3 || '%'
  )
`, kernelTestProjectID, agentID, kernelTestExaSecret).Scan(&leaked), "scan for key leak")
	require.LessOrEqual(t, leaked, 0, "provider API key leaked into")

	// Final model output produced after the wake.
	var finalOutputs int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_events event
JOIN content_blocks block
  ON block.agent_id = event.agent_id
 AND block.owner_model_output_id = event.model_output_id
JOIN agents agent ON agent.id = event.agent_id
WHERE agent.project_id = $1 AND event.agent_id = $2
  AND event.event_kind = 'model_output'
  AND block.block_kind = 'text'
  AND block.text_content = 'web research finished'
`, kernelTestProjectID, agentID).Scan(&finalOutputs), "count final output")
	require.Equal(t, 1, finalOutputs, "final outputs")
}

func kernelTestExaProvider(t *testing.T, server *httptest.Server) *webaccess.ExaProvider {
	t.Helper()
	target, err := url.Parse(server.URL)
	require.NoError(t, err, "parse Exa test server URL")
	client := server.Client()
	return &webaccess.ExaProvider{
		APIKey:     kernelTestExaSecret,
		HTTPClient: &http.Client{Transport: kernelExaTransport{target: target, base: client.Transport}},
	}
}

type kernelExaTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func (t kernelExaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = t.target.Scheme
	clone.URL.Host = t.target.Host
	return t.base.RoundTrip(clone)
}

// gatedSearchProvider blocks Search until released, so the test can hold a
// tool call in running state across a crash-replay re-dispatch.
type gatedSearchProvider struct {
	release chan struct{}
	started chan struct{}
	calls   atomic.Int32
}

func (g *gatedSearchProvider) Search(
	ctx context.Context,
	req webaccess.SearchRequest,
) (webaccess.SearchResponse, error) {
	g.calls.Add(1)
	select {
	case g.started <- struct{}{}:
	default:
	}
	select {
	case <-g.release:
	case <-ctx.Done():
		return webaccess.SearchResponse{}, ctx.Err()
	}
	return webaccess.SearchResponse{
		Provider: "gated",
		Results:  []webaccess.SearchResult{{URL: "https://example.org/gated", Title: "Gated", Snippet: "gated result"}},
	}, nil
}

func TestAgentExecutorWebSearchRemovesRunningToolCallFromToolWork(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixture := newKernelFixture(t, ctx)

	provider := &gatedSearchProvider{release: make(chan struct{}), started: make(chan struct{}, 1)}
	agentID, userID := fixture.createAgent(t, ctx, "openai/kernel-test", fixture.Now, "web_search")
	modelClient := &sequenceKernelModel{
		providerModelSlug: "kernel-test",
		responses: []model.Response{
			{
				ID:         "resp_gated_search",
				StopReason: model.StopReasonToolUse,
				Content: modeltest.ResponsePartsForToolCalls([]model.ToolCall{
					{ID: "call_gated_search", Name: "web_search", Input: json.RawMessage(`{"query":"gated"}`)},
				}),
			},
			{
				ID:         "resp_gated_final",
				Content:    []model.ResponsePart{{Type: "text", Text: "gated search finished"}},
				StopReason: model.StopReasonEndTurn,
			},
		},
	}
	executor := AgentExecutor{
		Store:         fixture.Store,
		ModelResolver: liveTestModelResolver(fixture.Store, modelClient),
		ToolExecutor:  tools.Executor{Store: fixture.Store, Web: webaccess.Clients{Search: provider}},
		Now:           func() time.Time { return fixture.Now.Add(2 * time.Second) },
	}
	turn := fixture.admitContentInputTurn(t, ctx, agentID, userID, "gated search", fixture.Now.Add(time.Second))

	require.NoError(t, executor.ExecuteModelWork(ctx, turn), "persist gated search output")
	scope := executeNextToolWork(t, ctx, fixture, executor, turn)
	var state string
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT state
FROM tool_call_read_projection
WHERE project_id = $1
  AND agent_id = $2
  AND id = (
    SELECT id
    FROM tool_call_read_projection
    WHERE project_id = $1 AND agent_id = $2 AND provider_call_id = 'call_gated_search'
  )
`, kernelTestProjectID, agentID).
		Scan(&state), "load running call")
	require.Equal(t, "running", state, "state after first dispatch")
	select {
	case <-provider.started:
	case <-time.After(2 * time.Second):
		t.Fatal("web search did not start")
	}

	var runnable int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_execution_state h JOIN agents a ON a.id=h.agent_id
WHERE a.project_id=$1 AND h.agent_id=$2 AND EXISTS(SELECT 1 FROM tool_calls t
 WHERE t.agent_id=h.agent_id AND t.model_output_id=h.pending_tool_output_id
 AND (t.state='awaiting_authorization' OR t.state='ready' AND t.type IN ('built_in','mcp')))
`, kernelTestProjectID, agentID).Scan(&runnable), "count runnable tool work")
	require.Equal(t, 0, runnable, "running web search exposed")
	require.Equal(t, int32(1), provider.calls.Load(), "web search calls")
	close(provider.release)
	select {
	case <-scope.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("gated web search did not finish")
	}
	require.NoError(t, scope.Err(), "gated web search completion")
	executeNextModelWork(t, ctx, fixture, executor, turn)

	var terminalResults int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM tool_call_results result
JOIN tool_call_read_projection call ON call.id = result.tool_call_id
  AND call.agent_id = result.agent_id
WHERE call.project_id = $1 AND call.agent_id = $2 AND call.provider_call_id = 'call_gated_search'
`, kernelTestProjectID, agentID).Scan(&terminalResults), "count terminal results")
	require.Equal(t, 1, terminalResults, "terminal results")
	var toolResultEvents int
	require.NoError(t, fixture.Pool.QueryRow(ctx, `
SELECT count(*)
FROM agent_events event
JOIN tool_call_results result ON result.id = event.tool_call_result_id
  AND result.agent_id = event.agent_id
JOIN tool_call_read_projection call ON call.id = result.tool_call_id
  AND call.agent_id = result.agent_id
WHERE call.project_id = $1
  AND event.agent_id = $2
  AND event.event_kind = 'tool_result'
  AND call.provider_call_id = 'call_gated_search'
`, kernelTestProjectID, agentID).Scan(&toolResultEvents), "count tool result events")
	require.Equal(t, 1, toolResultEvents, "tool result events")
}
