package publish

import (
	"encoding/json/v2"
	"fmt"
	"html"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/kit/textcut"
)

type MarkdownOptions struct {
	Depth   string
	Hide    map[string]bool
	Visible bool
}

func (o MarkdownOptions) filtering() bool {
	return o.Visible || len(o.Hide) > 0
}

type SessionTree struct {
	Session          *db.Session
	Messages         []db.Message
	AnchoredChildren map[string]*SessionTree
	AppendedChildren []*SessionTree
}

type markdownSegmentType string

const (
	markdownSegmentText     markdownSegmentType = "text"
	markdownSegmentThinking markdownSegmentType = "thinking"
	markdownSegmentTool     markdownSegmentType = "tool"
	markdownSegmentCode     markdownSegmentType = "code"
	markdownSegmentSkill    markdownSegmentType = "skill"
)

type markdownSegment struct {
	Type     markdownSegmentType
	Content  string
	Label    string
	ToolName string
	ToolCall *db.ToolCall
}

type markdownMatch struct {
	Start   int
	End     int
	Segment markdownSegment
}

func shouldLoadMarkdownChildren(depth string, level int) bool {
	switch depth {
	case "1":
		return level == 0
	case "all":
		return true
	default:
		return false
	}
}

func markdownAnchoredChildIDs(msgs []db.Message) map[string]bool {
	ids := map[string]bool{}
	for _, msg := range msgs {
		for _, tc := range msg.ToolCalls {
			if tc.SubagentSessionID != "" {
				ids[tc.SubagentSessionID] = true
			}
		}
	}
	return ids
}

var (
	mdThinkingMarkedRe  = regexp.MustCompile(`(?ms)^\[Thinking\]\n(.*?)\n?\[/Thinking\]$`)
	mdSkillInvocationRe = regexp.MustCompile(`(?s)^\[Skill: ([^\n]*?)\]\n(.*)\n\[/Skill\]$`)
	mdSkillRe           = regexp.MustCompile(`(?s)\[Skill: (.+?)\]\n?(.*?)\n?\[/Skill\]`)
)

const exportToolNames = "Tool|Read|Write|Edit|Patch|Bash|Glob|Grep|Other|TaskCreate|TaskUpdate|TaskGet|TaskList|Task|Agent|" +
	"SendMessage|Question|Todo List|Entering Plan Mode|" +
	"Exiting Plan Mode|exec_command|shell_command|" +
	"write_stdin|apply_patch|ApplyPatch|shell|parallel|view_image|" +
	"request_user_input|update_plan"

const markdownToolNames = exportToolNames + "|Skill"

var (
	mdToolAliases = map[string]string{
		"Agent":         "Task",
		"exec_command":  "Bash",
		"shell_command": "Bash",
		"write_stdin":   "Bash",
		"shell":         "Bash",
		"apply_patch":   "Edit",
		"ApplyPatch":    "Edit",
		"Patch":         "Edit",
		"str_replace":   "Edit",
		"run_command":   "Bash",
		"create_file":   "Write",
		"read_file":     "Read",
		"bash":          "Bash",
		"read":          "Read",
		"write":         "Write",
		"edit":          "Edit",
		"grep":          "Grep",
		"glob":          "Glob",
		"find":          "Read",
	}
	mdHeaderOnlyRe = regexp.MustCompile(`^\[(List|Find|Web|Undo)(: [^\n]*)?\](?m:$)`)
	mdLineEndings  = strings.NewReplacer("\r\n", "\n", "\r", "\n")
	// A < that starts HTML, and one that starts a tag this export writes.
	mdHTMLRe       = regexp.MustCompile(`<(/?[A-Za-z][A-Za-z0-9_-]*(?:[\s/>]|$)|[!?])`)
	mdInlineTagRe  = regexp.MustCompile(`^<(?:[!?]|/?[A-Za-z][A-Za-z0-9_-]*(?:\s+[A-Za-z_:][A-Za-z0-9_.:-]*(?:\s*=[\s>]*(?:"[^"]*"|'[^']*'|[^\s"'=<>\x60]+))?)*\s*/?>)`)
	mdBlockStartRe = regexp.MustCompile(`^(?:[ \t]*(?:>|(?:[-+*]|\d{1,9}[.)])[ \t]))*[ \t]*$`)
	mdExportTagRe  = regexp.MustCompile(`<(/?(?:session|child_session|subagent_session|subagent_anchor|message|thinking|code_block|skill|tool_call|tool_body|tool_result|arguments)(?:[\s/>]|$))`)
	mdToolStartRe  = regexp.MustCompile(`^\[(` + markdownToolNames + `)(:[^\n]*|[^\]]*)\](?m:$)`)
)

func generateExportMarkdown(
	session *db.Session,
	msgs []db.Message,
	opts MarkdownOptions,
) string {
	return SessionMarkdown(&SessionTree{
		Session:          session,
		Messages:         msgs,
		AnchoredChildren: map[string]*SessionTree{},
	}, opts)
}

func SessionMarkdown(
	tree *SessionTree,
	opts MarkdownOptions,
) string {
	if tree == nil || tree.Session == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Session: ")
	b.WriteString(markdownHeadingText(tree.Session.Project))
	b.WriteString("\n\n")
	renderMarkdownSession(&b, tree, opts, true)
	return b.String()
}

