package friction

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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
var (
	negativeResult = regexp.MustCompile(`(?im)\bexit(?:ed with)? (?:status|code)[:=]?\s*-?[1-9][0-9]*\b|^\s*(?:--- FAIL:|FAIL(?:ED)?(?:\s|$)|build failed\b|(?:fatal|error):\s)|\b[1-9][0-9]* (?:tests? )?failed\b|^(?:Process running with session ID|Script running with cell ID)\b`)
	// Anchored subsets of negativeResult for mid-line block boundaries so
	// fragmented block arrays stay linear in total text length.
	negativeResultIndented = regexp.MustCompile(`(?i)^(?:--- FAIL:|FAIL(?:ED)?(?:\s|$)|build failed\b|(?:fatal|error):\s)`)
	negativeResultRunning  = regexp.MustCompile(`(?i)^(?:Process running with session ID|Script running with cell ID)\b`)
)

type repairOutcome int

const (
	repairUnknown repairOutcome = iota
	repairFailed
	repairPassed
)

// outcomes decides whether to file this call and whether it repairs an earlier one.
func (c RawToolCall) outcomes(agent string, failed, ambiguousEmpty bool) (bool, repairOutcome) {
	switch c.EventStatus {
	case "failed", "error", "errored", "denied", "cancelled":
		return failed || agent == string(parser.AgentTraeX), repairFailed
	}
	if c.EventStatus != "" && !signals.IsCompletedToolStatus(c.EventStatus) {
		return failed, repairUnknown
	}
	switch c.EventSource {
	case "wait_output", "subagent_notification", "progress":
		// These describe a child or an update, not the call's completion.
		return failed, repairUnknown
	case "tool_result", "function_call_output", "custom_tool_call_output", "tool_execution":
	default:
		if !signals.IsCompletedToolStatus(c.EventStatus) {
			return failed, repairUnknown
		}
	}
	if c.LastEventContent == "" && c.EventContentLength != 0 {
		return failed, repairUnknown // stripped by storage policy
	}
	if ambiguousEmpty && c.EventStatus == "" && c.LastEventContent == "" {
		// Older archives recorded missing results just like silent completions.
		return failed, repairUnknown
	}
	if c.Category == "Bash" || (c.Category == "" && parser.NormalizeToolCategory(c.ToolName) == "Bash") {
		if (c.EventSource == "function_call_output" || c.EventSource == "custom_tool_call_output") && parser.IsCodexFormatAgent(parser.AgentType(agent)) {
			text := strings.TrimSpace(c.LastEventContent)
			if agent == string(parser.AgentTraeX) && !strings.HasPrefix(text, "[") {
				// TraeX archives joined stdout. Only a terminal exit in the whole
				// result can supersede the content heuristic for an error finding.
				if outcome, ok := codexTextOutcome(text); ok {
					if outcome != repairUnknown && (c.EventStatus == "" || c.EventStatus == "completed") {
						failed = outcome == repairFailed
					}
					return failed, outcome
				}
			} else if outcome, ok := codexExecOutcome(text, failed); ok {
				return failed, outcome
			}
		}
		if negativeResult.MatchString(c.LastEventContent) ||
			(c.ResultContent != c.LastEventContent && negativeResult.MatchString(c.ResultContent)) {
			return failed, repairFailed
		}
	}
	if failed {
		return failed, repairFailed
	}
	return failed, repairPassed
}

var (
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
		if len(run) > 0 {
			texts = append(texts, run)
		}
		run = nil
	}
	if len(run) > 0 {
		texts = append(texts, run)
	}
	return texts
}

