package webaccess

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/omnara-ai/omnara/internal/ssrf"
	"github.com/stretchr/testify/require"
)

func devFetcher() *Fetcher {
	return NewFetcher(FetcherOptions{AllowLoopback: true, UserAgent: "omnara-agent/test"})
}

func extractContent(ctx context.Context, body []byte, contentType, pageURL, format string) (extractedContent, error) {
	mt, label, err := parseContentType([]string{contentType})
	if err != nil {
		return extractedContent{}, err
	}
	return devFetcher().extract(ctx, body, mt, label, pageURL, format, &Observation{})
}

func prodFetcher() *Fetcher {
	return NewFetcher(FetcherOptions{})
}

func TestFetchAllowsPlainHTTPIntoWebFetchPrivateRanges(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "lan model endpoint")
	}))
	defer server.Close()

	allowlist, err := ssrf.ParseAllowlist([]string{"127.0.0.0/8"})
	require.NoError(t, err)
	result, err := NewFetcher(FetcherOptions{Allowlist: allowlist}).Fetch(context.Background(),
		FetchRequest{URL: server.URL})
	require.NoError(t, err, "fetch allowlisted loopback http")
	require.Equal(t, "lan model endpoint", result.Content, "content")
}

func TestFetchKeepsPlainHTTPOnlyForListedIPLiterals(t *testing.T) {
	allowlist, err := ssrf.ParseAllowlist([]string{"10.0.3.0/24", "127.0.0.1:3000", "0.0.0.0/0:11434"})
	require.NoError(t, err)
	for raw, want := range map[string]string{
		"http://10.0.3.7/":            "http://10.0.3.7/",
		"http://10.0.4.7/":            "https://10.0.4.7/",
		"http://93.184.216.34/":       "https://93.184.216.34/",
		"http://93.184.216.34:11434/": "http://93.184.216.34:11434/",
		"http://ollama/":              "https://ollama/",
		"http://localhost:3000/":      "https://localhost:3000/",
	} {
		got, err := normalizeFetchURL(raw, false, allowlist)
		if err != nil || got != want {
			t.Errorf("normalizeFetchURL(%s) = %q, %v; want %q", raw, got, err, want)
		}
	}
	response, err := newSSRFHTTPClient(false, allowlist).Get("http://93.184.216.34/")
	if err == nil {
		_ = response.Body.Close()
	}
	require.ErrorIs(t, err, ssrf.ErrBlockedAddress, "plain HTTP to an unlisted port error = %v, want ErrBlockedAddress",
		err)
}

const sampleHTML = `<!DOCTYPE html>
<html><head><title>Sample Page</title></head>
<body>
<article>
<h1>Sample Heading</h1>
<p>This is the first paragraph of readable article content in a small test fixture document.</p>
<p>Second paragraph mentions <a href="https://example.org/link">a link</a> and some <code>inline code</code> for the
markdown converter to handle properly.</p>
</article>
<script>console.log("should never appear")</script>
</body></html>`

const articleLikeHTML = `<!DOCTYPE html>
<html>
<head>
  <title>Product Changelog - Omnara Docs</title>
  <meta name="description" content="Release notes for Omnara web tools">
</head>
<body>
  <header><nav>Navigation Home Pricing Contact</nav></header>
  <main>
    <article>
      <h1>Web Tools Release Notes</h1>
      <p>The web access layer now supports anonymous search and guarded public fetching for agents that need current
      documentation.</p>
      <h2>Highlights</h2>
      <ul>
        <li>Search results include titles, URLs, and snippets.</li>
        <li>Markdown extraction keeps <a href="https://docs.example.com/web-tools">documentation links</a>
        readable.</li>
      </ul>
      <pre><code>web_fetch({"url":"https://example.com/docs"})</code></pre>
    </article>
  </main>
  <aside>Related posts that should not dominate extraction</aside>
  <script>console.log("navigation script should never appear")</script>
</body>
</html>`

func TestFetchExtractsMarkdownFromHTML(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != "omnara-agent/test" {
			t.Errorf("user agent = %q", got)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(sampleHTML))
	}))
	defer server.Close()

	result, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL})
	require.NoError(t, err, "fetch")
	require.Contains(t, result.Content, "Sample Heading", "markdown missing article content")
	require.Contains(t, result.Content, "first paragraph", "markdown missing article content")
	require.NotContains(t, result.Content, "should never appear", "script content leaked into extraction")
	if result.Title != "Sample Page" && result.Title != "Sample Heading" {
		t.Fatalf("unexpected title %q", result.Title)
	}
	require.NotEqual(t, int64(0), result.Bytes, "bytes")
	require.False(t, result.Truncated, "truncated")
	require.Equal(t, http.StatusOK, result.StatusCode, "status code")
}