func renderMarkdownSession(
	b *strings.Builder,
	tree *SessionTree,
	opts MarkdownOptions,
	root bool,
) {
	if tree == nil || tree.Session == nil {
		return
	}
	tag := "session"
	if !root {
		tag = "child_session"
	}
	attrs := markdownSessionAttrs(tree.Session, root, opts)
	b.WriteString(openTag(tag, attrs))
	b.WriteString("\n")

	renderedAnchors := map[string]bool{}
	for i := range tree.Messages {
		renderMarkdownMessage(b, tree, &tree.Messages[i], opts, renderedAnchors)
	}

	children := sortedExportChildren(tree.AppendedChildren)
	for _, child := range children {
		if child == nil || child.Session == nil {
			continue
		}
		if renderedAnchors[child.Session.ID] {
			continue
		}
		renderMarkdownChildSession(b, child, opts, false)
	}

	b.WriteString(closeTag(tag))
	b.WriteString("\n")
}

func renderMarkdownChildSession(
	b *strings.Builder,
	child *SessionTree,
	opts MarkdownOptions,
	anchored bool,
) {
	if child == nil || child.Session == nil {
		return
	}
	tag := "child_session"
	if anchored {
		tag = "subagent_session"
	}
	b.WriteString(openTag(tag, markdownSessionAttrs(child.Session, false, opts)))
	b.WriteString("\n")
	renderedAnchors := map[string]bool{}
	for i := range child.Messages {
		renderMarkdownMessage(b, child, &child.Messages[i], opts, renderedAnchors)
	}
	for _, appended := range sortedExportChildren(child.AppendedChildren) {
		if appended == nil || appended.Session == nil {
			continue
		}
		if renderedAnchors[appended.Session.ID] {
			continue
		}
		renderMarkdownChildSession(b, appended, opts, false)
	}
	b.WriteString(closeTag(tag))
	b.WriteString("\n")
}

func (seg markdownSegment) isProse() bool {
	return seg.Type == markdownSegmentText || seg.Type == markdownSegmentFold
}

func renderMarkdownMessage(
	b *strings.Builder,
	tree *SessionTree,
	msg *db.Message,
	opts MarkdownOptions,
	renderedAnchors map[string]bool,
) {
	if msg.SourceSubtype == parser.SourceSubtypeWithdrawn || opts.filtering() && markdownHiddenRow(*msg) {
		return
	}
	segments := parseMarkdownSegments(*msg, tree.Session.Agent, opts.filtering())
	visible := segments[:0]
	for _, seg := range segments {
		if !markdownBlockVisible(*msg, seg, opts.Hide) {
			continue
		}
		// A hidden block can turn indented code into a paragraph continuation.
		if len(visible) > 0 && seg.isProse() && visible[len(visible)-1].isProse() {
			visible[len(visible)-1].Content += "\n" + seg.Content
			continue
		}
		visible = append(visible, seg)
	}
	if len(segments) > 0 && len(visible) == 0 || len(segments) == 0 && !markdownBlockVisible(*msg, markdownSegment{Type: markdownSegmentText}, opts.Hide) {
		return
	}
	segments = visible

	attrs := map[string]string{
		"role":    msg.Role,
		"ordinal": strconv.Itoa(msg.Ordinal),
	}
	if msg.Timestamp != "" {
		attrs["timestamp"] = msg.Timestamp
	}
	if msg.IsSystem {
		attrs["is_system"] = "true"
	}
	if label := exportHookLabel(*msg); label != "" {
		attrs["label"] = label
	}
	if msg.HasThinking && !opts.Hide["thinking"] {
		attrs["has_thinking"] = "true"
	}
	if msg.HasToolUse && !opts.Hide["tool"] {
		attrs["has_tool_use"] = "true"
	}
	b.WriteString(openTag("message", attrs))

	if len(segments) == 0 {
		b.WriteString(closeTag("message"))
		b.WriteString("\n")
		return
	}
	b.WriteString("\n")
	for _, seg := range segments {
		switch seg.Type {
		case markdownSegmentText, markdownSegmentFold:
			b.WriteString("\n") // Markdown next to a tag needs a blank line.
			b.WriteString(markdownMessageText(seg.Content))
			b.WriteString("\n\n")
		case markdownSegmentThinking:
			b.WriteString(renderXMLBodyTag("thinking", nil, seg.Content))
			b.WriteString("\n")
		case markdownSegmentCode:
			codeAttrs := map[string]string{}
			if seg.Label != "" {
				codeAttrs["language"] = seg.Label
			}
			b.WriteString(renderXMLBodyTag("code_block", codeAttrs, seg.Content))
			b.WriteString("\n")
		case markdownSegmentSkill:
			skillAttrs := map[string]string{}
			if seg.Label != "" {
				skillAttrs["name"] = seg.Label
			}
			b.WriteString(renderXMLBodyTag("skill", skillAttrs, seg.Content))
			b.WriteString("\n")
		case markdownSegmentTool:
			renderMarkdownToolSegment(b, tree, seg, opts, renderedAnchors)
		}
	}
	b.WriteString(closeTag("message"))
	b.WriteString("\n")
}

