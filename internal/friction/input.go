package friction

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/signals"
)

// SourceSubtypeInterrupted marks Claude's interrupted-request system rows.
const SourceSubtypeInterrupted = "interrupted"

// RawMessage is one archived message row, as the caller read it from
// the store. The adapter never reads the store itself.
type RawMessage struct {
	Ordinal           int
	Role              string
	Content           string
	ThinkingText      string
	IsSystem          bool
	IsCompactBoundary bool
	SourceSubtype     string
	Timestamp         time.Time
	ContextTokens     int
	HasContextTokens  bool
}

// RawToolCall is one archived tool call. LastEventContent and
// EventStatus come from the call's last tool_result_events row.
// Timestamp is the call's time when known; zero falls back to the
// owning message's timestamp.
type RawToolCall struct {
	MessageOrdinal      int
	CallIndex           int
	ToolName            string
	Category            string
	InputJSON           string
	FilePath            string
	ResultContent       string
	LastEventContent    string
	EventSource         string
	EventContentLength  int
	EventStatus         string
	ContentFailure      bool
	ContentFailureKnown bool
	Timestamp           time.Time
}

// Summaries that contradict a successful exit veto repair links only. The
// historical failure detector intentionally uses a narrower set of signals.
var negativeResult = regexp.MustCompile(`(?im)\bexit(?:ed with)? (?:status|code)[:=]?\s*-?[1-9][0-9]*\b|^\s*(?:--- FAIL:|FAIL(?:ED)?(?:\s|$)|build failed\b|(?:fatal|error):\s)|\b[1-9][0-9]* (?:tests? )?failed\b|^(?:Process running with session ID|Script running with cell ID)\b`)

type repairOutcome int

const (
	repairUnknown repairOutcome = iota
	repairFailed
	repairPassed
)

func (c RawToolCall) repairOutcome(agent string, failed bool) repairOutcome {
	switch c.EventStatus {
	case "failed", "error", "errored", "denied", "cancelled":
		return repairFailed
	}
	if c.EventStatus != "" && !signals.IsCompletedToolStatus(c.EventStatus) {
		return repairUnknown
	}
	switch c.EventSource {
	case "wait_output", "subagent_notification", "progress":
		// These describe a child or an update, not the call's completion.
		return repairUnknown
	case "tool_result", "function_call_output", "custom_tool_call_output", "tool_execution":
	default:
		if !signals.IsCompletedToolStatus(c.EventStatus) {
			return repairUnknown
		}
	}
	if c.LastEventContent == "" && c.EventContentLength != 0 {
		return repairUnknown // stripped by storage policy
	}
	if c.Category == "Bash" || (c.Category == "" && parser.NormalizeToolCategory(c.ToolName) == "Bash") {
		if (c.EventSource == "function_call_output" || c.EventSource == "custom_tool_call_output") && parser.IsCodexFormatAgent(parser.AgentType(agent)) {
			if outcome, ok := codexExecOutcome(c.LastEventContent, failed); ok {
				return outcome
			}
		}
		if negativeResult.MatchString(c.LastEventContent) ||
			(c.ResultContent != c.LastEventContent && negativeResult.MatchString(c.ResultContent)) {
			return repairFailed
		}
	}
	if failed {
		return repairFailed
	}
	return repairPassed
}

type codexExecEnvelope struct {
	Output    jsontext.Value     `json:"output"`
	Metadata  *codexExecMetadata `json:"metadata"`
	SessionID jsontext.Value     `json:"session_id"`
	ChunkID   jsontext.Value     `json:"chunk_id"`
}

type codexExecMetadata struct {
	ExitCode  jsontext.Value `json:"exit_code"`
	Duration  *float64       `json:"duration_seconds"`
	SessionID jsontext.Value `json:"session_id"`
	ChunkID   jsontext.Value `json:"chunk_id"`
}

func (e codexExecEnvelope) exitCode() (int, bool) {
	var code int
	if e.Metadata == nil || e.Metadata.ExitCode.Kind() != '0' || json.Unmarshal(e.Metadata.ExitCode, &code) != nil {
		return 0, false
	}
	return code, true
}

