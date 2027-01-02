package qwen

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

// parseSession parses a Qwen Code JSONL chat transcript.
//
// Qwen emits one `type=assistant` line per model output, including
// every tool-call iteration in a multi-step turn. Each iteration's
// `message.parts` typically contains only a thought + a functionCall,
// with the final iteration carrying the user-facing text. Counting
// every iteration as a distinct message inflates MessageCount well
// beyond what other agents report for the same turn. To keep counts
// comparable across agents, consecutive tool-call-only assistant
// entries are coalesced into the next text-bearing assistant entry,
// aggregating their thinking text and token usage. A trailing run of
// tool-call-only entries with no text follow-up is emitted as a single
// coalesced assistant message so the data isn't lost.
func parseQwenSession(
	ctx context.Context, path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", path, err)
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()

	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)

	var (
		sessionID    string
		cwd          string
		firstMessage string
		atCommand    bool
		userTitle    string
		autoTitle    string
		startedAt    time.Time
		endedAt      time.Time
		ordinal      int
		userCount    int
		messages     []parser.ParsedMessage
		events       []parser.ParsedUsageEvent
		pending      qwenAssistantBuffer
		cuts         = qwenCuts{after: make(map[string]qwenCut)}
		lastID       string

		auxiliaryOutput int
	)

	flushPending := func() {
		if msg, requests, ok := pending.flush(ordinal); ok {
			events = append(events, requests...)
			messages = append(messages, msg)
			ordinal++
		}
	}

	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		if !gjson.Valid(line) {
			continue
		}

		root := gjson.Parse(line)
		// Record the previous entry after processing it, including entries that emitted no row.
		if lastID != "" {
			cuts.record(lastID, qwenCutAt(len(messages), &pending))
		}
		lastID = strings.Clone(root.Get("uuid").Str)
		if sessionID == "" {
			sessionID = root.Get("sessionId").Str
		}
		if cwd == "" {
			cwd = root.Get("cwd").Str
		}

		ts := parser.ParseTimestamp(root.Get("timestamp").Str)
		if !ts.IsZero() {
			if startedAt.IsZero() || ts.Before(startedAt) {
				startedAt = ts
			}
			if endedAt.IsZero() || ts.After(endedAt) {
				endedAt = ts
			}
		}

		switch root.Get("type").Str {
		case "system":
			if root.Get("subtype").Str == "rewind" {
				cut, known := cuts.rewind(root.Get("parentUuid"))
				if !known {
					continue
				}
				flushPending()
				for i := cut.start(messages); i < len(messages); i++ {
					messages[i].Withdraw()
				}
				continue
			}
			if root.Get("subtype").Str == "at_command" {
				atCommand = root.Get("systemPayload.status").Str == "success"
				continue
			}
			if root.Get("subtype").Str == "chat_compression" {
				flushPending()
				boundary := parser.CompactBoundary(root.Get("systemPayload.compressedHistory.0.parts.0.text").Str, ts)
				boundary.Ordinal = ordinal
				messages = append(messages, boundary)
				ordinal++
				continue
			}
			if root.Get("subtype").Str == "ui_telemetry" {
				if event, ok := qwenAuxiliaryRequest(root.Get("systemPayload.uiEvent")); ok {
					event.DedupKey = lastID
					if !ts.IsZero() {
						event.OccurredAt = ts.Format(time.RFC3339Nano)
					}
					events = append(events, event)
					auxiliaryOutput += event.OutputTokens
				}
				continue
			}
			// /rename and the title generator append custom_title
			// records. The latest user title wins over the latest
			// generated one; records written before titleSource
			// existed are user renames.
			if root.Get("subtype").Str != "custom_title" {
				continue
			}
			title := strings.TrimSpace(
				root.Get("systemPayload.customTitle").Str,
			)
			if root.Get("systemPayload.titleSource").Str == "auto" {
				autoTitle = title
			} else {
				userTitle = title
			}

		case "tool_result":
			pending.absorbToolResults(qwenExtractToolResults(root.Get("message.parts")))

		case "user":
			if root.Get("message.role").Str != "user" {
				continue
			}
			parts := root.Get("message.parts")
			content := qwenJoinedParts(parts, false, !parts.Get("#(functionResponse)").Exists())
			toolResults := qwenExtractToolResults(parts)
			if strings.TrimSpace(content) == "" {
				// Tool-result-only user entries are part of the
				// surrounding assistant turn; fold them into the
				// pending buffer so the coalesced turn carries its
				// own ToolResults without breaking message ordering.
				if len(toolResults) > 0 {
					pending.absorbToolResults(toolResults)
				} else {
					flushPending()
				}
				continue
			}
			// A new user text turn closes any pending tool-call-only run.
			flushPending()
			subtype := root.Get("subtype").Str
			hidden := subtype == "notification" || subtype == "cron"
			var attached string
			if atCommand && !hidden {
				texts := qwenTextParts(parts, false, true)
				if len(texts) > 1 {
					content = texts[0]
					attached = strings.Join(texts[1:], "\n")
				}
			}
			atCommand = false
			messages = append(messages, parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleUser,
				Content:       content,
				Timestamp:     ts,
				ContentLength: len(content),
				ToolResults:   toolResults,
				IsSystem:      hidden,
			})
			ordinal++
			if attached != "" {
				messages = append(messages, parser.AttachedText(messages[len(messages)-1], attached))
				ordinal++
			}

		case "assistant":
			if root.Get("message.role").Str != "model" {
				continue
			}

			parts := root.Get("message.parts")
			content := qwenJoinedParts(parts, false, false)
			thinking := qwenJoinedParts(parts, true, false)
			hasThinking := qwenHasThought(parts)
			toolCalls := qwenExtractToolCalls(parts)
			if strings.TrimSpace(content) == "" && !hasThinking &&
				len(toolCalls) == 0 && (!root.Get("usageMetadata").Exists() || !isQwenChild("", path)) {
				continue
			}

			pending.absorb(qwenAssistantEntry{
				content:     content,
				thinking:    thinking,
				hasThinking: hasThinking,
				toolCalls:   toolCalls,
				timestamp:   ts,
				model:       root.Get("model").Str,
				usage:       root.Get("usageMetadata"), requestID: lastID,
			})

			// Only flush on a "closing" entry: text with no tool call.
			// An entry that carries both text and a functionCall is an
			// intermediate iteration awaiting its tool result; flushing
			// here would orphan the upcoming functionResponse onto a new
			// pending assistant turn and inflate MessageCount.
			if strings.TrimSpace(content) != "" && len(toolCalls) == 0 {
				flushPending()
			}
		}
	}

	flushPending()

	if err := lr.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading qwen %s: %w", path, err)
	}
	if sessionID == "" {
		sessionID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	if project == "" && cwd != "" {
		project = parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
	}

	for _, msg := range messages {
		if msg.Role != parser.RoleUser || msg.IsSystem {
			continue
		}
		userCount++
		if firstMessage == "" {
			firstMessage = parser.Truncate(strings.ReplaceAll(msg.Content, "\n", " "), 300)
		}
	}
	sessionName := cmp.Or(userTitle, autoTitle)
	if firstMessage == "" {
		firstMessage = parser.Truncate(sessionName, 300)
	}

	sess := &parser.ParsedSession{
		UsageEvents:      events,
		MalformedLines:   lr.SkippedLines(),
		ID:               "qwen:" + sessionID,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentQwen,
		Cwd:              cwd,
		FirstMessage:     firstMessage,
		SessionName:      sessionName,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		File: parser.FileInfo{
			Path:  path,
			Size:  info.Size(),
			Mtime: info.ModTime().UnixNano(),
		},
	}
	parser.AccumulateMessageTokenUsage(sess, messages)
	if auxiliaryOutput > 0 {
		sess.TotalOutputTokens += auxiliaryOutput
		sess.HasTotalOutputTokens = true
	}
	return sess, messages, nil
}