func renderMarkdownToolSegment(
	b *strings.Builder,
	tree *SessionTree,
	seg markdownSegment,
	opts MarkdownOptions,
	renderedAnchors map[string]bool,
) {
	name, category := markdownToolIdentity(seg)
	attrs := map[string]string{}
	if name != "" {
		attrs["name"] = name
	}
	if category != "" {
		attrs["category"] = category
	}
	if seg.ToolCall != nil {
		if seg.ToolCall.ToolUseID != "" {
			attrs["id"] = seg.ToolCall.ToolUseID
		}
		if seg.ToolCall.SubagentSessionID != "" {
			attrs["subagent_session_id"] = seg.ToolCall.SubagentSessionID
		}
	}
	b.WriteString(openTag("tool_call", attrs))
	b.WriteString("\n")
	if seg.ToolCall != nil && seg.ToolCall.InputJSON != "" {
		b.WriteString(renderXMLBodyTag("arguments", nil, seg.ToolCall.InputJSON))
		b.WriteString("\n")
	}
	b.WriteString(closeTag("tool_call"))
	b.WriteString("\n")

	if body := markdownToolBody(seg); body != "" {
		b.WriteString(renderXMLBodyTag("tool_body", nil, body))
		b.WriteString("\n")
	}
	if seg.ToolCall != nil && seg.ToolCall.ResultContent != "" {
		b.WriteString(renderXMLBodyTag("tool_result", nil, seg.ToolCall.ResultContent))
		b.WriteString("\n")
	}
	if seg.ToolCall != nil {
		for _, ev := range seg.ToolCall.ResultEvents {
			evAttrs := map[string]string{}
			if ev.ToolUseID != "" {
				evAttrs["tool_call_id"] = ev.ToolUseID
			}
			if ev.Source != "" {
				evAttrs["source"] = ev.Source
			}
			if ev.Status != "" {
				evAttrs["status"] = ev.Status
			}
			if ev.AgentID != "" {
				evAttrs["agent_id"] = ev.AgentID
			}
			if ev.SubagentSessionID != "" {
				evAttrs["subagent_session_id"] = ev.SubagentSessionID
			}
			if ev.Timestamp != "" {
				evAttrs["timestamp"] = ev.Timestamp
			}
			b.WriteString(renderXMLBodyTag("tool_result", evAttrs, ev.Content))
			b.WriteString("\n")
		}
	}

	if seg.ToolCall != nil && seg.ToolCall.SubagentSessionID != "" && opts.Depth != "" {
		if child := tree.AnchoredChildren[seg.ToolCall.SubagentSessionID]; child != nil {
			if renderedAnchors[child.Session.ID] {
				return
			}
			renderedAnchors[child.Session.ID] = true
			anchorAttrs := map[string]string{
				"session_id": child.Session.ID,
			}
			if seg.ToolCall.ToolUseID != "" {
				anchorAttrs["tool_call_id"] = seg.ToolCall.ToolUseID
			}
			if opts.Depth != "" {
				anchorAttrs["depth"] = opts.Depth
			}
			b.WriteString(openTag("subagent_anchor", anchorAttrs))
			b.WriteString("\n")
			renderMarkdownChildSession(b, child, opts, true)
			b.WriteString(closeTag("subagent_anchor"))
			b.WriteString("\n")
		}
	}
}

func markdownToolIdentity(seg markdownSegment) (string, string) {
	if seg.ToolCall != nil {
		name := seg.ToolCall.ToolName
		if name == "" {
			name = seg.Label
		}
		category := seg.ToolCall.Category
		if category == "" {
			category = normalizeMarkdownToolName(name)
		}
		return name, category
	}
	name := strings.TrimSpace(seg.ToolName)
	if name == "" {
		name = strings.TrimSpace(seg.Label)
	}
	if name == "" {
		return "Tool", "Tool"
	}
	return name, normalizeMarkdownToolName(name)
}

func markdownToolBody(seg markdownSegment) string {
	if seg.ToolCall != nil {
		if prompt := markdownToolPrompt(seg.ToolCall); prompt != "" {
			return prompt
		}
	}
	if strings.TrimSpace(seg.Content) != "" {
		return seg.Content
	}
	if seg.ToolCall != nil {
		if seg.ToolCall.InputJSON == "" {
			return seg.ToolCall.FilePath
		}
		return markdownToolFallback(seg.ToolCall)
	}
	return ""
}

func markdownToolPrompt(tc *db.ToolCall) string {
	if tc == nil || tc.InputJSON == "" {
		return ""
	}
	var params map[string]any
	if json.Unmarshal([]byte(tc.InputJSON), &params) != nil {
		return ""
	}
	if tc.ToolName == "Task" || tc.ToolName == "Agent" || tc.Category == "Task" {
		if prompt, ok := params["prompt"].(string); ok {
			return prompt
		}
	}
	return ""
}

func markdownToolParams(tc *db.ToolCall) map[string]any {
	if tc == nil || tc.InputJSON == "" {
		return nil
	}
	var params map[string]any
	if json.Unmarshal([]byte(tc.InputJSON), &params) != nil {
		return nil
	}
	return params
}

func markdownToolFallback(tc *db.ToolCall) string {
	params := markdownToolParams(tc)
	if params == nil {
		return ""
	}
	toolName := normalizeMarkdownToolName(tc.ToolName)
	if toolName == "Task" {
		return ""
	}
	if toolName == "Edit" || toolName == "Write" || stringValue(params["command"]) == "strReplace" {
		if diff := EditDiff(toolName, tc.InputJSON, "", nil, 200); diff != "" {
			return diff
		}
	}
	if view, _ := readOrBashInput(toolName, params); view != "" {
		return view
	}
	lines := []string{}
	for _, key := range sortedJSONKeys(params) {
		if key == "agent__intent" || key == "_i" {
			continue
		}
		value := params[key]
		if value == nil {
			continue
		}
		str := stringValue(value)
		if str == "" {
			raw, err := json.Marshal(value)
			if err != nil {
				raw = fmt.Append(nil, value)
			}
			str = string(raw)
		}
		if str == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: %s", key, truncateMarkdownFallback(str, 200)))
	}
	return strings.Join(lines, "\n")
}

func readOrBashInput(name string, params map[string]any) (string, []string) {
	switch name {
	case "Read":
		if key, path := firstField(params, "path", "file_path"); path != "" {
			return path, []string{key}
		}
	case "Bash":
		if key, command := firstField(params, "command", "cmd"); command != "" {
			return "$ " + command, []string{key}
		}
	}
	return "", nil
}

// EditDiff renders an archived edit or write. Redaction precedes truncation.
func EditDiff(
	toolName, inputJSON, filePath string, redact func(string) string, maxLines int,
) string {
	diff, _ := editDiff(toolName, inputJSON, filePath, redact, maxLines)
	return diff
}

