package parser

import (
	"context"
	"encoding/xml"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var xmlCmdNameRe = regexp.MustCompile(`<command-name>([^<]+)</command-name>`)

var xmlCmdMsgRe = regexp.MustCompile(`<command-message>([^<]+)</command-message>`)

var xmlCmdArgsRe = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)

var xmlCmdStripRe = regexp.MustCompile(`<command-(?:name|message)>[^<]*</command-(?:name|message)>|(?s:<command-args>.*?</command-args>)`)

// ErrClaudeIncrementalNeedsFullParse signals that appended Claude
// lines contain content the incremental path cannot stitch into
// already-stored rows (renames and late identity fields).
var ErrClaudeIncrementalNeedsFullParse = errors.New("incremental parse: appended Claude lines require full parse")

type ClaudeSubagentLink struct {
	ToolUseID         string
	SubagentSessionID string
	ResultContentRaw  string
	// ResultContentText takes the place of ResultContentRaw when the parser
	// read the result as text; see ParsedToolResult.ContentText.
	ResultContentText string
	ResultContentLen  int
	ResultStatus      string
	ResultTimestamp   time.Time
	HasResult         bool
}

// annotateSubagentSessionsContext sets SubagentSessionID on tool calls
// whose ToolUseID appears in the subagentMap. Only tool calls that
// represent subagent invocations (category "Task" or name containing
// "subagent") are annotated.
func annotateSubagentSessionsContext(
	ctx context.Context,
	messages []ParsedMessage,
	subagentMap map[string]string,
) error {
	if len(subagentMap) == 0 {
		return ctx.Err()
	}
	for i := range messages {
		if err := contextErrEvery(ctx, i); err != nil {
			return err
		}
		for j := range messages[i].ToolCalls {
			tc := &messages[i].ToolCalls[j]
			if tc.ToolUseID == "" {
				continue
			}
			if sid, ok := subagentMap[tc.ToolUseID]; ok {
				if tc.Category == "Task" ||
					strings.Contains(tc.ToolName, "subagent") {
					tc.SubagentSessionID = sid
				}
			}
		}
	}
	return ctx.Err()
}

// extractCommandText detects Claude Code command/skill invocation
// messages and returns a human-readable representation like
// "/skill-name args". Only matches messages whose trimmed content
// starts with <command-message> or <command-name> (the standard
// envelope format), so user messages that merely mention these
// tags in prose are not affected.
// Returns ("", false) if the content is not a command message.
func extractCommandText(content string) (string, bool) {
	trimmed := strings.TrimLeftFunc(content, func(r rune) bool {
		return r == '\uFEFF' || unicode.IsSpace(r)
	})
	if !strings.HasPrefix(trimmed, "<command-message>") &&
		!strings.HasPrefix(trimmed, "<command-name>") {
		return "", false
	}
	// Verify the content is purely command XML tags with no
	// trailing prose — strip all known tags and check the
	// remainder is whitespace-only.
	stripped := xmlCmdStripRe.ReplaceAllString(trimmed, "")
	if strings.TrimSpace(stripped) != "" {
		return "", false
	}
	m := xmlCmdNameRe.FindStringSubmatch(content)
	if m == nil {
		// Bare <command-message> without <command-name>: extract
		// the command-message value as a fallback.
		if cm := xmlCmdMsgRe.FindStringSubmatch(content); cm != nil {
			return "/" + cm[1], true
		}
		return "", false
	}
	name := m[1]
	// Ensure the name starts with "/" for display.
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	args := ""
	if am := xmlCmdArgsRe.FindStringSubmatch(content); am != nil {
		args = strings.TrimSpace(am[1])
	}
	if args != "" {
		return name + " " + args, true
	}
	return name, true
}

// PromptText returns the text a user typed in a stored message. Some sources,
// such as sessions imported into Codex, keep Claude Code command envelopes in
// the transcript. A command envelope becomes "/name args", leading system
// reminders are dropped, and a message that is only another control wrapper,
// such as command output, becomes empty.
func PromptText(content string) string {
	text, _ := SplitUserImageLines(content)
	text, skip := preprocessClaudeUserText(text)
	if skip {
		return ""
	}
	trimmed := strings.TrimSpace(text)
	if end, ok := codexControlWrapperEnd(trimmed); ok && end == len(trimmed) {
		return ""
	}
	return text
}