// The bool reports whether the caller should use this outcome, including
// repairUnknown when a structured result lacks reliable completion evidence.
func codexExecOutcome(text string, failed bool) (repairOutcome, bool) {
	text = strings.TrimSpace(text)
	runs := codexTextRuns(text)
	if runs == nil {
		// An unsupported or truncated content-block array has no trustworthy completion evidence.
		if strings.HasPrefix(text, "[") && (jsontext.Value(text).IsValid(jsontext.AllowDuplicateNames(true)) || codexTruncatedArray.MatchString(text)) {
			return repairUnknown, true
		}
		return codexTextOutcome(text)
	}
	outcome, recognized := repairPassed, false
	for _, run := range runs {
		if o, ok := codexRunOutcome(run); ok {
			if o == repairUnknown {
				return o, true
			}
			outcome, recognized = min(outcome, o), true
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
	if slices.ContainsFunc(runs, runHasNegativeResult) {
		return repairFailed, true
	}
	return repairPassed, true
}

func runHasNegativeResult(run []string) bool {
	joined := strings.Join(run, "")
	if negativeResult.MatchString(joined) {
		return true
	}
	// Check individual non-empty blocks (sum of lengths == len(joined)) and
	// anchored prefixes at each distinct block boundary without rescanning
	// the entire remaining suffix.
	const maxAnchoredPrefix = 64
	offset := 0
	wsEnd := 0
	lastOffset := -1
	lastTrim := -1
	for _, block := range run {
		if block != "" && negativeResult.MatchString(block) {
			return true
		}
		if offset != lastOffset && offset < len(joined) {
			lastOffset = offset
			if negativeResultRunning.MatchString(joined[offset:min(len(joined), offset+maxAnchoredPrefix)]) {
				return true
			}
		}
		if wsEnd < offset {
			wsEnd = offset
		}
		for wsEnd < len(joined) {
			switch joined[wsEnd] {
			case ' ', '\t', '\r', '\f':
				wsEnd++
				continue
			}
			break
		}
		if wsEnd != lastTrim && wsEnd < len(joined) {
			lastTrim = wsEnd
			if negativeResultIndented.MatchString(joined[wsEnd:min(len(joined), wsEnd+maxAnchoredPrefix)]) {
				return true
			}
		}
		offset += len(block)
	}
	return false
}

// A leading exit header owns the entire run, including stdout in later blocks.
func codexRunOutcome(run []string) (repairOutcome, bool) {
	if o, ok := codexExitOutcome(strings.TrimSpace(strings.Join(run, ""))); ok {
		return o, true
	}
	outcome, recognized := repairPassed, false
	for _, seg := range parser.CodexTextSegments(run) {
		joined := strings.TrimRightFunc(strings.Join(seg, ""), unicode.IsSpace)
		offset := 0
		wsEnd := 0
		lastTrim := -1
		for i, block := range seg {
			if block != "" {
				if o, ok := codexTextOutcome(strings.TrimSpace(block)); ok {
					outcome, recognized = min(outcome, o), true
				}
			}
			if i+1 < len(seg) {
				if wsEnd < offset {
					wsEnd = offset
				}
				for wsEnd < len(joined) {
					r, size := utf8.DecodeRuneInString(joined[wsEnd:])
					if !unicode.IsSpace(r) {
						break
					}
					wsEnd += size
				}
				if wsEnd != lastTrim && wsEnd < len(joined) {
					lastTrim = wsEnd
					if hasCodexHeaderPrefix(joined[wsEnd:]) {
						if o, ok := codexHeaderOutcome(codexHeaderPrefix(joined[wsEnd:])); ok {
							outcome, recognized = min(outcome, o), true
						}
					}
				}
			}
			if outcome == repairUnknown {
				return outcome, true
			}
			offset += len(block)
		}
	}
	return outcome, recognized
}

func hasCodexHeaderPrefix(s string) bool {
	return strings.HasPrefix(s, "Exit code: ") ||
		strings.HasPrefix(s, "Chunk ID: ") ||
		strings.HasPrefix(s, "Wall time") ||
		strings.HasPrefix(s, "Process running with session ID") ||
		strings.HasPrefix(s, "Script running with cell ID")
}

// codexHeaderPrefix bounds header matching to five lines or 1 KiB plus lookahead.
func codexHeaderPrefix(s string) string {
	const maxBytes = 1024
	orig := s
	truncated := len(s) > maxBytes
	if truncated {
		s = s[:maxBytes]
	}
	lines := 0
	for i := range len(s) {
		if s[i] == '\n' {
			lines++
			if lines == 5 {
				return s[:i+1]
			}
		}
	}
	if !truncated {
		return s
	}
	// Preserve a real line ending at the cut. Otherwise keep the next byte
	// for word boundaries and prevent a synthetic end-of-string match.
	if orig[maxBytes] == '\n' {
		return orig[:maxBytes+1]
	}
	if strings.HasPrefix(orig[maxBytes:], "\r\n") {
		return orig[:maxBytes+2]
	}
	return orig[:maxBytes+1] + "\x00"
}

func codexHeaderOutcome(text string) (repairOutcome, bool) {
	if parser.CodexRunningHeader(text) {
		return repairUnknown, true
	}
	return codexExitOutcome(text)
}

func codexExitOutcome(text string) (repairOutcome, bool) {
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
	e, ok := parser.ParseCodexExecEnvelope(text)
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
	code, ok := e.CompletedExitCode()
	if !ok {
		return repairUnknown, true
	}
	if code != 0 {
		return repairFailed, true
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
	// EmptyResultStatusAmbiguous marks archives where a missing result and
	// an explicit silent completion both have empty content and status.
	EmptyResultStatusAmbiguous bool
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
		failed, outcome := c.outcomes(dims.Agent, signals.IsFailure(c.row()), opts.EmptyResultStatusAmbiguous)
		in.Messages = append(in.Messages, Message{
			Ordinal: c.MessageOrdinal, Role: "tool", Text: text,
			Failed: failed, Passed: outcome == repairPassed, InputJSON: c.repairInput(dims.Agent),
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
