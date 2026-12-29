package webaccess

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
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
	"testing/synctest"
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
			id := strings.Repeat("x", i+1)
			result, err := f.Fetch(t.Context(), FetchRequest{URL: server.URL + "/start?id=" + id})
			if err != nil || result.Content != id {
				t.Errorf("wrong per-fetch cookie: %q, %v", result.Content, err)
			}
			if stats := result.Observation; stats.Attempts != 1 || stats.Bytes != int64(len(id)) {
				t.Errorf("wrong per-fetch observation for %q: %+v", id, stats)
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
	result, err := f.Fetch(ctx, FetchRequest{URL: srv.URL})
	o := result.Observation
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
	require.Zero(t, retryAfter("18446744073709551616s", now))
	require.Equal(t, maxRetryAfter, retryAfter("86401", now))
	require.Equal(t, maxRetryAfter, retryAfter("18446744073709551616", now))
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
		"<tr><td><a href='/plan' title='A\\|B'>Plus</a></td><td>$30</td></tr>" +
		"<tr><td>Team</td><td></td></tr></table>"
	out, err := extractContent(t.Context(), []byte(src), "text/html", "https://example.org", "text")
	require.NoError(t, err)
	require.Equal(t, "\tPrice\nPro\t$42; 20% off\n\t$24\nPlus\t$30\nTeam\t", out.Content)
	out, err = extractContent(t.Context(), []byte(src), "text/html", "https://example.org", "markdown")
	require.NoError(t, err)
	require.Contains(t, out.Content, "| Pro | $42; 20% off |")
	require.Contains(t, out.Content, "![A\\|B](https://example.org/plan) | $24 |")
	require.Contains(t, out.Content, `[Plus](https://example.org/plan "A\\\|B") | $30 |`)
}

func TestStruckOutPrices(t *testing.T) {
	src := "<main><s><span><del>20</del></span></s><ins>15</ins>" +
		"<table><tr><th>Rate</th></tr><tr><td><strike><p>$20</p></strike>$15</td></tr></table></main>"
	for _, format := range []string{"text", "markdown"} {
		out, err := extractContent(t.Context(), []byte(src), "text/html", "", format)
		require.NoError(t, err)
		require.Contains(t, out.Content, "(struck out: 20) 15")
		require.Contains(t, out.Content, "(struck out: $20); $15")
		require.Equal(t, 2, strings.Count(out.Content, "struck out"))
	}
}

