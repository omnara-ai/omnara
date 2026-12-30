package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/model"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/omnara-ai/omnara/internal/toolcatalog"
	"github.com/omnara-ai/omnara/internal/webaccess"
	log "github.com/omnara-ai/omnara/observability/wideevent"
	"github.com/stretchr/testify/require"
)

func TestResolveWebSearchRequest(t *testing.T) {
	resolved, err := resolveWebSearchRequest(
		json.RawMessage(`{"query":"go generics","num_results":7,"recency":"week","domains":["go.dev","-spam.com"]}`),
	)
	require.NoError(t, err, "resolve")
	if resolved.Query != "go generics" || resolved.NumResults != 7 || resolved.Recency != "week" ||
		len(resolved.Domains) != 2 {
		t.Fatalf("resolved = %+v", resolved)
	}
	defaulted, err := resolveWebSearchRequest(json.RawMessage(`{"query":"x"}`))
	require.NoError(t, err, "defaults: %+v", defaulted)
	require.Equal(t, webSearchDefaultResults, defaulted.NumResults, "defaults: %+v", defaulted)
	bad := []string{
		`{}`,
		`{"query":"   "}`,
		`{"query":"x","num_results":0}`,
		`{"query":"x","num_results":21}`,
		`{"query":"x","recency":"decade"}`,
		`{"query":"x","domains":[" "]}`,
		`{"query":"x","unknown_field":true}`,
		`{"query":null}`,
	}
	for _, input := range bad {
		_, err := resolveWebSearchRequest(json.RawMessage(input))
		require.Error(t, err, "input %s should fail validation", input)
	}
}

func TestResolveWebFetchRequest(t *testing.T) {
	resolved, err := resolveWebFetchRequest(
		json.RawMessage(`{"url":"https://example.com/docs","format":"text","timeout_seconds":10}`),
	)
	require.NoError(t, err, "resolve")
	if resolved.URL != "https://example.com/docs" || resolved.Format != "text" || resolved.TimeoutSeconds != 10 {
		t.Fatalf("resolved = %+v", resolved)
	}
	defaulted, err := resolveWebFetchRequest(json.RawMessage(`{"url":"http://example.com"}`))
	if err != nil || defaulted.Format != "markdown" || defaulted.TimeoutSeconds != webaccess.DefaultFetchTimeoutSeconds {
		t.Fatalf("defaults: %+v err=%v", defaulted, err)
	}
	mixed, err := resolveWebFetchRequest(json.RawMessage(`{"url":"HtTpS://example.com/Case%2FItem?q=VaL#Here"}`))
	require.NoError(t, err)
	require.Equal(t, "HtTpS://example.com/Case%2FItem?q=VaL#Here", mixed.URL)
	bad := []string{
		`{}`,
		`{"url":"https://"}`,
		`{"url":"httpſ://example.com"}`,
		`{"url":"https://u:p@example.com"}`,
		`{"url":"ftp://example.com"}`,
		`{"url":"example.com"}`,
		`{"url":"https://example.com","format":"html"}`,
		`{"url":"https://example.com","timeout_seconds":0}`,
		`{"url":"https://example.com","timeout_seconds":121}`,
		`{"url":"https://example.com","extra":1}`,
	}
	for _, input := range bad {
		_, err := resolveWebFetchRequest(json.RawMessage(input))
		require.Error(t, err, "input %s should fail validation", input)
	}
}

func TestWebInputValidatorsAreRegistered(t *testing.T) {
	require.NoError(t, validateRegisteredToolInput("web_search",
		json.RawMessage(`{"query":"x"}`)), "valid web_search call rejected")
	require.NoError(t, validateRegisteredToolInput("web_fetch",
		json.RawMessage(`{"url":"https://x.example"}`)), "valid web_fetch call rejected")
	require.Error(t, validateRegisteredToolInput("web_search", json.RawMessage(`{"query":"   "}`)),
		"web_search with a blank query must fail semantic validation")
}

