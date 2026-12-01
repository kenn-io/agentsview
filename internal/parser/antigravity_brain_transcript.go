package parser

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// Antigravity's agent brain writes a plaintext transcript of a conversation to
//
//	brain/<uuid>/.system_generated/logs/transcript.jsonl
//
// one JSON object per line, one line per step:
//
//	step_index  number  step order, with gaps where a step logged nothing
//	source      string  USER_EXPLICIT, MODEL, or SYSTEM
//	type        string  USER_INPUT, PLANNER_RESPONSE, GENERIC, ...
//	status      string  DONE, ERROR, RUNNING, ...
//	created_at  string  RFC3339
//	content     string  the step's text; absent on some steps
//	thinking    string  the model's reasoning, when it logged any
//	tool_calls  array   [{"name": ..., "args": {...}}]
//
// The output of a tool call is a step of its own. It also has source MODEL,
// but it carries no tool_calls and its type is the tool step (GENERIC on
// current builds). It follows the planner step that made the call, and a
// planner step that makes several calls is followed by one such step per call
// in call order. Such a step is the call's result, not model prose, so it
// becomes a tool result paired with its call. The transcript names no call
// IDs, so results pair with the pending calls in order.
//
// This matters because a conversation's own stream, conversations/<uuid>.pb,
// is AES-encrypted: without the key it holds nothing this parser can read,
// while the brain transcript beside it is plaintext and carries the user's
// turns, the model's turns, its reasoning and its tool calls. So the
// transcript is a session source of its own whenever there is no
// conversations/<uuid>.db for the same conversation. When there is one, the
// database is the record, and its session takes from this transcript only the
// content of steps the database left empty, such as the output of a cleared
// tool step (see fillAntigravityDBStepsFromBrain).
//
// Trust posture (SECURITY.md, "Imports and new readers"): the transcript is
// untrusted structured input. The read is size-capped, unknown sources and
// malformed lines are skipped, and nothing read here is executed or echoed to
// any outbound channel.

const (
	// antigravityBrainTranscriptName is the transcript's file name; the two
	// directories above it are fixed by the brain's own layout.
	antigravityBrainTranscriptName = "transcript.jsonl"
	antigravityBrainGeneratedDir   = ".system_generated"
	antigravityBrainLogsDir        = "logs"

	// maxAntigravityBrainTranscriptBytes caps the transcript read, matching
	// the cap on the trajectory sidecar next door.
	maxAntigravityBrainTranscriptBytes = maxTrajectorySidecarBytes
)

// antigravityBrainTranscriptPath returns where conversation id's brain
// transcript lives under root.
func antigravityBrainTranscriptPath(root, id string) string {
	return filepath.Join(
		root, "brain", id,
		antigravityBrainGeneratedDir,
		antigravityBrainLogsDir,
		antigravityBrainTranscriptName,
	)
}

// antigravityBrainTranscriptConversation reports whether path is a brain
// transcript and, if so, returns the root it sits under and the conversation
// id it belongs to. The shape is checked segment by segment so a file that
// merely shares the name is not mistaken for one.
func antigravityBrainTranscriptConversation(path string) (string, string, bool) {
	clean := filepath.Clean(path)
	if filepath.Base(clean) != antigravityBrainTranscriptName {
		return "", "", false
	}
	logs := filepath.Dir(clean)
	if filepath.Base(logs) != antigravityBrainLogsDir {
		return "", "", false
	}
	generated := filepath.Dir(logs)
	if filepath.Base(generated) != antigravityBrainGeneratedDir {
		return "", "", false
	}
	conversation := filepath.Dir(generated)
	id := filepath.Base(conversation)
	if !IsValidSessionID(id) {
		return "", "", false
	}
	brain := filepath.Dir(conversation)
	if filepath.Base(brain) != "brain" {
		return "", "", false
	}
	return filepath.Dir(brain), id, true
}

