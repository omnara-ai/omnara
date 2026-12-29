package webaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/observability/metrics"
	"github.com/stretchr/testify/require"
)

func TestExaClientMetricsPath(t *testing.T) {
	for _, tc := range []struct{ key, path string }{
		{"test-key", "/search"},
		{"", "/mcp"},
		{" \t", "/mcp"},
	} {
		set := metrics.New()
		clients := NewClients(FetcherOptions{}, tc.key, metrics.NewHTTPClientRecorder(set, metrics.SubsystemHTTPClient))
		provider := testutil.RequireType[*ExaProvider](t, clients.Search)
		_, err := provider.HTTPClient.Get("https://127.0.0.1/private?tools=example")
		require.ErrorIs(t, err, ssrf.ErrBlockedAddress)
		scrape := httptest.NewRecorder()
		set.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, metrics.ScrapePath, nil))
		require.Contains(t, scrape.Body.String(), `path="`+tc.path+`"`)
		require.NotContains(t, scrape.Body.String(), "private")
		require.NotContains(t, scrape.Body.String(), "tools=")
	}
}

func exaProviderForServer(t *testing.T, server *httptest.Server, apiKey string) *ExaProvider {
	t.Helper()
	target, err := url.Parse(server.URL)
	require.NoError(t, err, "parse Exa test server URL")
	base := server.Client()
	return &ExaProvider{
		APIKey:     apiKey,
		HTTPClient: &http.Client{Transport: rewriteExaTransport{target: target, base: base.Transport}},
	}
}

type rewriteExaTransport struct {
	target *url.URL
	base   http.RoundTripper
}

func newExaMCPServer(
	t *testing.T,
	jsonResponse bool,
	handle func(exaMCPSearchArguments) *sdkmcp.CallToolResult,
) *httptest.Server {
	t.Helper()
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "exa-test", Version: "v0"}, nil)
	sdkmcp.AddTool(server, &sdkmcp.Tool{Name: exaMCPSearchTool}, func(
		_ context.Context,
		_ *sdkmcp.CallToolRequest,
		args exaMCPSearchArguments,
	) (*sdkmcp.CallToolResult, any, error) {
		return handle(args), nil, nil
	})
	httpServer := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(
		func(*http.Request) *sdkmcp.Server { return server },
		&sdkmcp.StreamableHTTPOptions{JSONResponse: jsonResponse},
	))
	t.Cleanup(httpServer.Close)
	return httpServer
}

func (t rewriteExaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = t.target.Scheme
	clone.URL.Host = t.target.Host
	clone.Host = t.target.Host
	return t.base.RoundTrip(clone)
}

func TestExaProviderDirectSearchMapsRequestAndResponse(t *testing.T) {
	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "test-key" {
			t.Errorf("expected x-api-key header, got %q", r.Header.Get("X-Api-Key"))
		}
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_, _ = w.Write([]byte(`{"results":[{"url":"https://go.dev/blog/x","title":"Go Blog","text":"snippet text",` +
			`"publishedDate":"2026-01-02"}]}`))
	}))
	defer server.Close()

	provider := exaProviderForServer(t, server, "test-key")
	resp, err := provider.Search(
		context.Background(),
		SearchRequest{Query: "go generics", NumResults: 3, Recency: "week", Domains: []string{"go.dev", "-example.com"}},
	)
	require.NoError(t, err, "search")
	require.Equal(t, "exa", resp.Provider, "provider")
	require.Len(t, resp.Results, 1, "unexpected results")
	require.Equal(t, "https://go.dev/blog/x", resp.Results[0].URL, "unexpected results")
	require.Equal(t, "snippet text", resp.Results[0].Snippet, "unexpected results")
	if captured["query"] != "go generics" {
		t.Fatalf("query = %v", captured["query"])
	}
	if captured["numResults"] != float64(3) {
		t.Fatalf("numResults = %v", captured["numResults"])
	}
	if captured["startPublishedDate"] == nil {
		t.Fatal("expected startPublishedDate for recency=week")
	}
	include, _ := captured["includeDomains"].([]any)
	exclude, _ := captured["excludeDomains"].([]any)
	if len(include) != 1 || include[0] != "go.dev" || len(exclude) != 1 || exclude[0] != "example.com" {
		t.Fatalf("domains include=%v exclude=%v", include, exclude)
	}
}