func preprocessClaudeUserText(content string) (string, bool) {
	trimmed := trimClaudeSystemMessagePrefix(content)
	remainder, stripped := stripLeadingClaudeSystemReminderBlocks(trimmed)
	if stripped && remainder != "" {
		trimmed = remainder
	}
	if cmdText, ok := extractCommandText(trimmed); ok {
		return cmdText, false
	}
	if isCommandEnvelope(trimmed) {
		return "", true
	}
	if stripped && remainder == "" {
		return content, false
	}
	if !stripped {
		return content, false
	}
	return trimmed, false
}

// isCommandEnvelope returns true if the content is a pure
// command XML envelope (starts with a command tag and contains
// nothing but command tags and whitespace). Used as a fallback
// to skip messages that look like command envelopes but couldn't
// be normalized by extractCommandText.
func isCommandEnvelope(content string) bool {
	trimmed := strings.TrimLeftFunc(content, func(r rune) bool {
		return r == '\uFEFF' || unicode.IsSpace(r)
	})
	if !strings.HasPrefix(trimmed, "<command-message>") &&
		!strings.HasPrefix(trimmed, "<command-name>") {
		return false
	}
	stripped := xmlCmdStripRe.ReplaceAllString(trimmed, "")
	return strings.TrimSpace(stripped) == ""
}

// IsSkippablePreviewCommand returns true when content is a Claude
// Code slash command (e.g. /login, /plan, /roborev-fix). Detection
// is generic: the trimmed content must start with "/" followed by one
// or more letters, digits, hyphens, or underscores, then either end
// or be followed by whitespace. Hyphens and underscores are included
// because command envelopes normalise to names like /skill-name.
// File-path references like "/usr/local/bin gives an error" are not
// skipped because the embedded "/" terminates the match.
func IsSkippablePreviewCommand(content string) bool {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, "/") {
		return false
	}
	rest := trimmed[1:]
	i := 0
	for i < len(rest) {
		r, size := utf8.DecodeRuneInString(rest[i:])
		if unicode.IsSpace(r) {
			return i > 0
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' {
			// Any other character (e.g. another "/") means this is not
			// a plain slash command.
			return false
		}
		i += size
	}
	return i > 0
}

// firstMessageAndUserCountContext returns the preview string and the
// total number of real (non-system) user turns. The preview skips
// Claude Code slash commands (e.g. /login, /plan, /clear) so
// sessions that begin with a command still show a meaningful
// preview; the user count always reflects every non-system user
// turn, including skipped commands.
func firstMessageAndUserCountContext(
	ctx context.Context, messages []ParsedMessage,
) (string, int, error) {
	firstMsg := ""
	userCount := 0
	for i, m := range messages {
		if err := contextErrEvery(ctx, i); err != nil {
			return "", 0, err
		}
		if !isRealClaudeUserMessage(m) {
			continue
		}
		userCount++
		preview, _ := SplitUserImageLines(m.Content)
		if firstMsg == "" && !IsSkippablePreviewCommand(preview) {
			if m.claudeChannelOrigin {
				preview = claudeChannelPreview(preview)
			}
			firstMsg = truncate(
				strings.ReplaceAll(preview, "\n", " "), 300,
			)
		}
	}
	return firstMsg, userCount, ctx.Err()
}

// claudeChannelPreview parses opening tags only: channel bodies are user text,
// so XML characters in a question must remain literal.
func claudeChannelPreview(text string) string {
	remaining := strings.TrimSpace(text)
	var bodies []string
	for remaining != "" {
		decoder := xml.NewDecoder(strings.NewReader(remaining))
		token, err := decoder.Token()
		opening, ok := token.(xml.StartElement)
		if err != nil || !ok || opening.Name.Local != "channel" || opening.Name.Space != "" {
			return text
		}
		body, tail, ok := strings.Cut(remaining[decoder.InputOffset():], "</channel>")
		if !ok {
			return text
		}
		bodies = append(bodies, strings.TrimSpace(body))
		remaining = strings.TrimSpace(tail)
	}
	return strings.Join(bodies, " ")
}