// editDiff is EditDiff plus the input fields the diff shows.
func editDiff(
	toolName, inputJSON, filePath string, redact func(string) string, maxLines int,
) (string, []string) {
	var params map[string]any
	err := json.Unmarshal([]byte(inputJSON), &params)
	if err == nil && (toolName == "Edit" || stringValue(params["command"]) == "strReplace") {
		if diff := stringValue(params["diff"]); diff != "" {
			if redact != nil {
				diff = redact(diff)
			}
			return capLines(diff, maxLines), []string{"diff"}
		}
	}
	patch, patchKey := "", ""
	if err != nil {
		if strings.Contains(inputJSON, "*** Begin Patch") {
			patch = inputJSON
		}
	} else if toolName != "Write" {
		patchKey, patch = firstField(params, "patch", "patch_text", "patchText", "input")
	}
	if strings.Contains(patch, "*** Begin Patch") {
		if filePath != "" {
			patch = codex.ApplyPatchSection(patch, filePath)
		}
		if redact != nil {
			patch = redact(patch)
		}
		return capLines(patch, maxLines), []string{patchKey}
	}
	if err != nil {
		return "", nil
	}
	finish := func(text string) string {
		if redact != nil {
			text = redact(text)
		}
		return capLines(text, maxLines)
	}
	if toolName == "Edit" || stringValue(params["command"]) == "strReplace" {
		if patch != "" {
			return finish(patch), []string{patchKey}
		}
		oldKey, oldText := firstField(params, "old_string", "old_str", "oldString", "oldStr")
		newKey, newText := firstField(params, "new_string", "new_str", "newString", "newStr")
		if oldText != "" || newText != "" {
			var oldLines, newLines []string
			for line := range strings.Lines(oldText) {
				oldLines = append(oldLines, strings.TrimSuffix(line, "\n"))
			}
			for line := range strings.Lines(newText) {
				newLines = append(newLines, strings.TrimSuffix(line, "\n"))
			}
			oldStart, newStart := 0, 0
			if len(oldLines) > 0 {
				oldStart = 1
			}
			if len(newLines) > 0 {
				newStart = 1
			}
			lines := []string{fmt.Sprintf("@@ -%d,%d +%d,%d @@", oldStart, len(oldLines), newStart, len(newLines))}
			for _, line := range oldLines {
				lines = append(lines, "-"+line)
			}
			for _, line := range newLines {
				lines = append(lines, "+"+line)
			}
			return finish(strings.Join(lines, "\n")), []string{oldKey, newKey}
		}
	}
	if toolName == "Write" {
		if text := stringValue(params["content"]); text != "" {
			if redact != nil {
				text = redact(text)
			}
			allLines := strings.Split(text, "\n")
			show := allLines
			if len(show) > maxLines {
				show = show[:maxLines]
			}
			body := []string{fmt.Sprintf("@@ -0,0 +1,%d @@", len(allLines))}
			for _, line := range show {
				body = append(body, "+"+line)
			}
			if len(show) != len(allLines) {
				body = append(body, fmt.Sprintf("... (%d lines total)", len(allLines)))
			}
			return strings.Join(body, "\n"), []string{"content"}
		}
	}
	return "", nil
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}

func firstString(params map[string]any, keys ...string) string {
	_, s := firstField(params, keys...)
	return s
}

// firstField returns the first of keys that holds a non-empty string.
func firstField(params map[string]any, keys ...string) (string, string) {
	for _, key := range keys {
		if s := stringValue(params[key]); s != "" {
			return key, s
		}
	}
	return "", ""
}

func truncateMarkdownFallback(s string, maximum int) string {
	if len(s) <= maximum {
		return s
	}
	return textcut.PrefixBytes(s, maximum) + "…"
}

func capLines(text string, maximum int) string {
	lines := strings.Split(text, "\n")
	if len(lines) <= maximum {
		return text
	}
	return strings.Join(lines[:maximum], "\n") + fmt.Sprintf("\n... (%d lines total)", len(lines))
}

func sortedJSONKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func markdownSessionAttrs(s *db.Session, root bool, opts MarkdownOptions) map[string]string {
	attrs := map[string]string{
		"id":      s.ID,
		"project": s.Project,
		"agent":   markdownAgentDisplay(s.Agent),
	}
	if !root && s.ParentSessionID != nil {
		attrs["parent_session_id"] = *s.ParentSessionID
	}
	if s.RelationshipType != "" && !root {
		attrs["relationship"] = s.RelationshipType
	}
	if s.StartedAt != nil && *s.StartedAt != "" {
		attrs["started_at"] = *s.StartedAt
	}
	if s.EndedAt != nil && *s.EndedAt != "" {
		attrs["ended_at"] = *s.EndedAt
	}
	if s.MessageCount > 0 && !opts.filtering() {
		attrs["message_count"] = strconv.Itoa(s.MessageCount)
	}
	return attrs
}

func markdownHeadingText(s string) string {
	replacer := strings.NewReplacer("\r", " ", "\n", " ")
	escaped := html.EscapeString(sanitizeXMLText(strings.TrimSpace(replacer.Replace(s))))
	mdEscaper := strings.NewReplacer(
		"\\", "\\\\",
		"`", "\\`",
		"*", "\\*",
		"_", "\\_",
		"[", "\\[",
		"]", "\\]",
		"(", "\\(",
		")", "\\)",
	)
	return mdEscaper.Replace(escaped)
}

func markdownAgentDisplay(agent string) string {
	if def, ok := parser.AgentByType(parser.AgentType(agent)); ok {
		if def.Type == parser.AgentClaude {
			return "Claude"
		}
		return def.DisplayName
	}
	return agent
}