// antigravityBrainTranscriptSources lists the brain transcripts under root
// that are sessions in their own right: those whose conversation has no
// conversations/<uuid>.db. A transcript whose conversation does have one is
// left out here and folded into that database's session instead, so one
// conversation never becomes two sessions.
func antigravityBrainTranscriptSources(root string) []string {
	if root == "" {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(root, "brain"))
	if err != nil {
		return nil
	}
	var paths []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id := entry.Name()
		if !IsValidSessionID(id) {
			continue
		}
		path := antigravityBrainTranscriptPath(root, id)
		if !IsRegularFile(path) {
			continue
		}
		if IsRegularFile(filepath.Join(root, "conversations", id+".db")) {
			continue
		}
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return paths
}

// antigravityBrainTranscriptEntry is one logged step.
type antigravityBrainTranscriptEntry struct {
	stepIndex int64
	source    string
	stepType  string
	status    string
	createdAt time.Time
	content   string
	thinking  string
	toolCalls []ParsedToolCall
}

// readAntigravityBrainTranscript parses the transcript at path into entries
// ordered by step_index. A line that is not an object, or that carries no
// step fields at all, is skipped; the rest of the file still reads.
func readAntigravityBrainTranscript(
	path string,
) ([]antigravityBrainTranscriptEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(
		io.LimitReader(f, maxAntigravityBrainTranscriptBytes+1),
	)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxAntigravityBrainTranscriptBytes {
		return nil, fmt.Errorf(
			"antigravity brain transcript %s exceeds %d-byte cap",
			path, int64(maxAntigravityBrainTranscriptBytes),
		)
	}

	var entries []antigravityBrainTranscriptEntry
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !gjson.Valid(line) {
			continue
		}
		parsed := gjson.Parse(line)
		if !parsed.IsObject() {
			continue
		}
		entry := antigravityBrainTranscriptEntry{
			stepIndex: parsed.Get("step_index").Int(),
			source:    parsed.Get("source").Str,
			stepType:  parsed.Get("type").Str,
			status:    parsed.Get("status").Str,
			content:   parsed.Get("content").Str,
			thinking:  parsed.Get("thinking").Str,
			toolCalls: antigravityBrainToolCalls(parsed.Get("tool_calls")),
		}
		if entry.source == "" && entry.stepType == "" {
			continue
		}
		if stamp := parsed.Get("created_at").Str; stamp != "" {
			if ts, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
				entry.createdAt = ts.UTC()
			}
		}
		entries = append(entries, entry)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].stepIndex < entries[j].stepIndex
	})
	return entries, nil
}

// antigravityBrainToolCalls reads the tool_calls array of one step. Arguments
// are kept as the raw JSON object the transcript carried, which is what the
// rest of the pipeline stores for a tool call's input.
func antigravityBrainToolCalls(calls gjson.Result) []ParsedToolCall {
	if !calls.IsArray() {
		return nil
	}
	var out []ParsedToolCall
	for _, call := range calls.Array() {
		name := call.Get("name").Str
		if name == "" {
			continue
		}
		out = append(out, ParsedToolCall{
			ToolName:  name,
			Category:  NormalizeToolCategory(name),
			InputJSON: call.Get("args").Raw,
		})
	}
	return out
}

// roleForAntigravityBrainSource maps a step's producer onto a message role. An
// unrecognized producer is treated as a system row rather than dropped: the
// step's text is still part of the conversation, and claiming it for the user
// or the model would be a guess.
func roleForAntigravityBrainSource(source string) (RoleType, bool) {
	switch source {
	case "USER_EXPLICIT":
		return RoleUser, false
	case "MODEL":
		return RoleAssistant, false
	default:
		return RoleSystem, true
	}
}

// isAntigravityUserTurn reports whether m counts as a user turn. A system row
// is not the user's, and a user message that only carries tool results is a
// transport for a call's output.
func isAntigravityUserTurn(m ParsedMessage) bool {
	return m.Role == RoleUser && !m.IsSystem && len(m.ToolResults) == 0
}

// antigravityBrainTranscriptStep pairs a rendered transcript message with its
// raw step_index from transcript.jsonl so callers can transfer per-step
// generation metadata from SQLite gen_metadata.
type antigravityBrainTranscriptStep struct {
	stepIndex int
	msg       ParsedMessage
}

// antigravityBrainPlannerResponseType is the type of a model turn, the only
// MODEL step that is the model's own output rather than a tool's.
const antigravityBrainPlannerResponseType = "PLANNER_RESPONSE"

