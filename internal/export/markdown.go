package export

import (
	"regexp"
	"strings"

	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
)

var (
	mdExportTagRe = regexp.MustCompile(`(?i)<(/?(?:session|child_session|subagent_session|subagent_anchor|message|thinking|code_block|skill|tool_call|arguments|tool_body|tool_result)(?:[\s>]|/>|$))`)
	mdMarkupRe    = regexp.MustCompile("<|```|~~~")
	mdLineEndings = strings.NewReplacer("\r\n", "\n", "\r", "\n")
	mdParser      = parser.New()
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
		var end int
		switch n := n.(type) {
		case *ast.HTMLBlock:
			end = n.Pos() + strings.IndexByte(s[n.Pos():], '<') + 1
		case *ast.RawHTML:
			indices := n.Value.Indices()
			end = indices[len(indices)-1].Stop
		}
		if entering && end > start {
			out.WriteString(s[start:n.Pos()] + strings.ReplaceAll(s[n.Pos():end], "<", "&lt;"))
			start = end
		}
		return ast.WalkContinue, nil
	})
	return out.String() + s[start:], doc
}
