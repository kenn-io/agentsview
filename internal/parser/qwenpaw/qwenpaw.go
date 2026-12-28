// ABOUTME: Parses QwenPaw sessions/<name>.json files into structured session data.
// ABOUTME: Reads legacy memory pairs and QwenPaw 2 context messages.
package qwenpaw

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
)

// IsValidQwenPawIDPart accepts workspace names and session file
// stems. QwenPaw emits channel-scoped filenames containing dots,
// at-signs, and double dashes (e.g. "<userId>@im.wechat_wechat--..."),
// so the check is permissive — but it still rejects path traversal
// components (".", "..") since those never appear in a real session
// stem and would let a crafted raw ID escape the QwenPaw root.
//
// It also rejects characters that are structurally significant once a
// part is joined into a session ID:
//
//   - ":" joins ID parts in qwenpawSessionID. A stem "foo:bar" would
//     produce qwenpaw:<workspace>:foo:bar, which source lookup reparses
//     as the sessions/foo/bar.json subdir layout.
//   - "~" is the remote-host separator (see StripHostPrefix). A part
//     containing it would be split off as a bogus host prefix.
//   - "?", "#", and "%" are URL delimiters. Session IDs are
//     interpolated into API path segments that are not all percent-
//     encoded (e.g. the export and watch routes), so these would
//     truncate or corrupt the path.
func IsValidQwenPawIDPart(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if strings.ContainsAny(s, "/\\:~?#%") {
		return false
	}
	if strings.ContainsRune(s, 0) {
		return false
	}
	return true
}

// qwenpawSessionID builds the canonical session ID for a file at
// `path`. Layout determines the namespace:
//
//   - <workspace>/sessions/<stem>.json            -> qwenpaw:<workspace>:<stem>
//   - <workspace>/sessions/<subdir>/<stem>.json   -> qwenpaw:<workspace>:<subdir>:<stem>
//
// The subdir segment prevents collisions when both
// sessions/foo.json and sessions/console/foo.json exist in the same
// workspace (otherwise both would become qwenpaw:<workspace>:foo
// and one would overwrite the other during sync).
//
// Every component is validated with IsValidQwenPawIDPart before
// joining: a ":" (the part separator) or path separator in any of
// workspace/subdir/stem would make the ID ambiguous, so such a file
// is rejected rather than silently colliding with another session.
func qwenpawSessionID(path, project, stem string) (string, error) {
	if !IsValidQwenPawIDPart(project) {
		return "", fmt.Errorf(
			"qwenpaw: invalid workspace %q for %s", project, path,
		)
	}
	if !IsValidQwenPawIDPart(stem) {
		return "", fmt.Errorf(
			"qwenpaw: invalid session stem %q for %s", stem, path,
		)
	}
	parent := filepath.Base(filepath.Dir(path))
	if parent == "sessions" {
		return "qwenpaw:" + project + ":" + stem, nil
	}
	if !IsValidQwenPawIDPart(parent) {
		return "", fmt.Errorf(
			"qwenpaw: invalid subdir %q for %s", parent, path,
		)
	}
	return "qwenpaw:" + project + ":" + parent + ":" + stem, nil
}

// QwenPaw 2 saves messages directly in agent.state.context. Without
// state, QwenPaw loads the 1.x [message, marks] pairs in agent.memory.content.
func parseQwenPawSession(
	path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	// gjson.GetBytes silently returns "not found" on malformed JSON,
	// which would otherwise surface as "agent.memory.content missing"
	// — masking the real cause. Validate up front so syntax errors
	// are reported as such.
	if !gjson.ValidBytes(raw) {
		return nil, nil, fmt.Errorf(
			"qwenpaw: malformed JSON in %s", path,
		)
	}

	stem := strings.TrimSuffix(filepath.Base(path), ".json")
	id, err := qwenpawSessionID(path, project, stem)
	if err != nil {
		return nil, nil, err
	}
	sess := &parser.ParsedSession{
		ID:      id,
		Project: project,
		Machine: machine,
		Agent:   parser.AgentQwenPaw,
	}

	v2 := gjson.GetBytes(raw, "agent.state").Type != gjson.Null
	field := "agent.memory.content"
	if v2 {
		sess.SourceVersion = "qwenpaw-2"
		field = "agent.state.context"
	}
	contentArr := gjson.GetBytes(raw, field)
	if !contentArr.Exists() {
		return nil, nil, fmt.Errorf(
			"qwenpaw: %s missing in %s", field, path,
		)
	}
	if !contentArr.IsArray() {
		return nil, nil, fmt.Errorf(
			"qwenpaw: %s not an array in %s", field, path,
		)
	}

	var messages []parser.ParsedMessage
	var malformed int
	ordinal := 0
	contentArr.ForEach(func(_, entry gjson.Result) bool {
		msgJSON := entry
		if !v2 {
			msgJSON = entry.Get("0")
		} else if entry.Get("role").Str == "user" && entry.Get("name").Str == "memory" {
			// The scroll manager inserts a history index as a user message.
			return true
		}
		if !msgJSON.IsObject() || (!v2 && !entry.IsArray()) {
			malformed++
			return true
		}
		pm, ok := parseQwenPawMessage(msgJSON, ordinal, v2)
		if !ok {
			malformed++
			return true
		}
		ordinal++
		messages = append(messages, pm)
		return true
	})

	sess.MalformedLines = malformed
	sess.MessageCount = len(messages)
	for _, m := range messages {
		if m.Role == parser.RoleUser && !m.IsSystem {
			sess.UserMessageCount++
		}
	}
	if len(messages) > 0 {
		sess.StartedAt = messages[0].Timestamp
		sess.EndedAt = messages[len(messages)-1].Timestamp
	}
	for _, m := range messages {
		if m.Role == parser.RoleUser && !m.IsSystem && strings.TrimSpace(m.Content) != "" {
			sess.FirstMessage = stringutil.TruncateRunes(m.Content, 300, "")
			break
		}
	}

	populateQwenPawFileFields(sess, info, path)
	if messages == nil {
		return sess, nil, nil
	}
	return sess, messages, nil
}

