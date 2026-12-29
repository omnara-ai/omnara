package webaccess

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

func withinMarkdownBudget(root *html.Node, baseBytes int) bool {
	remaining := 8 * MaxExtractedBytes
	for n := range root.Descendants() {
		switch n.Type {
		case html.TextNode:
			remaining -= len(n.Data)
		case html.ElementNode:
			remaining -= 16
			if n.DataAtom == atom.A || n.DataAtom == atom.Img {
				remaining -= baseBytes + len(attribute(n, "href")) + len(attribute(n, "src"))
			}
		default:
			continue
		}
		if remaining < 0 {
			return false
		}
	}
	return true
}

func setTag(node *html.Node, tag atom.Atom) {
	node.DataAtom = tag
	node.Data = tag.String()
}

func prepareDocument(ctx context.Context, root *html.Node, format string, baseBytes int) (plain bool, err error) {
	var navs, tables, strikes []*html.Node
	hasControls := false
	for n := range root.Descendants() {
		switch n.DataAtom {
		case atom.A:
			if hasAttribute(n, "href") {
				continue
			}
			if strings.EqualFold(attribute(n, "role"), "button") || n.Parent.DataAtom == atom.Menu {
				setTag(n, atom.Button)
				hasControls = true
			} else {
				setTag(n, atom.Span)
			}
		case atom.S, atom.Del, atom.Strike:
			if len(strikes) == 0 || !containsNode(strikes[len(strikes)-1], n) {
				strikes = append(strikes, n)
			}
		case atom.Nav:
			navs = append(navs, n)
		case atom.Button, atom.Option:
			hasControls = true
		case atom.Summary:
			setTag(n, atom.Div)
		case atom.Table:
			tables = append(tables, n)
		default:
			continue
		}
	}
	for _, n := range navs {
		n.Parent.RemoveChild(n)
		root.AppendChild(n)
	}
	remaining := maxTableCells
	for _, table := range tables {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		prepareTable(table, &remaining)
	}
	plain = format == "text" || !withinMarkdownBudget(root, baseBytes)
	for _, table := range tables {
		if table.DataAtom != atom.Table {
			continue
		}
		for cell := range table.Descendants() {
			if cell.DataAtom == atom.Td || cell.DataAtom == atom.Th {
				flattenCell(cell, plain)
			}
		}
	}
	for _, n := range strikes {
		for child := range n.Descendants() {
			if child.Type == html.TextNode && !blankText(child) || !plain && child.DataAtom == atom.Img {
				n.InsertBefore(&html.Node{Type: html.TextNode, Data: "(struck out: "}, n.FirstChild)
				n.AppendChild(&html.Node{Type: html.TextNode, Data: ")"})
				break
			}
		}
	}
	if hasControls || len(strikes) > 0 {
		separateInlineLabels(root, plain)
	}
	return plain, ctx.Err()
}

func separateInlineLabels(root *html.Node, plain bool) {
	var last rune
	var previous *html.Node
	var walk func(*html.Node, *html.Node)
	walk = func(n, control *html.Node) {
		if n.Type == html.TextNode && n.Data != "" {
			first, _ := utf8.DecodeRuneInString(n.Data)
			if previous != control && needsControlSpace(last, first, previous != nil && control != nil) {
				space := &html.Node{Type: html.TextNode, Data: " "}
				if control != nil {
					control.Parent.InsertBefore(space, control)
				} else {
					previous.Parent.InsertBefore(space, previous.NextSibling)
				}
			}
			last, _ = utf8.DecodeLastRuneInString(n.Data)
			previous = control
			return
		}
		switch n.DataAtom {
		case atom.Pre, atom.Br, atom.Hr:
			last, previous = 0, nil
			return
		case atom.Button, atom.Option, atom.S, atom.Del, atom.Strike:
			control = n
		default:
		}
		block := n.DataAtom == atom.Tr || n.DataAtom == atom.Td || n.DataAtom == atom.Th ||
			plain && textBlock(n.DataAtom)
		if block {
			last, previous = 0, nil
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, control)
		}
		if n == control {
			previous = n
		}
		if block {
			last, previous = 0, nil
		}
	}
	walk(root, nil)
}

func needsControlSpace(left, right rune, adjacent bool) bool {
	if left == 0 || unicode.IsSpace(left) || unicode.IsSpace(right) {
		return false
	}
	if adjacent {
		return true
	}
	return !(left == '.' && unicode.IsDigit(right)) && !strings.ContainsRune("([{$", left) &&
		!strings.ContainsRune(".,;:!?)]}", right)
}

