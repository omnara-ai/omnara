package webaccess

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	"github.com/omnara-ai/omnara/internal/testutil"
	"github.com/omnara-ai/omnara/internal/webpdf"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/unicode"
)

func TestFetchCookieScope(t *testing.T) {
	var leaked atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Language") == "" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected request headers")
		}
		if r.URL.Path == "/start" {
			if len(r.Cookies()) > 0 {
				leaked.Store(true)
			}
			http.SetCookie(w, &http.Cookie{Name: "state", Value: r.URL.Query().Get("id"), Path: "/"})
			http.Redirect(w, r, "/page", http.StatusFound)
			return
		}
		cookie, err := r.Cookie("state")
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(w, cookie.Value)
	}))
	defer server.Close()
	f := devFetcher()
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			id := fmt.Sprintf("value%d", i)
			result, err := f.Fetch(t.Context(), FetchRequest{URL: server.URL + "/start?id=" + id})
			if err != nil || result.Content != id {
				t.Errorf("wrong per-fetch cookie: %q, %v", result.Content, err)
			}
		})
	}
	wg.Wait()
	require.False(t, leaked.Load())
	_, err := f.Fetch(t.Context(), FetchRequest{URL: "https://u:p@example.org/"})
	require.ErrorContains(t, err, ErrorCodeFetchInvalidURL)
}

func TestFetchLimitsAndCancellation(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/healthy" {
			_, _ = io.WriteString(w, "readable")
			return
		}
		w.Header().Set("Content-Length", "30000000")
		w.Header().Set("Retry-After", "3")
		if r.URL.Path == "/missing" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	f := devFetcher()
	_, err := f.Fetch(t.Context(), FetchRequest{URL: srv.URL + "/missing"})
	require.ErrorContains(t, err, "404")
	_, err = f.Fetch(t.Context(), FetchRequest{URL: srv.URL})
	require.ErrorContains(t, err, ErrorCodeFetchRateLimited)
	require.ErrorContains(t, err, "retry in 3 seconds")
	out, err := f.Fetch(t.Context(), FetchRequest{URL: srv.URL + "/healthy"})
	require.NoError(t, err)
	require.Equal(t, "readable", out.Content)
	require.EqualValues(t, 3, hits.Load())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var o Observation
	_, err = f.Fetch(WithObservation(ctx, &o), FetchRequest{URL: srv.URL})
	require.Zero(t, o.Attempts)
	require.Equal(t, "queue", o.Stage)
	require.Equal(t, ErrorCodeFetchCanceled, o.Reason)
	var pe *ProviderError
	require.ErrorAs(t, err, &pe)
	require.Equal(t, ErrorCodeFetchCanceled, pe.Code)
	require.False(t, pe.Retryable)
	now := time.Now().UTC().Truncate(time.Second)
	require.Equal(t, 5*time.Second, retryAfter(now.Add(5*time.Second).Format(http.TimeFormat), now))
	require.Zero(t, retryAfter("-1", now))
}

func TestHTMLDocumentRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, html, fragment string
		want, omit           []string
		recovered            bool
	}{
		{"short", "<main>42</main><footer>more text than the answer</footer>", "",
			[]string{"42"}, []string{"footer", "more text"}, false},
		{"short header", "<header>42</header>", "", []string{"42"}, nil, false},
		{"alternate", "<main>Loading…</main><noscript><p>Forum replies</p><script>private</script></noscript>", "",
			[]string{"Forum replies"}, []string{"private"}, true},
		{"body", "<main></main><article>Useful details</article>", "", []string{"Useful details"}, nil, true},
		{"anchor outside main", "<main>Intro</main><section id='two'>Answer</section>", "#two",
			[]string{"Answer", "Intro"}, nil, true},
		{"base",
			`<base href="/reference/"><main><a href="next">Link</a><img alt="chart" src="data:image/png;base64,TEST"></main>`,
			"", []string{"https://example.org/reference/next", "chart"}, []string{"base64"}, false},
		{"anchor", `<main><nav>Menu</nav><p>Intro</p><section id="two"><h2>Answer</h2><p>Evidence</p></section></main>`,
			"#two", []string{"Answer", "Evidence", "Menu", "Intro"}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := extractContent(t.Context(), []byte(tc.html), "text/html; charset=utf-8",
				"https://example.org/doc/page"+tc.fragment, "markdown")
			require.NoError(t, err)
			require.Equal(t, tc.recovered, out.RecoveryMethod != "")
			for _, s := range tc.want {
				require.Contains(t, out.Content, s)
			}
			for _, s := range tc.omit {
				require.NotContains(t, out.Content, s)
			}
			if tc.fragment != "" {
				require.Less(t, strings.Index(out.Content, "Intro"), strings.Index(out.Content, "Answer"))
			}
		})
	}
	for _, s := range []string{"<main>Loading...</main>", "<p>Verify you are human</p>",
		"<body><header>Home</header><script>load()</script><nav>Pages</nav><footer>Company</footer></body>",
		"<title>Federal Register :: Request Access</title><p>Request Access</p>",
		"<title>Checking your browser - reCAPTCHA</title><p>Hold on</p>"} {
		_, err := extractContent(t.Context(), []byte(s), "text/html", "https://example.org", "markdown")
		require.Error(t, err)
	}
}

func TestTableConversion(t *testing.T) {
	html := `<main><table><tr><th>Plan</th><th>Features</th><th>Price</th></tr>
 <tr><td><p>Pro</p><p>monthly</p></td><td><ul><li>SSO</li><li>Audit</li></ul></td><td>$20</td></tr>
 <tr><td>Team</td><td></td><td>$50</td></tr></table></main>`
	out, err := extractContent(t.Context(), []byte(html), "text/html", "https://example.org", "markdown")
	require.NoError(t, err)
	require.Contains(t, out.Content, "| Plan | Features | Price |")
	require.Contains(t, out.Content, "| Pro; monthly | SSO; Audit | $20 |")
	require.Contains(t, out.Content, "| Team |  | $50 |")
	for _, attr := range []string{`colspan="65"`, `rowspan="invalid"`, `rowspan="2" colspan="64"`, `colspan="0"`} {
		src := "<table><tr><td " + attr + ">Data</td><td>End</td></tr></table>"
		result, err := extractContent(t.Context(), []byte(src), "text/html", "https://example.org", "markdown")
		require.NoError(t, err)
		require.Contains(t, result.Content, "Cell 1: Data")
		require.Contains(t, result.Content, "Cell 2: End")
	}
	text, err := extractContent(t.Context(), []byte("<h2>One</h2><p>Two</p><p>Three</p>"),
		"text/html", "https://example.org", "text")
	require.NoError(t, err)
	require.Equal(t, "One\nTwo\nThree", text.Content)
}

