package webaccess

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/table"
	"github.com/omnara-ai/omnara/internal/textutil"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/net/html/charset"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/htmlindex"
)

type extractedContent struct {
	Title          string
	Content        string
	PreviewStart   int
	RecoveryMethod string
	Truncated      bool
}

func cutUnquoted(header string, sep byte) (string, string) {
	quoted := false
	for i := 0; i < len(header); i++ {
		switch header[i] {
		case '\\':
			if quoted {
				i++
			}
		case '"':
			quoted = !quoted
		case sep:
			if !quoted {
				return header[:i], header[i+1:]
			}
		}
	}
	return header, ""
}

func parseContentType(headers []string) (string, string, error) {
	var common, label string
	var conflictingCharset bool
	addCharset := func(cs string) {
		cs = strings.ToLower(strings.TrimSpace(cs))
		if cs == "" {
			return
		}
		_, canonical := charset.Lookup(cs)
		current := cmp.Or(canonical, cs)
		conflictingCharset = conflictingCharset || label != "" && label != current
		label = current
	}
	for _, header := range headers {
		for header != "" {
			var part string
			part, header = cutUnquoted(header, ',')
			if strings.TrimSpace(part) == "" {
				continue
			}
			kind, params, err := mime.ParseMediaType(part)
			if err == nil {
				addCharset(params["charset"])
			} else {
				base, rest, _ := strings.Cut(part, ";")
				kind, _, err = mime.ParseMediaType(base)
				for rest != "" {
					var param string
					param, rest = cutUnquoted(rest, ';')
					if _, attrs, parseErr := mime.ParseMediaType("text/plain;" + param); parseErr == nil {
						addCharset(attrs["charset"])
					}
				}
			}
			if err != nil || !strings.Contains(kind, "/") || common != "" && common != kind {
				return "", "", unsupportedContent("")
			}
			common = kind
		}
	}
	if conflictingCharset {
		label = ""
	}
	return common, label, nil
}

const sniffBytes = 512

var (
	xmlDeclaration = regexp.MustCompile(`^<\?xml\s+version\s*=\s*['"]1\.[0-9]+['"]` +
		`(?:\s+encoding\s*=\s*['"]([A-Za-z][a-zA-Z0-9._-]*)['"])?[^?<>]*\?>`)
	nulRun = regexp.MustCompile(`\x00+`)
)

func genericType(mt string) bool {
	return mt == "" || mt == "application/octet-stream" || mt == "binary/octet-stream"
}

func isXML(mt string) bool {
	return mt == "text/xml" || mt == "application/xml" || strings.HasSuffix(mt, "+xml")
}

func isJSON(mt string) bool {
	return mt == "text/json" || mt == "application/json" || strings.HasSuffix(mt, "+json")
}

func xmlCharset(body []byte) string {
	switch {
	case bytes.HasPrefix(body, []byte("<\x00?\x00")):
		return "utf-16le"
	case bytes.HasPrefix(body, []byte("\x00<\x00?")):
		return "utf-16be"
	}
	if match := xmlDeclaration.FindSubmatch(body[:min(len(body), sniffBytes)]); match != nil {
		return string(match[1])
	}
	return ""
}

