package parser

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"html"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// ChatGPT answers carry two generations of rich-content markup in their text
// parts:
//
//   - Private-use markers, for example U+E200 "cite" U+E202 "turn0search1"
//     U+E201, used for citations, entities, links, and widgets.
//   - Intelligent UI components (from October 2026), written as JSX-like
//     tags: <Cite/>, <Entity/>, <Link/>, <CodeBlock>, and layout widgets
//     such as <box>, <grid>, and <text>.
//
// cleanChatGPTMarkup rewrites both into plain markdown. Citations that the
// message's content_references resolve become their markdown links; markup
// with no text equivalent (image searches, maps, file citations) is dropped;
// layout widgets keep only their text. Code blocks and inline code, as
// goldmark finds them, are copied unchanged.

// chatGPTContentRef is the part of a content_references entry the cleanup
// reads: grouped_webpages entries map search results to a markdown citation.
type chatGPTContentRef struct {
	Type  string         `json:"type"`
	Alt   string         `json:"alt"`
	Items []chatGPTGroup `json:"items"`
}

type chatGPTGroup struct {
	Refs []chatGPTRefID `json:"refs"`
}

type chatGPTRefID struct {
	RefType  string `json:"ref_type"`
	RefIndex int    `json:"ref_index"`
}

// chatGPTCitations maps search results to the markdown that
// grouped_webpages gives for them: byKey holds each item's results as one
// key from citationKey, and byRef each single result.
type chatGPTCitations struct {
	byKey, byRef map[string]string
}

func newChatGPTCitations(refs []jsontext.Value) chatGPTCitations {
	out := chatGPTCitations{byKey: map[string]string{}, byRef: map[string]string{}}
	for _, raw := range refs {
		var ref chatGPTContentRef
		// Entries vary by type; one that does not decode is skipped.
		if json.Unmarshal(raw, &ref) != nil || ref.Type != "grouped_webpages" || ref.Alt == "" {
			continue
		}
		for _, item := range ref.Items {
			ids := make([]string, 0, len(item.Refs))
			for _, r := range item.Refs {
				ids = append(ids, r.RefType+":"+strconv.Itoa(r.RefIndex))
			}
			key := citationKey(ids)
			if _, ok := out.byKey[key]; !ok {
				out.byKey[key] = ref.Alt
			}
			for id := range strings.SplitSeq(key, ",") {
				if _, ok := out.byRef[id]; !ok && id != "" {
					out.byRef[id] = ref.Alt
				}
			}
		}
	}
	return out
}

// chatGPTRefPattern matches a citation reference such as turn3search12. The
// turn number differs between the text and the metadata, so only the result
// type and index identify it.
var chatGPTRefPattern = regexp.MustCompile(`turn\d+([a-z]+)(\d+)`)

// lookup returns the markdown for a citation's references. A citation that
// matches one item exactly takes that item's markdown; otherwise each
// reference resolves on its own, a page cited by several references appears
// once, and references with no metadata are dropped.
func (c chatGPTCitations) lookup(text string) string {
	if len(c.byRef) == 0 {
		return ""
	}
	var ids []string
	for _, m := range chatGPTRefPattern.FindAllStringSubmatch(text, -1) {
		ids = append(ids, m[1]+":"+cmp.Or(strings.TrimLeft(m[2], "0"), "0"))
	}
	if len(ids) == 0 {
		return ""
	}
	if alt, ok := c.byKey[citationKey(slices.Clone(ids))]; ok {
		return alt
	}
	var alts []string
	for _, id := range ids {
		alt := c.byRef[id]
		if alt != "" && !slices.Contains(alts, alt) {
			alts = append(alts, alt)
		}
	}
	return strings.Join(alts, " ")
}

func citationKey(ids []string) string {
	for i, id := range ids {
		if typ, idx, ok := strings.Cut(id, ":"); ok {
			ids[i] = typ + ":" + cmp.Or(strings.TrimLeft(idx, "0"), "0")
		}
	}
	slices.Sort(ids)
	return strings.Join(ids, ",")
}

const (
	puaStart = ''
	puaEnd   = ''
	puaSep   = ''
)

// Tag and attribute names are matched case-insensitively: parseChatGPTTag
// lowercases them, so every name below is lowercase.

// chatGPTLayoutTags are Intelligent UI layout and widget tags that have no
// HTML meaning in an answer, so they are always component markup.
var chatGPTLayoutTags = map[string]bool{
	"box": true, "row": true, "col": true, "grid": true, "grid-item": true,
	"card": true, "badge": true, "list": true, "list-item": true,
	"table-row": true, "table-cell": true, "text": true, "caption": true,
	"title": true, "icon": true, "divider": true, "spacer": true,
	"radio": true, "checkbox": true,
}