// qwenAuxiliaryRequest returns the usage of a request that no assistant record
// holds: a compression or a permission check. Qwen Code saves every request as
// telemetry, so a reply is there too and must not count twice. A compression
// that starts by itself runs under the prompt ID of the turn, and only
// timing_excluded tells it apart.
func qwenAuxiliaryRequest(event gjson.Result) (parser.ParsedUsageEvent, bool) {
	auxiliary := event.Get("timing_excluded").Bool() ||
		event.Get("permission_classifier").Bool() ||
		strings.HasPrefix(event.Get("prompt_id").Str, "compress-")
	if !auxiliary || event.Get(`event\.name`).Str != "qwen-code.api_response" {
		return parser.ParsedUsageEvent{}, false
	}
	usage := qwenRequestUsage(
		event.Get("input_token_count").Int(),
		event.Get("output_token_count").Int(),
		event.Get("cached_content_token_count").Int(),
		event.Get("thoughts_token_count").Int(),
		event.Get("total_token_count").Int(),
	)
	// One request without a message, so prices for long prompts apply.
	usage.Source, usage.Model = "usage-record", event.Get("model").Str
	return usage, usage.InputTokens > 0 || usage.CacheReadInputTokens > 0 || usage.OutputTokens > 0
}

// qwenRequestUsage maps the counts of one request. The prompt includes cached
// tokens. Qwen's OpenAI converter already includes thoughts in candidates, so
// they are added only when the total counts them separately.
func qwenRequestUsage(prompt, candidates, cached, thoughts, total int64) parser.ParsedUsageEvent {
	output := candidates
	if thoughts > 0 && total == prompt+candidates+thoughts {
		output += thoughts
	}
	return parser.ParsedUsageEvent{
		Source:               string(parser.AgentQwen),
		InputTokens:          int(max(prompt-cached, 0)),
		CacheReadInputTokens: int(cached),
		OutputTokens:         int(output),
	}
}

