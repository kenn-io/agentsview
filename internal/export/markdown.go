package export

import (
	"regexp"
	"strings"

	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/extension"
	"github.com/yuin/goldmark/v2/parser"
)

// Batch only lines where no < can fall inside a code span.
const (
	mdSimpleSpan = `(?:\x60[^\x60<~\n]+\x60)`
	mdLineStart  = `(?:[^ \t\x60~\\\n]|\\[^\x60~\n])`
	mdLineChar   = `(?:[^\x60~\\\n]|\\[^\x60~\n])`
	mdHTMLLine   = `[ \t]*(?:` + mdLineStart + mdSimpleSpan + `?|` + mdSimpleSpan + `)(?:` + mdLineChar + mdSimpleSpan + `?)*`
)

var (
	mdExportTagRe = regexp.MustCompile(`<(/?(?:session|child_session|subagent_session|subagent_anchor|message|thinking|code_block|skill|tool_call|arguments|tool_body|tool_result)(?:[\s>]|/>|$))`)
	mdHTMLLinesRe = regexp.MustCompile(`^(?:` + mdHTMLLine + `(?:\n|$))+`)
	mdMarkupRe    = regexp.MustCompile("<|```|~~~")
	mdLineEndings = strings.NewReplacer("\r\n", "\n", "\r", "\n")
	mdParser      = parser.New(parser.WithExtensions(extension.NewTableParser()))
)

// MarkdownMessage returns message text for a Markdown export as written, except
// that HTML outside code stays escaped and an open code fence is closed, so
// nothing in it reaches the next message.
func MarkdownMessage(s string) string {
	s = mdExportTagRe.ReplaceAllString(mdLineEndings.Replace(s), "&lt;$1")
	if !mdMarkupRe.MatchString(s) {
		return s
	}
	escaped, doc := escapeMarkdownHTML(s)
	// Removing a block opener can reveal Markdown code or another HTML block.
	for escaped != s {
		s = escaped
		escaped, doc = escapeMarkdownHTML(s)
	}
	// Only an open fence takes in the paragraph the parse adds.
	block, ok := doc.LastChild().(*ast.CodeBlock)
	if !ok {
		return s
	}
	opener := s[block.Pos():]
	return s + "\n" + opener[:len(opener)-len(strings.TrimLeft(opener, opener[:1]))]
}

// escapeMarkdownHTML escapes each < that Markdown reads as HTML. The document
// it returns is s followed by a paragraph.
func escapeMarkdownHTML(s string) (string, ast.Node) {
	doc := mdParser.ParseStringSource(s + "\n\nend")
	var out strings.Builder
	start := 0
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		end, status := markdownHTMLEnd(s, n)
		if entering && end > start {
			out.WriteString(s[start:n.Pos()] + strings.ReplaceAll(s[n.Pos():end], "<", "&lt;"))
			start = end
		}
		return status, nil
	})
	return out.String() + s[start:], doc
}

// Stop before possible code: removing an HTML opener can change how later blocks parse.
func markdownHTMLEnd(s string, n ast.Node) (int, ast.WalkStatus) {
	switch n := n.(type) {
	case *ast.HTMLBlock:
		lines := n.Value.Segments()
		text := s[n.Pos():min(len(s), lines[len(lines)-1].Stop)]
		end := max(len(mdHTMLLinesRe.FindString(text)), strings.IndexByte(text, '<')+1)
		if end < len(text) {
			return n.Pos() + end, ast.WalkStop
		}
		return n.Pos() + end, ast.WalkContinue
	case *ast.RawHTML:
		indices := n.Value.Indices()
		return indices[len(indices)-1].Stop, ast.WalkContinue
	}
	return 0, ast.WalkContinue
}