// chatGPTHTMLVoidTags are layout tags that are also HTML void elements. HTML
// writes them with no closing tag, so one counts as a widget only with JSX
// attributes or inside another widget; otherwise a table's <col> would leave
// the rest of the answer inside an open component.
var chatGPTHTMLVoidTags = map[string]bool{"col": true}

// chatGPTInlineTags are components that stand for text within a line, so
// whitespace before one is authored, such as a nested list's indentation.
var chatGPTInlineTags = map[string]bool{
	"cite": true, "memorycite": true, "filecite": true, "entity": true,
	"link": true,
}

// chatGPTDroppedTags render a visual with no text equivalent in the export.
var chatGPTDroppedTags = map[string]bool{
	"memorycite": true, "filecite": true, "asyncimage": true,
	"asyncimagegroup": true, "chart": true, "icon": true, "divider": true,
	"spacer": true,
}

type chatGPTTag struct {
	name      string
	attrs     map[string]string
	closing   bool
	selfClose bool
	jsx       bool // an attribute has a JSX {...} value
	end       int  // index just past '>'
	// truncated reports that the tag ran to the end of the text before it
	// closed; valued, that an attribute value had begun.
	truncated, valued bool
}

// parseChatGPTTag reads a tag starting at s[i] == '<'.
func parseChatGPTTag(s string, i int) (chatGPTTag, bool) {
	t := chatGPTTag{}
	j := i + 1
	if j < len(s) && s[j] == '/' {
		t.closing = true
		j++
	}
	start := j
	if j >= len(s) || !isASCIILetter(s[j]) {
		return t, false
	}
	for j < len(s) && (isASCIILetter(s[j]) || isASCIIDigit(s[j]) || s[j] == '-' || s[j] == '_') {
		j++
	}
	t.name = strings.ToLower(s[start:j])
	for {
		for j < len(s) && isSpaceByte(s[j]) {
			j++
		}
		if j >= len(s) {
			t.truncated = true
			return t, false
		}
		switch {
		case s[j] == '>':
			t.end = j + 1
			return t, true
		case s[j] == '/' && j+1 < len(s) && s[j+1] == '>':
			t.selfClose = true
			t.end = j + 2
			return t, true
		case t.closing:
			return t, false
		}
		nameStart := j
		for j < len(s) && (isASCIILetter(s[j]) || isASCIIDigit(s[j]) || s[j] == '-' || s[j] == '_' || s[j] == ':') {
			j++
		}
		if j == nameStart {
			return t, false
		}
		name := strings.ToLower(s[nameStart:j])
		value := "true"
		if j < len(s) && s[j] == '=' {
			t.valued = true
			j++
			if j >= len(s) {
				t.truncated = true
				return t, false
			}
			switch s[j] {
			case '"', '\'':
				q := s[j]
				k := strings.IndexByte(s[j+1:], q)
				if k < 0 {
					t.truncated = true
					return t, false
				}
				value = html.UnescapeString(s[j+1 : j+1+k])
				j += k + 2
			case '{':
				k := skipJSXExpression(s, j)
				if k < 0 {
					t.truncated = true
					return t, false
				}
				value = s[j+1 : k-1]
				t.jsx = true
				j = k
			default:
				// Both widgets and HTML can have unquoted attributes.
				k := j
				for k < len(s) && !isSpaceByte(s[k]) && s[k] != '>' && s[k] != '/' && s[k] != '<' {
					k++
				}
				if k == j {
					return t, false
				}
				value = s[j:k]
				j = k
			}
		}
		if t.attrs == nil {
			t.attrs = map[string]string{}
		}
		t.attrs[name] = value
	}
}

// skipJSXExpression returns the index just past the brace that closes the
// one at s[i], skipping braces inside string literals, or -1.
func skipJSXExpression(s string, i int) int {
	depth := 0
	for j := i; j < len(s); j++ {
		switch s[j] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return j + 1
			}
		case '"', '\'':
			q := s[j]
			for j++; j < len(s) && s[j] != q; j++ {
				if s[j] == '\\' {
					j++
				}
			}
			if j >= len(s) {
				return -1
			}
		}
	}
	return -1
}

// indexTagFold returns the index of the first match of tag in s, ignoring
// ASCII case, or -1. tag starts with '<'.
func indexTagFold(s, tag string) int {
	for i := 0; ; i++ {
		k := strings.IndexByte(s[i:], '<')
		if k < 0 {
			return -1
		}
		i += k
		if hasPrefixFold(s[i:], tag) {
			return i
		}
	}
}