func TestTableCodePipes(t *testing.T) {
	for _, tag := range []string{"kbd", "samp", "var", "tt", "code"} {
		src := "<table><tr><th>Pattern</th><th>Cost</th></tr><tr><td><" + tag +
			"><code>a|b</code></" + tag + "></td><td>$15</td></tr></table>"
		out, err := extractContent(t.Context(), []byte(src), "text/html", "", "markdown")
		require.NoError(t, err)
		require.Contains(t, out.Content, "`a\\|b` | $15 |")
		src = strings.Replace(src, "a|b", "a<span>\\</span>|b", 1)
		out, err = extractContent(t.Context(), []byte(src), "text/html", "", "markdown")
		require.NoError(t, err)
		require.Contains(t, out.Content, "Cell 1: `a\\|b` Cell 2: $15")
	}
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
		{"text/html; charset=windows-1252", "<main>\xc3\xa9</main>", "é"},
		{"text/html; charset=iso-8859-1", "<main>Café €10</main>", "Café €10"},
		{"text/html; charset=latin1", "<main>東京</main>", "東京"},
		{"text/plain; charset=latin1; charset=cp1252", "\xc3\xa9", "é"},
		{"text/csv; charset=windows-1252", "Café,€10", "Café,€10"},
		{"text/csv; charset=windows-1252", "Caf\xe9,\x8010", "Café,€10"},
		{"text/plain; charset=iso-8859-1", "Caf\xe9", "Café"},
		{"text/csv; charset=us-ascii", "city,price\n東京,€10", "city,price\n東京,€10"},
		{"application/ld+json; charset=sjis", `{"city":"東京"}`, `{"city":"東京"}`},
		{"application/json; charset=iso-2022-jp", "\"\x1b$BEl5~\x1b(B\"", `"東京"`},
		{"text/html", "<meta charset='windows-1252'><main>\xc3\xa9</main>", "é"},
		{"text/csv", "name,price\nCaf\xe9,\x8010", "name,price\nCafé,€10"},
		{"text/plain", "Caf\xe9", "Café"},
		{"text/plain; charset=binary", "Café", "Café"},
		{"text/plain; charset=binary", "Caf\xe9", "Café"},
		{"application/json; charset=unknown", "{\"price\":5}", "{\"price\":5}"},
		{"text/html,", "<main>Price $20</main>", "Price $20"},
		{"text/html; x=\"a,\\\"b,c\"; charset=sjis,,text/html;charset=sjis,", "<main>\x93\x8c\x8b\x9e</main>", "東京"},
		{"text/markdown", "## 東京, Caf\xe9 €20", "## 東京, Café €20"},
		{"text/html, text/html; charset=utf-8", "<main>Price $20</main>", "Price $20"},
		{"text/html; charset=sjis, text/html; charset=utf-8", "<main>東京</main>", "東京"},
		{"text/plain; charset=sjis, text/plain; charset=shift_jis", "\x93\x8c\x8b\x9e", "東京"},
		{"text/plain; charset=Shift_JIS; charset=shift_jis", "\x93\x8c\x8b\x9e", "東京"},
		{"text/html; charset=sjis; charset=\"shift_jis\"", "<main>\x93\x8c\x8b\x9e</main>", "東京"},
		{"text/html; charset=sjis; x=\"a; charset=gbk\"; lang", "<main>\x93\x8c\x8b\x9e</main>", "東京"},
		{"text/html; charset=sjis; charset=utf-8", "<main>東京</main>", "東京"},
		{"text/html; charset=ascii; charset=utf-8", "<main>Price $20</main>", "Price $20"},
	} {
		got, err := extractContent(t.Context(), []byte(tc.body), tc.kind, "https://example.org", "text")
		require.NoError(t, err)
		require.Equal(t, tc.want, got.Content)
	}
	for _, ct := range []string{"application/json", "application/json;charset=UTF8", "application/ld+json",
		"application/octet-stream", "text/xml", "application/json; charset=unknown"} {
		_, err := extractContent(t.Context(), []byte("Caf\xe9"), ct, "", "text")
		require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	}
	for _, kind := range []string{"text/plain; charset=binary", "text/html; charset=unknown"} {
		_, err := extractContent(t.Context(), []byte("PK\x03\x04\x01\x03"), kind, "", "text")
		require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	}
	_, err := extractContent(t.Context(), []byte("PK\x03\x04"), "application/zip; name=private.zip", "", "text")
	require.ErrorContains(t, err, "application/zip")
	require.NotContains(t, err.Error(), "private")
}

