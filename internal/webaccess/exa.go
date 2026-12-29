package webaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omnara-ai/omnara/internal/outboundhttp"
	"github.com/omnara-ai/omnara/internal/textutil"
)

const (
	MaxSearchResults    = 20
	exaSearchPath       = "/search"
	exaKeylessMCPPath   = "/mcp"
	exaSearchURL        = "https://api.exa.ai" + exaSearchPath
	exaMCPSearchTool    = "web_search_advanced_exa"
	exaKeylessMCPURL    = "https://mcp.exa.ai" + exaKeylessMCPPath + "?tools=" + exaMCPSearchTool
	exaMCPClientName    = "omnara-web-search"
	exaMCPClientVersion = "v0"
	exaSearchType       = "auto"

	exaRequestTimeout  = 15 * time.Second
	exaCleanupTimeout  = 200 * time.Millisecond
	exaMaxResponseSize = 256 * 1024
	exaSnippetChars    = 3000
	exaResultBudget    = 40 * 1024
	exaMinTextBytes    = 256
)

var defaultExaHTTPClient = outboundhttp.NewPublicClient(
	outboundhttp.PublicClientOptions{Timeout: exaRequestTimeout},
)

// ExaProvider uses the direct search API when configured with an API key and
// Exa's public keyless MCP endpoint otherwise.
type ExaProvider struct {
	APIKey     string
	HTTPClient *http.Client
	keyless    keylessCooldown
}

func (p *ExaProvider) Search(ctx context.Context, req SearchRequest) (result SearchResponse, err error) {
	apiKey := strings.TrimSpace(p.APIKey)
	o := &Observation{Provider: "exa", Stage: "validation"}
	if apiKey == "" {
		o.Provider = "exa_keyless"
	}
	defer func() { result.Observation = o.finish(err) }()
	if strings.TrimSpace(req.Query) == "" {
		return SearchResponse{}, searchError("query is required")
	}
	if req.NumResults < 1 || req.NumResults > MaxSearchResults {
		return SearchResponse{}, searchError("num_results must be between 1 and 20")
	}
	if apiKey != "" {
		result, err = p.searchDirect(ctx, req, apiKey, o)
	} else {
		result, err = p.searchKeylessMCP(ctx, req, o)
	}
	if err != nil && isTimeout(err) {
		o.Reason = "timeout"
		err = searchError("Web search timed out before results were received")
	}
	return result, err
}

func (p *ExaProvider) searchDirect(
	ctx context.Context, req SearchRequest, key string, o *Observation,
) (SearchResponse, error) {
	include, exclude := splitDomains(req.Domains)
	request := exaDirectSearchRequest{
		Query:          req.Query,
		NumResults:     req.NumResults,
		Type:           exaSearchType,
		IncludeDomains: include,
		ExcludeDomains: exclude,
		Contents:       exaSearchContents{Highlights: exaHighlights{MaxCharacters: highlightLimit(req.NumResults)}},
	}
	if start, ok := recencyStart(req.Recency, time.Now().UTC()); ok {
		request.StartPublishedDate = start.Format(time.RFC3339)
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return SearchResponse{}, fmt.Errorf("marshal search request: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, exaRequestTimeout)
	defer cancel()
	for n := 0; ; n++ {
		result, delay, err := p.postSearch(ctx, key, payload, req, o)
		if err == nil || n > 0 || delay < 0 {
			return result, err
		}
		if waitErr := waitAfterFailure(ctx, delay, err, o); waitErr != nil {
			return SearchResponse{}, waitErr
		}
	}
}

func highlightLimit(count int) int {
	return min(exaSnippetChars, 10000/max(1, count))
}

func (p *ExaProvider) postSearch(
	ctx context.Context, key string, payload []byte, req SearchRequest, o *Observation,
) (SearchResponse, time.Duration, error) {
	o.Stage = "connect"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, exaSearchURL, bytes.NewReader(payload))
	if err != nil {
		return SearchResponse{}, -1, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Api-Key", key)
	if err := ctx.Err(); err != nil {
		return SearchResponse{}, -1, err
	}
	o.startAttempt()
	resp, err := p.httpClient().Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return SearchResponse{}, -1, ctx.Err()
		}
		if isTimeout(err) {
			return SearchResponse{}, -1, err
		}
		o.Reason = reason(err)
		return SearchResponse{}, -1, searchError("Exa request failed; the outcome is unknown")
	}
	defer func() { _ = resp.Body.Close() }()
	o.Stage, o.Status = "response", resp.StatusCode
	wait := retryAfter(resp.Header.Get("Retry-After"), time.Now())
	if resp.StatusCode == http.StatusTooManyRequests {
		wait = max(wait, time.Second)
		return SearchResponse{}, -1, throttled(ErrorCodeRateLimited, wait)
	}
	o.Stage = "download"
	body, err := io.ReadAll(io.LimitReader(resp.Body, exaMaxResponseSize+1))
	o.Bytes = int64(len(body))
	if err != nil {
		if isTimeout(err) {
			return SearchResponse{}, -1, err
		}
		o.Reason = reason(err)
		return SearchResponse{}, -1, searchError("could not read Exa response")
	}
	if len(body) > exaMaxResponseSize {
		return SearchResponse{}, -1, searchError("exa response exceeded size cap")
	}
	o.Stage = "response"
	if resp.StatusCode == http.StatusServiceUnavailable {
		var problem struct {
			Tag string `json:"tag"`
		}
		if json.Unmarshal(body, &problem) == nil && problem.Tag == "SERVICE_OVERLOADED" {
			return SearchResponse{}, wait, &ProviderError{
				Code: ErrorCodeProviderFailed, Message: "Exa is temporarily overloaded", Retryable: true,
			}
		}
	}
	if resp.StatusCode != http.StatusOK {
		return SearchResponse{}, -1, searchError(fmt.Sprintf("Exa request failed (status %d)", resp.StatusCode))
	}
	result, err := decodeExaSearchResults(body, req, o)
	return result, -1, err
}

