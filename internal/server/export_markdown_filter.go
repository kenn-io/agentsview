package server

import (
	"strings"
	"unicode"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// Match transcript row classification and block visibility.
func markdownBlockVisible(msg db.Message, seg markdownSegment, hide map[string]bool) bool {
	if exportHookLabel(msg) != "" {
		return !hide["hook"]
	}
	if msg.IsSystem && !msg.IsCompactBoundary {
		return !hide["system"]
	}
	switch seg.Type {
	case markdownSegmentThinking, markdownSegmentTool, markdownSegmentCode:
		return !hide[string(seg.Type)]
	case markdownSegmentFold:
		return !hide["system"] && !hide[msg.Role]
	default:
		return !hide[msg.Role]
	}
}

// Mirror isSystemMessage before applying the View menu's block checkboxes.
func markdownHiddenRow(msg db.Message) bool {
	if msg.IsCompactBoundary {
		return false
	}
	switch markdownDelegationSubtype(msg) {
	case "skill_invocation", "continuation", "resume", "interrupted", "task_notification", "stop_hook", "peer_message", "hook_success", "hook_additional_context", "hook_cancelled", "stop_hook_summary":
		return false
	}
	return msg.IsSystem || db.IsSystemPrefixed(msg.Content, msg.Role)
}

// Mirror delegationSubtype in frontend/src/lib/utils/messages.ts.
func markdownDelegationSubtype(msg db.Message) string {
	if msg.SourceSubtype != "" && msg.SourceType != "SYSTEM_MESSAGE" {
		return msg.SourceSubtype
	}
	if !msg.IsSystem {
		return msg.SourceSubtype
	}
	content := msg.Content[markdownLeadingSpace(msg.Content, 0):]
	if strings.HasPrefix(content, "[Message] ") && strings.Contains(content, " sender=") && strings.Contains(content, " content=") {
		return "peer_message"
	}
	return msg.SourceSubtype
}

// Split user harness envelopes before parsing the gaps, matching segmentsAroundFolds.
func parseMarkdownSegmentsForExport(msg db.Message, visible bool) []markdownSegment {
	if !visible || msg.Role != "user" || exportHookLabel(msg) != "" {
		return parseMarkdownSegments(msg)
	}
	text, images := parser.SplitUserImageLines(msg.Content)
	folds := markdownEnvelopeMatches(text)
	if len(folds) == 0 {
		return parseMarkdownSegments(msg)
	}
	var segments []markdownSegment
	if images != "" {
		segments = append(segments, markdownSegment{Type: markdownSegmentText, Content: strings.Repeat(parser.ImageUnavailable+"\n", strings.Count(images, "\n")) + parser.ImageUnavailable})
	}
	appendGap := func(gap string) {
		prefix := markdownLeadingSpace(gap, 0)
		if prefix == len(gap) {
			return
		}
		if at := strings.LastIndexByte(gap[:prefix], '\n'); at >= 0 {
			gap = gap[at+1:]
		}
		segments = append(segments, mergeThinkingSegments(buildMarkdownSegments(gap, extractMarkdownMatches(gap, msg.HasToolUse)))...)
	}
	pos := 0
	for _, fold := range folds {
		appendGap(text[pos:fold.Start])
		segments = append(segments, fold.Segment)
		pos = fold.End
	}
	appendGap(text[pos:])
	return enrichMarkdownSegments(segments, msg.ToolCalls)
}

// Match JavaScript whitespace, including BOM and excluding U+0085.
func markdownLeadingSpace(text string, from int) int {
	return len(text[from:]) - len(strings.TrimLeftFunc(text[from:], func(r rune) bool { return r == '\uFEFF' || r != '\u0085' && unicode.IsSpace(r) }))
}

// Port the transcript's envelopeRun and foldedXmlMatches layout recognition.
func markdownEnvelopeRun(text string, from int, tags []string, tail bool) []markdownMatch {
	var matches []markdownMatch
	pos := from
	for _, tag := range tags {
		start := pos
		if tail || len(matches) > 0 {
			start += markdownLeadingSpace(text, pos)
		}
		open, closingTag := "<"+tag+">", "</"+tag+">"
		if !strings.HasPrefix(text[start:], open) {
			return nil
		}
		body := start + len(open)
		end := strings.Index(text[body:], closingTag)
		reopen := strings.Index(text[body:], open)
		if end < 0 || reopen >= 0 && reopen < end {
			return nil
		}
		end += body
		pos = end + len(closingTag)
		content := strings.TrimPrefix(text[body:end], "\n")
		if strings.HasPrefix(text[body:end], "\r\n") {
			content = text[body+2 : end]
		}
		if trimmed, ok := strings.CutSuffix(content, "\r\n"); ok {
			content = trimmed
		} else {
			content = strings.TrimSuffix(content, "\n")
		}
		matches = append(matches, markdownMatch{Start: start, End: pos, Segment: markdownSegment{Type: markdownSegmentFold, Label: tag, Content: content}})
	}
	if tail && pos+markdownLeadingSpace(text, pos) < len(text) {
		return nil
	}
	return matches
}

func markdownEnvelopeMatches(text string) []markdownMatch {
	tailTags := []string{"runtime_info", "pull_request_linking"}
	if muse := markdownEnvelopeRun(text, 0, tailTags, false); muse != nil {
		return muse
	}
	head := markdownEnvelopeRun(text, 0, []string{"t3_code_instructions"}, false)
	if head == nil {
		return nil
	}
	pos := head[len(head)-1].End
	start := pos + markdownLeadingSpace(text, pos)
	body := start + len("<user_request>")
	if start == 0 || text[start-1] != '\n' || !strings.HasPrefix(text[start:], "<user_request>") || body >= len(text) || (!strings.HasPrefix(text[body:], "\n") && !strings.HasPrefix(text[body:], "\r\n")) {
		return nil
	}
	const closingTag = "\n</user_request>"
	first := true
	for pos = body; pos < len(text); first = false {
		at := strings.Index(text[pos:], closingTag)
		if at < 0 {
			break
		}
		pos += at + len(closingTag)
		if first && pos+markdownLeadingSpace(text, pos) == len(text) {
			return head
		}
		if tail := markdownEnvelopeRun(text, pos, tailTags, true); tail != nil {
			return append(head, tail...)
		}
	}
	return nil
}
