package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/mcp"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/testutil/mcptest"
	mlog "github.com/omnara-ai/omnara/observability/wideevent"
)

// silentCtx returns a context bound to a discard slog logger so the
// client's SSE warnings don't spam test output.
func silentCtx() context.Context {
	return mlog.WithLogger(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func newClient(t *testing.T) mcp.Client {
	t.Helper()
	return mcp.New(mcp.Options{HTTPClient: mcpTestHTTPClient(true)})
}

func mcpTestHTTPClient(allowLoopback bool) *http.Client {
	return outboundhttp.NewPublicClient(outboundhttp.PublicClientOptions{AllowLoopback: allowLoopback})
}

func initialized(t *testing.T, client mcp.Client, endpoint string) mcp.Conn {
	t.Helper()
	ctx := context.Background()
	sessionID, result, err := client.Initialize(ctx, mcp.Conn{EndpointURL: endpoint}, mcp.LegacyProtocolVersion)
	require.NoError(t, err, "initialize")
	conn := mcp.Conn{EndpointURL: endpoint, MCPSessionID: sessionID, ProtocolVersion: result.ProtocolVersion}
	require.NoError(t, client.Notify(ctx, conn, "notifications/initialized", json.RawMessage(`{}`)),
		"notifications/initialized")
	return conn
}

func TestInitializeJSON(t *testing.T) {
	ts := mcptest.NewJSONServer(t)
	client := newClient(t)

	sessionID, result, err := client.Initialize(context.Background(), mcp.Conn{EndpointURL: ts.URL},
		mcp.LegacyProtocolVersion)
	require.NoError(t, err, "initialize")
	assert.NotEmpty(t, sessionID, "expected non-empty session id, got empty")
	assert.NotEmpty(t, result.ProtocolVersion, "expected non-empty negotiated protocol version")
	if len(result.ServerInfo) == 0 || string(result.ServerInfo) == "{}" {
		t.Errorf("expected ServerInfo to be populated, got %+v", result.ServerInfo)
	}
}

func TestRoundTripJSON(t *testing.T) {
	ts := mcptest.NewJSONServer(t)
	client := newClient(t)
	conn := initialized(t, client, ts.URL)

	page, err := client.ListTools(context.Background(), conn, 2, "")
	require.NoError(t, err, "tools/list")
	tools := page.Tools
	require.NotEqual(t, 0, len(tools), "expected non-empty tool list")
	if !containsTool(tools, "greet") {
		t.Errorf("expected `greet` in tool list, got %v", toolNames(tools))
	}

	args, err := json.Marshal(map[string]any{"name": "world"})
	require.NoError(t, err, "marshal tool args")
	result, err := client.CallTool(context.Background(), conn, 3, mcp.ToolCall{Name: "greet", Arguments: args})
	require.NoError(t, err, "tools/call")
	assert.Equal(t, "Hi world", contentText(t, result), "expected 'Hi world'")
}

func TestClientSendsBearerAuthorization(t *testing.T) {
	var gotAuth atomic.Value
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		http.Error(w, "stop", http.StatusTeapot)
	}))
	defer ts.Close()

	client := newClient(t)
	_, err := client.CallTool(context.Background(), mcp.Conn{EndpointURL: ts.URL, BearerToken: "secret-token"}, 3,
		mcp.ToolCall{Name: "greet", Arguments: json.RawMessage(`{}`)})
	require.Error(t, err, "expected server error")
	if got := gotAuth.Load(); got != "Bearer secret-token" {
		t.Fatalf("Authorization header = %v, want bearer token", got)
	}
}

func TestRoundTripSSE(t *testing.T) {
	ts := mcptest.NewServer(t)
	client := newClient(t)
	conn := initialized(t, client, ts.URL)

	args, err := json.Marshal(map[string]any{"name": "world"})
	require.NoError(t, err, "marshal tool args")
	result, err := client.CallTool(context.Background(), conn, 3, mcp.ToolCall{Name: "greet", Arguments: args})
	require.NoError(t, err, "tools/call")
	assert.Equal(t, "Hi world", contentText(t, result), "expected 'Hi world'")
}

