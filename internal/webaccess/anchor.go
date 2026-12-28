package webaccess

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/textutil"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const anchorContextBytes = 800

func (e *extractedContent) boundedContent() (string, int) {
	content, start := e.Content, e.PreviewStart
	if len(content) > MaxExtractedBytes && start > MaxExtractedBytes-8*1024 {
		left := min(start-MaxExtractedBytes/2, len(content)-MaxExtractedBytes)
		for left < start && !utf8.RuneStart(content[left]) {
			left++
		}
		start -= left
		content = content[left:]
	}
	return textutil.TruncateBytes(content, MaxExtractedBytes), start
}

func containsNode(root, n *html.Node) bool {
	for ; n != nil; n = n.Parent {
		if n == root {
			return true
		}
	}
	return false
}

func findFragment(doc *html.Node, page *url.URL) *html.Node {
	if page.Fragment == "" {
		return nil
	}
	for _, key := range []string{page.EscapedFragment(), page.Fragment} {
		var id, named *html.Node
		duplicateName := false
		for n := range doc.Descendants() {
			if n.Type != html.ElementNode {
				continue
			}
			if attribute(n, "id") == key {
				if id != nil {
					return nil
				}
				id = n
			}
			if n.DataAtom == atom.A && attribute(n, "name") == key {
				duplicateName = named != nil
				named = n
			}
		}
		if id != nil || duplicateName {
			return id
		}
		if named != nil {
			if main := findElement(doc, atom.Main); main != nil && !hidden(main) && !containsNode(main, named) {
				return nil
			}
			return named
		}
		if key == page.Fragment {
			break
		}
	}
	return nil
}

func nextContent(n *html.Node) *html.Node {
	for n != nil && (blankText(n) || n.Type == html.CommentNode) {
		n = n.NextSibling
	}
	return n
}

func anchorTarget(target *html.Node) *html.Node {
	if target.FirstChild != nil || (target.DataAtom != atom.A && target.DataAtom != atom.Span) {
		return target
	}
	parent := target.Parent
	switch parent.DataAtom {
	case atom.P:
		if nextContent(parent.FirstChild) == target && nextContent(target.NextSibling) == nil {
			return nextContent(parent.NextSibling)
		}
		return parent
	case atom.Dt, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		return parent
	default:
		return nextContent(target.NextSibling)
	}
}

func anchorTextOffset(text string, limit int) int {
	trimmed := strings.TrimSpace(text)
	i := strings.IndexFunc(trimmed, unicode.IsLetter)
	if i < 0 {
		i = strings.IndexFunc(trimmed, unicode.IsDigit)
		if i == 0 {
			rest := strings.TrimLeftFunc(trimmed, unicode.IsDigit)
			if (strings.HasPrefix(rest, ".") || strings.HasPrefix(rest, ")")) &&
				(len(rest) == 1 || rest[1] == ' ' || rest[1] == '\t') {
				return 0
			}
		}
	}
	if i < 0 || i > limit {
		return 0
	}
	_, size := utf8.DecodeRuneInString(trimmed[i:])
	return strings.Index(text, trimmed) + i + size
}

func locateAnchor(root, requested *html.Node) (*html.Node, int) {
	if !containsNode(root, requested) {
		return nil, 0
	}
	target := anchorTarget(requested)
	if target == nil || target == root {
		return nil, 0
	}
	const scanBytes = 128
	if target.Type == html.TextNode {
		return target, anchorTextOffset(target.Data, scanBytes)
	}
	var navigation *html.Node
	var navOffset int
	remaining := scanBytes
	hasContent := false
	for n := range target.Descendants() {
		if n.DataAtom != atom.Img && (n.Type != html.TextNode || blankText(n)) {
			continue
		}
		parent := n.Parent
		for parent != target && parent.DataAtom != atom.Nav {
			parent = parent.Parent
		}
		if parent != target {
			if navigation == nil && n.Type == html.TextNode {
				if at := anchorTextOffset(n.Data, scanBytes); at > 0 {
					navigation, navOffset = n, at
				}
			}
			continue
		}
		hasContent = true
		if n.Type == html.TextNode {
			if at := anchorTextOffset(n.Data, remaining); at > 0 {
				return n, at
			}
			remaining -= len(strings.TrimSpace(n.Data))
			if remaining <= 0 {
				break
			}
		}
	}
	if hasContent {
		return nil, 0
	}
	return navigation, navOffset
}

func markAnchor(n *html.Node, at int) string {
	if n == nil || at == 0 {
		return ""
	}
	marker := uuid.NewString()
	n.Data = n.Data[:at] + marker + n.Data[at:]
	return marker
}

func (e *extractedContent) resolveAnchor(marker string) {
	if marker == "" {
		return
	}
	before, after, found := strings.Cut(e.Content, marker)
	if !found {
		return
	}
	e.Content = before + after
	start := max(strings.LastIndexByte(before, '\n')+1, len(before)-anchorContextBytes)
	for start > 0 && start < len(before) && !utf8.RuneStart(before[start]) {
		start--
	}
	e.PreviewStart = start
}