func (f *Fetcher) extract(
	ctx context.Context, body []byte, mt, label, pageURL, format string, o *Observation,
) (extractedContent, error) {
	o.Stage = "extract"
	var err error
	var lossy bool
	switch {
	case bytes.HasPrefix(body, []byte("\ufeff")):
		body, label = body[3:], "utf-8"
	case bytes.HasPrefix(body, []byte("\xff\xfe")), bytes.HasPrefix(body, []byte("\xfe\xff")):
		_, encodingName, _ := charset.DetermineEncoding(body, "")
		body, lossy, err = decodeText(body[2:], mt, encodingName)
		if err != nil {
			return extractedContent{}, err
		}
		label = "utf-8"
	}
	head := body[:min(len(body), sniffBytes)]
	if (genericType(mt) || mt == "text/plain") && xmlDeclaration.Match(head) && isTextBody(body, false) {
		switch {
		case genericType(mt) && looksLikeHTML(body):
			mt = "application/xhtml+xml"
		case mt == "text/plain" && (label == "" || label == "utf-8") && !utf8.Valid(body):
			if declared := xmlCharset(body); declared != "" {
				mt, label = "text/xml", declared
			}
		default:
			mt = "text/xml"
		}
	}
	if label == "" && isXML(mt) {
		label = xmlCharset(body)
	}
	_, name := charset.Lookup(label)
	switch {
	case name == "" && label != "" && !isTextBody(head, false):
		return extractedContent{}, unsupportedContent(mt)
	case isJSON(mt) && name != "" && name != "utf-8" && utf8.Valid(body) && json.Valid(body):
		name = "utf-8"
	case !genericType(mt) && (name == "utf-16le" || name == "utf-16be"):
		if isXML(mt) && bytes.HasPrefix(body, []byte("<?xml")) {
			if !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 {
				return extractedContent{}, unsupportedContent(mt)
			}
		} else {
			body, lossy, err = decodeText(body, mt, name)
			if err != nil {
				return extractedContent{}, err
			}
		}
		name = "utf-8"
	}
	if mt == "text/html" || mt == "application/xhtml+xml" || genericType(mt) && looksLikeHTML(body) {
		o.Stage, o.Method = "queue", "html"
		if err := f.parsers.Acquire(ctx, 1); err != nil {
			return extractedContent{}, canceledError(ctx, err)
		}
		defer f.parsers.Release(1)
		o.Stage = "extract"
		return extractHTML(ctx, body, name, pageURL, format, lossy)
	}
	return extractText(body, mt, name, pageURL, lossy, o)
}

func extractText(body []byte, mt, name, pageURL string, lossy bool, o *Observation) (extractedContent, error) {
	generic := genericType(mt)
	result := extractedContent{}
	switch {
	case generic:
		if !strings.HasPrefix(http.DetectContentType(body), "text/plain") {
			return extractedContent{}, unsupportedContent(mt)
		}
		result.RecoveryMethod = "sniffed_text"
		if isCSVDownload(pageURL, body) {
			mt = "text/csv"
		}
	case strings.HasPrefix(mt, "text/"), isJSON(mt), isXML(mt):
	default:
		return extractedContent{}, unsupportedContent(mt)
	}
	o.Method = "text"
	if name != "" && name != "utf-8" && (!generic || mt == "text/csv") {
		var err error
		body, lossy, err = decodeText(body, mt, name)
		if err != nil {
			return extractedContent{}, err
		}
	}
	if isXML(mt) {
		m := xmlDeclaration.FindSubmatchIndex(body[:min(len(body), sniffBytes)])
		if m != nil && m[2] >= 0 && !bytes.EqualFold(body[m[2]:m[3]], []byte("utf-8")) {
			body = bytes.Join([][]byte{body[:m[2]], []byte("UTF-8"), body[m[3]:]}, nil)
		}
	}
	if i := bytes.IndexByte(body, 0); i >= 0 {
		if i < sniffBytes || !generic && !repairableText(mt, body[:sniffBytes]) {
			return extractedContent{}, unsupportedContent(mt)
		}
		body = bytes.TrimRight(body, "\x00")
		if i < len(body) {
			body = nulRun.ReplaceAllLiteral(body, []byte("\ufffd"))
			lossy = true
		}
		result.RecoveryMethod = "repaired_text"
	}
	if len(bytes.TrimFunc(body, isTextSpace)) == 0 {
		return extractedContent{}, noContent()
	}
	invalidUTF8 := !utf8.Valid(body)
	if lossy || invalidUTF8 {
		if !repairableText(mt, body) {
			return extractedContent{}, unsupportedContent(mt)
		}
		result.RecoveryMethod = "repaired_text"
	}
	if invalidUTF8 {
		result.Content, result.Truncated = repairText(body, name == "")
		result.Truncated = result.Truncated || lossy
		if result.Truncated && strings.TrimFunc(result.Content, spaceOrReplacement) == "" &&
			!bytes.Contains(body, []byte("\ufffd")) {
			return extractedContent{}, unsupportedContent(mt)
		}
	} else {
		result.Content, result.Truncated = string(body), lossy
	}
	return result, nil
}