func TestSSEAcceptsSingleLineResponseUpToBodyLimit(t *testing.T) {
	t.Parallel()
	const bodyLimit = 4 * 1024 * 1024
	for _, tc := range []struct {
		name     string
		bodySize int
		wantErr  error
	}{
		{name: "above 1 MiB", bodySize: 1024*1024 + 1024},
		{name: "at the limit", bodySize: bodyLimit},
		{name: "over the limit", bodySize: bodyLimit + 1024, wantErr: mcp.ErrResponseTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prefix := `data: {"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"`
			suffix := `"}]}}` + "\n\n"
			wantText := strings.Repeat("x", tc.bodySize-len(prefix)-len(suffix))
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, prefix+wantText+suffix)
			}))
			t.Cleanup(ts.Close)

			result, err := newClient(t).CallTool(silentCtx(), mcp.Conn{EndpointURL: ts.URL}, 3,
				mcp.ToolCall{Name: "large", Arguments: json.RawMessage(`{}`)})
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.True(t, contentText(t, result) == wantText, "large tool result was altered")
		})
	}
}

func TestSSEInterleavedNotifications(t *testing.T) {
	ts := mcptest.NewServer(t)
	client := newClient(t)
	conn := initialized(t, client, ts.URL)

	params, err := json.Marshal(map[string]any{
		"name":      "noisy",
		"arguments": map[string]any{"steps": 3},
		"_meta":     map[string]any{"progressToken": "test-token"},
	})
	require.NoError(t, err, "marshal noisy tool params")
	result, err := client.Call(context.Background(), conn, "tools/call", params, 99)
	require.NoError(t, err, "tools/call")

	var ctr sdkmcp.CallToolResult
	require.NoError(t, json.Unmarshal(result, &ctr), "decode result")
	assert.Equal(t, "done", callToolResultText(t, &ctr), "expected 'done'")
}

func TestSessionResumption(t *testing.T) {
	ts := mcptest.NewServer(t)

	clientA := newClient(t)
	conn := initialized(t, clientA, ts.URL)
	require.NotEmpty(t, conn.MCPSessionID, "expected a session id from initialize")

	clientB := newClient(t)
	resumed := mcp.Conn{
		EndpointURL:     ts.URL,
		MCPSessionID:    conn.MCPSessionID,
		ProtocolVersion: conn.ProtocolVersion,
	}

	args, err := json.Marshal(map[string]any{"name": "resumed"})
	require.NoError(t, err, "marshal resumed tool args")
	result, err := clientB.CallTool(context.Background(), resumed, 100, mcp.ToolCall{Name: "greet", Arguments: args})
	require.NoError(t, err, "resumed call")
	assert.Equal(t, "Hi resumed", contentText(t, result), "expected 'Hi resumed'")
}

func TestSessionExpired404(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "session not found", http.StatusNotFound)
	}))
	t.Cleanup(ts.Close)

	client := newClient(t)
	conn := mcp.Conn{
		EndpointURL:     ts.URL,
		MCPSessionID:    "stale-session",
		ProtocolVersion: mcp.LegacyProtocolVersion,
	}
	_, err := client.Call(context.Background(), conn, "tools/list", json.RawMessage(`{}`), 1)
	assert.ErrorIs(t, err, mcp.ErrSessionExpired, "expected ErrSessionExpired, got %v", err)
}

func TestSSEIncomplete(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n"))
	}))
	t.Cleanup(ts.Close)

	client := newClient(t)
	conn := mcp.Conn{EndpointURL: ts.URL}
	_, err := client.Call(context.Background(), conn, "tools/list", json.RawMessage(`{}`), 1)
	assert.ErrorIs(t, err, mcp.ErrIncompleteStream, "expected ErrIncompleteStream, got %v", err)
}

// TestBodyCapJSONValidPrefix verifies that a valid JSON-RPC response
// followed by extra bytes past the cap is rejected. The old +N pattern
// would have happily decoded the valid prefix and ignored the rest.
func TestBodyCapJSONValidPrefix(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
		_, _ = w.Write([]byte(strings.Repeat(" ", 4096)))
	}))
	t.Cleanup(ts.Close)

	client := mcp.New(mcp.Options{HTTPClient: mcpTestHTTPClient(true), BodyLimit: 64})
	conn := mcp.Conn{EndpointURL: ts.URL}
	_, err := client.Call(context.Background(), conn, "ping", json.RawMessage(`{}`), 1)
	assert.ErrorIs(t, err, mcp.ErrResponseTooLarge, "expected ErrResponseTooLarge, got %v", err)
}

func TestBodyCapSSE(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// Emit a single oversized SSE event before any matching response.
		_, _ = w.Write([]byte("data: "))
		_, _ = w.Write([]byte(strings.Repeat("x", 8192)))
		_, _ = w.Write([]byte("\n\n"))
	}))
	t.Cleanup(ts.Close)

	client := mcp.New(mcp.Options{HTTPClient: mcpTestHTTPClient(true), BodyLimit: 1024})
	conn := mcp.Conn{EndpointURL: ts.URL}
	_, err := client.Call(silentCtx(), conn, "ping", json.RawMessage(`{}`), 1)
	assert.ErrorIs(t, err, mcp.ErrResponseTooLarge, "expected ErrResponseTooLarge, got %v", err)
}

