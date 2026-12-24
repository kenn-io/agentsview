package parser

import (
	"bytes"
	"iter"
	"strings"

	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
	"github.com/yuin/goldmark/v2/text"
	"github.com/yuin/goldmark/v2/util"
)

// codeFenceFor returns a backtick fence longer than every backtick run in
// body, so no line of body can close it.
func codeFenceFor(body string) string {
	longest := 0
	for run := range strings.FieldsFuncSeq(body, func(r rune) bool { return r != '`' }) {
		longest = max(longest, len(run))
	}
	return strings.Repeat("`", max(3, longest+1))
}

const chatGPTInlineCode ast.CodeBlockKind = 0

var chatGPTFenceParser = parser.NewFencedCodeBlockParser()

// chatGPTMarkdown parses CommonMark without HTML blocks. A line that opens
// with a component tag such as <box> would otherwise start an HTML block,
// and the markdown inside the widget, code included, would go unparsed.
var chatGPTMarkdown = parser.New(
	parser.WithDefaultParsers(false),
	parser.WithBlockParsers(
		util.Prioritized(parser.NewSetextHeadingParser(), 100),
		util.Prioritized(parser.NewThematicBreakParser(), 200),
		util.Prioritized(parser.NewListParser(), 300),
		util.Prioritized(parser.NewListItemParser(), 400),
		util.Prioritized(parser.NewCodeBlockParser(), 500),
		util.Prioritized(parser.NewATXHeadingParser(), 600),
		util.Prioritized(chatGPTFenceParser, 700),
		util.Prioritized(parser.NewBlockquoteParser(), 800),
		util.Prioritized(parser.NewParagraphParser(), 1000),
	),
	parser.WithInlineParsers(
		util.Prioritized(parser.NewCodeSpanParser(), 100),
		util.Prioritized(parser.NewLinkParser(), 200),
		util.Prioritized(parser.NewAutoLinkParser(), 300),
		util.Prioritized(parser.NewRawHTMLParser(), 400),
		util.Prioritized(parser.NewEmphasisParser(), 500),
	),
	parser.WithParagraphTransformers(
		util.Prioritized(parser.LinkReferenceParagraphTransformer, 100),
	),
)

// markdownCodeRanges yields source positions for code recognized by Goldmark.
func markdownCodeRanges(source []byte) iter.Seq2[ast.CodeBlockKind, text.Index] {
	return func(yield func(ast.CodeBlockKind, text.Index) bool) {
		_ = ast.Walk(chatGPTMarkdown.Parse(source), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
			if !entering {
				return ast.WalkContinue, nil
			}
			switch n := node.(type) {
			case *ast.CodeBlock:
				for _, seg := range n.Value.Segments() {
					if !yield(n.CodeBlockKind, text.NewIndexFromSegment(seg)) {
						return ast.WalkStop, nil
					}
				}
			case *ast.CodeSpan:
				if !n.Value.IsOwned() {
					if !yieldChatGPTSpanRanges(source, n.Value.Indices(), yield) {
						return ast.WalkStop, nil
					}
				}
			default:
				return ast.WalkContinue, nil
			}
			return ast.WalkSkipChildren, nil
		})
	}
}

func yieldChatGPTSpanRanges(source []byte, indices []text.Index, yield func(ast.CodeBlockKind, text.Index) bool) bool {
	for i, idx := range indices {
		if i > 0 {
			// Goldmark strips paragraph indentation before parsing inline
			// code. Keep the continuation line's original spaces.
			idx.Start = len(bytes.TrimRight(source[:idx.Start], " \t"))
		}
		if !yield(chatGPTInlineCode, idx) {
			return false
		}
	}
	if len(indices) > 0 {
		stop := indices[len(indices)-1].Stop
		if stop > 0 && source[stop-1] == '\n' {
			// A closing delimiter can be the first token on its line,
			// in which case Goldmark omits the empty final segment.
			rest := bytes.TrimLeft(source[stop:], " \t")
			if len(rest) > 0 && rest[0] == '`' {
				return yield(chatGPTInlineCode, text.NewIndex(stop, len(source)-len(rest)))
			}
		}
	}
	return true
}