func isCSVDownload(pageURL string, body []byte) bool {
	u, err := url.Parse(pageURL)
	if err != nil || !strings.HasSuffix(strings.ToLower(u.Path), ".csv") {
		return false
	}
	header, _, ok := bytes.Cut(body, []byte("\n"))
	return ok && bytes.IndexByte(header, ',') >= 0
}

func repairableText(mt string, body []byte) bool {
	return strings.HasPrefix(mt, "text/") && !isJSON(mt) && !isXML(mt) && isTextBody(body, true)
}

func isTextBody(body []byte, allowIsolatedControls bool) bool {
	head := body[:min(sniffBytes, len(body))]
	kind := http.DetectContentType(head)
	if kind == "application/octet-stream" && bytes.IndexByte(head, 0x1a) >= 0 {
		kind = http.DetectContentType(bytes.ReplaceAll(head, []byte{0x1a}, []byte{' '}))
	}
	if !strings.HasPrefix(kind, "text/") {
		return false
	}
	previousControl := false
	for i, b := range body {
		control := b < 0x09 || b == 0x0b || b >= 0x0e && b < 0x1a || b >= 0x1c && b <= 0x1f
		if control && (!allowIsolatedControls || i < sniffBytes || previousControl) {
			return false
		}
		previousControl = control
	}
	return true
}

func isTextSpace(r rune) bool {
	return r == 0x1a || unicode.IsSpace(r)
}

func spaceOrReplacement(r rune) bool {
	return r == utf8.RuneError || isTextSpace(r)
}

func repairText(body []byte, legacy bool) (string, bool) {
	var out strings.Builder
	out.Grow(len(body))
	lossy := false
	for len(body) > 0 {
		r, size := utf8.DecodeRune(body)
		if r == utf8.RuneError && size == 1 {
			if legacy {
				r = charmap.Windows1252.DecodeByte(body[0])
			}
			lossy = lossy || r == utf8.RuneError
		}
		out.WriteRune(r)
		body = body[size:]
	}
	return out.String(), lossy
}

func decodeText(body []byte, mt, name string) ([]byte, bool, error) {
	if name == "windows-1252" && !isJSON(mt) && utf8.Valid(body) {
		return body, false, nil
	}
	enc, err := htmlindex.Get(name)
	if err != nil || enc == encoding.Replacement {
		return nil, false, unsupportedContent(mt)
	}
	reader := enc.NewDecoder().Reader(bytes.NewReader(body))
	decoded, err := io.ReadAll(io.LimitReader(reader, fetchMaxBodyBytes*3+1))
	if err != nil || len(decoded) > fetchMaxBodyBytes*3 {
		return nil, false, unsupportedContent(mt)
	}
	replacements := bytes.Count(decoded, []byte("\ufffd"))
	if replacements == 0 {
		return decoded, false, nil
	}
	literals := countLiteralReplacements(enc, body, decoded)
	if literals == 0 && len(bytes.TrimFunc(decoded, spaceOrReplacement)) == 0 {
		return nil, false, unsupportedContent(mt)
	}
	return decoded, literals < replacements, nil
}

func countLiteralReplacements(enc encoding.Encoding, body, decoded []byte) int {
	literal, err := enc.NewEncoder().Bytes([]byte("\ufffd"))
	if err != nil || !bytes.Contains(body, literal) {
		return 0
	}
	dec := enc.NewDecoder()
	var dst [utf8.UTFMax]byte
	count := 0
	for len(decoded) > 0 {
		r, width := utf8.DecodeRune(decoded)
		written, consumed, _ := dec.Transform(dst[:width], body, true)
		if written != width || consumed == 0 {
			return count
		}
		if r == utf8.RuneError && bytes.Equal(body[:consumed], literal) {
			count++
		}
		body, decoded = body[consumed:], decoded[width:]
	}
	return count
}