func TestRequestHeaders(t *testing.T) {
	var accept, version atomic.Value
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accept.Store(r.Header.Get("Accept"))
		version.Store(r.Header.Get("Mcp-Protocol-Version"))
		body, _ := readBody(r)
		id := extractID(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, id)
	}))
	t.Cleanup(ts.Close)

	client := newClient(t)
	for id, test := range []struct {
		conn    mcp.Conn
		version string
	}{
		{conn: mcp.Conn{EndpointURL: ts.URL}},
		{conn: mcp.Conn{EndpointURL: ts.URL, ProtocolVersion: mcp.LegacyProtocolVersion}, version: mcp.LegacyProtocolVersion},
	} {
		_, err := client.Call(context.Background(), test.conn, "ping", json.RawMessage(`{}`), int64(id+1))
		require.NoError(t, err, "call %d", id)
		assert.Equal(t, "application/json, text/event-stream", accept.Load(), "Accept header")
		assert.Equal(t, test.version, version.Load(), "MCP-Protocol-Version header")
	}
}

func TestJSONRPCErrorSurfacesAsRPCError(t *testing.T) {
	ts := mcptest.NewJSONServer(t)
	client := newClient(t)
	conn := initialized(t, client, ts.URL)

	args, err := json.Marshal(map[string]any{})
	require.NoError(t, err, "marshal missing tool args")
	_, err = client.CallTool(context.Background(), conn, 99, mcp.ToolCall{Name: "does_not_exist", Arguments: args})
	require.Error(t, err, "expected an error for unknown tool")
	var rpcErr *mcp.RPCError
	require.ErrorAs(t, err, &rpcErr, "expected *mcp.RPCError, got %T: %v", err, err)
	assert.NotEqual(t, 0, rpcErr.Code, "expected non-zero JSON-RPC error code")
}

func TestSSRFLoopbackBlocked(t *testing.T) {
	ts := mcptest.NewJSONServer(t)

	client := mcp.New(mcp.Options{HTTPClient: mcpTestHTTPClient(false)})
	conn := mcp.Conn{EndpointURL: ts.URL}
	_, err := client.Call(context.Background(), conn, "ping", json.RawMessage(`{}`), 1)
	assert.ErrorIs(t, err, ssrf.ErrBlockedAddress, "expected ErrBlockedAddress, got %v", err)
}

func TestInitializeRejectsEmptyProtocolVersion(t *testing.T) {
	client := newClient(t)
	_, _, err := client.Initialize(context.Background(), mcp.Conn{EndpointURL: "http://example.invalid"}, "  ")
	require.Error(t, err, "expected error for empty protocol version, got nil")
}

func TestNotifyAccepts204(t *testing.T) {
	var hits int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(ts.Close)

	client := newClient(t)
	conn := mcp.Conn{EndpointURL: ts.URL}
	require.NoError(t, client.Notify(context.Background(), conn, "notifications/initialized", json.RawMessage(`{}`)),
		"notify returned error on 204")
	assert.Equal(t, int32(1), atomic.LoadInt32(&hits), "expected 1 server hit, got %d", hits)
}

func TestNotifySessionExpired(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no session", http.StatusNotFound)
	}))
	t.Cleanup(ts.Close)

	client := newClient(t)
	conn := mcp.Conn{EndpointURL: ts.URL, MCPSessionID: "stale"}
	err := client.Notify(context.Background(), conn, "notifications/canceled", json.RawMessage(`{}`))
	assert.ErrorIs(t, err, mcp.ErrSessionExpired, "expected ErrSessionExpired, got %v", err)
}

func TestHTTPErrorTypedStatus(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusBadGateway)
	}))
	t.Cleanup(ts.Close)

	client := newClient(t)
	conn := mcp.Conn{EndpointURL: ts.URL}
	_, err := client.Call(context.Background(), conn, "ping", json.RawMessage(`{}`), 1)

	var httpErr *mcp.HTTPError
	require.ErrorAs(t, err, &httpErr, "expected *mcp.HTTPError, got %T: %v", err, err)
	assert.Equal(t, http.StatusBadGateway, httpErr.Status, "expected status 502")
}