func searchError(message string) error {
	return &ProviderError{Code: ErrorCodeProviderFailed, Message: message}
}

func (p *ExaProvider) searchKeylessMCP(
	ctx context.Context, req SearchRequest, o *Observation,
) (SearchResponse, error) {
	requestCtx, cancel := context.WithTimeout(ctx, exaRequestTimeout)
	defer cancel()
	o.Stage = "connect"
	if err := p.keyless.wait(requestCtx, o); err != nil {
		return SearchResponse{}, err
	}
	var last atomic.Pointer[exaMCPResponse]
	o.startAttempt()

	client := sdkmcp.NewClient(
		&sdkmcp.Implementation{Name: exaMCPClientName, Version: exaMCPClientVersion},
		&sdkmcp.ClientOptions{Capabilities: &sdkmcp.ClientCapabilities{}},
	)
	session, err := client.Connect(requestCtx, &sdkmcp.StreamableClientTransport{
		Endpoint:             exaKeylessMCPURL,
		HTTPClient:           p.mcpHTTPClient(requestCtx, &last),
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		last.Load().record(o)
		return SearchResponse{}, p.exaMCPRequestError("connect", err, o)
	}
	defer func() { _ = session.Close() }()

	arguments := exaMCPSearchArguments{
		Query:                   req.Query,
		NumResults:              req.NumResults,
		Type:                    exaSearchType,
		EnableHighlights:        true,
		HighlightsMaxCharacters: highlightLimit(req.NumResults),
	}
	arguments.IncludeDomains, arguments.ExcludeDomains = splitDomains(req.Domains)
	if start, ok := recencyStart(req.Recency, time.Now().UTC()); ok {
		arguments.StartPublishedDate = start.Format(time.DateOnly)
	}
	if err := p.keyless.wait(requestCtx, o); err != nil {
		return SearchResponse{}, err
	}
	o.Stage = "connect"
	last.Store(nil)
	result, err := session.CallTool(requestCtx, &sdkmcp.CallToolParams{
		Name:      exaMCPSearchTool,
		Arguments: arguments,
	})
	delay := last.Load().record(o)
	if err == nil && result != nil && result.IsError && result.Meta["ai.exa/rateLimited"] == true {
		err = throttled(ErrorCodeRateLimited, max(time.Second, delay))
	}
	if err != nil {
		return SearchResponse{}, p.exaMCPRequestError("search", err, o)
	}
	text, err := exaMCPResultText(result)
	if err != nil {
		return SearchResponse{}, err
	}
	o.Bytes = int64(len(text))
	return decodeExaSearchResults([]byte(text), req, o)
}

type exaDirectSearchRequest struct {
	Query              string            `json:"query"`
	NumResults         int               `json:"numResults"`
	Type               string            `json:"type"`
	Contents           exaSearchContents `json:"contents"`
	IncludeDomains     []string          `json:"includeDomains,omitempty"`
	ExcludeDomains     []string          `json:"excludeDomains,omitempty"`
	StartPublishedDate string            `json:"startPublishedDate,omitempty"`
}

type exaSearchContents struct {
	Highlights exaHighlights `json:"highlights"`
}

type exaHighlights struct {
	MaxCharacters int `json:"maxCharacters"`
}

type exaMCPSearchArguments struct {
	Query                   string   `json:"query"`
	NumResults              int      `json:"numResults"`
	Type                    string   `json:"type"`
	IncludeDomains          []string `json:"includeDomains,omitempty"`
	ExcludeDomains          []string `json:"excludeDomains,omitempty"`
	StartPublishedDate      string   `json:"startPublishedDate,omitempty"`
	EnableHighlights        bool     `json:"enableHighlights"`
	HighlightsMaxCharacters int      `json:"highlightsMaxCharacters"`
}

func (p *ExaProvider) mcpHTTPClient(ctx context.Context, last *atomic.Pointer[exaMCPResponse]) *http.Client {
	client := p.httpClient()
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	client.Transport = exaMCPTransport{
		base: transport, last: last,
		cleanup: func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, exaCleanupTimeout)
		},
	}
	return client
}

