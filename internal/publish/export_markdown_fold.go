package publish

import (
	"regexp"
	"strings"
	"unicode"

	"go.kenn.io/agentsview/internal/parser"
)

const markdownSegmentFold markdownSegmentType = "xml-fold"

var (
	foldACPStart = regexp.MustCompile(`^<user_request>\r?\n`)
	foldACPGap   = regexp.MustCompile(`\n</user_request>\r?\n\r?\n$`)
	foldACPOpen  = regexp.MustCompile(`^\r?\n`)
	foldACPEnd   = regexp.MustCompile(`\r?\n\r?\n\[T3 Code [0-9a-f]{16}\]\r?\n$`)
	foldT3Head   = []string{"t3_code_instructions"}
	foldT3Tail   = []string{"runtime_info", "pull_request_linking"}
	foldMuseHead = []string{"runtime_info", "pull_request_linking"}
)

const (
	foldRequestOpen  = "<user_request>"
	foldRequestClose = "</user_request>"
)

// Parse a message the way parseContent in frontend/src/lib/utils/content-parser.ts
// does: user turns fold harness envelopes, and the text between them is parsed on its own.
func parseMarkdownText(content string, hasToolUse, filtering, foldHarness bool) []markdownSegment {
	if foldHarness {
		if folds := markdownFoldMatches(content); len(folds) > 0 {
			return markdownSegmentsAroundFolds(content, folds, hasToolUse)
		}
	}
	return mergeThinkingSegments(buildMarkdownSegments(content, extractMarkdownMatches(content, nil, hasToolUse, filtering)))
}

func markdownSegmentsAroundFolds(text string, folds []markdownMatch, hasToolUse bool) []markdownSegment {
	var segments []markdownSegment
	pos := 0
	for _, fold := range folds {
		segments = append(segments, markdownGapSegments(text[pos:fold.Start], hasToolUse)...)
		segments = append(segments, fold.Segment)
		pos = fold.End
	}
	return append(segments, markdownGapSegments(text[pos:], hasToolUse)...)
}

func markdownGapSegments(gap string, hasToolUse bool) []markdownSegment {
	if strings.TrimSpace(gap) == "" {
		return nil
	}
	lead := len(gap) - len(strings.TrimLeftFunc(gap, unicode.IsSpace))
	if at := strings.LastIndex(gap[:lead], "\n"); at >= 0 {
		gap = gap[at+1:]
	}
	return parseMarkdownText(gap, hasToolUse, true, false)
}

// Length of the attachment paragraph before the prompt, which the UI strips before folding.
func userImageLeadLen(text string) int {
	body, _ := parser.SplitUserImageLines(text)
	return len(text) - len(body)
}

// Mirror foldedXmlMatches: envelopes only in the layouts T3 Code writes.
func markdownFoldMatches(text string) []markdownMatch {
	from := userImageLeadLen(text)
	if foldACPStart.MatchString(text[from:]) {
		// A request can quote an entire turn. Only consider the final block.
		const open = "<t3_code_instructions>"
		start := strings.LastIndex(text, open)
		if start < from || !foldACPGap.MatchString(text[from:start]) {
			return nil
		}
		head := markdownEnvelopeRun(text, start, foldT3Head, false)
		if head == nil {
			return nil
		}
		end := head[0].End
		body := text[start+len(open) : end-len("</t3_code_instructions>")]
		if !foldACPOpen.MatchString(body) || !foldACPEnd.MatchString(body) {
			return nil
		}
		next := end + leadingSpace(text, end)
		if next == len(text) {
			return head
		}
		if !strings.HasPrefix(text[next:], "<runtime_info>") {
			return nil
		}
		return append(head, markdownEnvelopeRun(text, next, foldT3Tail, false)...)
	}
	if muse := markdownEnvelopeRun(text, from, foldMuseHead, false); muse != nil {
		return muse
	}
	head := markdownEnvelopeRun(text, from, foldT3Head, false)
	if head == nil {
		return nil
	}
	requestStart := head[len(head)-1].End + leadingSpace(text, head[len(head)-1].End)
	bodyStart := requestStart + len(foldRequestOpen)
	if requestStart == 0 || text[requestStart-1] != '\n' ||
		!strings.HasPrefix(text[requestStart:], foldRequestOpen) ||
		!strings.HasPrefix(text[bodyStart:], "\n") && !strings.HasPrefix(text[bodyStart:], "\r\n") {
		return nil
	}
	closeLine := "\n" + foldRequestClose
	first := true
	for at := indexFrom(text, closeLine, bodyStart); at >= 0; first = false {
		afterRequest := at + len(closeLine)
		if first && afterRequest+leadingSpace(text, afterRequest) == len(text) {
			return head
		}
		if tail := markdownEnvelopeRun(text, afterRequest, foldT3Tail, true); tail != nil {
			return append(head, tail...)
		}
		at = indexFrom(text, closeLine, afterRequest)
	}
	return nil
}