// A command can print JSON too. Only interpret the execution envelope,
// never a nested field or a substring of stdout.
func parseCodexExecEnvelope(text string) (codexExecEnvelope, bool) {
	var e codexExecEnvelope
	if !strings.HasPrefix(text, "{") || json.Unmarshal([]byte(text), &e, json.RejectUnknownMembers(true)) != nil {
		return e, false
	}
	if !isOptionalScalar(e.ChunkID) || (e.Metadata != nil && !isOptionalScalar(e.Metadata.ChunkID)) {
		return e, false
	}
	return e, e.Metadata != nil || hasSessionID(e.SessionID)
}

func isOptionalScalar(v jsontext.Value) bool {
	return len(v) == 0 || v.Kind() == 'n' || v.Kind() == '"' || v.Kind() == '0'
}

func hasSessionID(id jsontext.Value) bool {
	return len(id) > 0 && id.Kind() != 'n'
}

var (
	codexRunningHeader  = regexp.MustCompile(`^(?:Chunk ID: [^\r\n]+\r?\n)?(?:Wall time:? [^\r\n]+\r?\n)?(?:Process running with session ID|Script running with cell ID)\b`)
	codexTruncatedArray = regexp.MustCompile(`^\[\s*\{\s*"`)
	codexEnvelopeKey    = regexp.MustCompile(`"(?:output|metadata|session_id|chunk_id)"\s*:`)
)

// A function_call_output may carry typed content blocks instead of a string.
// Validate the whole array before interpreting any text as execution status.
func codexTextRuns(text string) [][]string {
	if !strings.HasPrefix(text, "[") {
		return nil
	}
	var blocks []jsontext.Value
	if json.Unmarshal([]byte(text), &blocks) != nil {
		return nil
	}
	// A valid array may contain no text (including an explicit empty result).
	// Keep nil for arrays whose shape we couldn't validate.
	texts := make([][]string, 0)
	var run []string
	for _, raw := range blocks {
		var tag struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &tag) != nil {
			return nil
		}
		switch tag.Type {
		case "text", "input_text", "output_text":
			var b struct {
				Type string  `json:"type"`
				Text *string `json:"text"`
			}
			if json.Unmarshal(raw, &b, json.RejectUnknownMembers(true)) != nil || b.Text == nil {
				return nil
			}
			run = append(run, *b.Text)
			continue
		case "input_image":
			var b struct {
				Type     string  `json:"type"`
				ImageURL *string `json:"image_url"`
			}
			if json.Unmarshal(raw, &b, json.RejectUnknownMembers(true)) != nil || b.ImageURL == nil {
				return nil
			}
		case "agentsview_image":
			// drop/offload replace input_image with a v1 archive placeholder.
			// Its text is a display caption, not command output.
			var b struct {
				Type      string  `json:"type"`
				Text      *string `json:"text"`
				Version   int     `json:"version"`
				MediaType string  `json:"media_type"`
				ByteSize  *int64  `json:"byte_size"`
				SHA256    string  `json:"sha256"`
				ImageRef  string  `json:"image_ref"`
			}
			if json.Unmarshal(raw, &b, json.RejectUnknownMembers(true)) != nil ||
				b.Text == nil || b.Version != 1 || b.MediaType == "" || b.ByteSize == nil || *b.ByteSize < 0 {
				return nil
			}
		default:
			return nil
		}
		// An image ends the contiguous text run; its caption is never output.
		texts = appendCodexTextRun(texts, run)
		run = nil
	}
	return appendCodexTextRun(texts, run)
}