// parseQwenPawMessage turns one gjson message object into a
// ParsedMessage. Returns ok=false when the role is missing or
// unrecognized.
func parseQwenPawMessage(
	msg gjson.Result, ordinal int, v2 bool,
) (parser.ParsedMessage, bool) {
	roleStr := msg.Get("role").Str
	role, isSystem, ok := qwenpawRole(roleStr)
	if !ok {
		return parser.ParsedMessage{}, false
	}
	timestamp := msg.Get("timestamp").Str
	if v2 {
		timestamp = strings.Replace(msg.Get("created_at").Str, "T", " ", 1)
	}
	pm := parser.ParsedMessage{
		Ordinal:    ordinal,
		Role:       role,
		IsSystem:   isSystem,
		Timestamp:  parseQwenPawTimestamp(timestamp),
		SourceUUID: msg.Get("id").Str,
	}

	if v2 && roleStr == "user" {
		switch msg.Get("metadata.qwenpaw_tag").Str {
		case "loop_continuation", "auto_continue":
			pm.IsSystem = true
		}
	}
	var textParts []string
	content := msg.Get("content")
	if content.IsArray() {
		content.ForEach(func(_, block gjson.Result) bool {
			kind := block.Get("type").Str
			// The 1.x converter promotes tool carriers to assistant but keeps their name.
			if v2 && role == parser.RoleAssistant && kind != "text" && kind != "data" {
				if name := msg.Get("name").Str; name == "user" || name == "system" {
					pm.Role, pm.IsSystem, _ = qwenpawRole(name)
				}
			}
			switch kind {
			case "text":
				if t := block.Get("text").Str; t != "" {
					textParts = append(textParts, t)
				}
			case "hint":
				hint := block.Get("hint")
				if hint.Type == gjson.String {
					textParts = append(textParts, hint.Str)
				} else {
					hint.ForEach(func(_, part gjson.Result) bool {
						if text := part.Get("text").Str; text != "" {
							textParts = append(textParts, text)
						}
						return true
					})
				}
			case "thinking":
				if th := block.Get("thinking").Str; th != "" {
					pm.HasThinking = true
					if pm.ThinkingText != "" {
						pm.ThinkingText += "\n"
					}
					pm.ThinkingText += th
				}
			case "tool_use", "tool_call":
				tc := parser.ParsedToolCall{
					ToolUseID: block.Get("id").Str,
					ToolName:  block.Get("name").Str,
					Category:  parser.NormalizeToolCategory(block.Get("name").Str),
				}
				tc.InputJSON = qwenpawToolInputJSON(block)
				pm.ToolCalls = append(pm.ToolCalls, tc)
				pm.HasToolUse = true
			case "tool_result":
				output := block.Get("output")
				tr := parser.ParsedToolResult{
					ToolUseID:     block.Get("id").Str,
					ContentLength: qwenpawOutputLength(output),
					ContentRaw:    output.Raw,
				}
				pm.ToolResults = append(pm.ToolResults, tr)
			}
			return true
		})
	}

	pm.Content = strings.Join(textParts, "\n")
	pm.ContentLength = len(pm.Content)
	return pm, true
}

// qwenpawOutputLength gives QwenPaw's folding note no length of its own, so
// it cannot replace a saved output's length when settings hide the text.
func qwenpawOutputLength(output gjson.Result) int {
	if strings.HasPrefix(parser.DecodeContent(output.Raw), "[scroll folded]") {
		return 0
	}
	return parser.ToolResultContentLength(output)
}

// qwenpawRole maps a QwenPaw role string to (ParsedMessage role,
// IsSystem, ok). System messages map to RoleUser + IsSystem so tool
// results remain queryable as user-side content while staying
// distinguishable from real user turns.
func qwenpawRole(role string) (parser.RoleType, bool, bool) {
	switch role {
	case "user":
		return parser.RoleUser, false, true
	case "assistant":
		return parser.RoleAssistant, false, true
	case "system":
		return parser.RoleUser, true, true
	}
	return "", false, false
}

// qwenpawToolInputJSON selects the canonical tool input payload.
// QwenPaw 2 stores JSON in a string. For 1.x, prefer the original
// raw_input string over the structured input object.
func qwenpawToolInputJSON(block gjson.Result) string {
	if block.Get("type").Str == "tool_call" {
		if input := block.Get("input").Str; input != "" {
			return input
		}
		return "{}"
	}
	if raw := block.Get("raw_input"); raw.Exists() {
		if s := strings.TrimSpace(raw.Str); s != "" {
			return s
		}
	}
	if input := block.Get("input"); input.Exists() {
		return input.Raw
	}
	return "{}"
}

// parseQwenPawTimestamp accepts both created_at and legacy timestamp
// values. Timestamps are recorded as local wall-clock time without a
// timezone offset, so naive values are interpreted as time.Local
// (mirroring the Hermes parser). Empty or unparseable inputs return
// the zero time.
func parseQwenPawTimestamp(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05.999",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil { //nolint:forbidigo // QwenPaw source timestamps omit the offset and represent local wall-clock time.
			return t
		}
	}
	return time.Time{}
}

// populateQwenPawFileFields fills the File metadata on the session.
func populateQwenPawFileFields(
	sess *parser.ParsedSession, info os.FileInfo, path string,
) {
	sess.File = parser.FileInfo{
		Path:  path,
		Size:  info.Size(),
		Mtime: info.ModTime().UnixNano(),
	}
}
