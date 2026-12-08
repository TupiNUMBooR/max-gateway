package main

import (
	"slices"
	"strings"
	"testing"
)

func TestMAXMarkdown(t *testing.T) {
	source := "# Heading\n\n1. **Bold** and *italic*\n2. `x < y`\n\n> Quoted\n\n" +
		"![Diagram](https://example.test/image.png)\n\n<script>literal</script>\n\n" +
		"[unsafe](javascript:alert) and [safe](https://example.test?a=1&b=2)"
	want := "<h1>Heading</h1>\n\n1. <b>Bold</b> and <i>italic</i>\n2. <code>x &lt; y</code>\n\n" +
		"<blockquote>Quoted\n\n</blockquote><a href=\"https://example.test/image.png\">Diagram</a>\n\n" +
		"&lt;script&gt;literal&lt;/script&gt;\n\nunsafe and <a href=\"https://example.test?a=1&amp;b=2\">safe</a>"
	if got := parseMAXMarkdown(source).html(); got != want {
		t.Fatalf("HTML = %q, want %q", got, want)
	}
}

func TestSplitMAXMarkdown(t *testing.T) {
	first := strings.Repeat("я", 2800) + "\n"
	second := strings.Repeat("&", 500) + "\n"
	source := "```\n" + first + second + "```\n\n[Docs](https://example.test)"
	want := []string{
		"<pre>" + first + "</pre>",
		"<pre>" + strings.Repeat("&amp;", 500) + "\n</pre>\n\n" +
			`<a href="https://example.test">Docs</a>`,
	}
	if got := parseMAXMarkdown(source).split(maxSendTextRunes); !slices.Equal(got, want) {
		t.Fatalf("HTML split did not preserve the code block, got %d parts", len(got))
	}
}