func unsupportedContent(mt string) error {
	message := "unsupported content"
	if mt != "" && len(mt) <= 128 && strings.Contains(mt, "/") {
		message += " (" + mt + ")"
	}
	return &ProviderError{Code: ErrorCodeFetchUnsupported,
		Message: message + ": expected HTML, text or a text PDF"}
}

func noContent() error {
	return &ProviderError{Code: ErrorCodeFetchEmpty,
		Message: "No readable content. The page may require JavaScript. Use an authorized browser or another source."}
}

const sparsePageBytes = 500

func htmlRoot(doc, requested *html.Node) *html.Node {
	if hidden(requested) {
		for n := requested; n != nil; n = n.Parent {
			if n.DataAtom == atom.Main {
				return n
			}
		}
	}
	body := findElement(doc, atom.Body)
	root := cmp.Or(findElement(doc, atom.Main), body, doc)
	if root.DataAtom != atom.Main || !hidden(root) || body == nil {
		return root
	}
	if article := findElement(body, atom.Article); article != nil && !placeholder(readableText(article, false)) {
		return article
	}
	if len(readableText(root, false)) < sparsePageBytes && hasVisibleAlternative(body) {
		filterHiddenAlternatives(body, false)
		return body
	}
	return root
}

func hasVisibleAlternative(root *html.Node) bool {
	return hasVisibleMatch(root, true, false)
}

func hasReadableMarkup(root *html.Node, format string) bool {
	return hasVisibleMatch(root, false, format != "text")
}

func hasVisibleMatch(root *html.Node, checkText, allowImages bool) bool {
	var walk func(*html.Node, bool, bool) bool
	walk = func(n *html.Node, linked, inContent bool) bool {
		if n.Type != html.ElementNode || hasAttribute(n, "hidden") {
			return false
		}
		switch n.DataAtom {
		case atom.Nav, atom.Footer, atom.Aside:
			return false
		case atom.Header:
			if checkText || !inContent {
				return false
			}
		case atom.Main, atom.Article:
			inContent = true
		case atom.P, atom.Section, atom.Table, atom.Ul, atom.Ol, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
			if checkText {
				return !placeholder(readableText(n, false))
			}
		case atom.A:
			linked = attribute(n, "href") != ""
		case atom.Img:
			return allowImages && linked && strings.TrimSpace(attribute(n, "alt")) != ""
		case atom.Code, atom.Pre:
			if !checkText {
				return readableText(n, false) != ""
			}
		default:
		}
		if checkText && n != root && strings.EqualFold(attribute(n, "role"), "main") && !placeholder(readableText(n, false)) {
			return true
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if checkText && n.DataAtom == atom.Div && c.Type == html.TextNode &&
				len(strings.Fields(c.Data)) > 1 && !placeholder(c.Data) {
				return true
			}
			if c.Type == html.ElementNode && walk(c, linked, inContent) {
				return true
			}
		}
		return false
	}
	return walk(root, false, false)
}