// hasPrefixFold reports whether s starts with prefix, ignoring ASCII case.
func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }
func isSpaceByte(b byte) bool  { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

// isComponent reports whether t is ChatGPT component markup rather than HTML
// an answer may legitimately contain: a known component name, or a tag with a
// JSX {...} attribute value.
func (t chatGPTTag) isComponent() bool {
	if t.name == "link" {
		// HTML <link> is a void element with an href; the component has a url.
		_, url := t.attrs["url"]
		return url || t.jsx
	}
	return t.isKnown() || t.jsx
}

// isKnown reports whether t names a component this cleaner handles.
func (t chatGPTTag) isKnown() bool {
	return chatGPTLayoutTags[t.name] || chatGPTDroppedTags[t.name] || chatGPTInlineTags[t.name] ||
		t.name == chatGPTDraftTag || t.isVerbatim()
}

// interrupted reports whether t, which failed to parse, is a component tag
// cut off by the end of an interrupted answer: it ran to the end of the text
// and either names a known component or had begun an attribute value. Text
// such as "A <B and C" is neither, and stays.
func (t chatGPTTag) interrupted() bool {
	if !t.truncated || t.name == "" {
		return false
	}
	return t.isKnown() || t.valued && t.jsx
}

// chatGPTMarkupCleaner holds the state of one cleanup pass.
type chatGPTMarkupCleaner struct {
	cites chatGPTCitations
	out   strings.Builder
	line  strings.Builder // the output line being built
	// The first and last protected inline-code bytes bound layout trimming.
	inlineStart, inlineEnd int
	// inside reports that the current line started inside an open
	// component; touched, that it holds component markup.
	inside, touched bool
	// layoutLead reports that the current line opens with a component that
	// is not inline, so whitespace before it is widget layout.
	layoutLead bool
	// dropped reports that the last line was dropped after a blank line, so
	// a blank line right after it would double the gap.
	dropped bool
	open    []chatGPTOpenTag
	// indent is the leading whitespace of the current source line.
	indent string
	// Draft lines retain indentation relative to their WritingBlock.
	draft       bool
	draftIndent string
	// verbatim reports that the current line is a line of a code block,
	// written as it is.
	verbatim   bool
	answerCode chatGPTCode
	fence      chatGPTLayoutFence
}

type chatGPTOpenTag struct {
	name, suffix string
	// Drafts have their own Markdown view and indentation.
	indent string
	code   *chatGPTCode
}

const chatGPTDraftTag = "writingblock"

func cleanChatGPTMarkup(s string, refs []jsontext.Value) string {
	if !strings.ContainsAny(s, "<\ue200\ue201\ue202") {
		return s
	}
	c := &chatGPTMarkupCleaner{cites: newChatGPTCitations(refs)}
	c.run(s)
	out := c.out.String()
	if !strings.HasSuffix(s, "\n") {
		out = strings.TrimRight(out, "\n")
	}
	return out
}

func (c *chatGPTMarkupCleaner) run(s string) {
	c.answerCode = findChatGPTCode(s, 0)
	lineStart := true
	for i := 0; i < len(s); {
		if lineStart {
			line, _, _ := strings.Cut(s[i:], "\n")
			c.startLine(line)
			if protected, ok := c.codeLine(s, i, line); ok {
				c.verbatim = true
				c.line.WriteString(protected)
				i += len(line)
				if i == len(s) {
					break
				}
			}
		}
		lineStart = false
		if end, ok := c.currentCode().spanAt(i); ok {
			if c.inlineEnd == 0 {
				c.inlineStart = c.line.Len()
			}
			c.line.WriteString(s[i:end])
			c.inlineEnd = c.line.Len()
			i = end
			continue
		}
		switch {
		case s[i] == '\n':
			if c.flushLine() {
				c.out.WriteByte('\n')
			}
			i++
			lineStart = true
		case s[i] == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]):
			// A backslash escape keeps the next character literal, so an
			// escaped tag is text.
			c.line.WriteString(s[i : i+2])
			i += 2
		case strings.HasPrefix(s[i:], string(puaStart)):
			i += len(string(puaStart))
			if end := strings.IndexRune(s[i:], puaEnd); end >= 0 {
				c.line.WriteString(c.puaReplacement(s[i : i+end]))
				i += end + len(string(puaEnd))
			}
		case strings.HasPrefix(s[i:], string(puaEnd)), strings.HasPrefix(s[i:], string(puaSep)):
			i += len(string(puaEnd))
		case s[i] == '<':
			i = c.replaceTag(s, i)
		default:
			c.line.WriteByte(s[i])
			i++
		}
	}
	c.flushLine()
}