func TestRedirectsBlocked(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://evil.example/")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(ts.Close)

	client := newClient(t)
	conn := mcp.Conn{EndpointURL: ts.URL, MCPSessionID: "secret-session"}
	_, err := client.Call(context.Background(), conn, "ping", json.RawMessage(`{}`), 1)
	assert.ErrorIs(t, err, outboundhttp.ErrRedirect, "expected ErrRedirect, got %v", err)
}

func TestContentTypeStrictMatch(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		wantOK      bool
	}{
		{"json bare", "application/json", true},
		{"json with charset", "application/json; charset=utf-8", true},
		{"jsonwhatever", "application/jsonwhatever", false},
		{"json-seq", "application/json-seq", false},
		{"sse bare", "text/event-stream", true},
		{"sse with charset", "text/event-stream; charset=utf-8", true},
		{"text/plain", "text/plain", false},
		{"garbage", "this is not a media type", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(http.StatusOK)
				if strings.HasPrefix(tc.contentType, "text/event-stream") {
					_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n"))
				} else {
					_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
				}
			}))
			t.Cleanup(ts.Close)

			client := newClient(t)
			conn := mcp.Conn{EndpointURL: ts.URL}
			_, err := client.Call(context.Background(), conn, "ping", json.RawMessage(`{}`), 1)
			if tc.wantOK && err != nil {
				t.Errorf("expected success for %q, got %v", tc.contentType, err)
			}
			if !tc.wantOK && !errors.Is(err, mcp.ErrUnsupportedResponse) {
				t.Errorf("expected ErrUnsupportedResponse for %q, got %v", tc.contentType, err)
			}
		})
	}
}

func TestJSONRPCBatchResponse(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := readBody(r)
		id := extractID(body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// Send a batch with an unrelated notification + the real
		// response. The client should pick out the matching id.
		_, _ = fmt.Fprintf(
			w,
			`[{"jsonrpc":"2.0","method":"notifications/log","params":{}},{"jsonrpc":"2.0","id":%s,"result":{"ok":true}}]`,
			id,
		)
	}))
	t.Cleanup(ts.Close)

	client := newClient(t)
	conn := mcp.Conn{EndpointURL: ts.URL}
	result, err := client.Call(context.Background(), conn, "ping", json.RawMessage(`{}`), 42)
	require.NoError(t, err, "call")
	assert.Contains(t, string(result), `"ok":true`, "expected ok:true in result, got %s", result)
}