const (
	maxTableCells   = 32 * 1024
	maxTableColumns = 64
)

func span(n *html.Node, key string) int {
	raw := strings.TrimSpace(attribute(n, key))
	if raw == "" {
		return 1
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return -1
	}
	return v
}

type tableCell struct {
	node               *html.Node
	column, rows, cols int
}

type tableRow struct {
	node  *html.Node
	cells []tableCell
}

func layoutRows(rows []tableRow, remaining int) int {
	var occupiedUntil [maxTableColumns]int
	width, groupEnd := 0, 0
	for y, row := range rows {
		if y == groupEnd {
			for groupEnd < len(rows) && rows[groupEnd].node.Parent == row.node.Parent {
				groupEnd++
			}
		}
		x := 0
		for c := row.node.FirstChild; c != nil; c = c.NextSibling {
			if c.DataAtom != atom.Th && c.DataAtom != atom.Td {
				continue
			}
			for x < maxTableColumns && occupiedUntil[x] > y {
				x++
			}
			h, w := span(c, "rowspan"), span(c, "colspan")
			if h == 0 {
				h = groupEnd - y
			}
			h = min(h, groupEnd-y)
			if w < 0 && attribute(c, "colspan") == "100%" && h == 1 && c.PrevSibling == nil && c.NextSibling == nil {
				if slices.ContainsFunc(occupiedUntil[:width], func(end int) bool { return end > y }) {
					return 0
				}
				w = 1
			}
			if h < 1 || w < 1 || w > maxTableColumns-x {
				return 0
			}
			for j := x; j < x+w; j++ {
				if occupiedUntil[j] > y {
					return 0
				}
				occupiedUntil[j] = y + h
			}
			rows[y].cells = append(rows[y].cells, tableCell{node: c, column: x, rows: h, cols: w})
			x += w
			width = max(width, x)
			if width*(len(rows)+1) > remaining {
				return 0
			}
		}
	}
	return width
}

func prepareTable(t *html.Node, remaining *int) {
	var rows []tableRow
	textBytes := 0
	multiline := false
	for n := range t.Descendants() {
		if n.Type == html.TextNode {
			textBytes += len(n.Data)
			continue
		}
		switch n.DataAtom {
		case atom.Table:
			fallbackTable(t)
			return
		case atom.Pre, atom.Blockquote, atom.Hr, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
			multiline = true
		case atom.Tr:
			if len(rows)+1 >= *remaining {
				fallbackTable(t)
				return
			}
			removeTableWhitespace(n)
			rows = append(rows, tableRow{node: n})
		default:
			continue
		}
	}
	width := layoutRows(rows, *remaining)
	expanded := width * (len(rows) + 1)
	if width == 0 || textBytes+expanded*32 > MaxExtractedBytes {
		fallbackTable(t)
		return
	}
	*remaining -= expanded
	removeTableWhitespace(t)
	for n := t.FirstChild; n != nil; n = n.NextSibling {
		if n.DataAtom == atom.Thead || n.DataAtom == atom.Tbody || n.DataAtom == atom.Tfoot {
			removeTableWhitespace(n)
		}
	}
	for y, row := range rows {
		row.normalize(width, y == 0)
	}
	if multiline {
		fallbackTable(t)
	}
}

func flattenCell(n *html.Node, plain bool) (hasContent, startsBlock, endsBlock bool) {
	if n.Type == html.TextNode {
		return !blankText(n), false, false
	}
	if n.DataAtom == atom.Img {
		return !plain && attribute(n, "src") != "", false, false
	}
	var previous *html.Node
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.DataAtom == atom.Br {
			previous, endsBlock = nil, false
			continue
		}
		content, leading, trailing := flattenCell(c, plain)
		switch c.DataAtom {
		case atom.Ul, atom.Ol, atom.Li, atom.P, atom.Div, atom.Figure, atom.Figcaption, atom.Section,
			atom.Article, atom.Dl, atom.Dt, atom.Dd, atom.Details, atom.Address:
			leading, trailing = true, true
			setTag(c, atom.Span)
		default:
		}
		if !content {
			continue
		}
		if !hasContent {
			startsBlock = leading
		}
		if previous != nil && (leading || endsBlock) {
			for c.PrevSibling != previous {
				n.RemoveChild(c.PrevSibling)
			}
			n.InsertBefore(&html.Node{Type: html.TextNode, Data: "; "}, c)
		}
		hasContent, previous, endsBlock = true, c, trailing
	}
	return hasContent || !plain && n.DataAtom == atom.A && attribute(n, "href") != "", startsBlock, endsBlock
}