func extractHTML(
	ctx context.Context, body []byte, name, pageURL, format string, lossy bool,
) (extractedContent, error) {
	if name == "" {
		enc, detected, _ := charset.DetermineEncoding(body, "")
		if enc != encoding.Nop && enc != charmap.Windows1252 {
			name = detected
		}
	}
	didRepair := false
	if name != "" && name != "utf-8" {
		var err error
		body, lossy, err = decodeText(body, "text/html", name)
		if err != nil {
			return extractedContent{}, err
		}
	} else if !utf8.Valid(body) {
		repaired, changed := repairText(body, name == "")
		body, lossy = []byte(repaired), changed
		didRepair = true
	}
	body = bytes.TrimRight(body, "\x00")
	var beforeNULRepair []byte
	if bytes.IndexByte(body, 0) >= 0 {
		beforeNULRepair = body
		body = nulRun.ReplaceAllLiteral(body, []byte("\ufffd"))
		lossy = true
	}
	recovery := ""
	if didRepair || lossy {
		recovery = "repaired_text"
	}
	doc, signals, err := parseHTML(ctx, body, true)
	if err != nil {
		return extractedContent{}, err
	}
	title := ""
	if n := findElement(doc, atom.Title); n != nil {
		title = textutil.TruncateBytes(strings.Join(strings.Fields(textContent(n, false)), " "), 1024)
	}
	page, _ := url.Parse(pageURL)
	if page == nil {
		page = &url.URL{}
	}
	requested := findFragment(doc, page)
	root := htmlRoot(doc, requested)
	raw := readableText(root, signals.script)
	if accessWall(title, raw) {
		return extractedContent{}, &ProviderError{
			Code:    ErrorCodeFetchDenied,
			Message: "the site returned an access check instead of the page; use an authorized source",
		}
	}
	missingTarget := page.Fragment != "" && !containsNode(root, requested)
	empty := placeholder(raw)
	sparse := signals.noscript && len(raw) < sparsePageBytes && !hidden(requested)
	if empty || missingTarget || sparse {
		alt, altTarget := doc, requested
		var alternate htmlSignals
		if signals.noscript && !(missingTarget && requested != nil) {
			alt, alternate, err = parseHTML(ctx, body, false)
			if err != nil {
				return extractedContent{}, err
			}
			altTarget = findFragment(alt, page)
		}
		if broad := findElement(alt, atom.Body); broad != nil && broad != root {
			if empty {
				stripNotices(broad)
			}
			filterHiddenAlternatives(broad, sparse && !alternate.noscript)
			candidate := readableText(broad, signals.script)
			anchor := missingTarget && containsNode(broad, altTarget)
			richer := empty || sparse && alternate.noscript && (hidden(root) || len(candidate) > len(raw)+min(100, len(raw)))
			if (anchor || richer) && !accessWall(title, candidate) &&
				(!placeholder(candidate) || hasReadableMarkup(broad, format)) {
				recovery = "body"
				if alternate.noscript {
					recovery = "noscript"
				}
				root, doc, requested = broad, alt, altTarget
				empty = false
			}
		}
	}
	if empty && !hasReadableMarkup(root, format) {
		return extractedContent{}, noContent()
	}
	if err := ctx.Err(); err != nil {
		return extractedContent{}, err
	}
	if n := findElement(doc, atom.Base); n != nil {
		if href := attribute(n, "href"); href != "" {
			if resolved, err := page.Parse(href); err == nil && resolved.User == nil &&
				(resolved.Scheme == "http" || resolved.Scheme == "https") {
				page = resolved
			}
		}
	}
	target, offset := locateAnchor(root, requested)
	page.Fragment, page.RawFragment = "", ""
	domain := page.String()
	plain, err := prepareDocument(ctx, root, format, len(domain))
	if err != nil {
		return extractedContent{}, err
	}
	result := extractedContent{Title: title, RecoveryMethod: recovery}
	marker := markAnchor(target, offset)
	if plain {
		result.Content = strings.Trim(textContent(root, false), " \r\n")
		if format != "text" {
			result.Truncated = true
			result.RecoveryMethod = "plain_text"
		}
	} else {
		escapeTablePipes(root)
		conv := converter.NewConverter(converter.WithPlugins(base.NewBasePlugin(), commonmark.NewCommonmarkPlugin(),
			table.NewTablePlugin(table.WithSpanCellBehavior(table.SpanBehaviorEmpty),
				table.WithCellPaddingBehavior(table.CellPaddingBehaviorMinimal),
				table.WithNewlineBehavior(table.NewlineBehaviorPreserve))))
		if err := ctx.Err(); err != nil {
			return extractedContent{}, err
		}
		conv.Register.Renderer(func(c converter.Context, _ converter.Writer, _ *html.Node) converter.RenderStatus {
			if c.Err() != nil {
				return converter.RenderSuccess
			}
			return converter.RenderTryNext
		}, converter.PriorityEarly-1)
		markdown, err := conv.ConvertNode(root, converter.WithDomain(domain), converter.WithContext(ctx))
		if err != nil {
			return extractedContent{}, &ProviderError{Code: ErrorCodeFetchFailed, Message: "HTML conversion failed"}
		}
		result.Content = strings.TrimSpace(string(markdown))
	}
	if err := ctx.Err(); err != nil {
		return extractedContent{}, err
	}
	result.resolveAnchor(marker)
	if result.Content == "" || beforeNULRepair != nil && strings.TrimFunc(result.Content, spaceOrReplacement) == "" &&
		!strings.Contains(html.UnescapeString(string(beforeNULRepair)), "\ufffd") {
		return extractedContent{}, noContent()
	}
	if lossy && (strings.ContainsRune(result.Title, utf8.RuneError) ||
		strings.ContainsRune(result.Content, utf8.RuneError) || !plain && strings.Contains(result.Content, "%EF%BF%BD")) {
		result.Truncated = true
	}
	return result, nil
}