func qwenJoinedParts(parts gjson.Result, thoughtsOnly, showImages bool) string {
	return strings.Join(qwenTextParts(parts, thoughtsOnly, showImages), "\n")
}

func qwenTextParts(parts gjson.Result, thoughtsOnly, showImages bool) []string {
	if !parts.IsArray() {
		return nil
	}
	var textParts []string
	parts.ForEach(func(_, part gjson.Result) bool {
		isThought := part.Get("thought").Bool()
		if isThought != thoughtsOnly {
			return true
		}
		if showImages && parser.GeminiImagePart(part) {
			textParts = append(textParts, parser.ImageMarker)
		}
		text := part.Get("text").Str
		if text != "" {
			textParts = append(textParts, text)
		}
		return true
	})
	return textParts
}

func qwenHasThought(parts gjson.Result) bool {
	if !parts.IsArray() {
		return false
	}

	hasThought := false
	parts.ForEach(func(_, part gjson.Result) bool {
		if part.Get("thought").Bool() {
			hasThought = true
			return false
		}
		return true
	})
	return hasThought
}

// qwenExtractToolCalls pulls functionCall parts out of a Qwen
// `message.parts` array into ParsedToolCall entries. Qwen uses the
// Gemini-style shape: {"functionCall": {"id": ..., "name": ..., "args": {...}}}.
func qwenExtractToolCalls(parts gjson.Result) []parser.ParsedToolCall {
	if !parts.IsArray() {
		return nil
	}
	var calls []parser.ParsedToolCall
	parts.ForEach(func(_, part gjson.Result) bool {
		fc := part.Get("functionCall")
		if !fc.Exists() {
			return true
		}
		name := fc.Get("name").Str
		if name == "" {
			return true
		}
		args := fc.Get("args")
		var skillName string
		if name == "skill" {
			skillName = args.Get("skill").Str
		}
		calls = append(calls, parser.ParsedToolCall{
			SkillName: skillName,
			ToolUseID: fc.Get("id").Str,
			ToolName:  name,
			Category:  parser.NormalizeToolCategory(name),
			InputJSON: args.Raw,
		})
		return true
	})
	return calls
}