func (p *ExaProvider) httpClient() *http.Client {
	base := p.HTTPClient
	if base == nil {
		base = defaultExaHTTPClient
	}
	client := outboundhttp.CloneWithoutRedirects(base)
	if client.Timeout == 0 || client.Timeout > exaRequestTimeout {
		client.Timeout = exaRequestTimeout
	}
	return client
}

type exaMCPResponse struct {
	status     int
	retryAfter time.Duration
}

func (r *exaMCPResponse) record(o *Observation) time.Duration {
	if r == nil {
		return 0
	}
	o.Stage, o.Status = "response", r.status
	return r.retryAfter
}

type exaMCPTransport struct {
	base    http.RoundTripper
	last    *atomic.Pointer[exaMCPResponse]
	cleanup func() (context.Context, context.CancelFunc)
}

func (t exaMCPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost {
		if prev := t.last.Load(); prev != nil && prev.status == http.StatusTooManyRequests {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, throttled(ErrorCodeRateLimited, max(time.Second, prev.retryAfter))
		}
		t.last.Store(nil)
	}
	if req.Method == http.MethodDelete {
		ctx, cancel := t.cleanup()
		defer cancel()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req = req.WithContext(ctx)
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	delay := retryAfter(resp.Header.Get("Retry-After"), time.Now())
	if req.Method == http.MethodPost {
		t.last.Store(&exaMCPResponse{status: resp.StatusCode, retryAfter: delay})
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		_ = resp.Body.Close()
		return nil, throttled(ErrorCodeRateLimited, max(time.Second, delay))
	}
	if resp.Body != nil {
		resp.Body = http.MaxBytesReader(nil, resp.Body, exaMaxResponseSize)
	}
	return resp, nil
}

func exaMCPResultText(result *sdkmcp.CallToolResult) (string, error) {
	if result == nil {
		return "", searchError("exa mcp returned no result")
	}
	parts := make([]string, 0, len(result.Content))
	for _, content := range result.Content {
		if text, ok := content.(*sdkmcp.TextContent); ok && strings.TrimSpace(text.Text) != "" {
			parts = append(parts, text.Text)
		}
	}
	text := strings.Join(parts, "\n")
	if result.IsError {
		message := strings.TrimSpace(text)
		if message == "" {
			message = "exa mcp search failed"
		}
		return "", searchError(message)
	}
	if len(parts) != 1 {
		return "", searchError("exa mcp response must contain exactly one text payload")
	}
	return parts[0], nil
}

func (p *ExaProvider) exaMCPRequestError(action string, err error, o *Observation) error {
	if pe, ok := AsProviderError(err); ok {
		if pe.Code == ErrorCodeRateLimited {
			p.keyless.pause(pe.retryDelay)
		}
		return pe
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		o.Reason = reason(err)
		return searchError("Exa MCP " + action + " canceled or timed out")
	}
	return searchError("Exa MCP " + action + " failed")
}

type exaResult struct {
	URL           string   `json:"url"`
	Title         string   `json:"title"`
	Text          string   `json:"text"`
	Highlights    []string `json:"highlights"`
	PublishedDate string   `json:"publishedDate"`
}

type rankedResult struct {
	SearchResult
	method string
}

func (r *rankedResult) merge(item exaResult) {
	if r.Title == "" {
		r.Title = cleanField(item.Title)
	}
	if r.Published == "" {
		r.Published = cleanField(item.PublishedDate)
	}
	if r.method == "highlights" {
		return
	}
	var passages []string
	for _, passage := range item.Highlights {
		if text := cleanField(passage); text != "" {
			passages = append(passages, text)
		}
	}
	if len(passages) > 0 {
		r.Snippet = strings.Join(passages, "\n…\n")
		r.method = "highlights"
	} else if r.Snippet == "" {
		r.Snippet = cleanField(item.Text)
		r.method = "text"
	}
}

func cleanField(value string) string {
	return strings.TrimSpace(strings.ReplaceAll(value, "\x00", " "))
}

func rankResults(items []exaResult, limit int) []rankedResult {
	seen := make(map[string]int)
	var results []rankedResult
	for _, item := range items {
		link := strings.TrimSpace(item.URL)
		if len(link) > 4096 || strings.ContainsAny(link, "\x00\r\n\t") {
			continue
		}
		u, err := ParseFetchURL(link)
		if err != nil {
			continue
		}
		u.Host = strings.ToLower(u.Host)
		if u.Path == "" {
			u.Path = "/"
		}
		id := u.String()
		i, ok := seen[id]
		if !ok {
			if len(results) >= limit {
				continue
			}
			i = len(results)
			seen[id] = i
			results = append(results, rankedResult{SearchResult: SearchResult{URL: link}})
		}
		results[i].merge(item)
	}
	return results
}

func decodeExaSearchResults(payload []byte, req SearchRequest, o *Observation) (SearchResponse, error) {
	o.Stage = "decode"
	var decoded struct {
		Results []exaResult `json:"results"`
	}
	if json.Unmarshal(payload, &decoded) != nil || decoded.Results == nil {
		return SearchResponse{}, searchError("invalid Exa search response")
	}
	ranked := rankResults(decoded.Results, req.NumResults)
	if len(decoded.Results) > 0 && len(ranked) == 0 {
		return SearchResponse{}, searchError("Exa returned no usable result URLs")
	}
	out := SearchResponse{Provider: "exa"}
	for _, r := range ranked {
		out.Results = append(out.Results, SearchResult{
			URL: r.URL, Published: textutil.TruncateRunes(r.Published, 80),
			Title: textutil.TruncateRunes(r.Title, 512), Snippet: textutil.TruncateRunes(r.Snippet, exaSnippetChars),
		})
	}
	if err := fitSearchResults(out.Results); err != nil {
		return SearchResponse{}, err
	}
	o.ResultCount = len(out.Results)
	for i, entry := range out.Results {
		r := ranked[i]
		o.Truncated = o.Truncated || entry != r.SearchResult
		if entry.Snippet != "" {
			o.SnippetCount++
			if o.Method == "" {
				o.Method = r.method
			} else if o.Method != r.method {
				o.Method = "mixed"
			}
		}
	}
	return out, nil
}

func fitSearchResults(results []SearchResult) error {
	encoded, err := json.Marshal(results)
	if err != nil || len(encoded) <= exaResultBudget {
		return err
	}
	remaining := exaResultBudget - 2
	for _, r := range results {
		fixed, err := json.Marshal(SearchResult{URL: r.URL, Published: r.Published})
		if err != nil {
			return err
		}
		remaining -= len(fixed) + 1
	}
	budget := remaining / len(results)
	if budget < exaMinTextBytes {
		return nil
	}
	for i := range results {
		r := &results[i]
		titleBudget := budget - min(budget/2, jsonStringBytes(r.Snippet))
		r.Title = fitField(r.Title, titleBudget)
		r.Snippet = fitField(r.Snippet, budget-jsonStringBytes(r.Title))
	}
	return nil
}

func jsonStringBytes(value string) int {
	encoded, err := json.Marshal(value)
	if err != nil {
		return exaResultBudget + 1
	}
	return len(encoded) - 2
}

func fitField(text string, budget int) string {
	for text != "" && jsonStringBytes(text) > budget {
		text = textutil.TruncateBytes(text, len(text)*3/4)
	}
	return text
}

func splitDomains(domains []string) (include, exclude []string) {
	for _, domain := range domains {
		domain = strings.TrimSpace(domain)
		if domain == "" || domain == "-" {
			continue
		}
		if rest, found := strings.CutPrefix(domain, "-"); found {
			exclude = append(exclude, rest)
			continue
		}
		include = append(include, domain)
	}
	return include, exclude
}

func recencyStart(recency string, now time.Time) (time.Time, bool) {
	switch recency {
	case "day":
		return now.AddDate(0, 0, -1), true
	case "week":
		return now.AddDate(0, 0, -7), true
	case "month":
		start := now.AddDate(0, -1, 0)
		if start.Month() == now.Month() {
			start = now.AddDate(0, 0, -now.Day())
		}
		return start, true
	case "year":
		start := now.AddDate(-1, 0, 0)
		if start.Month() != now.Month() {
			start = start.AddDate(0, 0, -1)
		}
		return start, true
	default:
		return time.Time{}, false
	}
}