type htmlReader struct {
	check  func() error
	reader io.Reader
}

func (r htmlReader) Read(b []byte) (int, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	return r.reader.Read(b)
}

func parseHTML(ctx context.Context, body []byte, scripting bool) (*html.Node, htmlSignals, error) {
	if err := ctx.Err(); err != nil {
		return nil, htmlSignals{}, err
	}
	if bytes.Count(body, []byte("<")) > 150000 {
		return nil, htmlSignals{}, &ProviderError{
			Code: ErrorCodeFetchTooLarge, Message: "HTML exceeds the markup complexity limit",
		}
	}
	var signals htmlSignals
	reader := htmlReader{ctx.Err, bytes.NewReader(body)}
	doc, err := html.ParseWithOptions(reader, html.ParseOptionEnableScripting(scripting))
	if ctx.Err() != nil {
		return nil, htmlSignals{}, ctx.Err()
	}
	if err != nil {
		return nil, htmlSignals{}, &ProviderError{Code: ErrorCodeFetchFailed, Message: fmt.Sprintf("parse html: %v", err)}
	}
	signals.clean(doc, scripting)
	return doc, signals, nil
}

type htmlSignals struct{ script, noscript bool }

func (s *htmlSignals) clean(n *html.Node, scripting bool) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		if c.Type == html.ElementNode {
			switch c.DataAtom {
			default:
			case atom.Script, atom.Style, atom.Template, atom.Svg:
				s.script = s.script || c.DataAtom == atom.Script
				n.RemoveChild(c)
			case atom.Noscript:
				if scripting {
					s.noscript = true
					n.RemoveChild(c)
				} else {
					s.clean(c, false)
					stripNotices(c)
					if readableText(c, false) == "" && !hasReadableMarkup(c, "markdown") {
						n.RemoveChild(c)
					} else {
						s.noscript = true
						setTag(c, atom.Div)
					}
				}
				c = next
				continue
			case atom.Img:
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(attribute(c, "src"))), "data:") {
					n.InsertBefore(&html.Node{Type: html.TextNode, Data: attribute(c, "alt")}, c)
					n.RemoveChild(c)
				}
			}
			if c.Parent == n {
				s.clean(c, scripting)
			}
		}
		c = next
	}
}

func readableText(root *html.Node, scripted bool) string {
	return strings.TrimSpace(textContent(root, scripted && root.DataAtom == atom.Body))
}

func placeholder(text string) bool {
	if len(text) > sparsePageBytes {
		return false
	}
	s := strings.ToLower(strings.Join(strings.Fields(text), " "))
	s = strings.Trim(s, ". …!")
	switch s {
	case "", "loading", "javascript is required", "javascript is required to view this page",
		"please enable javascript", "please enable javascript to continue", "please enable javascript to view this page",
		"you need to enable javascript", "you need to enable javascript to run this app",
		"you must enable javascript to run this app", "for full functionality of this site it is necessary to enable javascript":
		return true
	default:
		return false
	}
}

func stripNotices(root *html.Node) {
	switch root.DataAtom {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.Pre, atom.Code:
		return
	default:
	}
	for n := root.FirstChild; n != nil; {
		next := n.NextSibling
		if n.Type == html.TextNode && strings.TrimSpace(n.Data) != "" && placeholder(n.Data) {
			root.RemoveChild(n)
		} else if n.Type == html.ElementNode {
			stripNotices(n)
		}
		n = next
	}
}