func TestFetchXMLDeclaration(t *testing.T) {
	const decl = `<?xml version="1.0" encoding = 'windows-1252'?>`
	utf16, err := unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM).NewEncoder().String(
		`<?xml version="1.0" encoding="utf-16be"?><price>€10</price>`)
	require.NoError(t, err)
	for _, tc := range []struct{ kind, body string }{
		{"application/rss+xml", decl + "<price>\x8010</price>"},
		{"application/rss+xml; charset=iso-8859-1", "<price>€10</price>"},
		{"text/xml", `<?xml version="1.0" encoding="utf-16"?><price>€10</price>`},
		{"application/octet-stream", `<?xml version="1.0" encoding="utf-16"?><price>€10</price>`},
		{"text/plain; charset=utf-8", decl + "<price>\x8010</price>"},
		{"text/plain", `<?xml version="1.0"?>` + "<price>\x8010</price>"},
		{"text/xml; charset=utf-8", decl + "<price>€10</price>"},
		{"application/xml; charset=sjis", "\ufeff" + decl + "<price>€10</price>"},
		{"application/xml", utf16},
		{"application/octet-stream", "\xfe\xff" + utf16},
		{"text/plain", decl + "<price>\x8010</price>"},
		{"application/octet-stream", decl + "<price>\x8010</price>"},
		{"", decl + "<price>\x8010</price>"},
	} {
		got, err := extractContent(t.Context(), []byte(tc.body), tc.kind, "", "text")
		require.NoError(t, err)
		var price string
		require.NoError(t, xml.Unmarshal([]byte(got.Content), &price))
		require.Equal(t, "€10", price)
	}
	for _, kind := range []string{"application/xhtml+xml", "application/octet-stream"} {
		html := decl + "<html><main>\x8010</main></html>"
		got, err := extractContent(t.Context(), []byte(html), kind, "", "markdown")
		require.NoError(t, err)
		require.Equal(t, "€10", got.Content)
	}
	for _, body := range []string{
		`<?xml-stylesheet encoding="windows-1252"?>` + "<a>\xe9</a>",
		`<?xml version="1.0" encoding="utf-16"?>` + "<a>\xff</a>",
		decl + "<a>" + strings.Repeat("a", 512) + "\x03\x04\xff</a>",
	} {
		_, err := extractContent(t.Context(), []byte(body), "application/octet-stream", "", "text")
		require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	}
}

func TestXMLLegacyBytesThatAreValidUTF8(t *testing.T) {
	for _, tc := range []struct{ encoding, raw, want string }{
		{"gbk", "\xc3\xa9", "茅"},
		{"iso-2022-jp", "\x1b$BEl5~\x1b(B", "東京"},
	} {
		body := fmt.Sprintf(`<?xml version="1.0" encoding="%s"?><city>%s</city>`, tc.encoding, tc.raw)
		got, err := extractContent(t.Context(), []byte(body), "application/xml", "", "text")
		require.NoError(t, err)
		var city string
		require.NoError(t, xml.Unmarshal([]byte(got.Content), &city))
		require.Equal(t, tc.want, city)
	}
}

func TestFetchNULRecovery(t *testing.T) {
	prefix := strings.Repeat("a", 512)
	padding := strings.Repeat("\x00", 800_000)
	for _, kind := range []string{"text/plain", ""} {
		got, err := extractContent(t.Context(), []byte(prefix+padding), kind, "", "text")
		require.NoError(t, err)
		require.Equal(t, prefix, got.Content)
		require.False(t, got.Truncated)
	}
	got, err := extractContent(t.Context(), []byte(prefix+"Caf\xe9 12"+padding+"34"), "text/plain", "", "text")
	require.NoError(t, err)
	require.Equal(t, prefix+"Café 12�34", got.Content)
	require.True(t, got.Truncated)
	for kind, body := range map[string]string{
		"text/plain":       "12\x0034",
		"application/json": `{"value":"` + prefix + "12\x0034\"}",
		"text/xml":         "<value>" + prefix + "12\x0034</value>",
	} {
		_, err := extractContent(t.Context(), []byte(body), kind, "", "text")
		require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	}
	_, err = extractContent(t.Context(), []byte("<main>\x00</main>"), "text/html", "", "text")
	require.ErrorContains(t, err, ErrorCodeFetchEmpty)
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
		got, err := extractContent(t.Context(), []byte(data), tc.kind, "https://example.org/"+tc.path, "text")
		require.NoError(t, err)
		require.Equal(t, tc.want, got.Content)
		require.Equal(t, tc.partial, got.Truncated)
		require.Equal(t, "repaired_text", got.RecoveryMethod)
	}
	for _, src := range []string{"\xff\xff\xff", "name,value\nPK\x03\x04\xff", "name,value\nx,\x00"} {
		_, err := extractContent(t.Context(), []byte(src), "application/octet-stream", "https://example.org/file.csv", "text")
		require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	}
	md, err := extractContent(t.Context(), []byte("<!-- note -->\n# Caf\xe9"), "text/markdown", "", "markdown")
	require.NoError(t, err)
	require.Equal(t, "<!-- note -->\n# Café", md.Content)
	require.False(t, md.Truncated)
	prefix := strings.Repeat("a", 512)
	recovered, err := extractContent(t.Context(), []byte(prefix+"Caf\xe9\x08X\x0bY"), "text/plain", "", "text")
	require.NoError(t, err)
	require.Equal(t, prefix+"Café\x08X\x0bY", recovered.Content)
	for _, src := range []string{"PK\x03\x04\xff", "<!-- note -->" + strings.Repeat(" ", 512) + "\x03\x04\xff"} {
		_, err := extractContent(t.Context(), []byte(src), "text/markdown", "", "markdown")
		require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	}
}