func TestWebFetchURLDiagnostics(t *testing.T) {
	for target, reason := range map[string]string{
		"https://example.org/100%?token=private": "invalid URL escape",
		"https://example.org:wrong/":             "invalid port",
		"https://example.org:65536/":             "between 1 and 65535",
		"http://[::1]:0/":                        "between 1 and 65535",
	} {
		input, err := json.Marshal(webFetchRequest{URL: target})
		require.NoError(t, err)
		err = validateWebFetchInput(input)
		require.ErrorContains(t, err, reason)
		require.NotContains(t, err.Error(), target)
		require.NotContains(t, err.Error(), "private")
	}
}

type webValidationAuthority struct{ runtimeLockAuthority }

func (webValidationAuthority) complete(
	_ context.Context, _ Executor, _ Turn, id uuid.UUID, outcome executionstore.ToolResultOutcome, _ json.RawMessage,
) (executionstore.ToolCallRecord, error) {
	return executionstore.ToolCallRecord{ID: id, Outcome: outcome}, nil
}

func TestWebValidationLogsOnlyBuiltInCalls(t *testing.T) {
	turn := Turn{authority: webValidationAuthority{}}
	for _, name := range []string{toolcatalog.ToolNameWebFetch, toolcatalog.ToolNameWebSearch} {
		for _, kind := range []string{toolcatalog.ToolTypeBuiltIn, toolcatalog.ToolTypeCustom} {
			var events bytes.Buffer
			ctx := log.WithLogger(t.Context(), slog.New(log.NewJSONHandler(&events, nil)))
			call := executionstore.ToolCallRecord{ID: uuid.New(), Name: name, Type: kind}
			err := (Executor{}).completeInvalidToolCall(ctx, turn, &call, "malformed", errors.New("invalid input"))
			require.NoError(t, err)
			require.Equal(t, kind == toolcatalog.ToolTypeBuiltIn, strings.Contains(events.String(), "web_tool.result"))
		}
	}
}

type fakeSearchProvider struct {
	response webaccess.SearchResponse
	err      error
	gotReq   webaccess.SearchRequest
}

func (f *fakeSearchProvider) Search(
	ctx context.Context,
	req webaccess.SearchRequest,
) (webaccess.SearchResponse, error) {
	f.gotReq = req
	return f.response, f.err
}

func decodeParts(t *testing.T, raw json.RawMessage) []map[string]json.RawMessage {
	t.Helper()
	var parts []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &parts), "decode content parts (%s)", raw)
	return parts
}

func partText(t *testing.T, parts []map[string]json.RawMessage, partType, field string) string {
	t.Helper()
	for _, part := range parts {
		var pt string
		_ = json.Unmarshal(part["type"], &pt)
		if pt == partType {
			var value string
			_ = json.Unmarshal(part[field], &value)
			return value
		}
	}
	return ""
}

func asyncCompletionContent(t *testing.T, result asyncPhaseResult) json.RawMessage {
	t.Helper()
	completed, ok := result.(completeAsync)
	require.True(t, ok, "async result = %T, want complete", result)
	content, err := completed.content.contentParts()
	require.NoError(t, err, "marshal completed async content")
	return content
}

func asyncFailureContent(t *testing.T, result asyncPhaseResult) json.RawMessage {
	t.Helper()
	failed, ok := result.(failAsync)
	require.True(t, ok, "async result = %T, want failure", result)
	require.Error(t, failed.cause, "async failure has no cause")
	content, err := failed.content.contentParts()
	require.NoError(t, err, "marshal failed async content")
	return content
}

func TestWebSearchHandlerSuccessParts(t *testing.T) {
	provider := &fakeSearchProvider{response: webaccess.SearchResponse{
		Provider: "exa",
		Results: []webaccess.SearchResult{
			{URL: "https://go.dev/blog/a", Title: "Post A", Snippet: "alpha snippet"},
			{URL: "https://go.dev/blog/b", Title: "Post B", Snippet: "beta snippet"},
		},
	}}
	executor := Executor{Web: webaccess.Clients{Search: provider}}
	dispatch, err := runWebSearch(context.Background(), asyncToolContext{
		Executor: executor,
		Call:     model.ToolCall{Name: "web_search", Input: json.RawMessage(`{"query":"go releases","num_results":2}`)},
	})
	require.NoError(t, err, "run web search")
	require.Equal(t, "go releases", provider.gotReq.Query, "provider request = %+v", provider.gotReq)
	require.Equal(t, 2, provider.gotReq.NumResults, "provider request = %+v", provider.gotReq)
	parts := decodeParts(t, asyncCompletionContent(t, dispatch))
	require.Equal(t, 1, len(parts), "content parts")
	text := partText(t, parts, "text", "text")
	require.Contains(t, text, "Post A", "text part missing results")
	require.Contains(t, text, "https://go.dev/blog/b", "text part missing results")
}