func cellText(cell *html.Node) string {
	var b strings.Builder
	space := false
	for n := range cell.Descendants() {
		if n.DataAtom == atom.Br {
			space = true
		}
		if n.Type != html.TextNode {
			continue
		}
		for _, r := range n.Data {
			if unicode.IsSpace(r) && (n.Parent.DataAtom != atom.Code || r != ' ') {
				space = true
				continue
			}
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		}
	}
	return b.String()
}

func blankText(n *html.Node) bool {
	return n != nil && n.Type == html.TextNode && strings.TrimSpace(n.Data) == ""
}

func removeTableWhitespace(parent *html.Node) {
	for n := parent.FirstChild; n != nil; {
		next := n.NextSibling
		if blankText(n) || n.Type == html.CommentNode {
			parent.RemoveChild(n)
		}
		n = next
	}
}

func (row tableRow) normalize(width int, first bool) {
	column := 0
	pad := func(end int, before *html.Node) {
		for column < end {
			row.node.InsertBefore(&html.Node{Type: html.ElementNode, Data: "td", DataAtom: atom.Td}, before)
			column++
		}
	}
	for _, cell := range row.cells {
		n := cell.node
		pad(cell.column, n)
		column++
		if n.DataAtom == atom.Th && (!first || strings.EqualFold(attribute(n, "scope"), "row")) {
			setTag(n, atom.Td)
		}
		if n.FirstChild == n.LastChild && blankText(n.FirstChild) {
			n.RemoveChild(n.FirstChild)
		}
		if len(row.cells) == 1 && attribute(n, "colspan") == "100%" {
			cell.cols = width
		}
		n.Attr = slices.DeleteFunc(n.Attr, func(a html.Attribute) bool { return a.Key == "rowspan" || a.Key == "colspan" })
		if cell.rows == 1 && cell.cols == 1 {
			continue
		}
		var note string
		switch {
		case cell.rows == 1:
			note = fmt.Sprintf("[spans %d columns]", cell.cols)
		case cell.cols == 1:
			note = fmt.Sprintf("[spans %d rows]", cell.rows)
		default:
			note = fmt.Sprintf("[spans %d rows x %d columns]", cell.rows, cell.cols)
		}
		if n.FirstChild != nil {
			note = " " + note
		}
		n.AppendChild(&html.Node{Type: html.TextNode, Data: note})
	}
	pad(width, nil)
}

var tableAttributeEscaper = strings.NewReplacer("\\", "\\\\", "|", "\\|")

func escapeTablePipes(root *html.Node) {
	for table := range root.Descendants() {
		if table.DataAtom != atom.Table {
			continue
		}
		if strings.Contains(textContent(table, false), "\\|") {
			fallbackTable(table)
			continue
		}
		for n := range table.Descendants() {
			if n.DataAtom == atom.A || n.DataAtom == atom.Img {
				for i, a := range n.Attr {
					if (a.Key == "title" || a.Key == "alt") && strings.Contains(a.Val, "|") {
						n.Attr[i].Val = tableAttributeEscaper.Replace(a.Val)
					}
				}
			}
			if n.Type != html.TextNode || !strings.Contains(n.Data, "|") {
				continue
			}
			for parent := n.Parent; parent != table; parent = parent.Parent {
				switch parent.DataAtom {
				case atom.Code, atom.Kbd, atom.Samp, atom.Tt, atom.Var:
					n.Data = strings.ReplaceAll(n.Data, "|", "\\|")
				default:
					continue
				}
				break
			}
		}
	}
}

func fallbackTable(t *html.Node) {
	setTag(t, atom.Div)
	for n := t.FirstChild; n != nil; n = n.NextSibling {
		switch n.DataAtom {
		case atom.Thead, atom.Tbody, atom.Tfoot:
			fallbackTable(n)
		case atom.Tr:
			setTag(n, atom.Div)
			index := 0
			for cell := n.FirstChild; cell != nil; cell = cell.NextSibling {
				if cell.DataAtom != atom.Td && cell.DataAtom != atom.Th {
					continue
				}
				setTag(cell, atom.Span)
				index++
				label := fmt.Sprintf(" Cell %d: ", index)
				cell.InsertBefore(&html.Node{Type: html.TextNode, Data: label}, cell.FirstChild)
			}
		default:
		}
	}
}