// replaceTag consumes a component, or writes a literal '<' and advances one byte.
func (c *chatGPTMarkupCleaner) replaceTag(s string, i int) int {
	tag, ok := parseChatGPTTag(s, i)
	if !ok && tag.interrupted() {
		return len(s)
	}

	closeIndex := -1
	if ok && tag.closing {
		for j, open := range slices.Backward(c.open) {
			if open.name == tag.name {
				closeIndex = j
				break
			}
		}
	}
	if !ok || closeIndex < 0 && !c.isComponent(tag) {
		c.line.WriteByte('<')
		return i + 1
	}

	c.touched = true
	if !chatGPTInlineTags[tag.name] && strings.TrimSpace(c.line.String()) == "" {
		c.layoutLead = true
	}
	switch {
	case tag.closing:
		if closeIndex >= 0 {
			c.line.WriteString(c.open[closeIndex].suffix)
			c.open = c.open[:closeIndex]
		}
	case tag.isVerbatim() && !tag.selfClose:
		return c.writeVerbatimElement(s, i, tag)
	case tag.name == chatGPTDraftTag && !tag.selfClose:
		c.open = append(c.open, chatGPTOpenTag{
			name:   tag.name,
			indent: c.indent,
			code:   findChatGPTDraftCode(s, tag.end, c.indent),
		})
		if !c.draft {
			c.draft, c.draftIndent = true, c.indent
		}
	default:
		c.openTag(tag)
	}
	return tag.end
}

// isComponent reports whether t is component markup where it appears: an
// HTML void element name is a widget only with JSX attributes or inside
// another widget.
func (c *chatGPTMarkupCleaner) isComponent(t chatGPTTag) bool {
	if chatGPTHTMLVoidTags[t.name] && !t.jsx {
		return slices.ContainsFunc(c.open, func(o chatGPTOpenTag) bool {
			return !chatGPTInlineTags[o.name] && o.name != chatGPTDraftTag
		})
	}
	return t.isComponent()
}

// startLine resets the per-line state for a source line.
func (c *chatGPTMarkupCleaner) startLine(line string) {
	c.inside, c.touched, c.verbatim, c.layoutLead = len(c.open) > 0, false, false, false
	c.indent = line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	draft := c.currentDraft()
	c.draft, c.draftIndent = draft.code != nil, draft.indent
}

func (c *chatGPTMarkupCleaner) currentDraft() chatGPTOpenTag {
	for _, tag := range slices.Backward(c.open) {
		if tag.code != nil {
			return tag
		}
	}
	return chatGPTOpenTag{}
}

func (c *chatGPTMarkupCleaner) currentCode() *chatGPTCode {
	if code := c.currentDraft().code; code != nil {
		return code
	}
	return &c.answerCode
}

func isASCIIPunct(b byte) bool {
	return b > ' ' && b < 0x7f && !isASCIILetter(b) && !isASCIIDigit(b)
}

func (t chatGPTTag) isVerbatim() bool {
	return t.name == "codeblock" || t.name == "svg"
}

func (t chatGPTTag) verbatimEnd(s string) (bodyEnd, next int) {
	closeTag := "</" + t.name + ">"
	if end := indexTagFold(s[t.end:], closeTag); end >= 0 {
		return t.end + end, t.end + end + len(closeTag)
	}
	return len(s), len(s)
}

// writeVerbatimElement renders a CodeBlock as fenced code or skips an SVG.
func (c *chatGPTMarkupCleaner) writeVerbatimElement(s string, start int, tag chatGPTTag) int {
	end, next := tag.verbatimEnd(s)
	if _, ok := c.answerCode.blocks[sourceLineStart(s, start)]; ok && next < len(s) {
		// The answer-wide parse saw Markdown code here, so masking may
		// have skipped this element. Its body cannot open code past it.
		c.answerCode = findChatGPTCode(s[next:], next)
	}
	body := s[tag.end:end]
	if tag.name == "codeblock" {
		c.flushLine()
		if c.out.Len() > 0 && !strings.HasSuffix(c.out.String(), "\n") {
			c.out.WriteByte('\n')
		}
		fence := codeFenceFor(body)
		c.out.WriteString(fence + tag.attrs["language"] + "\n")
		c.out.WriteString(strings.Trim(body, "\n"))
		c.out.WriteString("\n" + fence + "\n")
		c.dropped = false
	}
	return next
}