// isAntigravityBrainToolOutput reports whether entry is the output of a tool
// call rather than a model turn.
func isAntigravityBrainToolOutput(entry antigravityBrainTranscriptEntry) bool {
	return entry.source == "MODEL" &&
		entry.stepType != antigravityBrainPlannerResponseType &&
		len(entry.toolCalls) == 0
}

// antigravityToolOutputText drops the timing lines Antigravity writes ahead of
// a tool's output, in the brain transcript and in the database alike. They
// repeat the step's timestamps and are not part of what the tool returned.
// Only leading lines whose value is a timestamp are dropped, so output that
// itself starts with such a label keeps it.
func antigravityToolOutputText(content string) string {
	for {
		line, rest, found := strings.Cut(content, "\n")
		if !isAntigravityTimingLine(line) {
			return content
		}
		if !found {
			return ""
		}
		content = rest
	}
}

func isAntigravityTimingLine(line string) bool {
	for _, label := range []string{"Created At: ", "Completed At: "} {
		if value, ok := strings.CutPrefix(line, label); ok {
			_, err := time.Parse(time.RFC3339, value)
			return err == nil
		}
	}
	return false
}

// collectAntigravityBrainTranscriptSteps reads the transcript at path and
// renders its steps.
func collectAntigravityBrainTranscriptSteps(
	path string,
) ([]antigravityBrainTranscriptStep, error) {
	entries, err := readAntigravityBrainTranscript(path)
	if err != nil {
		return nil, err
	}
	return renderAntigravityBrainTranscriptSteps(entries), nil
}

// renderAntigravityBrainTranscriptSteps renders one step-indexed message per
// logged step, in step order. A tool's output becomes a result-only user
// message that the sync engine pairs with its call and then drops, as for the
// trajectory sidecar. An output with no pending call to pair with stays a
// message of its own so its text is not lost.
func renderAntigravityBrainTranscriptSteps(
	entries []antigravityBrainTranscriptEntry,
) []antigravityBrainTranscriptStep {
	steps := make([]antigravityBrainTranscriptStep, 0, len(entries))
	// pending holds the IDs of the latest planner step's calls that have no
	// output yet.
	var pending []string
	for _, entry := range entries {
		stepIndex := int(entry.stepIndex)
		if isAntigravityBrainToolOutput(entry) && len(pending) > 0 {
			// The transcript names no call IDs; outputs follow their calls
			// in call order.
			id := pending[0]
			pending = pending[1:]
			output := antigravityToolOutputText(entry.content)
			raw, _ := json.Marshal(output)
			steps = append(steps, antigravityBrainTranscriptStep{
				stepIndex: stepIndex,
				msg: ParsedMessage{
					Role:          RoleUser,
					Timestamp:     entry.createdAt,
					SourceType:    entry.stepType,
					SourceSubtype: entry.status,
					ToolResults: []ParsedToolResult{{
						ToolUseID:     id,
						ContentRaw:    string(raw),
						ContentLength: len(output),
					}},
				},
			})
			continue
		}
		role, isSystem := roleForAntigravityBrainSource(entry.source)
		content := entry.content
		toolCalls := slices.Clone(entry.toolCalls)
		if entry.source == "MODEL" && !isAntigravityBrainToolOutput(entry) {
			// A new model turn: outputs that follow belong to its calls.
			pending = pending[:0]
			for i := range toolCalls {
				toolCalls[i].ToolUseID = fmt.Sprintf(
					"agy-brain-%d-%d", stepIndex, i,
				)
				pending = append(pending, toolCalls[i].ToolUseID)
			}
		} else if isAntigravityBrainToolOutput(entry) {
			content = antigravityToolOutputText(content)
		}
		if content == "" && len(toolCalls) > 0 {
			// A step that only called tools has no prose of its own, so the
			// call headers are the message text, exactly as the trajectory
			// reader renders them.
			headers := make([]string, 0, len(toolCalls))
			for i := range toolCalls {
				header := formatToolHeader(
					toolCalls[i].Category,
					agyToolDetail(
						toolCalls[i].ToolName, toolCalls[i].InputJSON,
					),
				)
				toolCalls[i].Rendering = header
				headers = append(headers, header)
			}
			content = strings.Join(headers, "\n")
		}
		steps = append(steps, antigravityBrainTranscriptStep{
			stepIndex: int(entry.stepIndex),
			msg: ParsedMessage{
				Role:          role,
				IsSystem:      isSystem,
				Content:       content,
				ContentLength: len(content),
				ThinkingText:  entry.thinking,
				HasThinking:   entry.thinking != "",
				ToolCalls:     toolCalls,
				HasToolUse:    len(toolCalls) > 0,
				Timestamp:     entry.createdAt,
				SourceType:    entry.stepType,
				SourceSubtype: entry.status,
			},
		})
	}
	return steps
}

