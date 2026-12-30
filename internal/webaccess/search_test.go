package webaccess

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSearchRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		retryAfter string
		calls      int32
		code       string
		retryable  bool
	}{
		{"rate limited", 429, "", "8", 1, ErrorCodeRateLimited, true},
		{"no retry hint", 429, "", "", 1, ErrorCodeRateLimited, true},
		{"bad request", 400, "", "", 1, ErrorCodeProviderFailed, false},
		{"unauthorized", 401, "", "", 1, ErrorCodeProviderFailed, false},
		{"ambiguous", 503, "", "", 1, ErrorCodeProviderFailed, false},
		{"incorrect status", 500, `{"tag":"SERVICE_OVERLOADED"}`, "", 1, ErrorCodeProviderFailed, false},
		{"overloaded", 503, `{"tag":"SERVICE_OVERLOADED"}`, "", 2, ErrorCodeProviderFailed, true},
		{"outside deadline", 503, `{"tag":"SERVICE_OVERLOADED"}`, "60", 1, ErrorCodeProviderFailed, true},
		{"timeout", 504, "", "", 1, ErrorCodeProviderFailed, false},
		{"unreadable", 200, "{", "", 1, ErrorCodeProviderFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count.Add(1)
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			p := exaProviderForServer(t, srv, "fake")
			_, err := p.Search(t.Context(), SearchRequest{Query: "test", NumResults: 5})
			var pe *ProviderError
			require.ErrorAs(t, err, &pe)
			require.Equal(t, tc.code, pe.Code)
			require.Equal(t, tc.retryable, pe.Retryable)
			require.Equal(t, tc.calls, count.Load())
			if tc.status == http.StatusTooManyRequests && tc.retryAfter != "" {
				require.ErrorContains(t, err, "retry in 8 seconds")
			}
		})
	}
}

func TestSearchNoTransportReplay(t *testing.T) {
	var calls int
	transport := roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, context.DeadlineExceeded
	})
	p := ExaProvider{APIKey: "test", HTTPClient: &http.Client{Transport: transport}}
	result, err := p.Search(t.Context(), SearchRequest{Query: "hello", NumResults: 1})
	o := result.Observation
	require.Error(t, err)
	require.Equal(t, 1, calls)
	require.ErrorContains(t, err, "Web search timed out")
	require.Equal(t, "timeout", o.Reason)
	require.Zero(t, o.Status)
}

func TestSearchTimeoutBeforeAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	for _, key := range []string{"test", ""} {
		p := ExaProvider{APIKey: key}
		result, err := p.Search(ctx, SearchRequest{Query: "test", NumResults: 1})
		o := result.Observation
		require.ErrorContains(t, err, "Web search timed out")
		require.Zero(t, o.Attempts)
		require.Equal(t, "connect", o.Stage)
		require.Equal(t, "timeout", o.Reason)
	}
}

func TestKeylessWaitersAreIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c keylessCooldown
		c.pause(time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		first := make(chan error, 1)
		second := make(chan error, 1)
		go func() { first <- c.wait(ctx, &Observation{}) }()
		go func() { second <- c.wait(t.Context(), &Observation{}) }()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-first, context.Canceled)
		require.NoError(t, <-second)
	})
}

func TestKeylessWaitStopsWhenCooldownExtends(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c keylessCooldown
		c.pause(time.Second)
		done := make(chan error, 1)
		go func() { done <- c.wait(t.Context(), &Observation{}) }()
		synctest.Wait()
		c.pause(2 * time.Second)
		require.ErrorContains(t, <-done, ErrorCodeRateLimited)
		require.NoError(t, c.wait(t.Context(), &Observation{}))
	})
}

func TestSearchHighlights(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req exaDirectSearchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.NumResults != 5 || req.Contents.Highlights.MaxCharacters != 2000 {
			t.Errorf("unexpected request: %+v", req)
		}
		_, _ = io.WriteString(w, `{"results":[
   {"url":"https://Example.org","title":"First\u0000plan","text":"prefix",
    "highlights":[" $12\u000034 ", "B"],"publishedDate":"2026-12-10"},
   {"url":"https://example.org/","title":"duplicate"},
   {"url":"file:///tmp","title":"invalid"},
   {"url":"https://example.org/b","highlights":["", " "],"text":"fallback"}]}`)
	}))
	defer server.Close()
	p := exaProviderForServer(t, server, "fake")
	got, err := p.Search(t.Context(), SearchRequest{Query: "example", NumResults: 5})
	o := got.Observation
	require.NoError(t, err)
	require.Equal(t, 2, o.ResultCount)
	require.Equal(t, 2, o.SnippetCount)
	require.Equal(t, "mixed", o.Method)
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, []SearchResult{
		{Title: "First plan", URL: "https://Example.org", Published: "2026-12-10", Snippet: "$12 34\n…\nB"},
		{URL: "https://example.org/b", Snippet: "fallback"},
	}, got.Results)
}

func TestSearchResponseShape(t *testing.T) {
	for _, raw := range []string{"{}", `{"results":null}`, `{"results":[{}]}`} {
		_, err := decodeExaSearchResults([]byte(raw), SearchRequest{NumResults: 5}, &Observation{})
		require.Error(t, err)
	}
}