func TestFetchExtractsMarkdownFromArticleLikeHTML(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(articleLikeHTML))
	}))
	defer server.Close()

	result, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL})
	require.NoError(t, err, "fetch")
	for _, want := range []string{
		"Web Tools Release Notes",
		"## Highlights",
		"Search results include titles",
		"[documentation links](https://docs.example.com/web-tools)",
		"web_fetch",
	} {
		require.Contains(t, result.Content, want, "markdown content missing %q:\n%s", want, result.Content)
	}
	for _, unwanted := range []string{"Navigation Home", "navigation script", "Related posts"} {
		require.NotContains(t, result.Content, unwanted, "markdown content retained non-article text %q:\n%s",
			unwanted, result.Content)
	}
	if result.Title != "Product Changelog - Omnara Docs" && result.Title != "Web Tools Release Notes" {
		t.Fatalf("unexpected title %q", result.Title)
	}
}

func TestFetchTextFormat(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(sampleHTML))
	}))
	defer server.Close()

	result, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL, Format: "text"})
	require.NoError(t, err, "fetch")
	if strings.Contains(result.Content, "#") || strings.Contains(result.Content, "](") ||
		!strings.Contains(result.Content, "first paragraph") || !strings.Contains(result.Content, "a link") {
		t.Fatalf("unexpected text content: %q", result.Content[:min(120, len(result.Content))])
	}
}

const styledCodeHTML = `<!DOCTYPE html>
<html><head><title>Install</title></head>
<body>
<main>
<p>Install the CLI:</p>
<div class="code-block not-prose overflow-hidden">
<div class="overflow-y-hidden scroll-area" style="overflow:scroll"><pre><code>npm i omnara</code></pre></div>
</div>
<p>Then describe the agent:</p>
<div class="code-block print:hidden"><div class="scroll-area"><pre><code>model:
  name: claude</code></pre></div></div>
</main>
</body></html>`

func TestFetchKeepsCodeBlocksInStyledWrappers(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(styledCodeHTML))
	}))
	defer server.Close()

	for _, format := range []string{"markdown", "text"} {
		result, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL, Format: format})
		require.NoError(t, err, "%s fetch", format)
		for _, want := range []string{"npm i omnara", "model:\n  name: claude"} {
			require.Contains(t, result.Content, want, "%s content missing %q:\n%s", format, want, result.Content)
		}
	}
}

const landmarkHTML = `<!DOCTYPE html>
<html><head><title>Guide
    - Example Docs</title></head>
<body>
<header><a href="/">Example Docs</a></header>
<nav><a href="/pricing">Pricing</a></nav>
<main hidden><p>Stale draft</p></main>
<main>
<h1>Guide</h1>
<p>Read the <a href="quickstart">quickstart</a>.</p>
<template><p>template payload</p></template>
</main>
<footer>Copyright Example</footer>
</body></html>`

func TestFetchConvertsMainElement(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(landmarkHTML))
	}))
	defer server.Close()

	result, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL + "/docs/guide"})
	require.NoError(t, err, "fetch")
	require.Equal(t, "Guide - Example Docs", result.Title, "title")
	for _, want := range []string{"# Guide", "[quickstart](" + server.URL + "/docs/quickstart)"} {
		require.Contains(t, result.Content, want, "markdown missing %q:\n%s", want, result.Content)
	}
	for _, unwanted := range []string{"Example Docs", "Pricing", "Stale draft", "Copyright", "template payload"} {
		require.NotContains(t, result.Content, unwanted, "markdown retained %q:\n%s", unwanted, result.Content)
	}
}

func TestExtractKeepsLoneHiddenMain(t *testing.T) {
	const page = `<html><body><main hidden><p>Hydrated later</p></main></body></html>`
	result, err := extractContent(t.Context(), []byte(page), "text/html", "https://example.com/", "markdown")
	require.NoError(t, err, "content")
	require.Contains(t, result.Content, "Hydrated later", "content")
}

func TestExtractSniffsHTMLWithoutContentType(t *testing.T) {
	const page = `<!doctype html><html><head><title>Sniffed</title></head><body><p>Body text</p></body></html>`
	result, err := extractContent(t.Context(), []byte(page), "", "https://example.com/", "text")
	if err != nil || result.Title != "Sniffed" || strings.Contains(result.Content, "<p>") {
		t.Fatalf("content = %q, title = %q, err = %v", result.Content, result.Title, err)
	}
}