// Plain text retains its original boundaries. An object occupies its own run,
// so neither its nested fields nor text across it becomes a status header.
func appendCodexTextRun(dst [][]string, run []string) [][]string {
	joined := strings.Join(run, "")
	for len(run) > 0 {
		i := slices.IndexFunc(run, func(s string) bool { return strings.HasPrefix(strings.TrimSpace(s), "{") })
		if i < 0 {
			return append(dst, run)
		}
		if i > 0 {
			dst = append(dst, run[:i])
			for _, block := range run[:i] {
				joined = joined[len(block):]
			}
			run = run[i:]
		}
		end := codexObjectSpan(joined, run[0])
		dst = append(dst, []string{joined[:end]})
		joined = joined[end:]
		for len(run) > 0 && len(run[0]) <= end {
			end -= len(run[0])
			run = run[1:]
		}
		if end > 0 {
			run[0] = run[0][end:] // trailing text in the object's last block
		}
	}
	return dst
}

func codexObjectSpan(joined, first string) int {
	// The envelope decoder still rejects duplicate keys.
	dec := jsontext.NewDecoder(strings.NewReader(joined), jsontext.AllowDuplicateNames(true))
	if dec.SkipValue() == nil {
		return int(dec.InputOffset())
	}
	if codexEnvelopeKey.MatchString(joined) {
		return len(joined) // a truncated envelope; its key can span blocks
	}
	return len(first)
}

// The bool reports whether the caller should use this outcome, including
// repairUnknown when a structured result lacks reliable completion evidence.
func codexExecOutcome(text string, failed bool) (repairOutcome, bool) {
	text = strings.TrimSpace(text)
	runs := codexTextRuns(text)
	if runs == nil {
		// An unsupported or truncated content-block array has no trustworthy completion evidence.
		if strings.HasPrefix(text, "[") && (jsontext.Value(text).IsValid() || codexTruncatedArray.MatchString(text)) {
			return repairUnknown, true
		}
		return codexTextOutcome(text)
	}
	// A session handle in any block leaves the call pending. Otherwise a
	// failure takes precedence over a successful exit in another block.
	outcome, recognized := repairPassed, false
	for _, run := range runs {
		suffix := strings.Join(run, "")
		for i, block := range run {
			if o, ok := codexTextOutcome(strings.TrimSpace(block)); ok {
				outcome, recognized = min(outcome, o), true
			}
			// Join only contiguous plain text: object runs are singletons.
			if i+1 < len(run) {
				if o, ok := codexHeaderOutcome(strings.TrimSpace(suffix)); ok {
					outcome, recognized = min(outcome, o), true
				}
			}
			if outcome == repairUnknown {
				return outcome, true
			}
			suffix = suffix[len(block):]
		}
	}
	if recognized {
		return outcome, true
	}
	// Only when there is no execution status, check both block boundaries
	// and the uninterrupted text. Neither view includes image captions.
	if failed {
		return repairFailed, true
	}
	for _, run := range runs {
		if slices.ContainsFunc(run, negativeResult.MatchString) ||
			(len(run) > 1 && negativeResult.MatchString(strings.Join(run, ""))) {
			return repairFailed, true
		}
	}
	return repairPassed, true
}

func codexHeaderOutcome(text string) (repairOutcome, bool) {
	if codexRunningHeader.MatchString(text) {
		return repairUnknown, true
	}
	if end, success := parser.CodexExitHeader(text); end != 0 {
		if success {
			return repairPassed, true
		}
		return repairFailed, true
	}
	return repairUnknown, false
}

func codexTextOutcome(text string) (repairOutcome, bool) {
	if outcome, ok := codexHeaderOutcome(text); ok {
		return outcome, true
	}
	e, ok := parseCodexExecEnvelope(text)
	if !ok {
		// An object can resemble an exec result but be truncated, repeat a key,
		// or carry business metadata. Do not trust its exit code or fall through
		// to the plain-text success path.
		if strings.HasPrefix(text, "{") {
			var fields map[string]jsontext.Value
			if json.Unmarshal([]byte(text), &fields, jsontext.AllowDuplicateNames(true)) == nil {
				return repairUnknown, fields["output"] != nil || fields["metadata"] != nil ||
					fields["session_id"] != nil || fields["chunk_id"] != nil
			}
			if codexEnvelopeKey.MatchString(text) {
				return repairUnknown, true
			}
		}
		return repairUnknown, false
	}
	code, ok := e.exitCode()
	if !ok || hasSessionID(e.SessionID) || hasSessionID(e.Metadata.SessionID) {
		return repairUnknown, true
	}
	if code != 0 {
		return repairFailed, true
	}
	if e.Output.Kind() != '"' {
		return repairUnknown, true
	}
	return repairPassed, true
}

