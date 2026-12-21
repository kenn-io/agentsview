package server

import (
	"regexp"
	"strings"
	"unicode"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// Match transcript row classification and block visibility.
func markdownBlockVisible(msg db.Message, seg markdownSegment, hide map[string]bool) bool {
	if len(hide) == 0 {
		return true
	}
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

func parseMarkdownSegmentsForExport(msg db.Message, transcript bool) []markdownSegment {
	if !transcript || exportHookLabel(msg) != "" {
		return parseMarkdownSegments(msg)
	}
	var segments []markdownSegment
	text := msg.Content
	if msg.Role == "user" {
		var images string
		text, images = parser.SplitUserImageLines(text)
		if images != "" {
			segments = append(segments, markdownSegment{Type: markdownSegmentText, Content: strings.Repeat(parser.ImageUnavailable+"\n", strings.Count(images, "\n")) + parser.ImageUnavailable})
		}
	}
	var folds []markdownMatch
	if msg.Role == "user" {
		folds = markdownEnvelopeMatches(text)
	}
	appendGap := func(gap string) {
		if strings.TrimSpace(gap) == "" {
			return
		}
		parts := buildMarkdownSegments(gap, extractMarkdownMatchesMode(gap, msg.HasToolUse, true))
		segments = append(segments, mergeThinkingSegments(parts)...)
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

// Port the transcript's envelopeRun and foldedXmlMatches layout recognition.
func markdownEnvelopeRun(text string, from int, tags []string, tail bool) []markdownMatch {
	var matches []markdownMatch
	pos := from
	for _, tag := range tags {
		start := pos
		if tail || len(matches) > 0 {
			start += len(text[pos:]) - len(strings.TrimLeftFunc(text[pos:], unicode.IsSpace))
		}
		open, close := "<"+tag+">", "</"+tag+">"
		if !strings.HasPrefix(text[start:], open) {
			return nil
		}
		body := start + len(open)
		end := strings.Index(text[body:], close)
		reopen := strings.Index(text[body:], open)
		if end < 0 || reopen >= 0 && reopen < end {
			return nil
		}
		end += body
		pos = end + len(close)
		content := strings.TrimPrefix(text[body:end], "\n")
		if strings.HasPrefix(text[body:end], "\r\n") {
			content = text[body+2 : end]
		}
		content = strings.TrimSuffix(strings.TrimSuffix(content, "\n"), "\r")
		matches = append(matches, markdownMatch{Start: start, End: pos, Segment: markdownSegment{Type: markdownSegmentFold, Label: tag, Content: content}})
	}
	if tail && strings.TrimSpace(text[pos:]) != "" {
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
	start := pos + len(text[pos:]) - len(strings.TrimLeftFunc(text[pos:], unicode.IsSpace))
	body := start + len("<user_request>")
	if start == 0 || text[start-1] != '\n' || !strings.HasPrefix(text[start:], "<user_request>") || body >= len(text) || !(strings.HasPrefix(text[body:], "\n") || strings.HasPrefix(text[body:], "\r\n")) {
		return nil
	}
	const close = "\n</user_request>"
	first := true
	for pos = body; pos < len(text); first = false {
		at := strings.Index(text[pos:], close)
		if at < 0 {
			break
		}
		pos += at + len(close)
		if first && strings.TrimSpace(text[pos:]) == "" {
			return head
		}
		if tail := markdownEnvelopeRun(text, pos, tailTags, true); tail != nil {
			return append(head, tail...)
		}
	}
	return nil
}

// Scan fences as the transcript does. Keep the legacy scanner for full exports.
func markdownFenceMatches(text string) []markdownMatch {
	var matches []markdownMatch
	atLineStart := func(at int) bool {
		prefix := text[strings.LastIndex(text[:at], "\n")+1 : at]
		return len(prefix) <= 3 && strings.Trim(prefix, " \t") == ""
	}
	ticks := func(at int) int { return len(text[at:]) - len(strings.TrimLeft(text[at:], "`")) }
	for pos := 0; pos < len(text); {
		offset := strings.Index(text[pos:], "```")
		if offset < 0 {
			break
		}
		start := pos + offset
		pos = start + 1
		if !atLineStart(start) {
			continue
		}
		count := ticks(start)
		infoStart := start + count
		eol := strings.IndexByte(text[infoStart:], '\n')
		if eol < 0 {
			break
		}
		eol += infoStart
		info := text[infoStart:eol]
		pos = infoStart
		if strings.Contains(info, "`") {
			continue
		}
		for search := eol + 1; search < len(text); {
			offset = strings.IndexByte(text[search:], '`')
			if offset < 0 {
				break
			}
			tick := search + offset
			n := ticks(tick)
			end := strings.IndexByte(text[tick:], '\n')
			if end < 0 {
				end = len(text)
			} else {
				end += tick
			}
			if n >= count && atLineStart(tick) && strings.Trim(text[tick+n:end], " \t") == "" {
				contentEnd := strings.LastIndex(text[:tick], "\n") + 1
				matches = append(matches, markdownMatch{Start: start, End: end, Segment: markdownSegment{Type: markdownSegmentCode, Label: strings.TrimSpace(info), Content: text[eol+1 : contentEnd]}})
				pos = end
				break
			}
			search = tick + n
		}
	}
	return matches
}

// Mirror isSystemMessage before applying the View menu's block checkboxes.
func markdownHiddenRow(msg db.Message) bool {
	if msg.IsCompactBoundary {
		return false
	}
	subtype := msg.SourceSubtype
	content := strings.TrimSpace(msg.Content)
	if msg.IsSystem && (subtype == "" || msg.SourceType == "SYSTEM_MESSAGE") && strings.HasPrefix(content, "[Message] ") && strings.Contains(content, " sender=") && strings.Contains(content, " content=") {
		subtype = "peer_message"
	}
	switch subtype {
	case "skill_invocation", "continuation", "resume", "interrupted", "task_notification", "stop_hook", "peer_message", "hook_success", "hook_additional_context", "hook_cancelled", "stop_hook_summary":
		return false
	}
	if msg.IsSystem {
		return true
	}
	if msg.Role != "user" {
		return false
	}
	original := content
	stripped := false
	for strings.HasPrefix(content, "<system-reminder>") {
		end := strings.Index(content, "</system-reminder>")
		if end < 0 {
			content = original
			stripped = false
			break
		}
		content = strings.TrimLeftFunc(content[end+len("</system-reminder>"):], unicode.IsSpace)
		stripped = true
	}
	if stripped && content == "" {
		return true
	}
	for _, prefix := range []string{"This session is being continued", "[Request interrupted", "<task-notification>", "<command-message>", "<command-name>", "<local-command-", "Stop hook feedback:", "<goal_context>"} {
		if strings.HasPrefix(content, prefix) {
			return true
		}
	}
	if strings.HasPrefix(content, "<codex_internal_context") {
		if end := strings.IndexByte(content, '>'); end >= 0 {
			return markdownGoalSourceRe.MatchString(content[:end])
		}
	}
	return false
}

var markdownGoalSourceRe = regexp.MustCompile(`(?:^|\s)source="goal"(?:\s|/|$)`)