// codeFenceFor returns a backtick fence longer than every backtick run in
// body, so no line of body can close it.
func codeFenceFor(body string) string {
	longest := 0
	for run := range strings.FieldsFuncSeq(body, func(r rune) bool { return r != '`' }) {
		longest = max(longest, len(run))
	}
	return strings.Repeat("`", max(3, longest+1))
}

func (c *chatGPTMarkupCleaner) openTag(t chatGPTTag) {
	switch {
	case t.name == "cite":
		ref := t.attrs["refs"] + " " + t.attrs["ref"]
		c.line.WriteString(c.cites.lookup(ref))
		return
	case t.name == "entity":
		c.line.WriteString(t.attrs["value"])
		return
	case t.name == "link":
		url, title := t.attrs["url"], t.attrs["title"]
		if t.selfClose {
			c.line.WriteString(markdownLink(title, url))
			return
		}
		if url != "" {
			c.push(t, "[", "]("+url+")")
			return
		}
	case chatGPTDroppedTags[t.name]:
		return
	case t.name == "checkbox":
		prefix := "[ ] "
		if t.attrs["checked"] == "true" {
			prefix = "[x] "
		}
		if t.selfClose {
			c.line.WriteString(prefix)
			return
		}
		c.push(t, prefix, "")
		return
	case t.name == "list-item":
		c.push(t, "- ", "")
		return
	case t.name == "title" || t.name == "text" && isBoldWeight(t.attrs["weight"]):
		c.push(t, "**", "**")
		return
	}
	c.push(t, "", "")
}

func (c *chatGPTMarkupCleaner) push(t chatGPTTag, prefix, suffix string) {
	if t.selfClose {
		return
	}
	c.line.WriteString(prefix)
	c.open = append(c.open, chatGPTOpenTag{name: t.name, suffix: suffix})
}

func isBoldWeight(w string) bool {
	return w == "bold" || w == "semibold"
}

func markdownLink(title, url string) string {
	if url == "" {
		return title
	}
	if title == "" {
		title = url
	}
	return "[" + title + "](" + url + ")"
}

// puaReplacement converts the body of one private-use marker: the kind,
// then fields separated by U+E202.
func (c *chatGPTMarkupCleaner) puaReplacement(body string) string {
	fields := strings.Split(body, string(puaSep))
	switch fields[0] {
	case "cite":
		return c.cites.lookup(strings.Join(fields[1:], " "))
	case "entity":
		if len(fields) < 2 {
			return ""
		}
		var parts []string
		if json.Unmarshal([]byte(fields[1]), &parts) != nil || len(parts) < 2 {
			return ""
		}
		return parts[1]
	case "url":
		if len(fields) < 3 {
			return ""
		}
		return markdownLink(fields[1], fields[2])
	default:
		return ""
	}
}

// flushLine writes the current line and reports whether it kept one. A code
// block line is written as it is. Authored text inside a text tag keeps its
// indentation, less the tag's own. A line that sits inside a component or
// opens with one that is not inline is trimmed, since widget indentation
// would otherwise read as an indented code block; any other line that held
// markup keeps its authored indentation, such as a nested list item's. A line
// that held nothing but markup is dropped.
func (c *chatGPTMarkupCleaner) flushLine() bool {
	line := c.line.String()
	c.line.Reset()
	leftLimit, rightLimit := len(line), 0
	if c.inlineEnd > 0 {
		leftLimit, rightLimit = c.inlineStart, c.inlineEnd
	}
	c.inlineStart, c.inlineEnd = 0, 0
	left, right := 0, len(line)
	switch {
	case c.verbatim:
		c.dropped = false
		c.out.WriteString(line)
		return true
	case c.draft:
		left = leftLimit - len(strings.TrimPrefix(line[:leftLimit], c.draftIndent))
		right = rightLimit + len(strings.TrimRight(line[rightLimit:], " \t"))
	case c.inside || c.layoutLead:
		left = leftLimit - len(strings.TrimLeftFunc(line[:leftLimit], unicode.IsSpace))
		right = rightLimit + len(strings.TrimRightFunc(line[rightLimit:], unicode.IsSpace))
	case c.touched:
		right = rightLimit + len(strings.TrimRight(line[rightLimit:], " \t"))
	}
	line = line[min(left, right):right]
	blank := rightLimit == 0 && strings.TrimSpace(line) == ""
	if c.touched && blank {
		out := c.out.String()
		c.dropped = c.dropped || out == "" || strings.HasSuffix(out, "\n\n")
		return false
	}
	if blank && c.dropped {
		return false
	}
	c.dropped = false
	c.out.WriteString(line)
	return true
}
