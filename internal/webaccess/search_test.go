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
	}{
		{"rate limited", 429, "", "8", 1},
		{"ambiguous", 503, "", "", 1},
		{"incorrect status", 500, `{"tag":"SERVICE_OVERLOADED"}`, "", 1},
		{"overloaded", 503, `{"tag":"SERVICE_OVERLOADED"}`, "", 2},
		{"outside deadline", 503, `{"tag":"SERVICE_OVERLOADED"}`, "60", 1},
		{"timeout", 504, "", "", 1},
		{"unreadable", 200, "{", "", 1},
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
			require.Error(t, err)
			require.Equal(t, tc.calls, count.Load())
			if tc.status == 429 {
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
	var o Observation
	_, err := p.Search(WithObservation(t.Context(), &o), SearchRequest{Query: "hello", NumResults: 1})
	require.Error(t, err)
	require.Equal(t, 1, calls)
	require.ErrorContains(t, err, "Web search timed out")
	require.Equal(t, "timeout", o.Reason)
	require.Zero(t, o.Status)
}

func TestSearchTimeoutBeforeAttempt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	p := ExaProvider{APIKey: "test"}
	var o Observation
	_, err := p.Search(WithObservation(ctx, &o), SearchRequest{Query: "test", NumResults: 1})
	require.ErrorContains(t, err, "Web search timed out")
	require.Zero(t, o.Attempts)
	require.Equal(t, "timeout", o.Reason)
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
   {"url":"https://Example.org","title":"First","text":"prefix","highlights":[" A ", "B"],"publishedDate":"2026-12-10"},
   {"url":"https://example.org/","title":"duplicate"},
   {"url":"file:///tmp","title":"invalid"},
   {"url":"https://example.org/b","highlights":["", " "],"text":"fallback"}]}`)
	}))
	defer server.Close()
	p := exaProviderForServer(t, server, "fake")
	var o Observation
	got, err := p.Search(WithObservation(t.Context(), &o), SearchRequest{Query: "example", NumResults: 5})
	require.NoError(t, err)
	require.Equal(t, 2, o.ResultCount)
	require.Equal(t, 2, o.SnippetCount)
	require.Equal(t, "mixed", o.Method)
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, []SearchResult{
		{Title: "First", URL: "https://Example.org", Published: "2026-12-10", Snippet: "A\n…\nB"},
		{URL: "https://example.org/b", Snippet: "fallback"},
	}, got.Results)
}

func TestSearchBudgetAndShape(t *testing.T) {
	for _, raw := range []string{"{}", `{"results":null}`, `{"results":[{}]}`} {
		_, err := decodeExaSearchResults([]byte(raw), SearchRequest{NumResults: 5}, &Observation{})
		require.Error(t, err)
	}
	for _, count := range []int{1, 5, 20} {
		for _, unit := range []string{"界", "&", "🌍"} {
			var rows []map[string]any
			for i := range count {
				rows = append(rows, map[string]any{"url": fmt.Sprintf("https://test.example/%d", i),
					"highlights": []string{strings.Repeat(unit, highlightLimit(count))}})
			}
			raw, err := json.Marshal(map[string]any{"results": rows})
			require.NoError(t, err)
			require.Less(t, len(raw), exaMaxResponseSize)
			response, err := decodeExaSearchResults(raw, SearchRequest{NumResults: count}, &Observation{})
			require.NoError(t, err)
			require.Len(t, response.Results, count)
			encoded, err := json.Marshal(response.Results)
			require.NoError(t, err)
			require.LessOrEqual(t, len(encoded), 40*1024+2)
			for _, r := range response.Results {
				require.NotEmpty(t, r.Snippet)
			}
		}
	}
}

func TestSearchKeepsLowerRankedURLsWhenSnippetsAreLarge(t *testing.T) {
	var rows []map[string]any
	for i := range MaxSearchResults {
		rows = append(rows, map[string]any{
			"url":        fmt.Sprintf("https://example.com/%d/%s", i, strings.Repeat("x", 700)),
			"title":      strings.Repeat("t", 140),
			"highlights": []string{strings.Repeat("界", highlightLimit(MaxSearchResults))},
		})
	}
	raw, err := json.Marshal(map[string]any{"results": rows})
	require.NoError(t, err)
	var a Observation
	out, err := decodeExaSearchResults(raw, SearchRequest{NumResults: MaxSearchResults}, &a)
	require.NoError(t, err)
	require.True(t, a.Truncated)
	require.Len(t, out.Results, MaxSearchResults)
	for i, entry := range out.Results {
		require.Equal(t, rows[i]["url"], entry.URL)
		require.NotEmpty(t, entry.Snippet)
	}
	b, err := json.Marshal(out.Results)
	require.NoError(t, err)
	require.LessOrEqual(t, len(b), 40*1024)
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
	var o Observation
	_, err := p.Search(WithObservation(ctx, &o), SearchRequest{Query: "test", NumResults: 1})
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

func TestSearchTitleBudget(t *testing.T) {
	for _, n := range []int{1, MaxSearchResults} {
		var rows []exaResult
		for i := range n {
			rows = append(rows, exaResult{
				URL:        fmt.Sprintf("https://example.org/%d?ref=%s", i, strings.Repeat("a", 1700)),
				Title:      strings.Repeat("文", 600),
				Highlights: []string{"Annual fee $42"},
			})
		}
		payload, err := json.Marshal(map[string]any{"results": rows})
		require.NoError(t, err)
		var o Observation
		result, err := decodeExaSearchResults(payload, SearchRequest{NumResults: n}, &o)
		require.NoError(t, err)
		require.True(t, o.Truncated)
		require.Len(t, result.Results, n)
		for i, item := range result.Results {
			require.Equal(t, rows[i].URL, item.URL)
			require.NotEmpty(t, item.Title)
			require.Equal(t, "Annual fee $42", item.Snippet)
		}
		encoded, err := json.Marshal(result.Results)
		require.NoError(t, err)
		require.LessOrEqual(t, len(encoded), exaResultBudget)
	}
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