func parseMarkdownSegments(msg db.Message, agent string, filtering bool) []markdownSegment {
	msg.Content = exportMessageContent(msg)
	if exportHookLabel(msg) != "" {
		return []markdownSegment{{Type: markdownSegmentText, Content: msg.Content}}
	}
	if msg.IsSystem && msg.SourceSubtype == "skill_invocation" {
		if m := mdSkillInvocationRe.FindStringSubmatch(strings.TrimSpace(msg.Content)); m != nil {
			return []markdownSegment{{Type: markdownSegmentSkill, Label: m[1], Content: m[2]}}
		}
	}
	saved, missing := savedToolMatches(msg.Content, agent, msg.ToolCalls)
	guess := msg.HasToolUse && (len(msg.ToolCalls) == 0 || len(missing) > 0)
	if len(saved) == 0 {
		return enrichMarkdownSegments(parseMarkdownText(msg.Content, guess, filtering, filtering && msg.Role == "user"), missing)
	}
	segments := buildMarkdownSegments(msg.Content, extractMarkdownMatches(msg.Content, saved, guess, filtering))
	return enrichMarkdownSegments(mergeThinkingSegments(segments), missing)
}

func extractMarkdownMatches(text string, saved []markdownMatch, parseTools, filtering bool) []markdownMatch {
	codeBlockSpans := scanCodeBlockSpans(text)
	spans := scanInlineCodeSpans(text, codeBlockSpans)
	matches := slices.Clone(saved)

	for _, m := range mdThinkingMarkedRe.FindAllStringSubmatchIndex(text, -1) {
		start, end := m[0], m[1]
		if insideInlineCodeSpan(start, spans) || insideCodeBlockSpan(start, codeBlockSpans) || overlapsMarkdownMatch(start, end, matches) {
			continue
		}
		matches = append(matches, markdownMatch{Start: start, End: end, Segment: markdownSegment{Type: markdownSegmentThinking, Content: strings.TrimSpace(text[m[2]:m[3]])}})
	}
	matches = append(matches, extractLegacyThinkingMatches(text, spans, codeBlockSpans, matches)...)
	for _, m := range mdSkillRe.FindAllStringSubmatchIndex(text, -1) {
		start, end := m[0], m[1]
		if insideInlineCodeSpan(start, spans) || insideCodeBlockSpan(start, codeBlockSpans) || overlapsMarkdownMatch(start, end, matches) {
			continue
		}
		matches = append(matches, markdownMatch{Start: start, End: end, Segment: markdownSegment{Type: markdownSegmentSkill, Label: text[m[2]:m[3]], Content: strings.TrimSpace(text[m[4]:m[5]])}})
	}
	if parseTools {
		matches = append(matches, extractLegacyToolMatches(text, spans, codeBlockSpans, matches, filtering)...)
	}
	for _, m := range markdownCodeBlockIndexes(text) {
		start, end := m[0], m[1]
		if overlapsMarkdownMatch(start, end, matches) {
			continue
		}
		label := ""
		if m[2] >= 0 {
			label = text[m[2]:m[3]]
		}
		content := strings.TrimSuffix(text[m[4]:m[5]], "\n")
		matches = append(matches, markdownMatch{Start: start, End: end, Segment: markdownSegment{Type: markdownSegmentCode, Label: label, Content: content}})
	}
	return resolveMarkdownMatches(matches)
}

// savedToolMatches finds the exact text a parser wrote for each saved call.
// Calls follow the prose they answer, so the search runs from the end.
func savedToolMatches(text, agent string, calls []db.ToolCall) ([]markdownMatch, []db.ToolCall) {
	if len(calls) == 0 {
		return nil, nil
	}
	excluded := scanCodeBlockSpans(text)
	for _, m := range mdThinkingMarkedRe.FindAllStringIndex(text, -1) {
		excluded = append(excluded, [2]int{m[0], m[1]})
	}
	var matches []markdownMatch
	var missing []db.ToolCall
	for i := len(calls) - 1; i >= 0; i-- {
		// A patch over several files has one header and a row per file.
		last := i
		tc := &calls[i]
		for i > 0 && tc.ToolUseID != "" && calls[i-1].ToolUseID == tc.ToolUseID && calls[i-1].InputJSON == tc.InputJSON {
			i--
		}
		tc = &calls[i]
		at, form, exact := savedToolText(text, agent, tc, excluded)
		if at < 0 {
			for j := last; j >= i; j-- {
				missing = append(missing, calls[j])
			}
			continue
		}
		end, body := at+len(form), ""
		if exact {
			body = savedToolBody(form, tc)
		} else if tc.InputJSON != "" && end < len(text) && !strings.HasPrefix(text[end:], "\n\n") {
			start := end + 1
			end = findLegacyBlockEnd(text, start, true)
			body = strings.TrimSpace(text[start:end])
		}
		text = text[:at]
		for j := i; j <= last; j++ {
			name := normalizeMarkdownToolName(calls[j].ToolName)
			matches = append(matches, markdownMatch{Start: at, End: end, Segment: markdownSegment{
				Type: markdownSegmentTool, Label: name, ToolName: name, ToolCall: &calls[j], Content: body,
			}})
			at, body = end, ""
		}
	}
	slices.Reverse(missing)
	return matches, missing
}

func savedToolText(text, agent string, tc *db.ToolCall, excluded [][2]int) (int, string, bool) {
	input := tc.InputJSON
	if input == "" && tc.FilePath != "" {
		input = stringutil.JSONObject([2]string{"file_path", tc.FilePath}, [2]string{"path", tc.FilePath})
	}
	at, longest, exact := -1, "", false
	for _, pair := range parser.ToolUseRenderingCandidates(parser.AgentType(agent), tc.Category, tc.ToolName, input) {
		for _, form := range []string{pair.Full, pair.Redacted} {
			form = strings.TrimRight(form, "\n")
			if len(form) <= len(longest) {
				continue
			}
			if i := lastExportLines(text, form, excluded); i >= 0 {
				at, longest, exact = i, form, tc.InputJSON != "" && form == strings.TrimRight(pair.Full, "\n")
			}
		}
	}
	return at, longest, exact
}