func TestExaProviderDoesNotFollowRedirects(t *testing.T) {
	requests := 0
	provider := ExaProvider{
		APIKey: "test-key",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests++
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": {"https://169.254.169.254/latest/meta-data/"}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		})},
	}

	_, err := provider.Search(context.Background(), SearchRequest{Query: "anything", NumResults: 1})
	require.Error(t, err, "expected redirect response to fail")
	require.Equal(t, 1, requests, "requests")
}

func TestExaProviderKeylessUsesAdvancedMCPFilters(t *testing.T) {
	var captured exaMCPSearchArguments
	server := newExaMCPServer(t, true, func(args exaMCPSearchArguments) *sdkmcp.CallToolResult {
		captured = args
		payload := `{"results":[{"url":"https://example.org/a","title":"A","text":"alpha"}]}`
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: payload}}}
	})

	provider := exaProviderForServer(t, server, "")
	resp, err := provider.Search(context.Background(),
		SearchRequest{Query: "rust async", NumResults: 4, Recency: "week", Domains: []string{"docs.rs", "-spam.com"}})
	require.NoError(t, err, "search")
	require.Equal(t, "exa", resp.Provider, "provider")
	require.Len(t, resp.Results, 1, "unexpected results")
	require.Equal(t, "https://example.org/a", resp.Results[0].URL, "unexpected results")
	if captured.Query != "rust async" || captured.Type != "auto" || captured.NumResults != 4 ||
		!captured.EnableHighlights || captured.HighlightsMaxCharacters != highlightLimit(4) {
		t.Fatalf("unexpected MCP search arguments: %+v", captured)
	}
	if len(captured.IncludeDomains) != 1 || captured.IncludeDomains[0] != "docs.rs" ||
		len(captured.ExcludeDomains) != 1 || captured.ExcludeDomains[0] != "spam.com" ||
		captured.StartPublishedDate == "" {
		t.Fatalf("MCP filters = %+v", captured)
	}
}

func TestExaProviderKeylessSupportsSSE(t *testing.T) {
	server := newExaMCPServer(t, false, func(exaMCPSearchArguments) *sdkmcp.CallToolResult {
		inner := `{"results":[{"url":"https://example.org/sse","title":"SSE","text":"via sse"}]}`
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: inner}}}
	})

	provider := exaProviderForServer(t, server, "")
	resp, err := provider.Search(context.Background(), SearchRequest{Query: "anything", NumResults: 1})
	require.NoError(t, err, "search")
	require.Len(t, resp.Results, 1, "unexpected results")
	require.Equal(t, "https://example.org/sse", resp.Results[0].URL, "unexpected results")
}

func TestExaProviderKeylessSurfacesMCPToolErrors(t *testing.T) {
	server := newExaMCPServer(t, true, func(exaMCPSearchArguments) *sdkmcp.CallToolResult {
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "search was rejected"}},
			IsError: true,
			Meta:    sdkmcp.Meta{"ai.exa/rateLimited": "true"},
		}
	})

	provider := exaProviderForServer(t, server, "")
	_, err := provider.Search(context.Background(), SearchRequest{Query: "anything", NumResults: 1})
	providerErr, ok := AsProviderError(err)
	if !ok || providerErr.Code != ErrorCodeProviderFailed || providerErr.Retryable {
		t.Fatalf("expected non-retryable MCP tool error, got %v", err)
	}
}