func TestFetchDOSText(t *testing.T) {
	for _, body := range []string{"\x1a", " \r\n\x1a\x1a"} {
		_, err := extractContent(t.Context(), []byte(body), "text/plain", "", "text")
		require.ErrorContains(t, err, ErrorCodeFetchEmpty)
	}
	for _, kind := range []string{"text/plain; charset=utf-8", "text/plain; charset=shift_jis"} {
		_, err := extractContent(t.Context(), []byte("\xff\x1a\n"), kind, "", "text")
		require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	}
	for _, prefix := range []string{"", strings.Repeat("x", 512)} {
		body := prefix + "Caf\xe9\r\n\x1aNext section\r\n\x1a"
		got, err := extractContent(t.Context(), []byte(body), "text/plain", "", "text")
		require.NoError(t, err)
		require.Equal(t, prefix+"Café\r\n\x1aNext section\r\n\x1a", got.Content)
		require.False(t, got.Truncated)
	}
	for _, body := range []string{"\x89PNG\r\n\x1a\n", "PK\x03\x04\xff\x1a", "Caf\xe9\x1a\x02"} {
		_, err := extractContent(t.Context(), []byte(body), "text/plain", "", "text")
		require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	}
}

func TestLegacyDecodingLoss(t *testing.T) {
	const gbReplacement = "\x84\x31\xa4\x37"
	const gbOverlap = "\x81" + gbReplacement
	for _, tc := range []struct {
		kind, body, want string
		partial          bool
	}{
		{"text/plain; charset=shift_jis", "price \x82", "price �", true},
		{"text/plain; charset=utf-8", "�", "�", false},
		{"text/plain; charset=utf-8", "�\xff", "��", true},
		{"text/plain; charset=gb18030", gbReplacement + "\x81", "��", true},
		{"text/plain; charset=gb18030", gbOverlap, "亜1�7", true},
		{"text/html; charset=gb18030", "<main>" + gbOverlap + "</main>", "亜1�7", true},
		{"text/html; charset=shift_jis", "<main>price \x82</main>", "price �", true},
		{"text/html", "<meta charset=sjis><main>price \x82</main>", "price �", true},
		{"text/html; charset=sjis", "<main>price 5</main><script>\x82</script>", "price 5", false},
		{"text/html; charset=sjis", "<main>literal &#xfffd;</main>", "literal �", false},
		{"text/plain; charset=gb18030", "\x80" + gbReplacement, "€�", false},
		{"text/plain; charset=gb18030", "\x80" + gbReplacement + "\x81", "€��", true},
	} {
		got, err := extractContent(t.Context(), []byte(tc.body), tc.kind, "", "markdown")
		require.NoError(t, err)
		require.Equal(t, tc.want, got.Content)
		require.Equal(t, tc.partial, got.Truncated, "%s %q", tc.kind, tc.body)
	}
	for kind, body := range map[string]string{
		"text/plain; charset=utf-8":         "\xff \xff\n",
		"text/plain; charset=shift_jis":     "\x82",
		"text/plain; charset=utf-16le":      "\x00\xd8",
		"text/xml; charset=sjis":            "<price>\x82</price>",
		"application/json; charset=sjis":    "{\"price\":\"\x82\"}",
		"text/xml; charset=gb18030":         "<a>" + gbOverlap + "</a>",
		"application/json; charset=gb18030": "{\"a\":\"" + gbOverlap + "\"}",
		"text/plain; charset=iso-2022-kr":   "Plan costs $20",
		"text/html; charset=hz-gb-2312":     "<main>Plan costs $20</main>",
	} {
		_, err := extractContent(t.Context(), []byte(body), kind, "", "text")
		require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	}
}