func TestTableCellBoundaries(t *testing.T) {
	src := "<table><tr><th></th><th>Price</th></tr>" +
		"<tr><!-- row --><td>Pro</td><td><p>$42</p>20% off</td></tr>" +
		"<tr><td><img src='/plan' alt='A|B'></td><td>$24</td></tr>" +
		"<tr><td>Team</td><td></td></tr></table>"
	out, err := extractContent(t.Context(), []byte(src), "text/html", "https://example.org", "text")
	require.NoError(t, err)
	require.Equal(t, "\tPrice\nPro\t$42; 20% off\n\t$24\nTeam\t", out.Content)
	out, err = extractContent(t.Context(), []byte(src), "text/html", "https://example.org", "markdown")
	require.NoError(t, err)
	require.Contains(t, out.Content, "| Pro | $42; 20% off |")
	require.Contains(t, out.Content, "![A\\|B](https://example.org/plan) | $24 |")
}

func TestCellSeparatorsIgnoreEmptyNeighbors(t *testing.T) {
	src := "<table><tr><th>Plan</th><th>Cost</th></tr>" +
		"<tr><td><i></i><p>Pro</p><!-- --> <div></div><p>Annual</p></td><td>\n  $42<br>today\n</td></tr>" +
		"<tr><td><span></span><div>Team</div><img></td><td><code>a  b</code></td></tr></table>"
	plain, err := extractContent(t.Context(), []byte(src), "text/html", "", "text")
	require.NoError(t, err)
	require.Equal(t, "Plan\tCost\nPro; Annual\t$42 today\nTeam\ta  b", plain.Content)
	md, err := extractContent(t.Context(), []byte(src), "text/html", "", "markdown")
	require.NoError(t, err)
	require.Contains(t, md.Content, "| Pro; Annual |")
	require.NotContains(t, md.Content, "| ;")
	require.NotContains(t, md.Content, "Team;")
}

func TestNestedCellBoundaries(t *testing.T) {
	src := []byte("<table><tr><th>Plan</th><th>Price</th></tr>" +
		"<tr><td><img src='/badge'><div>Pro</div></td>" +
		"<td><span><div>$20</div></span><span><div>50 seats</div></span></td></tr>" +
		"<tr><td><section>Plan</section><section>B</section></td>" +
		"<td><span><div>Annual</div>$20</span><span>.00<div>per seat</div></span></td></tr></table>")
	plain, err := extractContent(t.Context(), src, "text/html", "https://example.org", "text")
	require.NoError(t, err)
	require.Equal(t, "Plan\tPrice\nPro\t$20; 50 seats\nPlan; B\tAnnual; $20.00; per seat", plain.Content)
	md, err := extractContent(t.Context(), src, "text/html", "https://example.org", "markdown")
	require.NoError(t, err)
	require.Contains(t, md.Content, "https://example.org/badge); Pro | $20; 50 seats |")
	require.Contains(t, md.Content, "| Plan; B | Annual; $20.00; per seat |")
}

func TestHTMLTextBoundaries(t *testing.T) {
	src := []byte("<main><p>Seats: <select><option>5<option>10<option>25</select>.</p>" +
		"<button>Small</button><button><b>Medium</b></button><button>Large</button>" +
		"<p><button>$</button>15<button>.50</button></p>" +
		"<figure>Photo<figcaption>Author</figcaption></figure><blockquote>Quote</blockquote>" +
		"<details><summary>Price</summary>$42</details></main>")
	plain, err := extractContent(t.Context(), src, "text/html", "", "text")
	require.NoError(t, err)
	require.Equal(t, "Seats: 5 10 25.\nSmall Medium Large\n$15.50\nPhoto\nAuthor\nQuote\nPrice\n$42", plain.Content)
	md, err := extractContent(t.Context(), src, "text/html", "", "markdown")
	require.NoError(t, err)
	require.Contains(t, md.Content, "Seats: 5 10 25.")
	require.Contains(t, md.Content, "Small **Medium** Large")
	require.Contains(t, md.Content, "$15.50")
	require.Contains(t, md.Content, "Price\n\n$42")
	plain, err = extractContent(t.Context(), []byte("Useful?<button></button>Edit<hr>More"), "text/html", "", "text")
	require.NoError(t, err)
	require.Equal(t, "Useful? Edit\nMore", plain.Content)
	menu := []byte("<h2><ul><li><button>Ultra</button></li><li><button>Edge</button></li></ul></h2>")
	md, err = extractContent(t.Context(), menu, "text/html", "", "markdown")
	require.NoError(t, err)
	require.Contains(t, md.Content, "Ultra Edge")
}

func TestNestedTableAndRowGroups(t *testing.T) {
	for _, span := range []string{"0", "2", "156"} {
		src := "<table><tr><td><table><tr><th>Plan</th><th>Price</th></tr>" +
			"<tr><td colspan='100%'>Business plans</td></tr><tr><td rowspan='" + span + "'>Pro</td><td>$20</td></tr>" +
			"<tr><td>$25</td></tr><tbody><tr><td>Team</td><td>$45</td></tr></tbody></table>" +
			"</td><td>Sidebar</td></tr></table>"
		out, err := extractContent(t.Context(), []byte(src), "text/html", "https://example.org", "markdown")
		require.NoError(t, err)
		require.Contains(t, out.Content, "spans 2 columns")
		require.Contains(t, out.Content, "spans 2 rows")
		require.Contains(t, out.Content, "|  | $25 |\n| Team | $45 |")
		require.Contains(t, out.Content, "Cell 2: Sidebar")
	}
}

func TestTableBudgetCountsExpandedCells(t *testing.T) {
	table := "<table>" + strings.Repeat("<tr><td>Pro</td><td>$10</td></tr>", 7000) + "</table>"
	body := []byte(strings.Repeat(table, 3))
	out, err := extractContent(t.Context(), body, "text/html", "https://example.org", "markdown")
	require.NoError(t, err)
	require.Equal(t, 14000, strings.Count(out.Content, "| Pro | $10 |"))
	require.Equal(t, 7000, strings.Count(out.Content, "Cell 2: $10"))
}

