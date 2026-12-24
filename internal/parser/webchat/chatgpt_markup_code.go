package webchat

import (
	"sort"
	"strings"

	"github.com/yuin/goldmark/v2/ast"
	goldparser "github.com/yuin/goldmark/v2/parser"
	"github.com/yuin/goldmark/v2/text"
	"go.kenn.io/agentsview/internal/parser"
)

// chatGPTCode indexes source lines in Markdown blocks and the contents of
// inline code spans, split at line breaks.
type chatGPTCode struct {
	blocks map[int]chatGPTCodeLine
	spans  []text.Index
}

type chatGPTCodeLine struct {
	start int
	kind  ast.CodeBlockKind
}

func findChatGPTCode(s string, offset int) chatGPTCode {
	code := chatGPTCode{blocks: map[int]chatGPTCodeLine{}}
	for kind, idx := range parser.MarkdownCodeRanges(maskVerbatimElements(s)) {
		if kind == parser.ChatGPTInlineCode {
			code.addSpan(s, idx, offset)
			continue
		}
		start := min(idx.Start, len(s))
		code.blocks[sourceLineStart(s, start)+offset] = chatGPTCodeLine{start + offset, kind}
	}
	sort.Slice(code.spans, func(a, b int) bool { return code.spans[a].Start < code.spans[b].Start })
	return code
}

func sourceLineStart(s string, pos int) int {
	return strings.LastIndexByte(s[:pos], '\n') + 1
}

// findChatGPTDraftCode parses the draft with the wrapper indentation removed
// and maps the result back to the original answer. A tentative closing tag
// inside code is part of the draft, so extend the view past it.
func findChatGPTDraftCode(s string, start int, indent string) *chatGPTCode {
	const closeTag = "</" + chatGPTDraftTag
	for search := start; ; {
		end := len(s)
		if next := indexTagFold(s[search:], closeTag); next >= 0 {
			search += next
			// A closing backtick can be on any later line of the
			// paragraph. A blank line ends that Markdown block.
			end = search
			for line := range strings.SplitAfterSeq(s[search:], "\n") {
				if strings.Trim(line, " \t\r\n") == "" {
					break
				}
				end += len(line)
			}
		}

		normalized, lines := draftSource(s[start:end], start, indent)
		code := findChatGPTCode(normalized, 0)
		code.restoreDraftOffsets(lines)
		if end == len(s) {
			return &code
		}
		for {
			next := indexTagFold(s[search:end], closeTag)
			if next < 0 {
				break
			}
			closeAt := search + next
			tag, ok := parseChatGPTTag(s, closeAt)
			if ok && tag.name == chatGPTDraftTag && !escapedAt(s, closeAt) && !code.contains(s, closeAt) {
				return &code
			}
			search = closeAt + len(closeTag)
		}
		search = end
	}
}

// draftLine maps normalized line positions back to the answer. content is
// the byte offset after the indentation removed from the original line.
type draftLine struct {
	normalized, original, content int
}

func draftSource(s string, offset int, indent string) (string, []draftLine) {
	var source strings.Builder
	var lines []draftLine
	original := offset
	for line := range strings.SplitAfterSeq(s, "\n") {
		body := strings.TrimPrefix(line, indent)
		if len(lines) == 0 {
			body = strings.TrimLeft(line, " \t")
		}
		content := original + len(line) - len(body)
		lines = append(lines, draftLine{source.Len(), original, content})
		source.WriteString(body)
		original += len(line)
	}
	return source.String(), lines
}

func (c *chatGPTCode) restoreDraftOffsets(lines []draftLine) {
	lineAt := func(pos int) draftLine {
		return lines[sort.Search(len(lines), func(i int) bool { return lines[i].normalized > pos })-1]
	}
	blocks := make(map[int]chatGPTCodeLine, len(c.blocks))
	for pos, block := range c.blocks {
		line := lineAt(pos)
		block.start += line.content - line.normalized
		blocks[line.original] = block
	}
	c.blocks = blocks
	for i, span := range c.spans {
		line := lineAt(span.Start)
		offset := line.content - line.normalized
		c.spans[i] = text.NewIndex(span.Start+offset, span.Stop+offset)
	}
}

func (c *chatGPTCode) contains(source string, pos int) bool {
	if _, ok := c.blocks[sourceLineStart(source, pos)]; ok {
		return true
	}
	i := sort.Search(len(c.spans), func(i int) bool { return c.spans[i].Stop > pos })
	return i < len(c.spans) && c.spans[i].Start <= pos
}

// codeLine takes code from the current Markdown view or from a fence
// whose indentation is relative to the widget layout.
func (c *chatGPTMarkupCleaner) codeLine(s string, start int, line string) (string, bool) {
	code := c.currentCode()
	block, inBlock := code.blocks[start]
	layout := c.inside && !c.draft
	fenced := inBlock && block.kind != ast.CodeBlockKindIndented
	fenceOpen := c.fence.node != nil
	if content, ok := c.fence.consume(line, len(c.indent), layout && !fenced); ok {
		next := start + len(line) + 1
		if fenceOpen && c.fence.node == nil && next < len(s) {
			if block, ok := code.blocks[next]; ok && block.kind != ast.CodeBlockKindIndented {
				// Resume the answer's Markdown after the layout-relative
				// closer, which the answer-wide parse treated as code.
				c.answerCode = findChatGPTCode(s[next:], next)
			}
		}
		return content, true
	}
	if !inBlock || layout && !fenced {
		return "", false
	}

	switch {
	case c.draft:
		line = strings.TrimPrefix(line, c.draftIndent)
	case layout:
		line = line[min(block.start-start, len(line)):]
	}
	return line, true
}