// collectAntigravityBrainTranscriptMessages renders one message per logged
// step, in step order. Ordinals are assigned by the caller's own ordering
// pass when the messages join a database session.
func collectAntigravityBrainTranscriptMessages(path string) ([]ParsedMessage, error) {
	steps, err := collectAntigravityBrainTranscriptSteps(path)
	if err != nil {
		return nil, err
	}
	messages := make([]ParsedMessage, len(steps))
	for i, s := range steps {
		messages[i] = s.msg
	}
	return messages, nil
}

// parseAntigravityBrainTranscriptSession parses a brain transcript that is a
// session in its own right, which is the case for every conversation whose
// own stream is encrypted and has no database beside it.
func parseAntigravityBrainTranscriptSession(
	path, id, project, machine string,
) (*ParsedSession, []ParsedMessage, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}
	messages, err := collectAntigravityBrainTranscriptMessages(path)
	if err != nil {
		return nil, nil, err
	}
	for i := range messages {
		messages[i].Ordinal = i
	}

	var firstMessage string
	var userCount int
	var startedAt, endedAt time.Time
	for _, m := range messages {
		if isAntigravityUserTurn(m) {
			userCount++
			if firstMessage == "" && m.Content != "" {
				firstMessage = truncate(
					strings.ReplaceAll(m.Content, "\n", " "), 300,
				)
			}
		}
		if m.Timestamp.IsZero() {
			continue
		}
		if startedAt.IsZero() || m.Timestamp.Before(startedAt) {
			startedAt = m.Timestamp
		}
		if m.Timestamp.After(endedAt) {
			endedAt = m.Timestamp
		}
	}
	if startedAt.IsZero() {
		startedAt = info.ModTime()
	}
	if endedAt.IsZero() {
		endedAt = info.ModTime()
	}

	sess := &ParsedSession{
		ID:               antigravityIDPrefix + id,
		Project:          project,
		Machine:          machine,
		Agent:            AgentAntigravity,
		FirstMessage:     firstMessage,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		File: FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}
	accumulateMessageTokenUsage(sess, messages)
	return sess, messages, nil
}

// fillAntigravityDBStepsFromBrain fills in, from the brain transcript line
// with the same step_index, content a database step lacks. Antigravity clears
// old steps' content from the database to save context while the transcript
// keeps it, and older builds store tool output in typed bodies this decoder
// does not read. Only gaps are filled; content the database holds always wins.
// A step filled here no longer counts as unread.
func fillAntigravityDBStepsFromBrain(
	result antigravityStepLoadResult,
	entries []antigravityBrainTranscriptEntry,
) antigravityStepLoadResult {
	if len(entries) == 0 {
		return result
	}
	byStep := make(map[int]antigravityBrainTranscriptEntry, len(entries))
	for _, entry := range entries {
		byStep[int(entry.stepIndex)] = entry
	}
	changed := false
	for i := range result.steps {
		step := &result.steps[i]
		entry, ok := byStep[step.idx]
		if !ok {
			continue
		}
		if step.decoded && step.msg.Role == RoleAssistant &&
			step.msg.Timestamp.IsZero() && !entry.createdAt.IsZero() {
			// A turn rebuilt from a row that did not parse has no time of
			// its own.
			step.msg.Timestamp = entry.createdAt
			changed = true
		}
		if entry.content == "" && entry.thinking == "" {
			// A cleared planner the transcript logged with nothing more than
			// its calls, or a tool output it logged as empty, lost nothing
			// the database cannot show.
			planner := step.msg.Role == RoleAssistant && entry.source == "MODEL" &&
				len(entry.toolCalls) <= len(step.msg.ToolCalls)
			output := len(step.msg.ToolResults) == 1 && isAntigravityBrainToolOutput(entry)
			if step.lost && step.decoded && (planner || output) {
				step.unread = false
			}
			continue
		}
		filled, resolved := fillAntigravityDBStep(step, entry)
		if resolved {
			step.unread = false
		}
		changed = changed || filled
	}
	if changed {
		result.messages = decodedAntigravityMessages(result.steps)
	}
	return result
}