func TestFetchDecoding(t *testing.T) {
	for _, tc := range []struct{ kind, body, want string }{
		{"text/html", "<main>" + strings.Repeat(" ", 1400) + "café €10</main>", "café €10"},
		{"text/html", "<main>東京 €10 Caf\xe9</main>", "東京 €10 Café"},
		{"text/html", "<main>東京 €10<!--" + strings.Repeat(" ", 1100) + "--> Caf\xe9</main>", "東京 €10 Café"},
		{"text/html", "<main>東京 €10</main><script>var x='\xff'</script>", "東京 €10"},
		{"text/html; charset=windows-1252", "<main>\xc3\xa9</main>", "Ã©"},
		{"text/html", "<meta charset='windows-1252'><main>\xc3\xa9</main>", "Ã©"},
		{"text/csv", "name,price\nCaf\xe9,\x8010", "name,price\nCafé,€10"},
		{"text/plain", "Caf\xe9", "Café"},
		{"text/markdown", "## 東京, Caf\xe9 €20", "## 東京, Café €20"},
		{"text/html, text/html; charset=utf-8", "<main>Price $20</main>", "Price $20"},
		{"text/html; charset=ascii; charset=utf-8", "<main>Price $20</main>", "Price $20"},
	} {
		got, err := extractContent(t.Context(), []byte(tc.body), tc.kind, "https://example.org", "text")
		require.NoError(t, err)
		require.Equal(t, tc.want, got.Content)
	}
	for _, ct := range []string{"application/json", "application/json;charset=UTF8", "application/ld+json",
		"application/octet-stream", "text/xml"} {
		_, err := extractContent(t.Context(), []byte("Caf\xe9"), ct, "", "text")
		require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	}
	_, err := extractContent(t.Context(), []byte("PK\x03\x04"), "application/zip; name=private.zip", "", "text")
	require.ErrorContains(t, err, "application/zip")
	require.NotContains(t, err.Error(), "private")
}

func TestFetchTextRecovery(t *testing.T) {
	const data = "Language,price\n東京,Caf\xe9 €10\n"
	for _, tc := range []struct {
		kind, path, want string
		partial          bool
	}{
		{"text/plain; charset=utf-8", "file", "Language,price\n東京,Caf� €10\n", true},
		{"text/markdown; charset=UTF8", "file", "Language,price\n東京,Caf� €10\n", true},
		{"text/csv", "data", "Language,price\n東京,Café €10\n", false},
		{"application/octet-stream", "data.CSV?raw=1", "Language,price\n東京,Café €10\n", false},
	} {
		var o Observation
		got, err := devFetcher().extract(t.Context(), []byte(data), tc.kind, "https://example.org/"+tc.path, "text", &o)
		require.NoError(t, err)
		require.Equal(t, tc.want, got.Content)
		require.Equal(t, tc.partial, got.Truncated)
		require.Equal(t, "repaired_text", got.RecoveryMethod)
	}
	for _, src := range []string{"\xff\xff\xff", "name,value\nPK\x03\x04\xff", "name,value\nx,\x00"} {
		_, err := extractContent(t.Context(), []byte(src), "application/octet-stream", "https://example.org/file.csv", "text")
		require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	}
}

func TestUTF8HTMLRecovery(t *testing.T) {
	for _, format := range []string{"text", "markdown"} {
		for _, tc := range []struct {
			html, want string
			partial    bool
		}{
			{"<main>Caf\xe9 €10</main>", "Caf� €10", true},
			{"<main>Caf� €10</main>", "Caf� €10", false},
			{"<title>Caf\xe9</title><main>€10</main>", "€10", true},
			{"<main>€10</main><script>var x='\xff'</script>", "€10", false},
			{"<meta name='description' content='\xff'><main>€10</main>", "€10", false},
			{"<nav>Menu\xff</nav><main>€10</main>", "€10", false},
		} {
			got, err := extractContent(t.Context(), []byte(tc.html), "text/html;charset=UTF8", "", format)
			require.NoError(t, err)
			require.Equal(t, tc.want, got.Content)
			require.Equal(t, tc.partial, got.Truncated, "%s: %q", format, tc.html)
		}
		link := []byte("<main><a href='/pl\xffn'>Price</a></main>")
		got, err := extractContent(t.Context(), link, "text/html;charset=UTF8", "https://example.org", format)
		require.NoError(t, err)
		require.Equal(t, format == "markdown", got.Truncated)
	}
}

func TestByteOrderMarks(t *testing.T) {
	for _, tc := range []struct{ kind, source, want string }{
		{"text/html", "<title>Offer</title><p>東京 €10</p>", "東京 €10"},
		{"text/html", "<html><body><script>app()</script></body></html>", ""},
		{"text/plain; charset=utf-16", "東京 €10", "東京 €10"},
		{"text/csv", "city,price\n東京,€10", "city,price\n東京,€10"},
		{"application/octet-stream", "<html><body>東京 €10</body></html>", "東京 €10"},
	} {
		le, err := unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewEncoder().Bytes([]byte(tc.source))
		require.NoError(t, err)
		be, err := unicode.UTF16(unicode.BigEndian, unicode.UseBOM).NewEncoder().Bytes([]byte(tc.source))
		require.NoError(t, err)
		for _, body := range [][]byte{[]byte("\ufeff" + tc.source), le, be} {
			got, err := extractContent(t.Context(), body, tc.kind, "", "markdown")
			if tc.want == "" {
				require.ErrorContains(t, err, ErrorCodeFetchEmpty)
				continue
			}
			require.NoError(t, err, "%s %x", tc.kind, body[:2])
			require.Equal(t, tc.want, got.Content, "%s %x", tc.kind, body[:2])
		}
	}
}

func TestUTF16DecodingLoss(t *testing.T) {
	for _, tc := range []struct {
		order   unicode.Endianness
		charset string
		invalid []byte
	}{
		{unicode.LittleEndian, "utf-16le", []byte{0, 0xd8}},
		{unicode.BigEndian, "utf-16be", []byte{0xdc, 0}},
	} {
		enc := unicode.UTF16(tc.order, unicode.UseBOM)
		literal, err := enc.NewEncoder().Bytes([]byte("�"))
		require.NoError(t, err)
		short, err := enc.NewEncoder().Bytes([]byte("Price €10"))
		require.NoError(t, err)
		partial, err := extractContent(t.Context(), short[:len(short)-1], "text/plain", "", "text")
		require.NoError(t, err)
		require.Equal(t, "Price €1�", partial.Content)
		require.True(t, partial.Truncated)
		for _, sample := range []struct {
			kind, source string
			partial      bool
		}{
			{"text/plain", "📦 Price �20", true},
			{"text/csv", "city,rate\n東京,�20", true},
			{"text/html", "<main>Price �20</main>", true},
			{"text/html", "<main>Price €20</main><script>var s='�'</script>", false},
		} {
			valid, err := enc.NewEncoder().Bytes([]byte(sample.source))
			require.NoError(t, err)
			expected, err := extractContent(t.Context(), valid, sample.kind, "", "markdown")
			require.NoError(t, err)
			require.False(t, expected.Truncated)
			broken := bytes.Replace(valid, literal[2:], tc.invalid, 1)
			for _, bom := range []bool{true, false} {
				body, kind := broken, sample.kind
				if !bom {
					body, kind = broken[2:], kind+"; charset="+tc.charset
				}
				got, err := extractContent(t.Context(), body, kind, "", "markdown")
				require.NoError(t, err)
				require.Equal(t, expected.Content, got.Content)
				require.Equal(t, sample.partial, got.Truncated, "%s %s", kind, tc.charset)
			}
		}
		for kind, source := range map[string]string{
			"application/json":    `{"item":"a�b"}`,
			"application/ld+json": `{"item":"a�b"}`,
			"text/xml":            "<item>a�b</item>",
		} {
			valid, err := enc.NewEncoder().Bytes([]byte(source))
			require.NoError(t, err)
			got, err := extractContent(t.Context(), valid, kind, "", "text")
			require.NoError(t, err)
			require.Equal(t, source, got.Content)
			require.False(t, got.Truncated)
			broken := bytes.Replace(valid, literal[2:], tc.invalid, 1)
			for _, body := range [][]byte{broken, valid[:len(valid)-1]} {
				_, err = extractContent(t.Context(), body, kind, "", "text")
				require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
			}
		}
	}
}