// Widget bodies use indentation for layout. A fence starts at its own layout
// depth, and every line in it is read relative to that depth.
type chatGPTLayoutFence struct {
	context goldparser.Context
	node    *ast.CodeBlock
	indent  int
}

func (f *chatGPTLayoutFence) consume(line string, indent int, canOpen bool) (string, bool) {
	if f.node == nil {
		content := line[indent:]
		if !canOpen || content == "" || content[0] != '`' && content[0] != '~' {
			return "", false
		}
		pc := goldparser.NewContext()
		pc.SetBlockOffset(0)
		reader := text.NewReader([]byte(content+"\n"), nil)
		node, _ := parser.ChatGPTFenceParser.Open(nil, reader, pc)
		if node == nil {
			return "", false
		}
		f.context, f.node, f.indent = pc, node.(*ast.CodeBlock), indent
		return content, true
	}

	content := line[min(indent, f.indent):]
	reader := text.NewReader([]byte(content+"\n"), nil)
	if parser.ChatGPTFenceParser.Continue(f.node, reader, f.context) == goldparser.Close {
		*f = chatGPTLayoutFence{}
	} else {
		// The cleaner writes the original line, so the AST does not
		// need to retain segments from earlier lines.
		f.node.Value.Truncate(0)
	}
	return content, true
}

// addSpan records the source range idx, split at line breaks.
func (c *chatGPTCode) addSpan(s string, idx text.Index, offset int) {
	start, stop := max(idx.Start, 0), min(idx.Stop, len(s))
	for start < stop {
		end := stop
		if nl := strings.IndexByte(s[start:stop], '\n'); nl >= 0 {
			end = start + nl
		}
		if end > start {
			c.spans = append(c.spans, text.NewIndex(start+offset, end+offset))
		}
		start = end + 1
	}
}

// spanAt reports whether inline code starts at i and where it ends. Spans
// that end at or before i are discarded.
func (c *chatGPTCode) spanAt(i int) (int, bool) {
	for len(c.spans) > 0 && c.spans[0].Stop <= i {
		c.spans = c.spans[1:]
	}
	if len(c.spans) > 0 && c.spans[0].Start == i {
		return c.spans[0].Stop, true
	}
	return 0, false
}

// maskVerbatimElements hides Markdown syntax inside CodeBlock and SVG bodies
// while retaining their source offsets and line breaks. Escaped tags and tags
// inside Markdown code stay visible to Goldmark.
func maskVerbatimElements(s string) []byte {
	source := []byte(s)
	var ranges []text.Index
	validRanges := false
	for i := 0; i < len(s); {
		k := strings.IndexByte(s[i:], '<')
		if k < 0 {
			break
		}
		i += k
		if !hasPrefixFold(s[i:], "<codeblock") && !hasPrefixFold(s[i:], "<svg") {
			i++
			continue
		}
		tag, ok := parseChatGPTTag(s, i)
		if !ok || tag.selfClose || !tag.isVerbatim() || escapedAt(s, i) {
			i++
			continue
		}
		// Masking an element can change which text Goldmark reads as code,
		// so the ranges are recomputed only after a mask is applied.
		if !validRanges {
			ranges = ranges[:0]
			for _, idx := range parser.MarkdownCodeRanges(source) {
				ranges = append(ranges, idx)
			}
			validRanges = true
		}
		insideCode := false
		for _, idx := range ranges {
			if idx.Start <= i && i < idx.Stop {
				insideCode = true
				break
			}
		}
		if insideCode {
			i++
			continue
		}
		end, _ := tag.verbatimEnd(s)
		for j := tag.end; j < end; j++ {
			if source[j] != '\n' {
				source[j] = 'x'
			}
		}
		i = end
		validRanges = false
	}
	return source
}

// escapedAt reports whether s[i] follows an odd run of backslashes, which
// makes it a literal character.
func escapedAt(s string, i int) bool {
	n := 0
	for j := i - 1; j >= 0 && s[j] == '\\'; j-- {
		n++
	}
	return n%2 == 1
}

func normalizeChatGPTProse(s string) string {
	normalized := parser.NormalizeUnicode(s)
	if normalized == s || (!strings.Contains(s, "```") && !strings.Contains(s, "~~~")) {
		return normalized
	}
	var out strings.Builder
	pos := 0
	for kind, idx := range parser.MarkdownCodeRanges([]byte(s)) {
		if kind != ast.CodeBlockKindFenced {
			continue
		}
		out.WriteString(parser.NormalizeUnicode(s[pos:idx.Start]))
		out.WriteString(s[idx.Start:idx.Stop])
		pos = idx.Stop
	}
	out.WriteString(parser.NormalizeUnicode(s[pos:]))
	return out.String()
}