// qwenExtractToolResults pulls functionResponse parts out of a Qwen
// user or tool_result record. A typical part looks like
// {"functionResponse": {"id": ..., "name": ..., "response": {"output": ...}}}.
// Failed and cancelled calls carry error text instead of output.
func qwenExtractToolResults(parts gjson.Result) []parser.ParsedToolResult {
	if !parts.IsArray() {
		return nil
	}
	var results []parser.ParsedToolResult
	parts.ForEach(func(_, part gjson.Result) bool {
		fr := part.Get("functionResponse")
		if !fr.Exists() {
			return true
		}
		content := fr.Get("response.output")
		if !content.Exists() {
			content = fr.Get("response.error")
		}
		if !content.Exists() {
			content = fr.Get("response")
		}
		results = append(results, parser.ParsedToolResult{
			ToolUseID:     fr.Get("id").Str,
			ContentLength: parser.ToolResultContentLength(content),
			ContentRaw:    content.Raw,
		})
		return true
	})
	return results
}

// qwenCuts holds the cut after each record on the current branch.
type qwenCuts struct {
	after  map[string]qwenCut
	branch []string
}

func (c *qwenCuts) record(id string, cut qwenCut) {
	c.branch = append(c.branch, id)
	c.after[id] = cut
}

// rewind returns the cut after parent, or the start for a null parent, and
// forgets the records the rewind abandons. It reports false for any other
// parent that is not on the current branch.
func (c *qwenCuts) rewind(parent gjson.Result) (qwenCut, bool) {
	cut, known := c.after[parent.Str]
	if !known && (!parent.Exists() || parent.Type != gjson.Null) {
		return qwenCut{}, false
	}
	for len(c.branch) > 0 && c.branch[len(c.branch)-1] != parent.Str {
		delete(c.after, c.branch[len(c.branch)-1])
		c.branch = c.branch[:len(c.branch)-1]
	}
	return cut, true
}

// qwenCut records where one record ended: the rows built by then and, while an
// assistant turn was still merging, how much of that turn had arrived.
type qwenCut struct {
	rows, held int
	merging    bool
}

func qwenCutAt(rows int, b *qwenAssistantBuffer) qwenCut {
	thinkingBytes := max(0, len(b.thinking)-1)
	for _, part := range b.thinking {
		thinkingBytes += len(part)
	}
	held := qwenTurnSize(b.content, thinkingBytes, b.toolCalls, b.toolResults)
	return qwenCut{rows: rows, held: held, merging: b.pending}
}

// start returns the first row a rewind to this record withdraws. A turn that
// grew after the record is withdrawn whole, including its earlier part:
// splitting it would leave an already stored merged row visible.
func (c qwenCut) start(messages []parser.ParsedMessage) int {
	if !c.merging || c.rows >= len(messages) {
		return c.rows
	}
	m := messages[c.rows]
	if qwenTurnSize(m.Content, len(m.ThinkingText), m.ToolCalls, m.ToolResults) > c.held {
		return c.rows
	}
	return c.rows + 1
}

func qwenTurnSize(content string, thinkingBytes int, calls []parser.ParsedToolCall, results []parser.ParsedToolResult) int {
	return len(content) + thinkingBytes + len(calls) + len(results)
}

// qwenAssistantEntry holds the fields extracted from a single
// `type=assistant` JSONL line, ready to be folded into a turn buffer.
type qwenAssistantEntry struct {
	content     string
	thinking    string
	hasThinking bool
	toolCalls   []parser.ParsedToolCall
	timestamp   time.Time
	model       string
	usage       gjson.Result
	requestID   string
}