func TestHTMLRepairTelemetry(t *testing.T) {
	for _, tc := range []struct {
		kind, want, recovery string
		partial              bool
	}{
		{"text/html", "Café", "repaired_text", false},
		{"text/html; charset=utf-8", "Caf�", "repaired_text", true},
		{"text/html; charset=windows-1252", "Café", "", false},
	} {
		got, err := extractContent(t.Context(), []byte("<main>Caf\xe9</main>"), tc.kind, "", "text")
		require.NoError(t, err)
		require.Equal(t, tc.want, got.Content)
		require.Equal(t, tc.recovery, got.RecoveryMethod)
		require.Equal(t, tc.partial, got.Truncated)
	}
}

func TestUTF8HTMLRecovery(t *testing.T) {
	for _, format := range []string{"text", "markdown"} {
		literal := []byte("<main>�</main><script>\xff</script>")
		visible, err := extractContent(t.Context(), literal, "text/html; charset=utf-8", "", format)
		require.NoError(t, err)
		require.Equal(t, "�", visible.Content)

		for _, tc := range []struct {
			html, want string
			partial    bool
		}{
			{"<main>Caf\xe9 €10</main>", "Caf� €10", true},
			{"<main>Caf� €10</main>", "Caf� €10", false},
			{"<title>Caf\xe9</title><main>€10</main>", "€10", true},
			{"<main>€10</main><script>var x='\xff'</script>", "€10", false},
			{"<main>12\x00\x0034</main>", "12�34", true},
			{"<main>€10</main><script>\x00</script>", "€10", false},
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
	const japanese = "text/html; charset=shift_jis; note=\"a,b\""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sjis" {
			w.Header().Add("Content-Type", japanese)
			w.Header().Add("Content-Type", "text/html; charset=sjis")
			_, _ = io.WriteString(w, "<main>\x93\x8c\x8b\x9e</main>")
			return
		}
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
	got, err = f.Fetch(t.Context(), FetchRequest{URL: server.URL + "/sjis"})
	require.NoError(t, err)
	require.Equal(t, "東京", got.Content)
	require.Equal(t, japanese+", text/html; charset=sjis", got.ContentType)
	result, err := f.Fetch(t.Context(), FetchRequest{URL: server.URL + "/conflict"})
	o := result.Observation
	require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	require.Equal(t, "extract", o.Stage)
}

func TestFetchSniffing(t *testing.T) {
	_, err := extractContent(t.Context(), []byte("PK\x03\x04"),
		"application/octet-stream; charset=utf-16", "https://example.org/file", "text")
	require.ErrorContains(t, err, ErrorCodeFetchUnsupported)
	for _, data := range []string{
		"plain text", "<html><body><p>plain text</p></body></html>",
		strings.Repeat(" ", sniffBytes) + "<html><script>hidden()</script><main>plain text</main></html>",
	} {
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

func TestQueuedHTMLReleasesNetworkSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := devFetcher()
		require.NoError(t, f.parsers.Acquire(t.Context(), 2))
		defer f.parsers.Release(2)
		plain := strings.Repeat("x", sniffBytes-1) + "\nmore"
		var starts atomic.Int32
		f.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			starts.Add(1)
			kind, body := "text/html", "<html><main>queued</main></html>"
			switch req.URL.Path {
			case "/plain":
				kind, body = "text/plain", "available"
			case "/generic":
				kind = "application/octet-stream"
			case "/untyped":
				kind, body = "", plain
			case "/utf16":
				kind, body = "application/octet-stream", "\xff\xfeO\x00K\x00"
			}
			return &http.Response{Request: req, StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {kind}},
				Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var wg sync.WaitGroup
		for i := range maxInFlight - 1 {
			wg.Go(func() {
				path := []string{"/html", "/generic"}[i%2]
				_, err := f.Fetch(ctx, FetchRequest{URL: "https://example.org" + path})
				if pe, ok := AsProviderError(err); !ok || pe.Code != ErrorCodeFetchCanceled {
					t.Errorf("unexpected fetch result: %v", err)
				}
			})
		}
		synctest.Wait()
		require.EqualValues(t, maxInFlight-1, starts.Load())
		require.True(t, f.network.TryAcquire(maxDownloads))
		f.network.Release(maxDownloads)
		page, err := f.Fetch(t.Context(), FetchRequest{URL: "https://example.org/plain", TimeoutSeconds: 1})
		require.NoError(t, err)
		require.Equal(t, "available", page.Content)
		page, err = f.Fetch(t.Context(), FetchRequest{URL: "https://example.org/untyped", TimeoutSeconds: 1})
		require.NoError(t, err)
		require.Equal(t, plain, page.Content)
		page, err = f.Fetch(t.Context(), FetchRequest{URL: "https://example.org/utf16", TimeoutSeconds: 1})
		require.NoError(t, err)
		require.Equal(t, "OK", page.Content)
		require.True(t, f.inFlight.TryAcquire(1))
		before := starts.Load()
		blocked, err := f.Fetch(t.Context(), FetchRequest{URL: "https://example.org/plain", TimeoutSeconds: 1})
		require.ErrorContains(t, err, ErrorCodeFetchTimeout)
		require.Equal(t, "queue", blocked.Observation.Stage)
		require.Equal(t, before, starts.Load())
		f.inFlight.Release(1)
		cancel()
		wg.Wait()
		require.True(t, f.inFlight.TryAcquire(maxInFlight))
		f.inFlight.Release(maxInFlight)
	})
}