func TestStringIDMatch(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := readBody(r)
		id := extractID(body) // numeric, e.g. "7"
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// Echo the id back as a string. JSON-RPC spec violation, but
		// some servers do this; our matcher should tolerate it.
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":"%s","result":{}}`, strings.Trim(id, `"`))
	}))
	t.Cleanup(ts.Close)

	client := newClient(t)
	conn := mcp.Conn{EndpointURL: ts.URL}
	_, err := client.Call(context.Background(), conn, "ping", json.RawMessage(`{}`), 7)
	assert.NoError(t, err, "expected string-id to match int request id")
}

func TestSSEIgnoresNullIDResponse(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// First a parse-error response with id:null (must be skipped),
		// then the real response.
		_, _ = w.Write([]byte(
			"data: {\"jsonrpc\":\"2.0\",\"id\":null,\"error\":{\"code\":-32700,\"message\":\"parse error\"}}\n\n",
		))
		_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"id\":5,\"result\":{}}\n\n"))
	}))
	t.Cleanup(ts.Close)

	client := newClient(t)
	conn := mcp.Conn{EndpointURL: ts.URL}
	_, err := client.Call(context.Background(), conn, "ping", json.RawMessage(`{}`), 5)
	assert.NoError(t, err, "expected null-id response to be ignored")
}

func TestSSEWallClockTimeout(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(": keepalive\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(ts.Close)

	client := mcp.New(mcp.Options{
		HTTPClient:          mcpTestHTTPClient(true),
		SSEWallClockTimeout: 200 * time.Millisecond,
	})
	conn := mcp.Conn{EndpointURL: ts.URL}
	start := time.Now()
	_, err := client.Call(context.Background(), conn, "ping", json.RawMessage(`{}`), 1)
	elapsed := time.Since(start)
	require.Error(t, err, "expected an error from SSE wall-clock timeout")
	if elapsed > 3*time.Second {
		t.Errorf("expected timeout to fire within ~200ms, took %s", elapsed)
	}
}

func TestSSECanOutliveRequestTimeoutAfterHeaders(t *testing.T) {
	sseHeadersSent := make(chan struct{})
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/hang" {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush()
		}
		close(sseHeadersSent)

		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"ok\":true}}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(ts.Close)

	client := mcp.New(mcp.Options{
		HTTPClient:          mcpTestHTTPClient(true),
		RequestTimeout:      50 * time.Millisecond,
		SSEWallClockTimeout: 30 * time.Second,
	})

	type callResult struct {
		result json.RawMessage
		err    error
	}
	done := make(chan callResult, 1)
	go func() {
		conn := mcp.Conn{EndpointURL: ts.URL}
		result, err := client.Call(context.Background(), conn, "ping", json.RawMessage(`{}`), 1)
		done <- callResult{result: result, err: err}
	}()

	<-sseHeadersSent
	probeConn := mcp.Conn{EndpointURL: ts.URL + "/hang"}
	_, err := client.Call(context.Background(), probeConn, "ping", json.RawMessage(`{}`), 2)
	require.Error(t, err, "expected request timeout error from hanging endpoint")
	close(release)

	out := <-done
	require.NoError(t, out.err, "call")
	assert.Contains(t, string(out.result), `"ok":true`, "expected ok:true in result, got %s", out.result)
}

type panicRoundTripper struct{}

func (panicRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	panic("transport failure")
}

func TestHTTPClientContainsTransportPanic(t *testing.T) {
	client := mcp.New(mcp.Options{HTTPClient: &http.Client{Transport: panicRoundTripper{}}})
	_, _, err := client.Initialize(context.Background(), mcp.Conn{EndpointURL: "https://example.com/mcp"},
		mcp.LegacyProtocolVersion)
	require.Error(t, err, "initialize error")
	require.Contains(t, err.Error(), "mcp: HTTP request panicked: transport failure", "initialize error")
}

func containsTool(tools []*sdkmcp.Tool, name string) bool {
	for _, t := range tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

func toolNames(tools []*sdkmcp.Tool) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		out[i] = t.Name
	}
	return out
}

func contentText(t *testing.T, r *sdkmcp.CallToolResult) string {
	t.Helper()
	return callToolResultText(t, r)
}

func callToolResultText(t *testing.T, r *sdkmcp.CallToolResult) string {
	t.Helper()
	require.Equal(t, 1, len(r.Content), "expected 1 content block")
	text, ok := r.Content[0].(*sdkmcp.TextContent)
	if !ok {
		t.Fatalf("expected *TextContent, got %T", r.Content[0])
	}
	return text.Text
}

func readBody(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	var buf bytes.Buffer
	_, err := buf.ReadFrom(r.Body)
	return buf.Bytes(), err
}

func extractID(body []byte) string {
	var msg struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(body, &msg) != nil || len(msg.ID) == 0 {
		return "null"
	}
	return string(msg.ID)
}

func TestCallToolClassifiesLostResponses(t *testing.T) {
	refused := httptest.NewServer(http.NotFoundHandler())
	refusedURL := refused.URL
	refused.Close()
	for _, test := range []struct {
		name    string
		handler http.HandlerFunc
		url     string
		lost    bool
		want    string
	}{
		{
			name: "connection dropped after the request",
			handler: func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				conn, _, err := http.NewResponseController(w).Hijack()
				if err == nil {
					_ = conn.Close()
				}
			},
			lost: true,
		},
		{
			name: "gateway error",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "upstream timed out", http.StatusBadGateway)
			},
			lost: true,
			want: "upstream timed out",
		},
		{
			name: "unreadable body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":3,"result":{"content":`))
			},
			lost: true,
		},
		{
			name: "request rejected",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "bad arguments", http.StatusBadRequest)
			},
		},
		{
			name: "json-rpc error",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":3,"error":{"code":-32602,"message":"nope"}}`))
			},
		},
		{name: "never connected", url: refusedURL},
	} {
		t.Run(test.name, func(t *testing.T) {
			url := test.url
			if test.handler != nil {
				ts := httptest.NewServer(test.handler)
				defer ts.Close()
				url = ts.URL
			}
			_, err := newClient(t).CallTool(context.Background(), mcp.Conn{EndpointURL: url}, 3,
				mcp.ToolCall{Name: "send", Arguments: json.RawMessage(`{}`)})
			if err == nil {
				t.Fatal("expected an error")
			}
			var lost *mcp.ResponseLostError
			if got := errors.As(err, &lost); got != test.lost {
				t.Fatalf("response lost = %v, want %v (error %v)", got, test.lost, err)
			}
			if test.want != "" && !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error %q does not keep what the server returned (%q)", err, test.want)
			}
		})
	}
}