func TestFetchRepeatedContentTypes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "text/html")
		if r.URL.Path == "/conflict" {
			w.Header().Add("Content-Type", "application/zip")
		} else {
			w.Header().Add("Content-Type", "text/html; charset=utf-8")
		}
		_, _ = io.WriteString(w, "<main>Plan $20</main>")
	}))
	defer server.Close()
	f := devFetcher()
	got, err := f.Fetch(t.Context(), FetchRequest{URL: server.URL})
	require.NoError(t, err)
	require.Equal(t, "Plan $20", got.Content)
	_, err = f.Fetch(t.Context(), FetchRequest{URL: server.URL + "/conflict"})
	require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
}

func TestFetchSniffing(t *testing.T) {
	_, err := extractContent(t.Context(), []byte("PK\x03\x04"),
		"application/octet-stream; charset=utf-16", "https://example.org/file", "text")
	require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	for _, data := range []string{"plain text", "<html><body><p>plain text</p></body></html>"} {
		result, err := extractContent(t.Context(), []byte(data),
			"application/octet-stream", "https://example.org", "markdown")
		require.NoError(t, err)
		require.Equal(t, "plain text", result.Content)
	}
	for _, data := range []string{"\x00abc", "\xff\xff\xff", "\x89PNG\r\n\x1a\n", "\t\n",
		"\ufeff", "\xff\xfeX", "\xff\xfe\x00\x00A\x00", "\ufeffPK\x03\x04"} {
		_, err := extractContent(t.Context(), []byte(data),
			"application/octet-stream", "https://example.org", "markdown")
		require.Error(t, err)
	}
}

func TestRetryWaitStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, waitRetry(ctx, 0), context.Canceled)
}

func TestFetchBursts(t *testing.T) {
	for _, count := range []int{16, 64} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			body := "<main>" + strings.Repeat("<p>An ordinary paragraph with a date and a $10 price.</p>", 300) + "</main>"
			var active, hits atomic.Int32
			gate := make(chan struct{})
			f := devFetcher()
			f.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if active.Add(1) > 16 {
					t.Error("exceeded network concurrency limit")
				}
				defer active.Add(-1)
				if hits.Add(1) == 16 {
					close(gate)
				}
				select {
				case <-gate:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/html"}},
					Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})
			var wg sync.WaitGroup
			for range count {
				wg.Go(func() {
					result, err := f.Fetch(t.Context(), FetchRequest{URL: "https://example.org/", TimeoutSeconds: 5})
					if err != nil || strings.Count(result.Content, "$10") != 300 {
						t.Errorf("incomplete extraction: %d bytes, %v", len(result.Content), err)
					}
				})
			}
			wg.Wait()
			require.EqualValues(t, count, hits.Load())
			require.Zero(t, active.Load())
		})
	}
}

func TestFetchOmitsRefererOnEveryRedirect(t *testing.T) {
	end := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Referer() != "" {
			t.Errorf("unexpected referrer on %s", r.URL.Path)
		}
		if r.URL.Path == "/move" {
			http.Redirect(w, r, "/page", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<main><p>Intro</p><p>Read <span id='item'>this</span> first.</p></main>")
	}))
	defer end.Close()
	start := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, end.URL+"/move?next=private", http.StatusFound)
	}))
	defer start.Close()
	out, err := devFetcher().Fetch(t.Context(), FetchRequest{URL: start.URL + "/?token=private#item"})
	require.NoError(t, err)
	require.Equal(t, end.URL+"/page#item", out.FinalURL)
	require.Equal(t, "Intro\n\nRead this first.", out.Content)
}

func TestFetchSectionRedirects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/change":
			http.Redirect(w, r, "/move#new", http.StatusFound)
		case "/clear":
			http.Redirect(w, r, "/move#", http.StatusFound)
		case "/move":
			http.Redirect(w, r, "/page?q=%23", http.StatusFound)
		default:
			if strings.HasPrefix(r.Header.Get("Accept"), "text/markdown") {
				w.Header().Set("Content-Type", "text/markdown")
				_, _ = io.WriteString(w, "Served Markdown")
				return
			}
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<main>Intro<h2 id='new'>Current $19</h2></main>")
		}
	}))
	defer server.Close()
	f := devFetcher()
	for _, tc := range []struct{ path, final, want string }{
		{"/page#new", "/page#new", "Current $19"},
		{"/page#/route", "/page#/route", "Served Markdown"},
		{"/change", "/page?q=%23#new", "Current $19"},
		{"/change#old", "/page?q=%23#new", "Current $19"},
		{"/clear#old", "/page?q=%23", "Served Markdown"},
	} {
		got, err := f.Fetch(t.Context(), FetchRequest{URL: server.URL + tc.path})
		require.NoError(t, err)
		require.Equal(t, server.URL+tc.final, got.FinalURL)
		require.Contains(t, got.Content[got.PreviewStart:], tc.want)
	}
}

func TestFetchPDFBySignature(t *testing.T) {
	body := testutil.SamplePDF()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	f := devFetcher()
	f.pdfBinary = testutil.PDFBinary(t)
	var o Observation
	out, err := f.Fetch(WithObservation(t.Context(), &o), FetchRequest{URL: server.URL})
	require.NoError(t, err)
	require.Equal(t, "[Page 1 of 1]\nNative PDF text", out.Content)
	require.EqualValues(t, len(body), out.Bytes)
	require.False(t, out.Truncated)
	require.Equal(t, "pdf", o.Method)
	require.Equal(t, 1, o.Attempts)
}

func TestFetchSignatureControlsDownloadLimit(t *testing.T) {
	data := make([]byte, fetchMaxBodyBytes+1)
	copy(data, "%PDF-1.7")
	reader := bufio.NewReader(bytes.NewReader(data))
	pdf, err := checkResponseBody(reader, int64(len(data)))
	require.NoError(t, err)
	require.True(t, pdf)
	body, err := readBody(reader, fetchMaxPDFBytes, &Observation{})
	require.NoError(t, err)
	require.Equal(t, data, body)

	data[0] = '!'
	_, err = checkResponseBody(bufio.NewReader(bytes.NewReader(data)), int64(len(data)))
	require.ErrorContains(t, err, ErrorCodeFetchTooLarge)
	_, err = checkResponseBody(bufio.NewReader(http.NoBody), fetchMaxPDFBytes+1)
	require.ErrorContains(t, err, ErrorCodeFetchTooLarge)
}