func TestFetchBursts(t *testing.T) {
	for _, count := range []int{maxDownloads, 2 * maxInFlight} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			body := "<main>" + strings.Repeat("<p>An ordinary paragraph with a date and a $10 price.</p>", 300) + "</main>"
			var active, hits atomic.Int32
			gate := make(chan struct{})
			f := devFetcher()
			f.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if active.Add(1) > maxDownloads {
					t.Error("exceeded network concurrency limit")
				}
				defer active.Add(-1)
				if hits.Add(1) == maxDownloads {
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
	out, err := f.Fetch(t.Context(), FetchRequest{URL: server.URL})
	o := out.Observation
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

	o = Observation{Stage: "extract"}
	pe, ok = AsProviderError(pdfError(t.Context(), webpdf.ErrProcessingLimit, &o))
	require.True(t, ok)
	require.Equal(t, ErrorCodeFetchUnsupported, pe.Code)
	require.False(t, pe.Retryable)
	require.Equal(t, "extract", o.Stage)
	require.Equal(t, "pdf_processing_limit", o.Reason)

	o = Observation{Stage: "extract"}
	require.ErrorContains(t, pdfError(t.Context(), webpdf.ErrTerminated, &o), ErrorCodeFetchFailed)
	require.Equal(t, "extract", o.Stage)
	require.Equal(t, "pdf_terminated", o.Reason)

	o = Observation{Stage: "extract"}
	require.ErrorContains(t, pdfError(t.Context(), webpdf.ErrMemoryLimit, &o), ErrorCodeFetchFailed)
	require.Equal(t, "extract", o.Stage)
	require.Equal(t, "pdf_memory_limit", o.Reason)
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
		if r.URL.Path == "/broken" {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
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
	out, err = f.Fetch(t.Context(), FetchRequest{URL: origin.URL + "/broken"})
	require.ErrorContains(t, err, ErrorCodeFetchFailed)
	require.EqualValues(t, len("incomplete"), out.Observation.Bytes)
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
	result, err := devFetcher().Fetch(t.Context(), FetchRequest{URL: origin.URL})
	o := result.Observation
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
			result, err := f.Fetch(short, FetchRequest{URL: "https://example.org/pdf"})
			o := result.Observation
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
	result, err := f.Fetch(ctx, FetchRequest{URL: "https://example.org"})
	o := result.Observation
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
		result, err := f.Fetch(t.Context(), FetchRequest{URL: "https://example.org"})
		o := result.Observation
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