func TestWebSearchHandlerFailuresPreserveStructuredContent(t *testing.T) {
	provider := &fakeSearchProvider{
		err: &webaccess.ProviderError{Code: webaccess.ErrorCodeRateLimited, Message: "slow down", Retryable: true},
	}
	dispatch, err := runWebSearch(context.Background(), asyncToolContext{
		Executor: Executor{Web: webaccess.Clients{Search: provider}},
		Call:     model.ToolCall{Name: "web_search", Input: json.RawMessage(`{"query":"q"}`)},
	})
	require.NoError(t, err, "run web search failure")
	content := asyncFailureContent(t, dispatch)
	require.Contains(t, string(content), webaccess.ErrorCodeRateLimited, "structured failure missing fields: %s", content)
	require.Contains(t, string(content), `"retryable":true`, "structured failure missing fields: %s", content)
	require.NotContains(t, string(content), `"ok"`, "structured failure missing fields: %s", content)

	// Nil provider → structured unconfigured result.
	dispatch, err = runWebSearch(context.Background(), asyncToolContext{
		Executor: Executor{},
		Call:     model.ToolCall{Name: "web_search", Input: json.RawMessage(`{"query":"q"}`)},
	})
	content = asyncFailureContent(t, dispatch)
	require.NoError(t, err, "nil provider result=%s", content)
	require.Contains(t, string(content), webaccess.ErrorCodeSearchUnavailable, "nil provider result=%s", content)

	// Malformed input → structured failure, not error.
	dispatch, err = runWebSearch(context.Background(), asyncToolContext{
		Executor: Executor{Web: webaccess.Clients{Search: provider}},
		Call:     model.ToolCall{Name: "web_search", Input: json.RawMessage(`{}`)},
	})
	content = asyncFailureContent(t, dispatch)
	require.NoError(t, err, "malformed input result=%s", content)
	require.Contains(t, string(content), `"error"`, "malformed input result=%s", content)
}

func TestWebFetchHandlerSuccessAndBlockedParts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("plain body content"))
	}))
	defer server.Close()

	fetcher := webaccess.NewFetcher(webaccess.FetcherOptions{AllowLoopback: true})
	executor := Executor{Web: webaccess.Clients{Fetcher: fetcher}}
	input, err := json.Marshal(map[string]string{"url": server.URL})
	require.NoError(t, err, "marshal fetch input")
	dispatch, err := runWebFetch(context.Background(),
		asyncToolContext{Executor: executor, Call: model.ToolCall{Name: "web_fetch", Input: input}})
	require.NoError(t, err, "run web fetch")
	parts := decodeParts(t, asyncCompletionContent(t, dispatch))
	require.Contains(t, partText(t, parts, "text", "text"), "plain body content", "text part")

	blockedFetcher := webaccess.NewFetcher(webaccess.FetcherOptions{})
	dispatch, err = runWebFetch(context.Background(), asyncToolContext{
		Executor: Executor{Web: webaccess.Clients{Fetcher: blockedFetcher}},
		Call:     model.ToolCall{Name: "web_fetch", Input: json.RawMessage(`{"url":"http://169.254.169.254/latest/"}`)},
	})
	require.NoError(t, err, "run blocked web fetch")
	content := asyncFailureContent(t, dispatch)
	require.Contains(t, string(content), webaccess.ErrorCodeFetchBlocked, "blocked result missing guidance: %s", content)
	require.Contains(t, string(content), "run_command", "blocked result missing guidance: %s", content)
}

func TestWebFetchHandlerFailuresPreserveStructuredContent(t *testing.T) {
	dispatch, err := runWebFetch(context.Background(), asyncToolContext{
		Executor: Executor{},
		Call:     model.ToolCall{Name: "web_fetch", Input: json.RawMessage(`{"url":"https://example.com"}`)},
	})
	require.NoError(t, err, "run unconfigured web fetch")
	content := asyncFailureContent(t, dispatch)
	require.Contains(t, string(content), "web fetch is not configured",
		"nil fetcher result missing structured failure: %s", content)
}