// savedToolBody drops the header, which can span lines for a prompt or pattern.
func savedToolBody(full string, tc *db.ToolCall) string {
	if _, cmd, ok := strings.Cut(full, "]\n$ "); ok && strings.HasPrefix(full, "[Bash") {
		return savedBashBody(tc, "$ "+cmd)
	}
	header, body, _ := strings.Cut(full, "\n")
	if strings.HasSuffix(header, "]") {
		return strings.TrimSpace(body)
	}
	return ""
}

// Codex writes only the first line of a multiline command into the message.
func savedBashBody(tc *db.ToolCall, preview string) string {
	if command := "$ " + firstString(markdownToolParams(tc), "command", "cmd"); strings.HasPrefix(command, preview+"\n") {
		return command
	}
	return preview
}

func extractLegacyThinkingMatches(
	text string,
	inlineSpans [][2]int,
	codeBlockSpans [][2]int,
	existing []markdownMatch,
) []markdownMatch {
	matches := []markdownMatch{}
	for search := 0; search < len(text); {
		idx := strings.Index(text[search:], "[Thinking]\n")
		if idx < 0 {
			break
		}
		start := search + idx
		if (start > 0 && text[start-1] != '\n') || insideInlineCodeSpan(start, inlineSpans) || insideCodeBlockSpan(start, codeBlockSpans) {
			search = start + len("[Thinking]")
			continue
		}
		contentStart := start + len("[Thinking]\n")
		end := findLegacyBlockEnd(text, contentStart, false)
		if overlapsMarkdownMatch(start, end, existing) || overlapsMarkdownMatch(start, end, matches) {
			search = start + len("[Thinking]")
			continue
		}
		matches = append(matches, markdownMatch{
			Start: start,
			End:   end,
			Segment: markdownSegment{
				Type:    markdownSegmentThinking,
				Content: strings.TrimSpace(text[contentStart:end]),
			},
		})
		search = end
	}
	return matches
}

func extractLegacyToolMatches(
	text string,
	inlineSpans, codeBlockSpans [][2]int,
	existing []markdownMatch,
	filtering bool,
) []markdownMatch {
	matches := []markdownMatch{}
	for search := 0; search < len(text); {
		next := strings.IndexByte(text[search:], '[')
		if next < 0 {
			break
		}
		start := search + next
		if (start > 0 && text[start-1] != '\n') || insideInlineCodeSpan(start, inlineSpans) || insideCodeBlockSpan(start, codeBlockSpans) {
			search = start + 1
			continue
		}
		match := mdToolStartRe.FindStringSubmatch(text[start:])
		headerOnly := match == nil
		if headerOnly {
			match = mdHeaderOnlyRe.FindStringSubmatch(text[start:])
		}
		if match == nil {
			search = start + 1
			continue
		}
		name := match[1]
		args := strings.TrimSpace(match[2])
		contentStart := start + len(match[0])
		if strings.Contains(args, "](") || strings.Contains(args, "][") {
			search = contentStart
			continue
		}
		if contentStart < len(text) && text[contentStart] == '\n' {
			contentStart++
		}
		end := contentStart
		if !headerOnly {
			end = findLegacyBlockEnd(text, contentStart, filtering)
		}
		if overlapsMarkdownMatch(start, end, matches) || overlapsMarkdownMatch(start, end, existing) {
			search = start + 1
			continue
		}
		normalized := normalizeMarkdownToolName(name)
		content := strings.TrimSpace(text[contentStart:end])
		if headerOnly {
			content = strings.TrimPrefix(match[2], ": ")
		}
		label := normalized
		if args != "" {
			label += " " + args
		}
		matches = append(matches, markdownMatch{
			Start: start,
			End:   end,
			Segment: markdownSegment{
				Type:     markdownSegmentTool,
				Label:    label,
				ToolName: normalized,
				Content:  content,
			},
		})
		search = end
	}
	return matches
}

func findLegacyBlockEnd(text string, contentStart int, ignoreFences bool) int {
	body := text[contentStart:]
	if strings.HasPrefix(body, "[") || (!ignoreFences && strings.HasPrefix(body, "```")) {
		return contentStart
	}
	markers := []string{"\n[", "\n\n"}
	if !ignoreFences {
		markers = append(markers, "\n```")
	}
	end := len(text)
	for _, marker := range markers {
		if idx := strings.Index(body, marker); idx >= 0 {
			end = min(end, contentStart+idx)
		}
	}
	return end
}

func overlapsMarkdownMatch(start, end int, matches []markdownMatch) bool {
	for _, m := range matches {
		if start < m.End && end > m.Start {
			return true
		}
	}
	return false
}

func resolveMarkdownMatches(matches []markdownMatch) []markdownMatch {
	sort.SliceStable(matches, func(i, j int) bool { return matches[i].Start < matches[j].Start })
	out := make([]markdownMatch, 0, len(matches))
	lastEnd := 0
	for _, m := range matches {
		if m.Start < lastEnd {
			continue
		}
		out = append(out, m)
		lastEnd = m.End
	}
	return out
}