// Match tags in order from `from` with only whitespace between them, or return nil.
// A head starts exactly at `from`; a tail may follow whitespace and must reach the end.
func markdownEnvelopeRun(text string, from int, tags []string, tail bool) []markdownMatch {
	var matches []markdownMatch
	pos := from
	for i, tag := range tags {
		start := pos
		if tail || i > 0 {
			start += leadingSpace(text, pos)
		}
		open, closeTag := "<"+tag+">", "</"+tag+">"
		if !strings.HasPrefix(text[start:], open) {
			return nil
		}
		bodyStart := start + len(open)
		closeAt := indexFrom(text, closeTag, bodyStart)
		reopenAt := indexFrom(text, open, bodyStart)
		if closeAt < 0 || (reopenAt >= 0 && reopenAt < closeAt) {
			return nil
		}
		pos = closeAt + len(closeTag)
		matches = append(matches, markdownMatch{Start: start, End: pos, Segment: markdownSegment{Type: markdownSegmentFold, Label: tag, Content: text[start:pos]}})
	}
	if tail && pos+leadingSpace(text, pos) < len(text) {
		return nil
	}
	return matches
}

func leadingSpace(text string, from int) int {
	rest := text[from:]
	return len(rest) - len(strings.TrimLeftFunc(rest, unicode.IsSpace))
}

func indexFrom(text, sub string, from int) int {
	at := strings.Index(text[from:], sub)
	if at < 0 {
		return -1
	}
	return from + at
}

// Find fenced code blocks like the transcript does: a fence closes at a run of
// at least as many backticks as opened it, so shorter fences nest inside.
// Each entry is [start, end, labelStart, labelEnd, contentStart, contentEnd].
func markdownCodeBlockIndexes(text string) [][]int {
	var blocks [][]int
	for i := 0; i < len(text); {
		if text[i] != '`' || !fenceLineStart(text, i) {
			i++
			continue
		}
		fence := backtickRun(text, i)
		if block := markdownCodeBlockAt(text, i, fence); block != nil {
			blocks = append(blocks, block)
			i = block[1]
			continue
		}
		i += fence
	}
	return blocks
}

func markdownCodeBlockAt(text string, start, fence int) []int {
	if fence < 3 {
		return nil
	}
	labelStart := start + fence
	labelEnd := labelStart
	for labelEnd < len(text) && text[labelEnd] != '\n' && text[labelEnd] != '`' {
		labelEnd++
	}
	if labelEnd >= len(text) || text[labelEnd] != '\n' {
		return nil
	}
	contentStart := labelEnd + 1
	for j := contentStart; j < len(text); {
		if text[j] != '`' {
			j++
			continue
		}
		run := backtickRun(text, j)
		if run >= fence && fenceLineStart(text, j) && blankRest(text, j+run) {
			return []int{start, j + run, labelStart, labelEnd, contentStart, j}
		}
		j += run
	}
	return nil
}

// A fence sits at a line start, after at most three spaces or tabs.
func fenceLineStart(text string, at int) bool {
	indent := 0
	for at > 0 && (text[at-1] == ' ' || text[at-1] == '\t') {
		at--
		indent++
	}
	return indent <= 3 && (at == 0 || text[at-1] == '\n')
}

// A closing fence has nothing but blanks after it on its line.
func blankRest(text string, from int) bool {
	end := indexFrom(text, "\n", from)
	if end < 0 {
		end = len(text)
	}
	return strings.Trim(text[from:end], " \t\r") == ""
}

func backtickRun(text string, from int) int {
	n := 0
	for from+n < len(text) && text[from+n] == '`' {
		n++
	}
	return n
}