func TestExtractHandlesDocumentWithoutBody(t *testing.T) {
	const frameset = `<html><head><title>Frames</title></head><frameset><frame src="a.html"></frameset></html>`
	for _, format := range []string{"markdown", "text"} {
		result, err := extractContent(t.Context(), []byte(frameset), "text/html", "https://example.com/", format)
		if providerErr, ok := AsProviderError(err); err != nil && (!ok || providerErr.Code != ErrorCodeFetchEmpty) {
			t.Fatalf("%s extract error = %v, want nil or no readable content", format, err)
		}
		if err == nil && result.Title != "Frames" {
			t.Fatalf("%s title = %q", format, result.Title)
		}
	}
}

func TestFetchPrefersServedMarkdown(t *testing.T) {
	const served = "# Served\n\n```sh\nnpm i omnara\n```"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Accept"), "text/markdown") {
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			_, _ = w.Write([]byte(served))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(sampleHTML))
	}))
	defer server.Close()

	markdown, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL})
	require.NoError(t, err, "markdown fetch")
	require.Equal(t, served, markdown.Content, "markdown content")
	text, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL, Format: "text"})
	require.NoError(t, err, "text fetch")
	require.Contains(t, text.Content, "first paragraph", "text content")
	require.NotContains(t, text.Content, "```", "text content")
}

func TestFetchDecodesHTMLCharset(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        string
		want        string
	}{
		{
			name:        "content type charset",
			contentType: "text/html; charset=windows-1252",
			body:        "<html><body><p>caf\xe9</p></body></html>",
			want:        "café",
		},
		{
			name:        "meta charset",
			contentType: "text/html",
			body:        `<html><head><meta charset="windows-1252"></head><body><p>caf` + "\xe9" + `</p></body></html>`,
			want:        "café",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			result, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL})
			require.NoError(t, err, "fetch")
			require.Contains(t, result.Content, tc.want, "content = %q, want %q", result.Content, tc.want)
		})
	}
}

func TestFetchPassesThroughPlainText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer server.Close()

	result, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL})
	require.NoError(t, err, "fetch")
	require.Equal(t, `{"ok":true}`, result.Content, "content")
}

func TestFetchRejectsBinaryContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte{0x89, 0x50, 0x4e, 0x47})
	}))
	defer server.Close()

	_, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL})
	providerErr, ok := AsProviderError(err)
	require.True(t, ok, "expected unsupported content error, got %v", err)
	require.Equal(t, ErrorCodeFetchUnsupported, providerErr.Code, "expected unsupported content error, got %v", err)
}

func TestFetchSizeCap(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(make([]byte, fetchMaxBodyBytes+1024))
	}))
	defer server.Close()

	_, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL})
	providerErr, ok := AsProviderError(err)
	require.True(t, ok, "expected too-large error, got %v", err)
	require.Equal(t, ErrorCodeFetchTooLarge, providerErr.Code, "expected too-large error, got %v", err)
}

func TestFetchFollowsRedirectsWithCap(t *testing.T) {
	var server *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/hop/", func(w http.ResponseWriter, r *http.Request) {
		var n int
		_, _ = fmt.Sscanf(r.URL.Path, "/hop/%d", &n)
		if n <= 0 {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("arrived"))
			return
		}
		http.Redirect(w, r, fmt.Sprintf("%s/hop/%d", server.URL, n-1), http.StatusFound)
	})
	server = httptest.NewServer(mux)
	defer server.Close()

	result, err := devFetcher().Fetch(context.Background(),
		FetchRequest{URL: fmt.Sprintf("%s/hop/%d", server.URL, fetchMaxRedirects-1)})
	if err != nil {
		t.Fatalf("fetch through %d redirects: %v", fetchMaxRedirects-1, err)
	}
	require.Equal(t, "arrived", result.Content, "content finalURL=%q", result.FinalURL)
	require.True(t, strings.HasSuffix(result.FinalURL, "/hop/0"), "content finalURL=%q", result.FinalURL)

	_, err = devFetcher().Fetch(context.Background(),
		FetchRequest{URL: fmt.Sprintf("%s/hop/%d", server.URL, fetchMaxRedirects)})
	providerErr, ok := AsProviderError(err)
	require.True(t, ok, "expected redirect cap error, got %v", err)
	require.Equal(t, ErrorCodeFetchTooManyHops, providerErr.Code, "expected redirect cap error, got %v", err)
}

func TestFetchSSRFBlocksPrivateAddresses(t *testing.T) {
	fetcher := prodFetcher()
	blocked := []string{
		"http://127.0.0.1:8080/",
		"http://localhost:3000/",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.5/internal",
		"http://192.168.1.1/router",
		"http://172.16.0.1/",
		"http://100.64.0.1/",
		"http://[::1]:8080/",
		"http://0.0.0.0/",
	}
	for _, target := range blocked {
		_, err := fetcher.Fetch(context.Background(), FetchRequest{URL: target, TimeoutSeconds: 5})
		providerErr, ok := AsProviderError(err)
		require.True(t, ok, "%s: expected ProviderError, got %v", target, err)
		require.Equal(t, ErrorCodeFetchBlocked, providerErr.Code, "%s (err: %v)", target, err)
		require.Contains(t, providerErr.Message, "run_command", "%s", target)
	}
}

