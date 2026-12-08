package main

import (
	"encoding/json"
	"errors"
	"html"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	goldtext "github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

type textFormat string

const (
	formatPlain    textFormat = "plain"
	formatMarkdown textFormat = "markdown"
)

func (f *textFormat) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	switch textFormat(value) {
	case formatPlain, formatMarkdown:
		*f = textFormat(value)
	default:
		return errors.New("text_format must be plain or markdown")
	}
	return nil
}

var maxMarkdown = goldmark.New(goldmark.WithExtensions(
	extension.Table, extension.Strikethrough, extension.Linkify,
))

type markdownStyle struct {
	parent      *markdownStyle
	open, close string
	depth       int
	openRunes   int
	closeRunes  int
}

type markdownSpan struct {
	text  string
	style *markdownStyle
}

type maxMarkdownText []markdownSpan

func parseMAXMarkdown(text string) maxMarkdownText {
	source := []byte(text)
	renderer := markdownRenderer{source: source}
	renderer.render(maxMarkdown.Parser().Parse(goldtext.NewReader(source)), nil)
	spans := renderer.spans
	for len(spans) > 0 {
		last := &spans[len(spans)-1]
		if last.style != nil {
			break
		}
		last.text = strings.TrimRightFunc(last.text, unicode.IsSpace)
		if last.text != "" {
			break
		}
		spans = spans[:len(spans)-1]
	}
	for _, span := range spans {
		if strings.TrimSpace(span.text) != "" {
			return spans
		}
	}
	if text = strings.TrimSpace(text); text != "" {
		return maxMarkdownText{{text: text}}
	}
	return nil
}

type markdownRenderer struct {
	source []byte
	spans  maxMarkdownText
}

func (r *markdownRenderer) write(text string, style *markdownStyle) {
	if text != "" {
		r.spans = append(r.spans, markdownSpan{text, style})
	}
}

func (r *markdownRenderer) newline(count int, style *markdownStyle) {
	if len(r.spans) == 0 {
		return
	}
	for i := len(r.spans) - 1; i >= 0; i-- {
		text := r.spans[i].text
		tail := len(text) - len(strings.TrimRight(text, "\n"))
		count -= tail
		if count <= 0 {
			return
		}
		if tail != len(text) {
			break
		}
	}
	r.write(strings.Repeat("\n", count), style)
}

func (r *markdownRenderer) children(n ast.Node, style *markdownStyle) {
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		r.render(child, style)
	}
}

func (r *markdownRenderer) render(n ast.Node, style *markdownStyle) {
	switch node := n.(type) {
	case *ast.Paragraph:
		r.children(node, style)
		r.newline(2, style)
	case *ast.Heading:
		// MAX displays all heading levels the same way.
		r.children(node, withMarkdownTag(style, "h1", ""))
		r.newline(2, style)
	case *ast.Emphasis:
		tag := "i"
		if node.Level == 2 {
			tag = "b"
		}
		r.children(node, withMarkdownTag(style, tag, ""))
	case *extast.Strikethrough:
		r.children(node, withMarkdownTag(style, "s", ""))
	case *ast.Blockquote:
		r.children(node, withMarkdownTag(style, "blockquote", ""))
		r.newline(2, style)
	case *ast.CodeSpan:
		codeStyle := withMarkdownTag(style, "code", "")
		for child := node.FirstChild(); child != nil; child = child.NextSibling() {
			text := string(child.(*ast.Text).Value(r.source))
			if strings.HasSuffix(text, "\n") {
				text = strings.TrimSuffix(text, "\n") + " "
			}
			r.write(text, codeStyle)
		}
	case *ast.CodeBlock, *ast.FencedCodeBlock:
		r.write(string(node.Lines().Value(r.source)), withMarkdownTag(style, "pre", ""))
		// Keep the separator outside <pre>, even when its contents end with a newline.
		r.write("\n\n", style)
	case *ast.Link:
		r.children(node, markdownLink(style, node.Destination))
	case *ast.AutoLink:
		r.write(string(node.Label(r.source)), markdownLink(style, node.URL(r.source)))
	case *ast.Image:
		link := markdownLink(style, node.Destination)
		if node.HasChildren() {
			r.children(node, link)
		} else {
			r.write(string(node.Destination), link)
		}
	case *ast.List:
		r.newline(1, style)
		number := node.Start
		for item := node.FirstChild(); item != nil; item = item.NextSibling() {
			prefix := "• "
			if node.IsOrdered() {
				prefix = strconv.Itoa(number) + ". "
				number++
			}
			r.write(prefix, style)
			r.children(item, style)
			r.newline(1, style)
		}
		r.newline(2, style)
	case *ast.ThematicBreak:
		r.write("────", style)
		r.newline(2, style)
	case *extast.Table:
		r.children(node, style)
		r.newline(2, style)
	case *extast.TableHeader, *extast.TableRow:
		for cell := node.FirstChild(); cell != nil; cell = cell.NextSibling() {
			if cell != node.FirstChild() {
				r.write(" | ", style)
			}
			r.children(cell, style)
		}
		r.newline(1, style)
	case *ast.HTMLBlock:
		r.write(string(node.Lines().Value(r.source)), style)
		if node.HasClosure() {
			r.write(string(node.ClosureLine.Value(r.source)), style)
		}
		r.newline(2, style)
	case *ast.RawHTML:
		r.write(string(node.Segments.Value(r.source)), style)
	case *ast.Text:
		r.write(markdownLiteral(node.Value(r.source)), style)
		if node.SoftLineBreak() || node.HardLineBreak() {
			r.write("\n", style)
		}
	case *ast.String:
		r.write(string(node.Value), style)
	default:
		r.children(node, style)
	}
}