// fillAntigravityDBStep fills one step's gaps from its transcript line. It
// reports whether it changed anything, and whether the step is now complete:
// a tool output with no call to pair with is shown but stays unread, so a
// covering sidecar that pairs it still wins.
func fillAntigravityDBStep(
	step *antigravityLoadedStep, entry antigravityBrainTranscriptEntry,
) (filled, resolved bool) {
	msg := &step.msg
	prior := *msg
	switch {
	case step.decoded && len(msg.ToolResults) == 1:
		// A tool result the database kept no output for.
		if msg.ToolResults[0].ContentLength > 0 || !isAntigravityBrainToolOutput(entry) {
			return false, false
		}
		output := antigravityToolOutputText(entry.content)
		if output == "" {
			// The transcript logged this output as empty, so nothing is
			// missing.
			return false, true
		}
		raw, err := json.Marshal(output)
		if err != nil {
			return false, false
		}
		msg.ToolResults[0].ContentRaw = string(raw)
		msg.ToolResults[0].ContentLength = len(output)
		return true, true
	case step.decoded && msg.Role == RoleAssistant:
		// A model turn whose text or thinking was cleared.
		filled := false
		if msg.ThinkingText == "" && entry.thinking != "" {
			msg.ThinkingText = entry.thinking
			msg.HasThinking = true
			filled = true
		}
		if entry.content != "" && msg.Content == antigravityToolHeaders(msg.ToolCalls) {
			// Prose replaces the call headers, so no call carries one.
			msg.Content = entry.content
			msg.ContentLength = len(msg.Content)
			for i := range msg.ToolCalls {
				msg.ToolCalls[i].Rendering = ""
			}
			filled = true
		}
		// The transcript line accounts for the turn's text and thinking;
		// calls it records that the database could not restore stay missing.
		return filled, len(entry.toolCalls) <= len(msg.ToolCalls)
	case step.decoded:
		return false, false
	default:
		// A step that showed nothing, such as a cleared system message.
		role, isSystem := roleForAntigravityBrainSource(entry.source)
		// A planner line whose calls the database could not restore shows
		// its text but stays missing those calls.
		resolved = len(entry.toolCalls) == 0
		if role == RoleAssistant && entry.stepType != antigravityBrainPlannerResponseType {
			// Tool output with no call to pair with.
			role, isSystem = RoleUser, true
			resolved = false
		}
		if role == RoleSystem {
			role = RoleUser
		}
		content := entry.content
		if isAntigravityBrainToolOutput(entry) {
			content = antigravityToolOutputText(content)
		}
		if content == "" && entry.thinking == "" {
			return false, false
		}
		timestamp := step.createdAt
		if timestamp.IsZero() {
			timestamp = entry.createdAt
		}
		*msg = ParsedMessage{
			Role:          role,
			IsSystem:      isSystem,
			Content:       content,
			ContentLength: len(content),
			ThinkingText:  entry.thinking,
			HasThinking:   entry.thinking != "",
			Timestamp:     timestamp,
		}
	}
	// Generation metadata the database attached to this step stays.
	msg.Model = prior.Model
	msg.ReasoningEffort = prior.ReasoningEffort
	msg.ContextTokens, msg.HasContextTokens = prior.ContextTokens, prior.HasContextTokens
	msg.OutputTokens, msg.HasOutputTokens = prior.OutputTokens, prior.HasOutputTokens
	step.decoded = true
	return true, resolved
}