func TestFetchSSRFBlocksRedirectToPrivateAddress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer server.Close()

	// Dev fetcher allows loopback (so we can reach the test server) but the
	// metadata endpoint is link-local, which stays blocked even in dev mode.
	_, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL, TimeoutSeconds: 5})
	providerErr, ok := AsProviderError(err)
	require.True(t, ok, "expected blocked redirect target, got %v", err)
	require.Equal(t, ErrorCodeFetchBlocked, providerErr.Code, "expected blocked redirect target, got %v", err)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestFetchRejectsUnsafeRedirectsInProduction(t *testing.T) {
	for location, want := range map[string]string{
		"http://example.com/plain":       "redirect to insecure http url is not allowed",
		"ftp://example.com/file":         "redirect to unsupported scheme",
		"https://example.com:0/file":     "invalid redirect port",
		"https://example.com:65536/file": "invalid redirect port",
	} {
		t.Run(location, func(t *testing.T) {
			fetcher := prodFetcher()
			var requests int
			fetcher.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				if requests > 1 {
					t.Fatalf("fetch followed unsafe redirect to %s", req.URL)
				}
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{location}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			})

			_, err := fetcher.Fetch(context.Background(),
				FetchRequest{URL: "https://example.com/start"})
			providerErr, ok := AsProviderError(err)
			if !ok || providerErr.Code != ErrorCodeFetchInvalidURL || !strings.Contains(providerErr.Message, want) {
				t.Fatalf("expected %q invalid-url error, got %v", want, err)
			}
			require.Equal(t, 1, requests, "requests")
		})
	}
}

func TestFetchSchemeValidationAndUpgrade(t *testing.T) {
	if _, err := prodFetcher().Fetch(context.Background(), FetchRequest{URL: "file:///etc/passwd"}); err == nil {
		t.Fatal("file scheme must be rejected")
	} else if providerErr, ok := AsProviderError(err); !ok || providerErr.Code != ErrorCodeFetchInvalidURL {
		t.Fatalf("expected invalid url error, got %v", err)
	}
	_, err := prodFetcher().Fetch(context.Background(), FetchRequest{URL: "ftp://example.com/x"})
	require.Error(t, err, "ftp scheme must be rejected")
	upgraded, err := normalizeFetchURL("http://example.com/page", false, nil)
	require.NoError(t, err, "https upgrade")
	require.Equal(t, "https://example.com/page", upgraded, "https upgrade")
	kept, err := normalizeFetchURL("http://example.com/page", true, nil)
	require.NoError(t, err, "dev mode should keep http")
	require.Equal(t, "http://example.com/page", kept, "dev mode should keep http")
	listedPort, err := ssrf.ParseAllowlist([]string{"0.0.0.0/0:11434"})
	require.NoError(t, err)
	for rawURL, want := range map[string]string{
		"http://93.184.216.34/":       "https://93.184.216.34/",
		"http://93.184.216.34:11434/": "http://93.184.216.34:11434/",
	} {
		if got, err := normalizeFetchURL(rawURL, false, listedPort); err != nil || got != want {
			t.Fatalf("normalizeFetchURL(%s) = %q %v, want %q", rawURL, got, err, want)
		}
	}
}

func TestFetchTimeoutMapsToRetryableProviderError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()

	_, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL, TimeoutSeconds: 1})
	providerErr, ok := AsProviderError(err)
	if !ok || providerErr.Code != ErrorCodeFetchTimeout || !providerErr.Retryable {
		t.Fatalf("expected retryable timeout error, got %v", err)
	}
}

func TestFetchDoesNotMarkMultibyteContentWithinCapTruncated(t *testing.T) {
	body := strings.Repeat("é", MaxExtractedBytes/2-5)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	result, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL})
	require.NoError(t, err, "fetch")
	if result.Truncated || result.Content != body {
		t.Fatalf("truncated=%v runes=%d, want untruncated %d runes", result.Truncated,
			utf8.RuneCountInString(result.Content), utf8.RuneCountInString(body))
	}
}

func TestFetchTruncatesExtractedContentOnRuneBoundary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(strings.Repeat("é", MaxExtractedBytes/2+5)))
	}))
	defer server.Close()

	result, err := devFetcher().Fetch(context.Background(), FetchRequest{URL: server.URL})
	require.NoError(t, err, "fetch")
	require.True(t, result.Truncated, "truncated")
	require.Equal(t, MaxExtractedBytes/2, utf8.RuneCountInString(result.Content), "truncated")
	require.True(t, utf8.ValidString(result.Content), "truncated")
}