func TestFetchFailureCategories(t *testing.T) {
	_, delay, err := fetchFailure(t.Context(), os.ErrDeadlineExceeded)
	pe, ok := AsProviderError(err)
	require.True(t, ok)
	require.Equal(t, ErrorCodeFetchTimeout, pe.Code)
	require.True(t, pe.Retryable)
	require.Zero(t, delay)

	var o Observation
	require.ErrorContains(t, pdfError(t.Context(), webpdf.ErrReader, &o), ErrorCodeFetchFailed)
	require.Equal(t, "internal", o.Stage)
	require.Equal(t, "pdf_reader_failed", o.Reason)
	require.ErrorContains(t, pdfError(t.Context(), webpdf.ErrInvalid, &Observation{}), ErrorCodeFetchUnsupported)
}

func TestHTMLConversionBudgets(t *testing.T) {
	html := "<base href='/" + strings.Repeat("x", 4096) + "/'><main>" +
		strings.Repeat("<a href='a'>link</a> ", 4096) + "</main>"
	out, err := extractContent(t.Context(), []byte(html), "text/html", "https://example.org", "markdown")
	require.NoError(t, err)
	require.True(t, out.Truncated)
	require.Equal(t, 4096, strings.Count(out.Content, "link"))
	require.NotContains(t, out.Content, "xxxx")
	_, err = extractContent(t.Context(), []byte(strings.Repeat("<br>", 150001)), "text/html", "", "markdown")
	require.ErrorContains(t, err, ErrorCodeFetchTooLarge)
}

func TestFetchInterruptedResponse(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 || r.URL.Path == "/broken" {
			w.Header().Set("Content-Length", "4000")
			_, _ = io.WriteString(w, "incomplete")
			return
		}
		if r.URL.Path == "/part" {
			w.WriteHeader(http.StatusPartialContent)
		}
		_, _ = io.WriteString(w, "expected")
	}))
	defer origin.Close()
	f := devFetcher()
	out, err := f.Fetch(t.Context(), FetchRequest{URL: origin.URL})
	require.NoError(t, err)
	require.Equal(t, "expected", out.Content)
	require.False(t, out.Truncated)
	require.EqualValues(t, 2, hits.Load())
	_, err = f.Fetch(t.Context(), FetchRequest{URL: origin.URL + "/broken"})
	require.ErrorContains(t, err, ErrorCodeFetchFailed)
	require.EqualValues(t, 4, hits.Load())
	out, err = f.Fetch(t.Context(), FetchRequest{URL: origin.URL + "/part"})
	require.NoError(t, err)
	require.True(t, out.Truncated)
	require.EqualValues(t, 5, hits.Load())
}

func TestFetchRetryClearsPreviousMethod(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Content-Length", "4000")
			_, _ = io.WriteString(w, "%PDF-1.7")
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer origin.Close()
	var o Observation
	_, err := devFetcher().Fetch(WithObservation(t.Context(), &o), FetchRequest{URL: origin.URL})
	require.ErrorContains(t, err, "404")
	require.Equal(t, http.StatusOK, o.RetryStatus)
	require.Equal(t, http.StatusNotFound, o.Status)
	require.Empty(t, o.Method)
}

func TestFetchKeepsLinkDirectories(t *testing.T) {
	menu := "<body><script>render()</script><a>Terms</a><a>Privacy</a>More" +
		"<a>About</a><a>Press</a><a>Contact</a><a>Ads</a><title>Directory</title>"
	out, err := extractContent(t.Context(), []byte(menu), "text/html", "https://example.org", "text")
	require.NoError(t, err)
	require.Contains(t, out.Content, "Contact")
}

func TestFetchAnchorPreservesInlineText(t *testing.T) {
	body := "<main><p>Intro</p><div>Price is <span id='cost'>$42</span> monthly</div></main>"
	out, err := extractContent(t.Context(), []byte(body), "text/html", "https://example.org#cost", "text")
	require.NoError(t, err)
	require.Equal(t, "Intro\nPrice is $42 monthly", out.Content)
	body = "<main><p>Intro</p><section><h2>Plan</h2><p id='cost'>$42 monthly</p></section></main>"
	out, err = extractContent(t.Context(), []byte(body), "text/html", "https://example.org#cost", "text")
	require.NoError(t, err)
	require.Equal(t, "Intro\nPlan\n$42 monthly", out.Content)
	body = "<main><section><dl><dt>First</dt><dd>A</dd><dt id='cost'>Cost</dt><dd>$42</dd></dl></section></main>"
	out, err = extractContent(t.Context(), []byte(body), "text/html", "https://example.org#cost", "text")
	require.NoError(t, err)
	require.Equal(t, "First\nA\nCost\n$42", out.Content)
}

type pausedDownload struct {
	ready chan<- struct{}
	done  <-chan struct{}
}

func (r pausedDownload) Read([]byte) (int, error) {
	r.ready <- struct{}{}
	<-r.done
	return 0, context.Canceled
}

func TestSlowDownloadsLeaveCapacity(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		count        int
	}{
		{"pages", "<main>slow", 3},
		{"PDFs", "%PDF-1.7", maxBufferedPDFs - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := devFetcher()
			ready := make(chan struct{}, tc.count)
			var wg sync.WaitGroup
			defer wg.Wait()
			f.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var body io.Reader = strings.NewReader("available")
				switch req.URL.Path {
				case "/slow":
					body = io.MultiReader(strings.NewReader(tc.prefix), pausedDownload{ready: ready, done: req.Context().Done()})
				case "/pdf":
					body = io.MultiReader(strings.NewReader("%PDF-1.7"), iotest.ErrReader(io.ErrClosedPipe))
				}
				return &http.Response{Request: req, StatusCode: http.StatusOK,
					ContentLength: -1, Body: io.NopCloser(body)}, nil
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			for range tc.count {
				wg.Go(func() { _, _ = f.Fetch(ctx, FetchRequest{URL: "https://slow.example/slow"}) })
			}
			for range tc.count {
				select {
				case <-ready:
				case <-time.After(3 * time.Second):
					t.Fatal("downloads did not start")
				}
			}
			short, stop := context.WithTimeout(t.Context(), time.Second)
			defer stop()
			page, err := f.Fetch(short, FetchRequest{URL: "https://example.org/page"})
			require.NoError(t, err)
			require.Equal(t, "available", page.Content)
			var o Observation
			_, err = f.Fetch(WithObservation(short, &o), FetchRequest{URL: "https://example.org/pdf"})
			require.ErrorContains(t, err, ErrorCodeFetchFailed)
			require.Equal(t, "download", o.Stage)
			require.EqualValues(t, len("%PDF-1.7"), o.Bytes)
		})
	}
}

func TestFetchObservationCancellationDuringRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := devFetcher()
	f.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		cancel()
		return &http.Response{Request: req, Body: http.NoBody, StatusCode: http.StatusServiceUnavailable}, nil
	})
	var o Observation
	_, err := f.Fetch(WithObservation(ctx, &o), FetchRequest{URL: "https://example.org"})
	require.ErrorContains(t, err, ErrorCodeFetchCanceled)
	require.Equal(t, 1, o.Attempts)
	require.Equal(t, ErrorCodeFetchCanceled, o.Reason)
	require.Equal(t, "backoff", o.Stage)
	require.Equal(t, http.StatusServiceUnavailable, o.RetryStatus)
	require.Equal(t, ErrorCodeFetchFailed, o.RetryReason)
	require.Zero(t, o.Status)
}

func TestFetchObservationMeasuresReturnedContent(t *testing.T) {
	f := devFetcher()
	for _, n := range []int{1, 20000} {
		body := "<main>" + strings.Repeat("x", n) + "</main><script>" + strings.Repeat("x", 20000-n) + "</script>"
		f.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{Request: r, StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/html"}},
				Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		var o Observation
		_, err := f.Fetch(WithObservation(t.Context(), &o), FetchRequest{URL: "https://example.org"})
		require.NoError(t, err)
		require.EqualValues(t, len(body), o.Bytes)
		require.Equal(t, n, o.ExtractedBytes)
	}
}

func TestHTMLRecoveryChoosesSubstantiveContent(t *testing.T) {
	for _, tc := range []struct {
		name, body, want, omit string
	}{
		{"role main", "<main hidden>Out of stock</main><div role='main'>Available</div>", "Available", "Out of stock"},
		{"visible div", "<main hidden>Out of stock</main><div>In stock for $40</div>", "$40", "Out of stock"},
		{"visible list", "<main hidden>Expired</main><ul><li>Today $20</li></ul>", "Today $20", "Expired"},
		{"hidden price", "<main hidden>Old $10</main><div><p>Now $20</p></div>", "Now $20", "$10"},
		{"hidden price with noscript",
			"<main hidden>Unavailable</main><noscript>Today $20</noscript>", "Today $20", "Unavailable"},
		{"hidden article with footer",
			"<main hidden>Article" + strings.Repeat(" body", 200) + "</main><p>Copyright</p>", "Article", "Copyright"},
		{"hidden article with menu", "<div>Menu</div><div hidden><main>Article</main></div>", "Article", "Menu"},
		{"body with login", "<body role='main'><main hidden>Article</main><a href='/'>Login</a></body>", "Article", "Login"},
		{"visible article", "<main hidden>Old</main><article>New</article>", "New", "Old"},
		{"hidden parent", "<div hidden><main>Old</main></div><main>New</main>", "New", "Old"},
		{"hidden alone", "<main></main><div hidden><main>Article</main></div>", "Article", ""},
		{"competing prices", "<main hidden>$15</main><main>Loading...</main><noscript>$25</noscript>", "$25", "$15"},
		{"notice", "<main>42</main><noscript>Please enable JavaScript.</noscript><footer>More</footer>", "42", "More"},
		{"mixed", "<main>Loading...</main><noscript>Please enable JavaScript. Tickets $15.</noscript>", "$15", "Loading"},
		{"body", "<main>Loading...</main><article>Price $30</article>", "$30", "Loading"},
		{"boundaries", "<p>First</p>Second<div>Third</div>Fourth", "First\nSecond\nThird\nFourth", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := extractContent(t.Context(), []byte(tc.body), "text/html", "https://example.org", "text")
			require.NoError(t, err)
			require.Contains(t, out.Content, tc.want)
			if tc.omit != "" {
				require.NotContains(t, out.Content, tc.omit)
			}
		})
	}
	for _, notice := range []string{"Verify you are human", "Please enable JavaScript to continue."} {
		html := "<main hidden>Expired</main><main>Loading...</main><noscript>" + notice + "</noscript>"
		_, err := extractContent(t.Context(), []byte(html), "text/html", "https://example.org", "markdown")
		require.Error(t, err)
	}
}

func TestFetchLogoAndImageLinks(t *testing.T) {
	const link = "<a href='/manual.pdf'><picture><img src='/cover.png' alt='Read the manual'></picture></a>"
	for _, src := range []string{
		"<main>" + link + "</main>",
		"<main><header>" + link + "</header></main>",
		"<main>Loading...</main><noscript>" + link + "</noscript>",
	} {
		out, err := extractContent(t.Context(), []byte(src), "text/html", "https://example.org", "markdown")
		require.NoError(t, err)
		require.Contains(t, out.Content, "https://example.org/manual.pdf")
	}
	for _, tag := range []string{"nav", "footer", "header", "aside"} {
		src := "<script>app()</script><" + tag + ">" + link + "</" + tag + "><nav>Products</nav>"
		_, err := extractContent(t.Context(), []byte(src), "text/html", "https://example.org", "markdown")
		require.ErrorContains(t, err, ErrorCodeFetchEmpty)
	}
	const notice = "For full functionality of this site it is necessary to enable JavaScript."
	_, err := extractContent(t.Context(), []byte("<noscript>"+notice+"</noscript>"), "text/html", "", "markdown")
	require.ErrorContains(t, err, ErrorCodeFetchEmpty)
	out, err := extractContent(t.Context(), []byte("<main>"+notice+" Annual fee $25.</main>"), "text/html", "", "markdown")
	require.NoError(t, err)
	require.Contains(t, out.Content, "$25")
}

func TestHTMLMeaningfulMarkup(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{"<main><a href='/manual.pdf'><img src='/cover.png' alt='Manual'></a></main>", "https://example.org/manual.pdf"},
		{"<main><pre><code>Loading...</code></pre></main>", "Loading..."},
		{"<main>Loading...</main><noscript><h2>Loading</h2><p>Use the import method.</p></noscript>", "## Loading"},
		{"<header><main><a href='/'><img src='/logo' alt='Company'></a></main></header><article>Story</article>", "Story"},
	} {
		out, err := extractContent(t.Context(), []byte(tc.src), "text/html", "https://example.org", "markdown")
		require.NoError(t, err)
		require.Contains(t, out.Content, tc.want)
	}
	for _, src := range []string{
		"<SCRIPT>app()</SCRIPT><nav>Menu</nav>",
		"<main>Loading...</main><noscript>You must enable JavaScript to run this app.</noscript>",
	} {
		_, err := extractContent(t.Context(), []byte(src), "text/html", "", "markdown")
		require.ErrorContains(t, err, ErrorCodeFetchEmpty)
	}
}