func markdownLiteral(value []byte) string {
	return string(util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(value))))
}

func markdownLink(style *markdownStyle, destination []byte) *markdownStyle {
	link := string(util.URLEscape(destination, true))
	u, err := url.Parse(link)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return style
	}
	return withMarkdownTag(style, "a", ` href="`+html.EscapeString(link)+`"`)
}

func withMarkdownTag(parent *markdownStyle, tag, attributes string) *markdownStyle {
	style := &markdownStyle{
		parent: parent, open: "<" + tag + attributes + ">", close: "</" + tag + ">", depth: 1,
	}
	style.openRunes = utf8.RuneCountInString(style.open)
	style.closeRunes = len(style.close)
	if parent != nil {
		style.openRunes += parent.openRunes
		style.closeRunes += parent.closeRunes
		style.depth += parent.depth
	}
	// Keep room for text even for deeply nested markup or exceptionally long link targets.
	if style.openRunes+style.closeRunes > maxSendTextRunes/2 {
		return parent
	}
	return style
}

func writeMarkdownOpens(out *strings.Builder, from, to *markdownStyle) {
	if from == to {
		return
	}
	writeMarkdownOpens(out, from, to.parent)
	out.WriteString(to.open)
}

func writeMarkdownCloses(out *strings.Builder, from, to *markdownStyle) {
	for style := from; style != to; style = style.parent {
		out.WriteString(style.close)
	}
}

func writeMarkdownTransition(out *strings.Builder, from, to *markdownStyle) {
	commonFrom, commonTo := from, to
	for commonFrom != commonTo {
		if commonTo == nil || (commonFrom != nil && commonFrom.depth >= commonTo.depth) {
			commonFrom = commonFrom.parent
		} else {
			commonTo = commonTo.parent
		}
	}
	writeMarkdownCloses(out, from, commonFrom)
	writeMarkdownOpens(out, commonTo, to)
}

func (spans maxMarkdownText) html() string {
	var out strings.Builder
	var style *markdownStyle
	for _, span := range spans {
		writeMarkdownTransition(&out, style, span.style)
		out.WriteString(html.EscapeString(span.text))
		style = span.style
	}
	writeMarkdownCloses(&out, style, nil)
	return out.String()
}

type markdownPosition struct {
	span, offset int
}

type markdownBreak struct {
	next  markdownPosition
	bytes int
	style *markdownStyle
	rank  int
}

func (spans maxMarkdownText) split(limit int) []string {
	if rendered := spans.html(); utf8.RuneCountInString(rendered) <= limit {
		return []string{rendered}
	}
	var parts []string
	for start := (markdownPosition{}); start.span < len(spans); {
		var out strings.Builder
		var style *markdownStyle
		var best markdownBreak
		var visible, newline bool
		runes := 0
		next := start
		for next.span < len(spans) {
			span := spans[next.span]
			if span.style != style {
				before := out.Len()
				writeMarkdownTransition(&out, style, span.style)
				runes += utf8.RuneCountInString(out.String()[before:])
				style = span.style
			}
			char, size := utf8.DecodeRuneInString(span.text[next.offset:])
			escaped := html.EscapeString(span.text[next.offset : next.offset+size])
			length := utf8.RuneCountInString(escaped)
			closing := 0
			if style != nil {
				closing = style.closeRunes
			}
			// Every part needs space for closing tags, including a part cut inside a style.
			if runes+length+closing > limit {
				break
			}
			out.WriteString(escaped)
			runes += length
			next.offset += size
			if next.offset == len(span.text) {
				next = markdownPosition{span: next.span + 1}
			}
			rank := 0
			switch {
			case char == '\n' && newline:
				rank = 3
			case char == '\n':
				rank = 2
			case unicode.IsSpace(char):
				rank = 1
			default:
				visible = true
			}
			newline = char == '\n'
			if visible && rank >= best.rank {
				best = markdownBreak{next, out.Len(), style, rank}
			}
		}
		if next.span == len(spans) {
			if visible {
				writeMarkdownCloses(&out, style, nil)
				parts = append(parts, out.String())
			}
			break
		}
		if best.bytes != 0 {
			// Continue from the chosen break. The next part reopens its first span's style.
			var part strings.Builder
			part.WriteString(out.String()[:best.bytes])
			writeMarkdownCloses(&part, best.style, nil)
			parts = append(parts, part.String())
			next = best.next
		}
		start = next
	}
	return parts
}