func isRealClaudeUserMessage(m ParsedMessage) bool {
	return !m.IsSystem && m.Role == RoleUser && m.Content != ""
}

// classifyClaudeSystemMessage inspects a user-entry content string and
// returns the matched system subtype (e.g. "continuation", "resume"),
// or "" if the content is an ordinary user message.
//
// Non-caveat <local-command-*> envelopes (stdout/stderr surrounds for
// local command output) are treated as regular noise and return "";
// only the caveat variant is a semantic "resume" marker.
func classifyClaudeSystemMessage(content string) string {
	trimmed := trimClaudeSystemMessagePrefix(content)
	switch {
	case strings.HasPrefix(trimmed, "This session is being continued"):
		return "continuation"
	case strings.HasPrefix(trimmed, "<local-command-caveat>"):
		return "resume"
	case strings.HasPrefix(trimmed, "[Request interrupted"):
		return "interrupted"
	case strings.HasPrefix(trimmed, "<task-notification>"):
		return "task_notification"
	case strings.HasPrefix(trimmed, "<cross-session-message"):
		// Another Claude Code session sent this message. Claude Code
		// persists it as a queued_command whose prompt keeps the
		// sender attributes in this wrapper.
		return "peer_message"
	case strings.HasPrefix(trimmed, "Stop hook feedback:"):
		return "stop_hook"
	case strings.HasPrefix(trimmed, "<system-reminder>"):
		remainder, stripped := stripLeadingClaudeSystemReminderBlocks(trimmed)
		if !stripped {
			return ""
		}
		if remainder != "" {
			return ""
		}
		return "system_reminder"
	case isStandaloneClaudeTaggedMessage(trimmed, "ide_opened_file"):
		return "ide_opened_file"
	case isStandaloneClaudeTaggedMessage(trimmed, "ide_selection"):
		return "ide_selection"
	}
	return ""
}

func isStandaloneClaudeTaggedMessage(content, tag string) bool {
	trimmed := strings.TrimSpace(content)
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	if !strings.HasPrefix(trimmed, openTag) ||
		!strings.HasSuffix(trimmed, closeTag) {
		return false
	}

	afterOpen := trimmed[len(openTag):]
	return strings.Index(afterOpen, closeTag) ==
		len(afterOpen)-len(closeTag)
}

func stripLeadingClaudeSystemReminderBlocks(content string) (string, bool) {
	rest := trimClaudeSystemMessagePrefix(content)
	stripped := false
	for strings.HasPrefix(rest, "<system-reminder>") {
		closeIdx := strings.Index(rest, "</system-reminder>")
		if closeIdx < 0 {
			return "", false
		}
		rest = trimClaudeSystemMessagePrefix(
			rest[closeIdx+len("</system-reminder>"):],
		)
		stripped = true
	}
	return rest, stripped
}

func trimClaudeSystemMessagePrefix(content string) string {
	return strings.TrimLeftFunc(content, func(r rune) bool {
		return r == '\uFEFF' || unicode.IsSpace(r)
	})
}

// isClaudeSystemMessage returns true if the content matches
// a known system-injected user message pattern.
func isClaudeSystemMessage(content string) bool {
	trimmed := trimClaudeSystemMessagePrefix(content)
	if classifyClaudeSystemMessage(trimmed) != "" {
		return true
	}
	return strings.HasPrefix(trimmed, "<local-command-")
}

// IsClaudeHookSubtype reports whether the parser imports this hook subtype.
func IsClaudeHookSubtype(subtype string) bool {
	return slices.Contains(ClaudeHookSubtypes(), subtype)
}

// ClaudeHookSubtypes returns the hook subtypes imported by the parser.
func ClaudeHookSubtypes() []string {
	return []string{"hook_success", "hook_additional_context", "hook_cancelled", "stop_hook_summary"}
}