func TestTableGridPreservesColumnIdentity(t *testing.T) {
	html := `<table>
	<thead><tr><th rowspan="2">Item</th><th colspan="2">Annual</th><th rowspan="2">Total</th></tr>
	<tr><th>2023</th><th>2024</th></tr></thead>
	<tbody><tr><th scope="row">Pro</th><td>5</td><td>10</td><td>15</td></tr>
	<tr><td colspan="2">Left</td><td colspan="2">Right</td></tr></tbody></table>`
	out, err := extractContent(t.Context(), []byte(html), "text/html", "https://example.org", "markdown")
	require.NoError(t, err)
	require.Contains(t, out.Content, "|  | 2023 | 2024 |  |")
	require.Contains(t, out.Content, "| Pro | 5 | 10 | 15 |")
	require.Contains(t, out.Content, "spans 2 rows")
	plain, err := extractContent(t.Context(), []byte(html), "text/html", "https://example.org", "text")
	require.NoError(t, err)
	require.Contains(t, plain.Content, "\n\t2023\t2024\t\nPro\t5\t10\t15\n"+
		"Left [spans 2 columns]\t\tRight [spans 2 columns]")
}

func TestTableRowHeadersAndFormatting(t *testing.T) {
	src := `<table><tr><td><p>Pro</p><ul><li>SSO</li><li>Audit</li></ul></td><td>10</td></tr>
	<tr><th scope="row">Total</th><td>20</td></tr>
	<tr><td><code>a | b</code></td><td>$20</td></tr>
	<tr><td><a href="/p" title="a | b">Link</a></td><td>$30</td></tr></table>`
	out, err := extractContent(t.Context(), []byte(src), "text/html", "https://example.org", "markdown")
	require.NoError(t, err)
	require.Contains(t, out.Content, "| Pro; SSO; Audit | 10 |\n| Total | 20 |")
	require.Equal(t, 2, strings.Count(out.Content, `a \| b`))
	plain, err := extractContent(t.Context(), []byte(src), "text/html", "https://example.org", "text")
	require.NoError(t, err)
	require.Contains(t, plain.Content, "a | b\t$20")
	src = "<table><tr><td><pre><code>a | b\nx | y</code></pre></td><td>42</td></tr></table>"
	out, err = extractContent(t.Context(), []byte(src), "text/html", "https://example.org", "markdown")
	require.NoError(t, err)
	require.Contains(t, out.Content, "a | b\nx | y")
	require.Contains(t, out.Content, "Cell 2: 42")
}

func TestPDFSignatureDoesNotWaitForTheBody(t *testing.T) {
	for _, prefix := range []string{"%PDF-", "\xef\xbb\xbf  \n%PDF-"} {
		reader := io.MultiReader(strings.NewReader(prefix), iotest.ErrReader(io.ErrUnexpectedEOF))
		pdf, err := sniffPDF(bufio.NewReader(reader))
		require.NoError(t, err)
		require.True(t, pdf)
	}
}

func TestPendingPDFsLeaveNetworkCapacity(t *testing.T) {
	f := devFetcher()
	require.NoError(t, f.pdf.Acquire(t.Context(), 1))
	defer f.pdf.Release(1)
	f.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := "%PDF-1.7"
		if req.URL.Path == "/page" {
			body = "available"
		}
		return &http.Response{Request: req, Body: io.NopCloser(strings.NewReader(body)), StatusCode: http.StatusOK}, nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	var pending sync.WaitGroup
	defer func() { cancel(); pending.Wait() }()
	file := FetchRequest{URL: "https://example.org/pdf"}
	for range maxPendingPDFs {
		pending.Go(func() {
			_, err := f.Fetch(ctx, file)
			if pe, ok := AsProviderError(err); !ok || pe.Code != ErrorCodeFetchCanceled {
				t.Errorf("unexpected PDF result: %v", err)
			}
		})
	}
	require.Eventually(t, func() bool {
		if !f.pendingPDFs.TryAcquire(1) {
			return true
		}
		f.pendingPDFs.Release(1)
		return false
	}, 3*time.Second, time.Millisecond)
	short, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	page, err := f.Fetch(short, FetchRequest{URL: "https://example.org/page"})
	require.NoError(t, err)
	require.Equal(t, "available", page.Content)
	_, err = f.Fetch(short, file)
	pe, ok := AsProviderError(err)
	require.True(t, ok)
	require.True(t, pe.Retryable)
	require.Equal(t, ErrorCodePDFBusy, pe.Code)
	cancel()
	pending.Wait()
	require.True(t, f.pendingPDFs.TryAcquire(maxPendingPDFs))
	f.pendingPDFs.Release(maxPendingPDFs)
	require.True(t, f.pdfBodies.TryAcquire(maxBufferedPDFs))
	f.pdfBodies.Release(maxBufferedPDFs)
}

func TestAnchorKeepsDocumentAndLinkOrder(t *testing.T) {
	for _, id := range []string{"item—name", "item%E2%80%94name"} {
		body := []byte("<main><a href=''>Source</a><p>" + strings.Repeat("é", 7000) +
			"</p><h2>Pricing</h2><p>Basic $10</p><h2 id='" + id + "'>Pricing</h2>" +
			"<p>Annual subscription with all features costs $50.</p></main>")
		const url = "https://example.org/page"
		base, err := extractContent(t.Context(), body, "text/html; charset=utf-8", url, "markdown")
		require.NoError(t, err)
		doc, err := extractContent(t.Context(), body, "text/html; charset=utf-8", url+"#item%E2%80%94name", "markdown")
		require.NoError(t, err)
		require.Equal(t, base.Content, doc.Content)
		require.Positive(t, doc.PreviewStart)
		preview := doc.Content[doc.PreviewStart:]
		require.Contains(t, preview, "Pricing")
		require.Contains(t, preview, "$50")
		require.NotContains(t, preview, "$10")
	}
}

func TestAnchorLinksRequireHref(t *testing.T) {
	body := []byte("<main>Rating <a name='section'>S</a>ection: $<a>20</a>.00. " +
		"<a href=''>Home</a> <a href='/more'>More</a></main>")
	out, err := extractContent(t.Context(), body, "text/html", "https://example.org/page", "markdown")
	require.NoError(t, err)
	require.Equal(t, "Rating Section: $20.00. [Home](https://example.org/page) [More](https://example.org/more)",
		out.Content)
}

func TestUnlinkedButtonAndMenuLabels(t *testing.T) {
	body := []byte("<main><p><a role='button'>Yes</a><a role='button'>No</a></p>" +
		"<menu><a>Fresh</a><a>New</a></menu><p><a href='/buy' role='button'>Buy</a></p>" +
		"<p><a onclick='details()'>$20</a><a onclick='details()'>.50</a></p></main>")
	for _, format := range []string{"markdown", "text"} {
		out, err := extractContent(t.Context(), body, "text/html", "https://example.org/", format)
		require.NoError(t, err)
		require.Contains(t, out.Content, "Yes No")
		require.Contains(t, out.Content, "Fresh New")
		require.Contains(t, out.Content, "$20.50")
		if format == "markdown" {
			require.Contains(t, out.Content, "[Buy](https://example.org/buy)")
		}
	}
}