func TestSearchResultBudget(t *testing.T) {
	check := func(t *testing.T, count, urlPadding int, title, snippet string, overflow bool) []SearchResult {
		t.Helper()
		var rows []exaResult
		for i := range count {
			rows = append(rows, exaResult{
				URL:   fmt.Sprintf("https://example.org/%d/%s", i, strings.Repeat("x", urlPadding)),
				Title: title, Highlights: []string{snippet},
			})
		}
		payload, err := json.Marshal(map[string]any{"results": rows})
		require.NoError(t, err)
		require.Less(t, len(payload), exaMaxResponseSize)
		var o Observation
		out, err := decodeExaSearchResults(payload, SearchRequest{NumResults: count}, &o)
		require.NoError(t, err)
		require.Len(t, out.Results, count)
		require.Equal(t, count, o.ResultCount)
		for i, item := range out.Results {
			require.Equal(t, rows[i].URL, item.URL)
			require.NotEmpty(t, item.Snippet)
			require.Equal(t, item.Title != title || item.Snippet != snippet, o.Truncated)
		}
		encoded, err := json.Marshal(out.Results)
		require.NoError(t, err)
		require.Equal(t, overflow, len(encoded) > exaResultBudget)
		return out.Results
	}
	for _, n := range []int{1, 5, MaxSearchResults} {
		for _, unit := range []string{"界", "&", "🌍"} {
			t.Run(fmt.Sprintf("%d/%s", n, unit), func(t *testing.T) {
				check(t, n, 0, "", strings.Repeat(unit, highlightLimit(n)), false)
			})
		}
	}
	const price = "Annual fee $42"
	t.Run("long URLs", func(t *testing.T) {
		long := strings.Repeat("界", highlightLimit(MaxSearchResults))
		results := check(t, MaxSearchResults, 700, strings.Repeat("t", 140), long, false)
		require.Less(t, len(results[0].Snippet), len(long))
	})
	t.Run("long titles", func(t *testing.T) {
		for _, n := range []int{1, MaxSearchResults} {
			for _, item := range check(t, n, 1700, strings.Repeat("文", 600), price, false) {
				require.NotEmpty(t, item.Title)
				require.LessOrEqual(t, len([]rune(item.Title)), 512)
				require.Equal(t, price, item.Snippet)
			}
		}
	})
	t.Run("URLs alone exceed budget", func(t *testing.T) {
		for _, item := range check(t, MaxSearchResults, 3400, "Pricing", price, true) {
			require.Equal(t, "Pricing", item.Title)
			require.Equal(t, price, item.Snippet)
		}
	})
}

func TestSearchCalendarBoundaries(t *testing.T) {
	for in, want := range map[string]string{
		"2026-03-31": "2026-02-28", "2024-03-31": "2024-02-29", "2024-01-31": "2023-12-31",
	} {
		now, err := time.Parse(time.DateOnly, in)
		require.NoError(t, err)
		got, ok := recencyStart("month", now)
		require.True(t, ok)
		require.Equal(t, want, got.Format(time.DateOnly))
	}
}

func TestSearchObservationCancellationDuringRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		cancel()
		return &http.Response{Request: req, StatusCode: http.StatusServiceUnavailable,
			Body: io.NopCloser(strings.NewReader(`{"tag":"SERVICE_OVERLOADED"}`))}, nil
	})
	p := ExaProvider{APIKey: "test", HTTPClient: &http.Client{Transport: transport}}
	result, err := p.Search(ctx, SearchRequest{Query: "test", NumResults: 1})
	o := result.Observation
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, o.Attempts)
	require.Equal(t, "canceled", o.Reason)
	require.Equal(t, "backoff", o.Stage)
	require.Equal(t, http.StatusServiceUnavailable, o.RetryStatus)
	require.Zero(t, o.Status)
}

func TestSearchDuplicateEnrichment(t *testing.T) {
	const raw = `{"results":[
		{"url":"https://example.org/#invalid\u0000"},
		{"url":"https://example.org:65536/"},
		{"url":"https://example.org:0/"},
		{"url":"https://EXAMPLE.org","text":"prefix"},
		{"url":"https://example.org/#pricing","title":"Plans","text":"Rates"},
		{"url":"https://example.org/","title":"Manual","publishedDate":"2026-11-03","highlights":["Chapter one"]},
		{"url":"https://example.org/#pricing","title":"Duplicate"}
	]}`
	var o Observation
	res, err := decodeExaSearchResults([]byte(raw), SearchRequest{NumResults: 2}, &o)
	require.NoError(t, err)
	require.Equal(t, []SearchResult{
		{URL: "https://EXAMPLE.org", Title: "Manual", Published: "2026-11-03", Snippet: "Chapter one"},
		{URL: "https://example.org/#pricing", Title: "Plans", Snippet: "Rates"},
	}, res.Results)
	require.Equal(t, "mixed", o.Method)
	require.Equal(t, 2, o.SnippetCount)
}

func TestSearchRetainsUnevenExcerptsWithinBudget(t *testing.T) {
	var rows []exaResult
	for i := range MaxSearchResults {
		title := strings.Repeat("x", 50)
		snippet := strings.Repeat("x", 500)
		if i == 0 {
			title = strings.Repeat("文", 200)
			snippet = strings.Repeat("文", 488) + " TARGET $999"
		}
		rows = append(rows, exaResult{
			URL: fmt.Sprintf("https://example.org/%d", i), Title: title, Highlights: []string{snippet},
		})
	}
	payload, err := json.Marshal(map[string]any{"results": rows})
	require.NoError(t, err)
	var o Observation
	result, err := decodeExaSearchResults(payload, SearchRequest{NumResults: MaxSearchResults}, &o)
	require.NoError(t, err)
	require.False(t, o.Truncated)
	require.Len(t, result.Results, MaxSearchResults)
	for i, entry := range result.Results {
		require.Equal(t, rows[i].Title, entry.Title)
		require.Equal(t, rows[i].Highlights[0], entry.Snippet)
	}
}