func TestExaKeylessToolRateLimit(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		jsonResponse bool
		status       int
		delay        time.Duration
	}{
		{"HTTP 429", "60", true, http.StatusTooManyRequests, time.Minute},
		{"JSON with retry guidance", "60", true, http.StatusOK, time.Minute},
		{"SSE without retry guidance", "", false, http.StatusOK, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := newExaMCPServer(t, tc.jsonResponse, func(exaMCPSearchArguments) *sdkmcp.CallToolResult {
				limited := calls.Add(1) == 1 && tc.status == http.StatusOK
				text := `{"results":[{"url":"https://example.org"}]}`
				if limited {
					text = "sign up"
				}
				return &sdkmcp.CallToolResult{
					IsError: limited, Meta: sdkmcp.Meta{"ai.exa/rateLimited": true},
					Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: text}},
				}
			})
			p := exaProviderForServer(t, server, "")
			base := p.HTTPClient.Transport
			p.HTTPClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				resp, err := base.RoundTrip(req)
				if err != nil || req.Method != http.MethodPost {
					return resp, err
				}
				if calls.Load() == 0 {
					resp.Header.Set("Retry-After", "120")
				} else if tc.header != "" {
					resp.StatusCode = tc.status
					resp.Header.Set("Retry-After", tc.header)
				}
				return resp, nil
			})

			ctx := t.Context()
			req := SearchRequest{Query: "test", NumResults: 1}
			started := time.Now()
			result, err := p.Search(ctx, req)
			pe, ok := AsProviderError(err)
			require.True(t, ok)
			require.Equal(t, ErrorCodeRateLimited, pe.Code)
			require.True(t, pe.Retryable)
			require.Equal(t, tc.delay, pe.retryDelay)
			require.Contains(t, pe.Message, "retry in")
			require.Equal(t, tc.status, result.Observation.Status)
			require.Equal(t, 1, result.Observation.Attempts)
			require.Equal(t, ErrorCodeRateLimited, result.Observation.Reason)
			require.Equal(t, "response", result.Observation.Stage)
			p.keyless.mu.Lock()
			until := p.keyless.until
			p.keyless.mu.Unlock()
			require.False(t, until.Before(started.Add(tc.delay)))

			short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			result, err = p.Search(short, req)
			require.ErrorContains(t, err, ErrorCodeRateLimited)
			require.Equal(t, ErrorCodeRateLimited, result.Observation.Reason)
			require.Equal(t, "cooldown", result.Observation.Stage)
			require.Zero(t, result.Observation.Attempts)
			require.Zero(t, result.Observation.Status)
			require.EqualValues(t, 1, calls.Load())

			if tc.delay > time.Second {
				return
			}
			result, err = p.Search(ctx, req)
			require.NoError(t, err)
			require.Empty(t, result.Observation.Reason)
			require.Equal(t, 1, result.Observation.Attempts)
			require.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestKeylessStopsAfterDiscoveryRateLimit(t *testing.T) {
	var posts atomic.Int32
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost {
			posts.Add(1)
		}
		return &http.Response{Request: req, StatusCode: http.StatusTooManyRequests,
			Header: http.Header{"Retry-After": {"60"}}, Body: http.NoBody}, nil
	})
	p := ExaProvider{HTTPClient: &http.Client{Transport: transport}}
	result, err := p.Search(t.Context(), SearchRequest{Query: "test", NumResults: 1})
	require.ErrorContains(t, err, "retry in 60 seconds")
	require.Equal(t, http.StatusTooManyRequests, result.Observation.Status)
	require.EqualValues(t, 1, posts.Load())
}

func TestKeylessRechecksCooldownAfterSetup(t *testing.T) {
	server := newExaMCPServer(t, true, func(exaMCPSearchArguments) *sdkmcp.CallToolResult {
		t.Error("search submitted during cooldown")
		return nil
	})
	p := exaProviderForServer(t, server, "")
	base := p.HTTPClient.Transport
	p.HTTPClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(req)
		if req.Method == http.MethodPost {
			p.keyless.pause(time.Minute)
		}
		return resp, err
	})
	result, err := p.Search(t.Context(), SearchRequest{Query: "test", NumResults: 1})
	require.ErrorContains(t, err, ErrorCodeRateLimited)
	require.Equal(t, "cooldown", result.Observation.Stage)
	require.Zero(t, result.Observation.Status)
}

func TestExaProviderKeylessCapsMCPResponses(t *testing.T) {
	server := newExaMCPServer(t, true, func(exaMCPSearchArguments) *sdkmcp.CallToolResult {
		return &sdkmcp.CallToolResult{
			Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: strings.Repeat("x", exaMaxResponseSize)}},
		}
	})

	provider := exaProviderForServer(t, server, "")
	_, err := provider.Search(context.Background(), SearchRequest{Query: "anything", NumResults: 1})
	providerErr, ok := AsProviderError(err)
	require.True(t, ok, "expected capped provider failure, got %v", err)
	require.Equal(t, ErrorCodeProviderFailed, providerErr.Code, "expected capped provider failure, got %v", err)
}