func buildMarkdownSegments(text string, matches []markdownMatch) []markdownSegment {
	if len(matches) == 0 {
		trimmed := strings.TrimRight(text, "\n")
		if trimmed == "" {
			return nil
		}
		return []markdownSegment{{Type: markdownSegmentText, Content: trimmed}}
	}
	segments := []markdownSegment{}
	pos := 0
	for _, m := range matches {
		if m.Start > pos {
			gap := strings.TrimRight(strings.TrimLeft(text[pos:m.Start], "\n"), "\n")
			if gap != "" {
				segments = append(segments, markdownSegment{Type: markdownSegmentText, Content: gap})
			}
		}
		segments = append(segments, m.Segment)
		pos = m.End
	}
	if pos < len(text) {
		tail := strings.TrimRight(strings.TrimLeft(text[pos:], "\n"), "\n")
		if tail != "" {
			segments = append(segments, markdownSegment{Type: markdownSegmentText, Content: tail})
		}
	}
	return segments
}

func mergeThinkingSegments(segments []markdownSegment) []markdownSegment {
	out := []markdownSegment{}
	for _, seg := range segments {
		if len(out) > 0 && seg.Type == markdownSegmentThinking && out[len(out)-1].Type == markdownSegmentThinking {
			out[len(out)-1].Content += "\n\n" + seg.Content
			continue
		}
		out = append(out, seg)
	}
	return out
}

func enrichMarkdownSegments(segments []markdownSegment, calls []db.ToolCall) []markdownSegment {
	if len(calls) == 0 {
		return segments
	}
	result := make([]markdownSegment, 0, len(segments)+len(calls))
	tcIdx := 0
	for i := 0; i < len(segments); i++ {
		seg := segments[i]
		if seg.Type == markdownSegmentTool && seg.ToolCall == nil && tcIdx < len(calls) {
			tc := calls[tcIdx]
			tcIdx++
			seg.ToolCall = &tc
			if tc.Category == "Bash" && tc.InputJSON != "" {
				var input map[string]any
				if json.Unmarshal([]byte(tc.InputJSON), &input) == nil {
					if cmd := firstString(input, "command", "cmd"); strings.Contains(cmd, "\n") {
						rendered := "$ " + cmd
						prefix := strings.TrimSpace(seg.Content)
						if tail, ok := strings.CutPrefix(prefix, rendered+"\n"); ok {
							seg.Content = rendered
							result = append(result, seg, markdownSegment{Type: markdownSegmentText, Content: strings.TrimSpace(tail)})
							continue
						}
						pos := consumedBashPrefix(rendered, seg.Content)
						for i+1 < len(segments) {
							next, ok := absorbBashSegment(rendered, pos, &segments[i+1])
							if !ok {
								break
							}
							pos = next
							i++
						}
						seg.Content = rendered
					}
				}
			}
			result = append(result, seg)
			continue
		}
		result = append(result, seg)
	}
	for tcIdx < len(calls) {
		tc := calls[tcIdx]
		tcIdx++
		normalized := normalizeMarkdownToolName(tc.ToolName)
		result = append(result, markdownSegment{
			Type:     markdownSegmentTool,
			Label:    normalized,
			ToolName: normalized,
			Content:  markdownToolFallback(&tc),
			ToolCall: &tc,
		})
	}
	return result
}

// consumedBashPrefix returns how much of rendered the tool segment's own
// content already covers, or -1 when it covers none.
func consumedBashPrefix(rendered, content string) int {
	content = strings.TrimSpace(content)
	if content == "" || !strings.HasPrefix(rendered, content) {
		return -1
	}
	return len(content)
}

// absorbBashSegment reports whether seg is the next in-order piece of the
// structured command in rendered, and where the consumed part now ends. A text
// segment that finishes the command and goes on keeps only what follows it.
func absorbBashSegment(rendered string, pos int, seg *markdownSegment) (int, bool) {
	var src string
	var ok bool
	rest := strings.TrimLeft(rendered[max(pos, 0):], " \t\r\n")
	switch seg.Type {
	case markdownSegmentText:
		src = strings.TrimSpace(seg.Content)
	case markdownSegmentTool:
		m := mdHeaderOnlyRe.FindStringSubmatch(rest)
		if m == nil || m[1] != seg.ToolName || strings.TrimPrefix(m[2], ": ") != seg.Content {
			return pos, false
		}
		src = m[0]
	case markdownSegmentCode:
		if src, ok = codeSegmentSource(seg, rest); !ok {
			return pos, false
		}
	default:
		return pos, false
	}
	if src == "" || src == strings.TrimSpace(rendered) {
		return pos, true
	}
	if pos < 0 {
		return pos, false
	}
	if after, ok := strings.CutPrefix(src, rest); ok && rest != "" && seg.Type == markdownSegmentText {
		seg.Content = strings.TrimSpace(after)
		return len(rendered), seg.Content == ""
	}
	if !strings.HasPrefix(rest, src) {
		return pos, false
	}
	return len(rendered) - len(rest) + len(src), true
}

// codeSegmentSource returns the fenced block rest opens with, as written, and
// whether it is the block seg was parsed from.
func codeSegmentSource(seg *markdownSegment, rest string) (string, bool) {
	b := markdownCodeBlockAt(rest, 0, backtickRun(rest, 0))
	if b == nil || rest[b[2]:b[3]] != seg.Label || strings.TrimSuffix(rest[b[4]:b[5]], "\n") != seg.Content {
		return "", false
	}
	return rest[:b[1]], true
}

func normalizeMarkdownToolName(name string) string {
	if alias, ok := mdToolAliases[name]; ok {
		return alias
	}
	return name
}

func sortedExportChildren(children []*SessionTree) []*SessionTree {
	out := append([]*SessionTree(nil), children...)
	sort.SliceStable(out, func(i, j int) bool {
		ai, aj := out[i], out[j]
		if ai == nil || ai.Session == nil {
			return false
		}
		if aj == nil || aj.Session == nil {
			return true
		}
		asi, asj := "", ""
		if ai.Session.StartedAt != nil {
			asi = *ai.Session.StartedAt
		}
		if aj.Session.StartedAt != nil {
			asj = *aj.Session.StartedAt
		}
		if asi != asj {
			return asi < asj
		}
		return ai.Session.ID < aj.Session.ID
	})
	return out
}