func TestWebFetchToolResultContentRetainsFullExtractedContent(t *testing.T) {
	content := strings.Repeat("é", 30_005)
	result, err := webFetchToolResultContent(webaccess.FetchResult{
		URL:         "https://example.com/start",
		FinalURL:    "https://example.com/final",
		Title:       "Example Title",
		StatusCode:  200,
		ContentType: "text/html",
		Content:     content,
		Bytes:       int64(len(content)),
	})
	require.NoError(t, err, "content parts")
	contentParts, err := result.contentParts()
	require.NoError(t, err, "marshal content parts")
	parts := decodeParts(t, contentParts)
	text := partText(t, parts, "text", "text")
	if !strings.HasPrefix(text, "# Example Title\n\n") || strings.Contains(text, "[content truncated:") {
		t.Fatalf("rendered text missing title or truncation marker: %q", text[:min(len(text), 120)])
	}
	require.True(t, utf8.ValidString(text), "rendered text invalid or wrong rune count")
	require.Equal(t, 30_005, strings.Count(text, "é"), "rendered text invalid or wrong rune count")
	var structuredFound bool
	for _, part := range parts {
		var pt string
		_ = json.Unmarshal(part["type"], &pt)
		if pt != "structured_data" {
			continue
		}
		structuredFound = true
		var value struct {
			Title      string `json:"title"`
			StatusCode int    `json:"status_code"`
			Truncated  bool   `json:"truncated"`
		}
		require.NoError(t, json.Unmarshal(part["value"], &value), "decode structured value")
		if value.Title != "Example Title" || value.StatusCode != http.StatusOK || value.Truncated {
			t.Fatalf("structured value = %+v", value)
		}
	}
	require.True(t, structuredFound, "structured_data part missing")
}

func TestWebFetchPreviewOffsetIsPrivate(t *testing.T) {
	result, err := webFetchToolResultContent(webaccess.FetchResult{
		URL: "https://example.org/#price", Title: "Résumé", Content: "文\nPrice $42", PreviewStart: len("文\n"),
	})
	require.NoError(t, err)
	raw, err := result.contentParts()
	require.NoError(t, err)
	require.Len(t, decodeParts(t, raw), 2)
	require.NotContains(t, string(raw), "preview_start_byte")
	require.Equal(t, len("# Résumé\n\n文\n"), result.previewStart)
}

func TestWebFetchToolResultContentPreservesEmptyTextBlock(t *testing.T) {
	result, err := webFetchToolResultContent(webaccess.FetchResult{
		URL:         "https://example.com/empty",
		FinalURL:    "https://example.com/empty",
		StatusCode:  http.StatusNoContent,
		ContentType: "text/plain",
	})
	require.NoError(t, err, "content parts")
	contentParts, err := result.contentParts()
	require.NoError(t, err, "marshal content parts")
	parts := decodeParts(t, contentParts)
	require.Len(t, parts, 2, "content parts = %s, want empty text and structured blocks", contentParts)
	require.Equal(t, "", partText(t, parts, "text", "text"), "text content")
	require.Contains(t, string(contentParts), `"status_code":204`,
		"structured content = %s, want status code 204", contentParts)
}

func TestWebSearchToolResultContentKeepsTextVerbatim(t *testing.T) {
	snippet := strings.Repeat("é", 2000) + ` <b>"quoted" & \ raw</b>`
	result := webSearchToolResultContent(`say "hi" \ <now>`, webaccess.SearchResponse{
		Provider: "test",
		Results: []webaccess.SearchResult{{
			URL:       "https://example.com/?a=1&b=2",
			Title:     "<Unicode> & co",
			Snippet:   snippet,
			Published: "2026-01-02",
		}},
	})
	contentParts, err := result.contentParts()
	require.NoError(t, err, "marshal content parts")
	text := partText(t, decodeParts(t, contentParts), "text", "text")
	for _, want := range []string{
		`Web search results for "say "hi" \ <now>":`,
		"<Unicode> & co",
		"https://example.com/?a=1&b=2",
		"Published: 2026-01-02",
		snippet,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("search text missing %q verbatim: %q", want, text[:min(len(text), 200)])
		}
	}
}