func TestExaProviderRetriesConfirmedOverloadOnce(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"tag":"SERVICE_OVERLOADED"}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"url":"https://ok.example","title":"OK","text":"fine"}]}`))
	}))
	defer server.Close()

	provider := exaProviderForServer(t, server, "k")
	resp, err := provider.Search(context.Background(), SearchRequest{Query: "q", NumResults: 1})
	require.NoError(t, err, "search after retry")
	require.Equal(t, 2, attempts, "attempts")
	require.Len(t, resp.Results, 1, "results")
}

func TestExaProviderTruncatesSnippetsOnRuneBoundary(t *testing.T) {
	text := strings.Repeat("é", exaSnippetChars+5)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).
			Encode(map[string]any{"results": []map[string]any{{"url": "https://example.com", "title": "Unicode", "text": text}}})
	}))
	defer server.Close()

	provider := exaProviderForServer(t, server, "k")
	resp, err := provider.Search(context.Background(), SearchRequest{Query: "q", NumResults: 1})
	require.NoError(t, err, "search")
	require.Len(t, resp.Results, 1, "results")
	snippet := resp.Results[0].Snippet
	require.True(t, utf8.ValidString(snippet), "snippet valid")
	require.Equal(t, exaSnippetChars, utf8.RuneCountInString(snippet), "snippet valid")
}

func TestExaProviderResponseSizeCap(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"results":[{"title":"`))
		_, _ = w.Write(make([]byte, exaMaxResponseSize+10))
	}))
	defer server.Close()

	provider := exaProviderForServer(t, server, "k")
	_, err := provider.Search(context.Background(), SearchRequest{Query: "q", NumResults: 1})
	providerErr, ok := AsProviderError(err)
	require.True(t, ok, "expected size cap error, got %v", err)
	require.Contains(t, providerErr.Message, "size cap", "expected size cap error, got %v", err)
}

func TestRecencyStart(t *testing.T) {
	now := time.Date(2026, 6, 12, 0, 0, 0, 0, time.UTC)
	if start, ok := recencyStart("week", now); !ok || now.Sub(start) != 7*24*time.Hour {
		t.Fatalf("week recency wrong: %v %v", start, ok)
	}
	_, ok := recencyStart("", now)
	require.False(t, ok, "empty recency should not produce a start date")
}

func TestKeylessSearchDoesNotReportHandshakeStatus(t *testing.T) {
	server := newExaMCPServer(t, true, func(exaMCPSearchArguments) *sdkmcp.CallToolResult {
		t.Error("unexpected search")
		return nil
	})
	p := exaProviderForServer(t, server, "")
	base := p.HTTPClient.Transport
	p.HTTPClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Body != nil {
			body, err := io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil {
				return nil, err
			}
			if bytes.Contains(body, []byte("tools/call")) {
				return nil, context.DeadlineExceeded
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
		}
		return base.RoundTrip(req)
	})
	result, err := p.Search(t.Context(), SearchRequest{Query: "anything", NumResults: 1})
	o := result.Observation
	require.Error(t, err)
	require.Equal(t, 1, o.Attempts)
	require.Zero(t, o.Status)
	require.Equal(t, "timeout", o.Reason)
	require.Empty(t, o.Method)
}

func TestKeylessSearchCleanupCannotThrottleSuccessfulCalls(t *testing.T) {
	var cleanups atomic.Int32
	server := newExaMCPServer(t, true, func(exaMCPSearchArguments) *sdkmcp.CallToolResult {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: `{"results":[]}`}}}
	})
	p := exaProviderForServer(t, server, "")
	base := p.HTTPClient.Transport
	p.HTTPClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodDelete {
			cleanups.Add(1)
			return &http.Response{Request: r, StatusCode: http.StatusTooManyRequests,
				Header: http.Header{"Retry-After": {"60"}}, Body: http.NoBody}, nil
		}
		return base.RoundTrip(r)
	})
	for range 2 {
		_, err := p.Search(t.Context(), SearchRequest{Query: "test", NumResults: 1})
		require.NoError(t, err)
	}
	require.EqualValues(t, 2, cleanups.Load())
}

func TestKeylessCleanupHonorsCallerCancellation(t *testing.T) {
	server := newExaMCPServer(t, true, func(exaMCPSearchArguments) *sdkmcp.CallToolResult {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{
			Text: `{"results":[{"url":"https://example.org","highlights":["Evidence"]}]}`,
		}}}
	})
	provider := exaProviderForServer(t, server, "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	base := provider.HTTPClient.Transport
	closed := make(chan error, 1)
	provider.HTTPClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodDelete {
			return base.RoundTrip(req)
		}
		cancel()
		<-req.Context().Done()
		closed <- req.Context().Err()
		return nil, req.Context().Err()
	})
	res, err := provider.Search(ctx, SearchRequest{Query: "test", NumResults: 1})
	require.NoError(t, err)
	require.Len(t, res.Results, 1)
	require.Equal(t, "Evidence", res.Results[0].Snippet)
	select {
	case err := <-closed:
		require.ErrorIs(t, err, context.Canceled)
	default:
		t.Fatal("session was not closed")
	}
}