func renderXMLBodyTag(tag string, attrs map[string]string, body string) string {
	body = sanitizeXMLText(body)
	if strings.Contains(body, "]]>") {
		return openTag(tag, attrs) + escapeXMLText(body) + closeTag(tag)
	}
	return openTag(tag, attrs) + "<![CDATA[\n" + body + "\n]]>" + closeTag(tag)
}

func openTag(tag string, attrs map[string]string) string {
	preferred := preferredTagAttrOrder(tag)
	seen := map[string]bool{}
	keys := make([]string, 0, len(attrs))
	for _, k := range preferred {
		if v := attrs[k]; v != "" {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	for k, v := range attrs {
		if v == "" || seen[k] {
			continue
		}
		keys = append(keys, k)
	}
	var b strings.Builder
	b.WriteString("<")
	b.WriteString(tag)
	for _, k := range keys {
		b.WriteString(" ")
		b.WriteString(k)
		b.WriteString(`="`)
		b.WriteString(escapeXMLAttr(attrs[k]))
		b.WriteString(`"`)
	}
	b.WriteString(">")
	return b.String()
}

func preferredTagAttrOrder(tag string) []string {
	switch tag {
	case "session":
		return []string{"id", "project", "agent", "started_at", "ended_at", "message_count"}
	case "message":
		return []string{"role", "ordinal", "timestamp", "is_system", "has_thinking", "has_tool_use"}
	case "tool_call":
		return []string{"id", "name", "category", "subagent_session_id"}
	case "subagent_anchor":
		return []string{"session_id", "tool_call_id", "depth"}
	case "subagent_session", "child_session":
		return []string{"id", "parent_session_id", "relationship", "project", "agent", "started_at", "ended_at", "message_count"}
	case "tool_result":
		return []string{"tool_call_id", "source", "status", "agent_id", "subagent_session_id", "timestamp"}
	case "skill":
		return []string{"name"}
	case "code_block":
		return []string{"language"}
	default:
		return nil
	}
}

func closeTag(tag string) string {
	return "</" + tag + ">"
}

func sanitizeXMLText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return r
		}
		if r < 0x20 {
			return -1
		}
		return r
	}, s)
}

// markdownMessageText keeps text as written but escapes each < that starts HTML
// outside code or one of the export's own tags anywhere.
func markdownMessageText(s string) string {
	s = mdLineEndings.Replace(sanitizeXMLText(s))
	// Find code as it will be once the HTML around it is escaped.
	masked := mdHTMLRe.ReplaceAllString(s, "&$1")
	var b strings.Builder
	pos := 0
	for kind, code := range parser.MarkdownCodeRanges([]byte(masked)) {
		if kind == parser.ChatGPTInlineCode && !strings.HasSuffix(strings.TrimRight(s[:code.Start], " "), "`") {
			continue // A later line of inline code can still start an HTML block.
		}
		writeMarkdownProse(&b, s, pos, code.Start)
		b.WriteString(mdExportTagRe.ReplaceAllString(s[code.Start:code.Stop], "&lt;$1"))
		pos = code.Stop
	}
	writeMarkdownProse(&b, s, pos, len(s))
	return b.String()
}

func writeMarkdownProse(b *strings.Builder, s string, start, end int) {
	pos := start
	for _, match := range mdHTMLRe.FindAllStringIndex(s[start:end], -1) {
		at := start + match[0]
		// Block tags can be unfinished after indentation, quotes, or list markers.
		// Inline tags must be complete, even when an attribute contains backticks.
		lineStart := strings.LastIndexByte(s[:at], '\n') + 1
		blockStart := mdBlockStartRe.MatchString(s[lineStart:at])
		if !blockStart && !mdInlineTagRe.MatchString(s[at:]) && !mdExportTagRe.MatchString(s[at:start+match[1]]) {
			continue
		}
		b.WriteString(s[pos:at])
		b.WriteString("&lt;")
		pos = at + 1
	}
	b.WriteString(s[pos:end])
}

func escapeXMLText(s string) string {
	return html.EscapeString(sanitizeXMLText(s))
}

func escapeXMLAttr(s string) string {
	return html.EscapeString(sanitizeXMLText(s))
}

func scanCodeBlockSpans(text string) [][2]int {
	spans := make([][2]int, 0)
	for _, m := range markdownCodeBlockIndexes(text) {
		spans = append(spans, [2]int{m[0], m[1]})
	}
	return spans
}

func scanInlineCodeSpans(text string, fences [][2]int) [][2]int {
	spans := [][2]int{}
	for i := 0; i < len(text); {
		if text[i] != '`' || insideCodeBlockSpan(i, fences) {
			i++
			continue
		}
		open := i
		for i < len(text) && text[i] == '`' {
			i++
		}
		runLen := i - open
		for j := i; j < len(text) && !insideCodeBlockSpan(j, fences); j++ {
			if text[j] != '`' {
				continue
			}
			closeStart := j
			for j < len(text) && text[j] == '`' {
				j++
			}
			if j-closeStart == runLen {
				spans = append(spans, [2]int{open, j})
				i = j
				break
			}
		}
	}
	return spans
}

func insideCodeBlockSpan(pos int, spans [][2]int) bool {
	for _, span := range spans {
		if pos >= span[0] && pos < span[1] {
			return true
		}
	}
	return false
}

func insideInlineCodeSpan(pos int, spans [][2]int) bool {
	for _, span := range spans {
		if pos > span[0] && pos < span[1] {
			return true
		}
	}
	return false
}