func accessWall(title, text string) bool {
	title = strings.ToLower(strings.TrimSpace(title))
	if title == "just a moment..." || title == "access denied" || strings.HasPrefix(title, "checking your browser") ||
		title == "attention required! | cloudflare" || strings.HasSuffix(title, ":: request access") {
		return true
	}
	if len(text) > 3000 {
		return false
	}
	s := strings.ToLower(strings.Join(strings.Fields(text), " "))
	return strings.HasPrefix(s, "verify you are human") || strings.HasPrefix(s, "please verify you are a human") ||
		strings.HasPrefix(s, "checking your browser before accessing") ||
		strings.HasPrefix(s, "enable javascript and cookies to continue")
}

func attribute(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasAttribute(n *html.Node, key string) bool {
	return slices.ContainsFunc(n.Attr, func(a html.Attribute) bool { return a.Key == key })
}

func hidden(n *html.Node) bool {
	for ; n != nil; n = n.Parent {
		if hasAttribute(n, "hidden") {
			return true
		}
	}
	return false
}

func findElement(n *html.Node, tag atom.Atom) *html.Node {
	var fallback *html.Node
	for d := range n.Descendants() {
		if d.Type != html.ElementNode || d.DataAtom != tag {
			continue
		}
		if !hidden(d) {
			return d
		}
		if tag == atom.Main && fallback == nil {
			fallback = d
		}
	}
	return fallback
}

func filterHiddenAlternatives(body *html.Node, noticeOnly bool) {
	var alternatives []*html.Node
	for n := range body.Descendants() {
		if (n.DataAtom == atom.Main || n.DataAtom == atom.Aside) && hidden(n) {
			alternatives = append(alternatives, n)
		}
	}
	if len(alternatives) == 0 || !noticeOnly && placeholder(collectText(body, true, true)) {
		return
	}
	for _, n := range alternatives {
		n.Parent.RemoveChild(n)
	}
}

func textContent(n *html.Node, skipNavigation bool) string {
	return collectText(n, skipNavigation, false)
}

func textBlock(tag atom.Atom) bool {
	switch tag {
	case atom.Nav, atom.Footer, atom.Header, atom.Title, atom.Main, atom.Aside, atom.P, atom.Div, atom.Li, atom.Tr,
		atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.Section, atom.Article, atom.Pre, atom.Dt, atom.Dd,
		atom.Figure, atom.Figcaption, atom.Blockquote, atom.Summary, atom.Details, atom.Hr:
		return true
	default:
		return false
	}
}

func collectText(n *html.Node, skipNavigation, skipAlternatives bool) string {
	var b strings.Builder
	pending := false
	newline := func() {
		if b.Len() > 0 && b.String()[b.Len()-1] != '\n' {
			b.WriteByte('\n')
		}
		pending = false
	}
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.TextNode {
			if pending {
				if strings.TrimSpace(node.Data) == "" {
					return
				}
				newline()
			}
			b.WriteString(node.Data)
			return
		}
		if skipAlternatives && (node.DataAtom == atom.Main || node.DataAtom == atom.Aside) && hidden(node) {
			return
		}
		switch node.DataAtom {
		default:
		case atom.Nav, atom.Footer, atom.Header, atom.Title:
			if skipNavigation {
				return
			}
		case atom.Br:
			pending = false
			b.WriteByte('\n')
		case atom.Td, atom.Th:
			pending = false
			if node.PrevSibling != nil {
				b.WriteByte('\t')
			}
			b.WriteString(cellText(node))
			return
		}
		block := textBlock(node.DataAtom)
		if block {
			newline()
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if block {
			pending = true
		}
	}
	walk(n)
	return b.String()
}

func looksLikeHTML(body []byte) bool {
	body = bytes.TrimSpace(body)
	head := bytes.ToLower(body[:min(sniffBytes, len(body))])
	return bytes.Contains(head, []byte("<html")) || bytes.HasPrefix(head, []byte("<!doctype html"))
}