// qwenAssistantBuffer accumulates one logical assistant turn across
// one or more JSONL entries. Tool-call-only iterations contribute
// thinking, tool calls, and token usage; the closing text-bearing
// entry (or EOF / next user text turn) flushes the buffer to a single
// ParsedMessage. Intermediate tool-result user entries fold their
// ParsedToolResult entries into the same buffer so the coalesced turn
// retains its tool-use evidence.
type qwenAssistantBuffer struct {
	pending     bool
	content     string
	thinking    []string
	hasThinking bool
	toolCalls   []parser.ParsedToolCall
	toolResults []parser.ParsedToolResult
	timestamp   time.Time
	model       string

	sumOutput  int
	events     []parser.ParsedUsageEvent
	hasOutput  bool
	peakPrompt int
	hasContext bool
}

func (b *qwenAssistantBuffer) absorb(e qwenAssistantEntry) {
	b.pending = true
	if e.content != "" {
		if b.content != "" {
			b.content += "\n" + e.content
		} else {
			b.content = e.content
		}
	}
	if e.thinking != "" {
		b.thinking = append(b.thinking, e.thinking)
	}
	if e.hasThinking {
		b.hasThinking = true
	}
	if len(e.toolCalls) > 0 {
		b.toolCalls = append(b.toolCalls, e.toolCalls...)
	}
	if !e.timestamp.IsZero() {
		b.timestamp = e.timestamp
	}
	if e.model != "" {
		b.model = e.model
	}

	if !e.usage.Exists() {
		return
	}
	inputField := e.usage.Get("promptTokenCount")
	outputField := e.usage.Get("candidatesTokenCount")
	cacheReadField := e.usage.Get("cachedContentTokenCount")
	if !inputField.Exists() && !outputField.Exists() &&
		!cacheReadField.Exists() {
		return
	}

	// Keep billing per request even when the transcript shows one reply
	// with the peak prompt size.
	prompt := int(inputField.Int())
	event := qwenRequestUsage(
		inputField.Int(), outputField.Int(), cacheReadField.Int(),
		e.usage.Get("thoughtsTokenCount").Int(),
		e.usage.Get("totalTokenCount").Int(),
	)
	event.Model, event.DedupKey = e.model, e.requestID
	output := event.OutputTokens
	if !e.timestamp.IsZero() {
		event.OccurredAt = e.timestamp.Format(time.RFC3339Nano)
	}
	b.events = append(b.events, event)

	if outputField.Exists() || output > 0 {
		b.hasOutput = true
		b.sumOutput += output
	}
	if inputField.Exists() || cacheReadField.Exists() {
		b.hasContext = true
		if prompt > b.peakPrompt {
			b.peakPrompt = prompt
		}
	}
}

func (b *qwenAssistantBuffer) absorbToolResults(trs []parser.ParsedToolResult) {
	if len(trs) == 0 {
		return
	}
	b.pending = true
	b.toolResults = append(b.toolResults, trs...)
}

func (b *qwenAssistantBuffer) flush(ordinal int) (parser.ParsedMessage, []parser.ParsedUsageEvent, bool) {
	if !b.pending {
		return parser.ParsedMessage{}, nil, false
	}

	msg := parser.ParsedMessage{
		Ordinal:       ordinal,
		Role:          parser.RoleAssistant,
		Content:       b.content,
		ThinkingText:  strings.Join(b.thinking, "\n"),
		Timestamp:     b.timestamp,
		HasThinking:   b.hasThinking,
		HasToolUse:    len(b.toolCalls) > 0,
		ContentLength: len(b.content),
		Model:         b.model,
		ToolCalls:     b.toolCalls,
		ToolResults:   b.toolResults,
	}

	if b.hasOutput || b.hasContext {
		msg.OutputTokens = b.sumOutput
		msg.HasOutputTokens = b.hasOutput
		msg.ContextTokens = b.peakPrompt
		msg.HasContextTokens = b.hasContext
	}

	events := b.events
	for i := range events {
		events[i].MessageOrdinal = &ordinal
	}
	*b = qwenAssistantBuffer{}
	if msg.Content == "" && !msg.HasThinking && !msg.HasToolUse && len(msg.ToolResults) == 0 {
		if msg.ContextTokens <= 0 && msg.OutputTokens <= 0 {
			return parser.ParsedMessage{}, nil, false
		}
		msg.IsSystem = true
	}
	return msg, events, true
}