func (c RawToolCall) repairInput(agent string) string {
	// Cloud commandExecution used to flatten argv into the "command" field.
	// Only new projections carry argv (null for a shell string).
	if agent == "codex-cloud" && c.ToolName == "shell_command" {
		var input struct {
			Argv jsontext.Value `json:"argv"`
		}
		if json.Unmarshal([]byte(c.InputJSON), &input) != nil || len(input.Argv) == 0 {
			return ""
		}
	}
	// Only trust {} when the provider retains the original argument field.
	if c.InputJSON == "{}" {
		switch agent {
		case "claude", "copilot", "fx", "opencode":
			return c.InputJSON
		default:
			return ""
		}
	}
	// Codex custom apply_patch calls retain the patch itself, not JSON.
	if c.ToolName == "apply_patch" && strings.HasPrefix(c.InputJSON, "*** Begin Patch\n") &&
		strings.HasSuffix(strings.TrimSpace(c.InputJSON), "*** End Patch") {
		return c.InputJSON
	}
	if strings.TrimSpace(c.InputJSON) == "null" || !jsontext.Value(c.InputJSON).IsValid() {
		return ""
	}
	return c.InputJSON
}

// BuildOptions tunes BuildSessionInput.
type BuildOptions struct {
	// RedactedToolRenderings prefers the redacted rendering when
	// stripping tool calls from assistant text (storage policies that
	// drop tool inputs store the redacted form).
	RedactedToolRenderings bool
	// PressureMax is the session's peak context pressure as the
	// quality signal pass computed it (sessions.context_pressure_max).
	PressureMax *float64
}

// SessionInput is one subject mapped into the stream the detectors
// expect.
type SessionInput struct {
	SubjectID  string
	Dims       Dims
	IsSubAgent bool
	Excluded   bool
	Messages   []Message
	// Interruptions holds the rows with is_system=1 and
	// source_subtype "interrupted" that Messages drops as system rows.
	// It feeds DetectInterruptions (spec §6.8).
	Interruptions []Message
	Patterns      PatternInput
}

func (c RawToolCall) row() signals.ToolCallRow {
	return signals.ToolCallRow{
		ToolName:            c.ToolName,
		Category:            c.Category,
		InputJSON:           c.InputJSON,
		FilePath:            c.FilePath,
		ResultContent:       c.ResultContent,
		MessageOrdinal:      c.MessageOrdinal,
		CallIndex:           c.CallIndex,
		EventStatus:         c.EventStatus,
		ContentFailure:      c.ContentFailure,
		ContentFailureKnown: c.ContentFailureKnown,
	}
}

// NoiseToolName is the name the expected-noise allowlist matches
// (spec §6.3): "bash" for any Bash-category call, otherwise the
// lowercased tool name.
func NoiseToolName(toolName, category string) string {
	if category == "Bash" {
		return "bash"
	}
	return strings.ToLower(toolName)
}