func TestAnchorPrecedenceAndScope(t *testing.T) {
	const url = "https://example.org/page#cost"
	body := "<main><p>Intro</p><a name='cost'></a>Old $30</main><section id='cost'>Current $20</section>"
	out, err := extractContent(t.Context(), []byte(body), "text/html", url, "markdown")
	require.NoError(t, err)
	require.Equal(t, "Current $20", out.Content[out.PreviewStart:])
	for _, src := range []string{
		"<nav><a name='cost'></a>Menu</nav><main>Article</main>",
		"<nav><a name='cost'></a>Menu</nav><main><p>Intro</p><a name='cost'></a>Article</main>",
		"<nav id='cost'>Menu</nav><main><p>Intro</p><p id='cost'>Article</p></main>",
	} {
		out, err := extractContent(t.Context(), []byte(src), "text/html", url, "markdown")
		require.NoError(t, err)
		require.Zero(t, out.PreviewStart)
		require.NotContains(t, out.Content, "Menu")
	}
}

func TestAnchorSelection(t *testing.T) {
	const address = "https://example.org/page"
	for _, section := range []string{
		"<h2 id='hit'>2026</h2><p>Annual fee $99</p>",
		"<section id='hit'><nav>Annual fee $99</nav></section><p>Next section</p>",
		"<a id='hit'></a>Annual fee $99",
		"<h2><a name='hit'></a>Annual fee $99</h2>",
		"<p> <a name='hit'></a> </p><h2>Annual fee $99</h2>",
		"<h2 id='hit'><span>1.</span> Pricing</h2><p>Annual fee $99</p>",
		"<a id='hit'></a> \n <h2>Rates</h2><p>Annual fee $99</p>",
		"<table><tr id='hit'><td>001</td><td>Annual fee $99</td></tr></table>",
		"<pre>" + strings.Repeat("&amp;", 1500) + "</pre><p id='hit'>Annual fee $99</p>",
	} {
		body := []byte("<main><h2>Rates</h2><p>Annual fee $99</p><p>" + strings.Repeat("文", 20000) +
			"</p><h2>Other service $22</h2>" + section + "</main>")
		for _, format := range []string{"text", "markdown"} {
			base, err := extractContent(t.Context(), body, "text/html;charset=utf-8", address, format)
			require.NoError(t, err)
			out, err := extractContent(t.Context(), body, "text/html;charset=utf-8", address+"#hit", format)
			require.NoError(t, err)
			require.Equal(t, base.Content, out.Content)
			require.Greater(t, out.PreviewStart, 60000)
			require.Contains(t, out.Content[out.PreviewStart:], "$99")
			require.NotContains(t, out.Content[out.PreviewStart:], "$22")
		}
	}
	body := []byte("<main><h2 id='hit'>Old</h2><p>Intro</p><h2 id='hit'>New</h2></main>")
	out, err := extractContent(t.Context(), body, "text/html", address+"#hit", "markdown")
	require.NoError(t, err)
	require.Zero(t, out.PreviewStart)
}

func TestAnchorDoesNotFollowUnrelatedBlock(t *testing.T) {
	body := []byte("<main><p>Introduction</p><h2 id='hit'>Enterprise pricing</h2>" +
		"<table><tr><td>Plan</td><td>$99</td></tr></table><div>" + strings.Repeat("a", MaxExtractedBytes+1000) +
		"</div><p>Another product costs $22 per year.</p></main>")
	out, err := extractContent(t.Context(), body, "text/html", "https://example.org/#hit", "markdown")
	require.NoError(t, err)
	saved, start := out.boundedContent()
	require.Contains(t, saved[start:start+100], "$99")
	require.NotContains(t, saved, "$22")
}

func TestAnchorPreservesLateEvidenceWithinLimit(t *testing.T) {
	body := "<main><p>" + strings.Repeat("界", MaxExtractedBytes/3+1000) + "</p>" +
		"<h2 id='price'>Enterprise pricing</h2><p>Annual price is $99</p></main>"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()
	res, err := devFetcher().Fetch(t.Context(), FetchRequest{URL: srv.URL + "#price", Format: "text"})
	require.NoError(t, err)
	require.True(t, res.Truncated)
	require.LessOrEqual(t, len(res.Content), MaxExtractedBytes)
	require.True(t, utf8.ValidString(res.Content))
	require.Positive(t, res.PreviewStart)
	require.Contains(t, res.Content[res.PreviewStart:], "Annual price is $99")
}

func TestFetchAnchorOnSelectedRoot(t *testing.T) {
	src := []byte("<header>Unrelated</header><main id='content'><nav>Previous plan $22</nav>" +
		"<h1>Current plan $99</h1><p>" + strings.Repeat("A", 75000) + "</p></main><footer>More</footer>")
	base, err := extractContent(t.Context(), src, "text/html", "https://example.org", "markdown")
	require.NoError(t, err)
	out, err := extractContent(t.Context(), src, "text/html", "https://example.org/#content", "markdown")
	require.NoError(t, err)
	require.Equal(t, base.Content, out.Content)
	require.Zero(t, out.PreviewStart)
	require.Empty(t, out.RecoveryMethod)
}

func TestAnchorInHiddenMain(t *testing.T) {
	body := []byte("<main hidden><p id='q2'>Q2 $20</p></main><main>Q1 $10</main><noscript>Q1</noscript>")
	for _, format := range []string{"markdown", "text"} {
		base, err := extractContent(t.Context(), body, "text/html", "https://example.org/", format)
		require.NoError(t, err)
		require.Equal(t, "Q1 $10", base.Content)
		section, err := extractContent(t.Context(), body, "text/html", "https://example.org/#q2", format)
		require.NoError(t, err)
		require.Equal(t, "Q2 $20", section.Content)
	}
}

func TestSectionAnchorPrefersContentToNestedNavigation(t *testing.T) {
	for _, src := range []string{"<h2>Current $99</h2>", "<p>$99.00</p>"} {
		body := []byte("<main><p>Intro</p><section id='plans'><nav>Old $22</nav>" + src +
			"<p>" + strings.Repeat("a", MaxExtractedBytes+1000) + "</p></section></main>")
		out, err := extractContent(t.Context(), body, "text/html", "https://example.org/#plans", "markdown")
		require.NoError(t, err)
		saved, start := out.boundedContent()
		require.Contains(t, saved[start:start+100], "$99")
		require.NotContains(t, saved, "$22")
	}
}