// BuildSessionInput maps archived rows into the detector stream and pattern input.
// It does not mutate the caller's slices.
func BuildSessionInput(subjectID string, dims Dims, isSubAgent bool, msgs []RawMessage, calls []RawToolCall, opts BuildOptions) SessionInput {
	msgs = slices.Clone(msgs)
	slices.SortStableFunc(msgs, func(a, b RawMessage) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	calls = slices.Clone(calls)
	slices.SortStableFunc(calls, func(a, b RawToolCall) int {
		return cmp.Or(cmp.Compare(a.MessageOrdinal, b.MessageOrdinal), cmp.Compare(a.CallIndex, b.CallIndex))
	})

	msgTime := make(map[int]time.Time, len(msgs))
	for _, m := range msgs {
		if _, ok := msgTime[m.Ordinal]; !ok {
			msgTime[m.Ordinal] = m.Timestamp
		}
	}
	callTime := func(c RawToolCall) time.Time {
		if !c.Timestamp.IsZero() {
			return c.Timestamp
		}
		return msgTime[c.MessageOrdinal]
	}

	in := SessionInput{SubjectID: subjectID, Dims: dims, IsSubAgent: isSubAgent}
	emitCall := func(c RawToolCall) {
		text := c.ResultContent
		if c.EventStatus != "" && c.LastEventContent != "" {
			text = c.LastEventContent
		}
		failed := signals.IsFailure(c.row())
		in.Messages = append(in.Messages, Message{
			Ordinal: c.MessageOrdinal, Role: "tool", Text: text,
			Failed: failed, Passed: c.repairOutcome(dims.Agent, failed) == repairPassed, InputJSON: c.repairInput(dims.Agent),
			ToolName: c.ToolName, NoiseName: NoiseToolName(c.ToolName, c.Category),
			CallIndex: c.CallIndex, Timestamp: callTime(c),
		})
	}

	j := 0
	for _, m := range msgs {
		for j < len(calls) && calls[j].MessageOrdinal < m.Ordinal {
			emitCall(calls[j])
			j++
		}
		k := j
		for k < len(calls) && calls[k].MessageOrdinal == m.Ordinal {
			k++
		}
		own := calls[j:k]
		switch {
		case m.IsCompactBoundary:
			in.Patterns.CompactBoundaries = append(in.Patterns.CompactBoundaries, m.Ordinal)
			in.Patterns.BoundaryTimes = append(in.Patterns.BoundaryTimes, m.Timestamp)
		case m.IsSystem && m.SourceSubtype == SourceSubtypeInterrupted:
			in.Interruptions = append(in.Interruptions, Message{
				Ordinal: m.Ordinal, Role: m.Role, Text: m.Content, Timestamp: m.Timestamp,
			})
		case m.IsSystem || m.SourceSubtype == "tool_result":
			// System and tool-result rows do not enter the correction stream.
		case m.Role == "user":
			in.Messages = append(in.Messages, Message{
				Ordinal: m.Ordinal, Role: m.Role, Text: m.Content, Timestamp: m.Timestamp,
			})
			in.Patterns.UserOrdinals = append(in.Patterns.UserOrdinals, m.Ordinal)
		case m.Role == "assistant":
			in.Messages = append(in.Messages, Message{
				Ordinal: m.Ordinal, Role: m.Role,
				Text:      AssistantText(dims.Agent, m.Content, m.ThinkingText, own, opts.RedactedToolRenderings),
				Timestamp: m.Timestamp,
			})
		}
		for _, c := range own {
			emitCall(c)
		}
		j = k
	}
	for ; j < len(calls); j++ {
		emitCall(calls[j])
	}

	ordinals := make([]signals.ToolCallOrdinal, 0, len(calls))
	for _, c := range calls {
		in.Patterns.Calls = append(in.Patterns.Calls, c.row())
		in.Patterns.CallTimes = append(in.Patterns.CallTimes, callTime(c))
		ordinals = append(ordinals, signals.ToolCallOrdinal{MessageOrdinal: c.MessageOrdinal, ToolName: c.ToolName})
	}
	in.Patterns.MidTaskCompactions = signals.CountMidTaskCompactions(in.Patterns.CompactBoundaries, ordinals)
	in.Patterns.PressureMax = opts.PressureMax
	if opts.PressureMax != nil {
		in.Patterns.PressureAt = peakContextTime(msgs)
	}
	return in
}

// peakContextTime returns the first assistant timestamp at the maximum
// recorded context size, including system rows.
func peakContextTime(msgs []RawMessage) time.Time {
	var at time.Time
	best := -1
	for _, m := range msgs {
		if m.Role == "assistant" && m.HasContextTokens && m.ContextTokens > best {
			best, at = m.ContextTokens, m.Timestamp
		}
	}
	return at
}
