package grok

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"

	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/stringutil"
)

type grokSummaryFields struct {
	Summary             string
	FirstPrompt         string
	ModelID             string
	CreatedAt           string
	UpdatedAt           string
	LastActiveAt        string
	Hostname            string
	NumMessages         int
	WorktreeLabel       string
	GitRootDir          string
	Cwd                 string
	HeadBranch          string
	ParentSessionID     string
	SourceWorkspaceDir  string
	ProducerSessionKind string
}

type grokSignalMetrics struct {
	TotalOutputTokens int
	PeakContextTokens int
	UserMessageCount  int
	HasUserMessages   bool
}

type grokPromptContext struct {
	IsNonInteractive bool `json:"is_non_interactive"`
}

func ParseGrokSummary(
	ctx context.Context, path, projectHint, machine string,
) (parser.ParseResult, error) {
	info, err := os.Stat(path)
	if err != nil {
		return parser.ParseResult{}, fmt.Errorf("stat %s: %w", path, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return parser.ParseResult{}, fmt.Errorf("read %s: %w", path, err)
	}
	if !gjson.ValidBytes(data) {
		return parser.ParseResult{}, fmt.Errorf("decode %s: invalid json", path)
	}

	summary := decodeGrokSummary(data)
	rawID := filepath.Base(filepath.Dir(path))
	if !parser.IsValidSessionID(rawID) {
		return parser.ParseResult{}, fmt.Errorf("invalid grok session id for %s", path)
	}
	sessionDir := filepath.Dir(path)
	signals, err := parseGrokSignals(filepath.Join(sessionDir, "signals.json"))
	if err != nil {
		return parser.ParseResult{}, err
	}
	promptContext, err := parseGrokPromptContext(
		filepath.Join(sessionDir, "prompt_context.json"),
	)
	if err != nil {
		return parser.ParseResult{}, err
	}
	sessionKind := ""
	if promptContext.IsNonInteractive {
		sessionKind = parser.SessionKindNonInteractive
	}

	project, cwd := grokProjectAndCwd(ctx, summary, projectHint)
	startedAt := grokParseTime(summary.CreatedAt)
	endedAt := grokEndedAt(summary)
	parentSessionID := strings.TrimSpace(summary.ParentSessionID)
	relationshipType := parser.RelNone
	if subagentParent, _, ok := grokSubagentParentFromDisk(
		sessionDir, summary.ProducerSessionKind,
	); ok {
		parentSessionID = "grok:" + subagentParent
		relationshipType = parser.RelSubagent
	} else if grokIsSubagentKind(summary.ProducerSessionKind) {
		if summary.ProducerSessionKind == "subagent_fork" && parentSessionID != "" {
			parentSessionID = "grok:" + parentSessionID
		} else {
			parentSessionID = ""
		}
		relationshipType = parser.RelSubagent
	} else if parentSessionID != "" {
		parentSessionID = "grok:" + parentSessionID
		relationshipType = parser.RelFork
	}

	messages, malformed, transcriptErr := parseGrokChatHistory(
		ctx, filepath.Join(sessionDir, "chat_history.jsonl"),
	)
	if transcriptErr != nil && !os.IsNotExist(transcriptErr) {
		return parser.ParseResult{}, transcriptErr
	}
	updatesPath := filepath.Join(sessionDir, "updates.jsonl")
	updates, timestampErr := parseGrokUpdateTimestampAnchors(ctx, updatesPath)
	if timestampErr != nil && !errors.Is(timestampErr, os.ErrNotExist) {
		return parser.ParseResult{}, timestampErr
	}
	malformed += updates.skipped
	enrichGrokMessageTimestamps(messages, updates.anchors)
	enrichGrokToolResultEvents(messages, updates.anchors)
	// Without chat_history.jsonl the turns after the last compaction are
	// missing, so the session keeps its summary-only fallback.
	complete := false
	if len(messages) > 0 {
		segments, err := parseGrokCompactedSegments(ctx, updatesPath, updates.checkpoints)
		if err != nil {
			return parser.ParseResult{}, err
		}
		// A compacted chat_history.jsonl without updates.jsonl has lost the
		// turns before the compaction.
		lostHistory := timestampErr != nil && slices.ContainsFunc(messages,
			func(msg parser.ParsedMessage) bool { return msg.IsCompactBoundary })
		messages, complete, err = grokAssembleTranscript(ctx, sessionDir, segments, messages)
		if err != nil {
			return parser.ParseResult{}, err
		}
		complete = complete && !lostHistory
	}
	grokDropLoneStartEvents(messages)
	grokAttachSpawnedSubagents(messages)

	firstPrompt := ""
	for _, msg := range messages {
		if msg.Role == parser.RoleUser && !msg.IsSystem && strings.TrimSpace(msg.Content) != "" {
			firstPrompt = strings.TrimSpace(msg.Content)
			break
		}
	}
	if firstPrompt == "" {
		for _, msg := range messages {
			if msg.Role == parser.RoleUser && msg.SourceSubtype != "agent_message" && strings.TrimSpace(msg.Content) != "" {
				firstPrompt = strings.TrimSpace(msg.Content)
				break
			}
		}
	}
	if firstPrompt == "" {
		firstPrompt = strings.TrimSpace(summary.FirstPrompt)
	}
	// Current Grok Build stores the searchable prompt text in
	// session_summary / generated_title rather than firstPrompt.
	if firstPrompt == "" {
		firstPrompt = strings.TrimSpace(summary.Summary)
	}

	userMessageCount := 0
	messageCount := 0
	countsAuthoritative := false
	transcriptFidelity := parser.TranscriptFidelityFull
	sourceVersion := "grok-chat-v1"

	if len(messages) > 0 {
		for _, msg := range messages {
			messageCount++
			// Tool-result carrier rows are RoleUser with empty content so the
			// sync engine can pair them onto tool calls and then drop them.
			if msg.Role == parser.RoleUser && !msg.IsSystem &&
				strings.TrimSpace(msg.Content) != "" {
				userMessageCount++
			}
		}
	} else {
		// Fall back to summary-only when chat_history is missing/empty.
		transcriptFidelity = parser.TranscriptFidelitySummary
		sourceVersion = "grok-summary-v1"
		countsAuthoritative = true
		switch {
		case signals.HasUserMessages:
			userMessageCount = signals.UserMessageCount
		case firstPrompt != "":
			userMessageCount = 1
		}
		messageCount = max(summary.NumMessages, userMessageCount)
		if firstPrompt != "" {
			messages = []parser.ParsedMessage{{
				Role:      parser.RoleUser,
				Content:   firstPrompt,
				Timestamp: startedAt,
			}}
		}
	}

	result := parser.ParseResult{
		Session: parser.ParsedSession{
			ID:               "grok:" + rawID,
			Project:          project,
			Machine:          machine,
			Agent:            parser.AgentGrok,
			SessionKind:      sessionKind,
			ParentSessionID:  parentSessionID,
			RelationshipType: relationshipType,
			Cwd:              cwd, SourceRootPath: grokSourceRoot(summary),
			SourceRepositoryPath: grokSourceRepository(summary),
			GitBranch:            summary.HeadBranch,
			SourceSessionID:      rawID,
			SourceVersion:        sourceVersion,
			TranscriptFidelity:   transcriptFidelity,
			MalformedLines:       malformed,
			FirstMessage: parser.Truncate(
				strings.ReplaceAll(firstPrompt, "\n", " "),
				300,
			),
			SessionName:         strings.TrimSpace(summary.Summary),
			StartedAt:           startedAt,
			EndedAt:             endedAt,
			MessageCount:        messageCount,
			UserMessageCount:    userMessageCount,
			CountsAuthoritative: countsAuthoritative,
			File: parser.FileInfo{
				Path:  path,
				Size:  info.Size(),
				Mtime: info.ModTime().UnixNano(),
			},
		},
		Messages: messages,
		// Later records change stored rows: a result pairs onto a stored
		// call, and a compaction renumbers rebuilt rows. A complete
		// transcript therefore replaces the stored one. A parse missing a
		// source file appends instead and keeps what an earlier sync stored.
		ReplacesStored: complete,
	}
	if signals.TotalOutputTokens > 0 {
		result.Session.TotalOutputTokens = signals.TotalOutputTokens
		result.Session.HasTotalOutputTokens = true
	}
	if signals.PeakContextTokens > 0 {
		result.Session.PeakContextTokens = signals.PeakContextTokens
		result.Session.HasPeakContextTokens = true
	}
	result.UsageEvents, result.Session.GrokUndeductedPrompts, err = parseGrokUsageEvents(
		ctx, filepath.Join(sessionDir, "updates.jsonl"),
		result.Session.ID, summary.ModelID, startedAt, endedAt,
	)
	if err != nil {
		return parser.ParseResult{}, err
	}
	totalOutput, hasOutput, _, _ := parser.UsageEventTokenAggregate(result.UsageEvents)
	if hasOutput {
		result.Session.TotalOutputTokens = totalOutput
		result.Session.HasTotalOutputTokens = true
	}
	result.Session.AggregateTokenPresenceKnown = result.Session.HasTotalOutputTokens ||
		result.Session.HasPeakContextTokens
	return result, nil
}

func parseGrokPromptContext(path string) (grokPromptContext, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return grokPromptContext{}, nil
	}
	if err != nil {
		return grokPromptContext{}, fmt.Errorf("read %s: %w", path, err)
	}
	var context grokPromptContext
	if err := json.Unmarshal(data, &context); err != nil {
		return grokPromptContext{}, fmt.Errorf("decode %s: %w", path, err)
	}
	return context, nil
}

// Grok Build writes one usage payload per completed turn, and those
// payloads are per-turn measurements — not cumulative session snapshots
// (cachedReadTokens is non-monotonic across a session's turns, and
// modelCalls resets each turn). Emit one event per turn and model so
// session totals and daily bucketing sum correctly; keeping only the
// final payload undercounts multi-turn sessions by orders of magnitude
// and attributes everything to the session's end date (#1227).
//
// A payload also holds the usage of the subagents that ended before the
// prompt did. They are sessions of their own, so their part is taken out. The
// second result names the prompts where a missing log prevented that.
func parseGrokUsageEvents(
	ctx context.Context, path, sessionID, summaryModel string,
	startedAt, endedAt time.Time,
) ([]parser.ParsedUsageEvent, []string, error) {
	usage, err := scanGrokUsage(ctx, path, sessionID, summaryModel, startedAt, endedAt)
	if err != nil {
		return nil, nil, err
	}
	if err := usage.removeSubagents(ctx, filepath.Dir(path), sessionID, summaryModel); err != nil {
		return nil, nil, err
	}
	return usage.events, usage.undeducted, nil
}

// scanGrokUsage reads the usage payloads of one session as Grok wrote them.
func scanGrokUsage(
	ctx context.Context, path, sessionID, summaryModel string,
	startedAt, endedAt time.Time,
) (grokUsage, error) {
	result := grokUsage{turns: map[string]grokTurnCalls{}, promptOf: map[string]string{}}
	sessionFallback := parser.TimeString(endedAt, startedAt)
	var events []parser.ParsedUsageEvent
	// Last-wins in-memory dedupe: a re-emitted payload for the same turn
	// and model (retry/replay lines share a prompt_id) is a rewrite of
	// that turn, and duplicate DedupKeys would violate the DB's unique
	// (session_id, source, dedup_key) index and roll back the replace.
	eventIndex := map[string]int{}
	emit := func(ev parser.ParsedUsageEvent) {
		if i, ok := eventIndex[ev.DedupKey]; ok {
			events[i] = ev
			return
		}
		eventIndex[ev.DedupKey] = len(events)
		events = append(events, ev)
	}
	turn := 0
	var costErr error
	_, err := parser.ReadJSONLFrom(ctx, path, 0, func(line string) {
		if costErr != nil {
			return
		}
		result.noteSubagent(line)
		usage := gjson.Get(line, "params.update.usage")
		if !usage.Exists() || !usage.IsObject() {
			return
		}
		turn++
		// prompt_id is unique per turn and stable across re-parses; the
		// ordinal fallback covers payloads that predate prompt_id.
		turnKey := gjson.Get(line, "params.update.prompt_id").String()
		if turnKey == "" {
			turnKey = fmt.Sprintf("turn-%d", turn)
		}
		result.turns[turnKey] = readGrokTurnCalls(usage)
		occurredAt := parser.TimeString(
			parser.HermesUnixTime(gjson.Get(line, "timestamp").Float()), time.Time{},
		)
		if occurredAt == "" {
			occurredAt = sessionFallback
		}
		modelUsage := usage.Get("modelUsage")
		emitted := false
		if modelUsage.IsObject() {
			modelUsage.ForEach(func(model, modelData gjson.Result) bool {
				event, eventErr := grokUsageEvent(
					sessionID, model.Str, turnKey, modelData, occurredAt,
				)
				if eventErr != nil {
					costErr = eventErr
					return false
				}
				emit(event)
				emitted = true
				return true
			})
		}
		if costErr != nil {
			return
		}
		if !emitted {
			model := summaryModel
			if model == "" {
				model = "grok-summary"
			}
			event, eventErr := grokUsageEvent(
				sessionID, model, turnKey, usage, occurredAt,
			)
			if eventErr != nil {
				costErr = eventErr
				return
			}
			emit(event)
		}
	})
	if errors.Is(err, os.ErrNotExist) {
		return grokUsage{}, nil
	}
	if err != nil {
		return grokUsage{}, err
	}
	if costErr != nil {
		return grokUsage{}, costErr
	}
	result.events = events
	return result, nil
}

func grokUsageEvent(
	sessionID, model, turnKey string, usage gjson.Result, occurredAt string,
) (parser.ParsedUsageEvent, error) {
	input := int(usage.Get("inputTokens").Int())
	cachedRead := int(usage.Get("cachedReadTokens").Int())
	cost, err := grokUsageCost(usage)
	if err != nil {
		return parser.ParsedUsageEvent{}, err
	}
	return parser.ParsedUsageEvent{
		SessionID:            sessionID,
		Source:               "session",
		Model:                model,
		InputTokens:          max(input-cachedRead, 0),
		OutputTokens:         int(usage.Get("outputTokens").Int()),
		CacheReadInputTokens: cachedRead,
		ReasoningTokens:      int(usage.Get("reasoningTokens").Int()),
		Cost:                 cost,
		OccurredAt:           occurredAt,
		DedupKey:             grokUsageKey(sessionID, turnKey, model),
	}, nil
}

func grokUsageCost(usage gjson.Result) (*money.Money, error) {
	ticks := usage.Get("costUsdTicks")
	if !ticks.Exists() {
		return nil, nil
	}
	if strings.HasPrefix(ticks.Raw, "-") {
		return nil, fmt.Errorf("parsing Grok cost ticks: %w", money.ErrNegative)
	}
	microdollars, err := money.ParseScaledDecimal(ticks.Raw+"e-10", 6)
	if err != nil {
		return nil, fmt.Errorf("parsing Grok cost ticks: %w", err)
	}
	cost := money.Money{Microdollars: microdollars}
	return &cost, nil
}

func parseGrokChatHistory(ctx context.Context, path string) ([]parser.ParsedMessage, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()

	lr := parser.NewLineReaderContext(ctx, f, parser.MaxLineSize)
	defer parser.ReleaseLineReader(lr)

	var (
		messages         []parser.ParsedMessage
		malformed        int
		pendingThink     string
		hasPending       bool
		ordinal          int
		seenBackendTools = make(map[string]struct{})
	)

	for {
		line, ok := lr.Next()
		if !ok {
			break
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !gjson.Valid(line) {
			malformed++
			continue
		}
		root := gjson.Parse(line)
		switch grokChatRowKind(root) {
		case "system":
			// System prompts are vendor boilerplate; skip them.
			continue

		case "user":
			pendingThink = ""
			hasPending = false
			reason := strings.TrimSpace(root.Get("synthetic_reason").Str)
			if reason == "compaction_meta" {
				// Only the summary row marks the compaction; the injected
				// user-info prefix and image notes are not transcript.
				if summary, ok := grokCompactionSummary(root.Get("content")); ok {
					boundary := parser.CompactBoundary(summary, time.Time{})
					boundary.Ordinal = ordinal
					messages = append(messages, boundary)
					ordinal++
				}
				continue
			}
			if reason != "" && reason != "interjection" && reason != "agent_message" {
				continue
			}
			content := grokUserContent(root.Get("content"))
			if content == "" {
				// Meta-only injections (user_info / system-reminder /
				// skills catalog) are not real user turns.
				continue
			}
			msg := parser.ParsedMessage{
				Ordinal:       ordinal,
				Role:          parser.RoleUser,
				Content:       content,
				ContentLength: len(content),
			}
			if reason == "agent_message" {
				// Messages routed to a subagent after its initial task come
				// primarily from the parent agent; keep them visible without
				// counting them as user prompts.
				msg.IsSystem = true
				msg.SourceSubtype = "agent_message"
			}
			messages = append(messages, msg)
			ordinal++

		case "reasoning":
			text := grokReasoningText(root)
			if text == "" {
				continue
			}
			if hasPending {
				pendingThink += "\n\n" + text
			} else {
				pendingThink = text
				hasPending = true
			}

		case "backend_tool_call":
			msg, ok := grokBackendToolMessage(root, ordinal)
			if !ok {
				continue
			}
			messages = append(messages, msg)
			ordinal++
			if len(msg.ToolCalls) > 0 {
				id := strings.TrimSpace(msg.ToolCalls[0].ToolUseID)
				if id != "" {
					seenBackendTools[id] = struct{}{}
				}
			}

		case "assistant":
			for _, backendMsg := range grokRawOutputBackendTools(
				root, seenBackendTools,
			) {
				backendMsg.Ordinal = ordinal
				messages = append(messages, backendMsg)
				ordinal++
			}
			content := strings.TrimSpace(root.Get("content").Str)
			toolCalls := grokToolCalls(ctx, root.Get("tool_calls"))
			thinking := pendingThink
			if inline := grokAssistantReasoning(root); inline != "" {
				thinking = inline
			}
			pendingThink = ""
			hasPending = false
			if content == "" && len(toolCalls) == 0 && thinking == "" {
				continue
			}
			msg := grokAssistantMessage(
				content, thinking,
				strings.TrimSpace(root.Get("model_id").Str), toolCalls,
			)
			msg.Ordinal = ordinal
			messages = append(messages, msg)
			ordinal++

		case "tool_result":
			pendingThink = ""
			hasPending = false
			msg, ok := grokToolResultMessage(root)
			if !ok {
				continue
			}
			msg.Ordinal = ordinal
			messages = append(messages, msg)
			ordinal++

		default:
			// Unknown entry types are ignored but not treated as malformed.
			continue
		}
	}
	if err := lr.Err(); err != nil {
		return nil, malformed, fmt.Errorf("reading %s: %w", path, err)
	}
	return messages, malformed + lr.SkippedLines(), nil
}

// grokToolResultMessage turns a tool_result row into the result carrier
// that pairing attaches to its call.
func grokToolResultMessage(root gjson.Result) (parser.ParsedMessage, bool) {
	toolCallID := strings.TrimSpace(root.Get("tool_call_id").Str)
	if toolCallID == "" {
		return parser.ParsedMessage{}, false
	}
	content := root.Get("content")
	contentRaw := content.Raw
	contentLen := parser.ToolResultContentLength(content)
	if content.Type == gjson.String {
		// Preserve tool output as JSON-quoted string so
		// pairToolResults / DecodeContent can surface it.
		contentRaw = stringutil.QuoteJSON(content.Str)
		contentLen = len(content.Str)
	}
	return parser.ParsedMessage{
		Role:          parser.RoleUser,
		ContentLength: contentLen,
		ToolResults: []parser.ParsedToolResult{{
			ToolUseID:     toolCallID,
			ContentRaw:    contentRaw,
			ContentLength: contentLen,
		}},
	}, true
}

type grokTimestampAnchor struct {
	role         parser.RoleType
	content      string
	timestamp    time.Time
	toolCallIDs  []string
	toolResultID string
	toolStatus   string
}

type grokTimestampAnchorBuilder struct {
	anchors     []grokTimestampAnchor
	role        parser.RoleType
	content     strings.Builder
	timestamp   time.Time
	toolCallIDs []string
}

func (b *grokTimestampAnchorBuilder) flush() {
	if b.role == "" {
		return
	}
	b.anchors = append(b.anchors, grokTimestampAnchor{
		role:        b.role,
		content:     b.content.String(),
		timestamp:   b.timestamp,
		toolCallIDs: append([]string(nil), b.toolCallIDs...),
	})
	b.role = ""
	b.content.Reset()
	b.timestamp = time.Time{}
	b.toolCallIDs = b.toolCallIDs[:0]
}

func (b *grokTimestampAnchorBuilder) start(role parser.RoleType, timestamp time.Time) {
	if b.role != role {
		b.flush()
		b.role = role
	}
	if b.timestamp.IsZero() && !timestamp.IsZero() {
		b.timestamp = timestamp
	}
}

func (b *grokTimestampAnchorBuilder) addUserText(text string) {
	if text == "" {
		return
	}
	if b.content.Len() > 0 {
		b.content.WriteByte('\n')
	}
	b.content.WriteString(text)
}

// grokUpdateScan is what one pass over updates.jsonl yields: the timestamp
// anchors for the rows chat_history.jsonl still holds, the compaction
// checkpoints, and how many oversized records it skipped. The usage pass
// reads the same file, so the session counts those records once, from here.
type grokUpdateScan struct {
	anchors     []grokTimestampAnchor
	checkpoints []grokCheckpoint
	skipped     int
}

func parseGrokUpdateTimestampAnchors(
	ctx context.Context, path string,
) (grokUpdateScan, error) {
	var (
		builder     grokTimestampAnchorBuilder
		checkpoints []grokCheckpoint
	)
	_, skipped, err := parser.ReadJSONLFromCounting(ctx, path, 0, 0, func(line string) {
		if !gjson.Valid(line) {
			return
		}
		root := gjson.Parse(line)
		update := grokUpdatePayload(root)
		if !update.Exists() {
			return
		}
		timestamp := parser.HermesUnixTime(root.Get("timestamp").Float())
		switch update.Get("sessionUpdate").Str {
		case "user_message_chunk":
			if update.Get("_meta.hostTurn").Bool() {
				builder.flush()
				return
			}
			builder.start(parser.RoleUser, timestamp)
			if update.Get("content.type").Str == "text" {
				builder.addUserText(update.Get("content.text").Str)
			}

		case "agent_message_chunk":
			if update.Get("_meta.hostTurn").Bool() {
				builder.flush()
				return
			}
			builder.start(parser.RoleAssistant, timestamp)
			if update.Get("content.type").Str == "text" {
				builder.content.WriteString(update.Get("content.text").Str)
			}

		case "tool_call":
			builder.flush()
			anchor := grokTimestampAnchor{
				role:      parser.RoleAssistant,
				timestamp: timestamp,
			}
			if id := strings.TrimSpace(update.Get("toolCallId").Str); id != "" {
				anchor.toolCallIDs = []string{id}
			}
			builder.anchors = append(builder.anchors, anchor)

		case "tool_call_update":
			status := update.Get("status").Str
			if status != "completed" && status != "failed" {
				return
			}
			builder.flush()
			if id := strings.TrimSpace(update.Get("toolCallId").Str); id != "" {
				if status == "failed" {
					status = "errored"
				}
				builder.anchors = append(builder.anchors, grokTimestampAnchor{
					timestamp:    timestamp,
					toolResultID: id,
					toolStatus:   status,
				})
			}

		case "compaction_checkpoint":
			// chat_history.jsonl restarts here, so its rows match only the
			// anchors that follow.
			builder = grokTimestampAnchorBuilder{}
			checkpoints = append(checkpoints, grokCheckpoint{
				file:      update.Get("checkpoint_file").Str,
				timestamp: timestamp,
			})
		}
	})
	builder.flush()
	return grokUpdateScan{
		anchors:     builder.anchors,
		checkpoints: checkpoints,
		skipped:     skipped,
	}, err
}

func enrichGrokMessageTimestamps(
	messages []parser.ParsedMessage, anchors []grokTimestampAnchor,
) {
	anchorIndex := 0
	for i := range messages {
		for j := anchorIndex; j < len(anchors); j++ {
			if !grokTimestampAnchorMatches(messages[i], anchors[j]) {
				continue
			}
			messages[i].Timestamp = anchors[j].timestamp
			anchorIndex = j + 1
			break
		}
	}
}

func enrichGrokToolResultEvents(
	messages []parser.ParsedMessage, anchors []grokTimestampAnchor,
) {
	calls := make(map[string]*parser.ParsedToolCall)
	results := make(map[string]string)
	for i := range messages {
		for j := range messages[i].ToolCalls {
			call := &messages[i].ToolCalls[j]
			if id := strings.TrimSpace(call.ToolUseID); id != "" {
				calls[id] = call
			}
		}
		for _, result := range messages[i].ToolResults {
			if id := strings.TrimSpace(result.ToolUseID); id != "" {
				results[id] = parser.DecodeContent(result.ContentRaw)
			}
		}
	}
	for _, anchor := range anchors {
		for _, id := range anchor.toolCallIDs {
			call := calls[id]
			if call == nil {
				continue
			}
			call.ResultEvents = append(call.ResultEvents, parser.ParsedToolResultEvent{
				ToolUseID: id,
				Source:    "tool_execution",
				Status:    "started",
				Timestamp: anchor.timestamp,
			})
		}
		if anchor.toolResultID == "" {
			continue
		}
		call := calls[anchor.toolResultID]
		if call == nil {
			continue
		}
		call.ResultEvents = append(call.ResultEvents, parser.ParsedToolResultEvent{
			ToolUseID: anchor.toolResultID,
			Source:    "tool_execution",
			Status:    anchor.toolStatus,
			Content:   results[anchor.toolResultID],
			Timestamp: anchor.timestamp,
		})
	}
}

func grokTimestampAnchorMatches(
	message parser.ParsedMessage, anchor grokTimestampAnchor,
) bool {
	if message.Role != anchor.role {
		return false
	}
	if len(message.ToolResults) > 0 {
		for _, result := range message.ToolResults {
			if result.ToolUseID != "" && result.ToolUseID == anchor.toolResultID {
				return true
			}
		}
		return false
	}
	if len(message.ToolCalls) > 0 && len(anchor.toolCallIDs) > 0 {
		hasComparableIDs := false
		for _, call := range message.ToolCalls {
			for _, id := range anchor.toolCallIDs {
				if call.ToolUseID == "" || id == "" {
					continue
				}
				hasComparableIDs = true
				if call.ToolUseID == id {
					return true
				}
			}
		}
		if hasComparableIDs {
			return false
		}
	}
	switch message.Role {
	case parser.RoleUser:
		return message.Content == grokNormalizeUserText(anchor.content)
	case parser.RoleAssistant:
		if message.IsCompactBoundary || message.DialogueText == nil {
			return false
		}
		return *message.DialogueText == strings.TrimSpace(anchor.content)
	default:
		return false
	}
}

func grokChatRowKind(root gjson.Result) string {
	switch kind := strings.TrimSpace(root.Get("type").Str); kind {
	case "system", "user", "reasoning", "backend_tool_call", "assistant", "tool_result":
		return kind
	}
	switch strings.TrimSpace(root.Get("role").Str) {
	case "system":
		return "system"
	case "user":
		return "user"
	case "assistant":
		return "assistant"
	case "tool":
		return "tool_result"
	default:
		return ""
	}
}

func grokBackendToolMessage(
	root gjson.Result, ordinal int,
) (parser.ParsedMessage, bool) {
	payload := root.Get("kind")
	rowType := strings.TrimSpace(root.Get("type").Str)
	if !payload.Exists() {
		payload = root
	}
	toolName := strings.TrimSpace(payload.Get("tool_type").Str)
	if toolName == "" {
		switch rowType {
		case "web_search_call":
			toolName = "web_search"
		case "custom_tool_call":
			toolName = "x_search"
		case "code_interpreter_call":
			toolName = "code_interpreter"
		}
	}
	if toolName == "" {
		return parser.ParsedMessage{}, false
	}
	id := strings.TrimSpace(payload.Get("id").Str)
	action := payload.Get("action")
	inputJSON := action.Raw
	if inputJSON == "" {
		if input := payload.Get("input"); input.Type == gjson.String {
			inputJSON = input.Str
		} else {
			inputJSON = input.Raw
		}
	}
	if inputJSON == "" {
		inputJSON = payload.Raw
	}
	content := parser.GrokBackendToolSummary(toolName, payload)
	call := parser.ParsedToolCall{
		ToolUseID: id,
		ToolName:  toolName,
		Category:  parser.NormalizeToolCategory(toolName),
		InputJSON: inputJSON,
		// The summary is the message text, so storage policies that drop
		// tool inputs can replace it verbatim.
		Rendering: content,
	}
	return parser.ParsedMessage{
		Ordinal:       ordinal,
		Role:          parser.RoleAssistant,
		Content:       content,
		ContentLength: len(content),
		HasToolUse:    true,
		ToolCalls:     []parser.ParsedToolCall{call},
	}, true
}

func grokRawOutputBackendTools(
	root gjson.Result, seen map[string]struct{},
) []parser.ParsedMessage {
	var messages []parser.ParsedMessage
	rawOutput := root.Get("raw_output")
	if !rawOutput.IsArray() {
		return nil
	}
	rawOutput.ForEach(func(_, item gjson.Result) bool {
		switch item.Get("type").Str {
		case "web_search_call", "custom_tool_call", "code_interpreter_call":
		default:
			return true
		}
		id := strings.TrimSpace(item.Get("id").Str)
		if _, exists := seen[id]; id != "" && exists {
			return true
		}
		message, ok := grokBackendToolMessage(item, 0)
		if !ok {
			return true
		}
		messages = append(messages, message)
		if id != "" {
			seen[id] = struct{}{}
		}
		return true
	})
	return messages
}

func grokUserContent(content gjson.Result) string {
	var text string
	switch {
	case content.Type == gjson.String:
		text = content.Str
	case content.IsArray():
		var parts []string
		content.ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").Str == "text" {
				if t := part.Get("text").Str; t != "" {
					parts = append(parts, t)
				}
			}
			return true
		})
		text = strings.Join(parts, "\n")
	default:
		return ""
	}
	return grokNormalizeUserText(text)
}

func grokNormalizeUserText(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	// Prefer the explicit user query when Grok wraps prompts.
	if extracted := parser.ExtractUserQuery(strings.Split(text, "\n")); extracted != text {
		return extracted
	}
	if strings.Contains(text, "<user_query>") {
		return parser.ExtractUserQuery(strings.Split(text, "\n"))
	}
	// Strip injected context blocks; keep any remaining real prompt text.
	// Meta-only payloads collapse to empty and are skipped by the caller.
	return grokStripMetaUserBlocks(text)
}

// grokStripMetaUserBlocks removes recognized Grok context-injection blocks
// (user_info, git_status, system-reminder, agent_skills, mcp_servers) while
// preserving any surrounding user text. Mixed payloads therefore keep the
// real prompt instead of being discarded wholesale.
func grokStripMetaUserBlocks(text string) string {
	for _, tag := range []string{
		"user_info",
		"git_status",
		"system-reminder",
		"agent_skills",
		"mcp_servers",
	} {
		text = grokStripXMLTagBlock(text, tag)
	}
	return strings.TrimSpace(text)
}

// grokStripXMLTagBlock removes every <tag>...</tag> span from text. An
// unclosed opening tag drops the remainder of the string from that point.
func grokStripXMLTagBlock(text, tag string) string {
	open := "<" + tag + ">"
	closing := "</" + tag + ">"
	for {
		start := strings.Index(text, open)
		if start < 0 {
			return text
		}
		rest := text[start+len(open):]
		endRel := strings.Index(rest, closing)
		if endRel < 0 {
			return strings.TrimSpace(text[:start])
		}
		end := start + len(open) + endRel + len(closing)
		text = text[:start] + text[end:]
	}
}

func grokReasoningText(root gjson.Result) string {
	var parts []string
	for _, path := range []string{"summary", "content"} {
		content := root.Get(path)
		if !content.IsArray() {
			continue
		}
		content.ForEach(func(_, part gjson.Result) bool {
			if text := strings.TrimSpace(part.Get("text").Str); text != "" {
				parts = append(parts, text)
			}
			return true
		})
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n\n")
	}
	return strings.TrimSpace(root.Get("content").Str)
}

func grokAssistantReasoning(root gjson.Result) string {
	if text := strings.TrimSpace(root.Get("reasoning.text").Str); text != "" {
		return text
	}
	var parts []string
	rawOutput := root.Get("raw_output")
	if rawOutput.IsArray() {
		rawOutput.ForEach(func(_, item gjson.Result) bool {
			if item.Get("type").Str != "reasoning" {
				return true
			}
			if text := grokReasoningText(item); text != "" {
				parts = append(parts, text)
			}
			return true
		})
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n\n")
	}
	return strings.TrimSpace(root.Get("reasoning_content").Str)
}

func grokToolCalls(ctx context.Context, arr gjson.Result) []parser.ParsedToolCall {
	if !arr.IsArray() {
		return nil
	}
	var out []parser.ParsedToolCall
	arr.ForEach(func(_, tc gjson.Result) bool {
		name := parser.FirstNonEmptyJSONLString(
			tc.Get("name").Str,
			tc.Get("function.name").Str,
		)
		if name == "" {
			return true
		}
		inputJSON := grokToolCallInputJSON(tc)
		out = append(out, parser.ParsedToolCall{
			ToolUseID: parser.FirstNonEmptyJSONLString(tc.Get("id").Str, tc.Get("tool_call_id").Str),
			ToolName:  name,
			Category:  parser.NormalizeToolCategory(name),
			InputJSON: inputJSON,
			SkillName: parser.InferToolSkillName(ctx, name, inputJSON),
		})
		return true
	})
	return out
}

// grokToolCallInputJSON picks the first present arguments field and normalizes
// JSON-encoded string values (OpenAI-style function.arguments) to the raw
// object JSON so path extraction and skill inference can read them.
func grokToolCallInputJSON(tc gjson.Result) string {
	for _, path := range []string{"arguments", "function.arguments", "input"} {
		args := tc.Get(path)
		if !args.Exists() {
			continue
		}
		if args.Type == gjson.String {
			// Unwrap JSON-encoded strings (OpenAI-style); plain text stays as-is.
			return args.Str
		}
		if raw := args.Raw; raw != "" && raw != "null" {
			return raw
		}
	}
	return ""
}

// grokAssistantMessage builds an assistant row the way the Claude parser
// does: the visible text, then one rendered block per tool call, with the
// streamed thinking ahead of both. DialogueText keeps only what the model
// said, so tool blocks never read as dialogue.
func grokAssistantMessage(
	text, thinking, model string, calls []parser.ParsedToolCall,
) parser.ParsedMessage {
	parts := make([]string, 0, len(calls)+1)
	if text != "" {
		parts = append(parts, text)
	}
	for i := range calls {
		calls[i].Rendering = grokToolRendering(calls[i].ToolName, calls[i].InputJSON)
		parts = append(parts, calls[i].Rendering)
	}
	content := strings.Join(parts, "\n")
	msg := parser.ParsedMessage{
		Role:          parser.RoleAssistant,
		Content:       content,
		DialogueText:  new(text),
		ContentLength: len(content),
		Model:         model,
		ToolCalls:     calls,
		HasToolUse:    len(calls) > 0,
	}
	if thinking != "" {
		msg.HasThinking = true
		msg.ThinkingText = thinking
		msg.Content = "[Thinking]\n" + thinking + "\n[/Thinking]\n" + content
		msg.ContentLength = len(thinking) + len(content)
	}
	return msg
}

// grokToolRendering renders a Grok Build tool call with the shared tool
// formats, mapping Grok's argument names onto them.
func grokToolRendering(name, inputJSON string) string {
	if name == grokStreamWebSearch && inputJSON != "" {
		return parser.GrokToolUseRendering(name, inputJSON)
	}
	if rendering, ok := parser.GrokNativeToolRendering(name, inputJSON); ok {
		return rendering
	}
	return parser.FormatToolUseInput(name, gjson.Parse(inputJSON))
}

// grokSummaryMessageCount prefers the chat-transcript count over the broader
// event counter. Current Grok Build stores both: num_chat_messages is the
// transcript-shaped total AgentsView should surface, while num_messages also
// includes non-chat events and would inflate summary-only sessions.
func grokSummaryMessageCount(root gjson.Result) int {
	for _, path := range []string{
		"num_chat_messages",
		"num_messages",
		"numMessages",
	} {
		if v := root.Get(path); v.Exists() {
			return int(v.Int())
		}
	}
	return 0
}

func decodeGrokSummary(data []byte) grokSummaryFields {
	root := gjson.ParseBytes(data)
	return grokSummaryFields{
		Summary: parser.FirstNonEmptyJSONLString(
			strings.TrimSpace(root.Get("generated_title").String()),
			strings.TrimSpace(root.Get("session_summary").String()),
			strings.TrimSpace(root.Get("summary").String()),
		),
		FirstPrompt: parser.FirstNonEmptyJSONLString(
			strings.TrimSpace(root.Get("firstPrompt").String()),
			strings.TrimSpace(root.Get("first_prompt").String()),
		),
		ModelID: parser.FirstNonEmptyJSONLString(
			strings.TrimSpace(root.Get("current_model_id").String()),
			strings.TrimSpace(root.Get("modelId").String()),
			strings.TrimSpace(root.Get("model_id").String()),
		),
		CreatedAt: parser.FirstNonEmptyJSONLString(
			strings.TrimSpace(root.Get("created_at").String()),
			strings.TrimSpace(root.Get("createdAt").String()),
		),
		UpdatedAt: parser.FirstNonEmptyJSONLString(
			strings.TrimSpace(root.Get("updated_at").String()),
			strings.TrimSpace(root.Get("updatedAt").String()),
		),
		LastActiveAt: parser.FirstNonEmptyJSONLString(
			strings.TrimSpace(root.Get("last_active_at").String()),
			strings.TrimSpace(root.Get("lastActiveAt").String()),
		),
		Hostname:    strings.TrimSpace(root.Get("hostname").String()),
		NumMessages: grokSummaryMessageCount(root),
		WorktreeLabel: parser.FirstNonEmptyJSONLString(
			strings.TrimSpace(root.Get("worktreeLabel").String()),
			strings.TrimSpace(root.Get("worktree_label").String()),
		),
		GitRootDir: parser.FirstPath(
			root.Get("git_root_dir").String(),
			root.Get("gitRootDir").String(),
		),
		Cwd: parser.FirstPath(
			root.Get("info.cwd").String(),
			root.Get("cwd").String(),
		),
		HeadBranch: parser.FirstNonEmptyJSONLString(
			strings.TrimSpace(root.Get("head_branch").String()),
			strings.TrimSpace(root.Get("headBranch").String()),
			strings.TrimSpace(root.Get("git.branch").String()),
		),
		ParentSessionID: strings.TrimSpace(
			root.Get("parent_session_id").String(),
		),
		SourceWorkspaceDir: parser.FirstPath(root.Get("source_workspace_dir").String()),
		ProducerSessionKind: strings.TrimSpace(
			root.Get("session_kind").String(),
		),
	}
}

// grokSourceRoot returns the recorded git root only when it is an absolute
// path with exact bytes. The producer converts paths with to_string_lossy, so
// a replacement character marks bytes that cannot be recovered. A worktree
// fork records no git root, so its cwd, the worktree Grok created, stands in.
func grokSourceRoot(summary grokSummaryFields) string {
	root := parser.FirstPath(summary.GitRootDir, summary.Cwd)
	if !grokExactPath(root) || root != summary.GitRootDir && summary.ProducerSessionKind != "worktree" {
		return ""
	}
	return root
}

func grokExactPath(path string) bool {
	return filepath.IsAbs(path) && utf8.ValidString(path) && !strings.ContainsRune(path, utf8.RuneError)
}

func grokSourceRepository(summary grokSummaryFields) string {
	root := grokSourceRoot(summary)
	source := summary.SourceWorkspaceDir
	if summary.ProducerSessionKind != "worktree" || root == "" || !grokExactPath(source) {
		return ""
	}
	return source
}

func grokProjectAndCwd(
	ctx context.Context, summary grokSummaryFields, projectHint string,
) (project, cwd string) {
	cwd = parser.FirstPath(summary.Cwd, summary.GitRootDir)
	projectCwd := parser.FirstPath(summary.SourceWorkspaceDir, cwd)
	if projectCwd != "" {
		if p := parser.ExtractProjectFromCwdWithBranchContext(ctx, projectCwd, summary.HeadBranch); p != "" {
			return p, cwd
		}
	}

	// Prefer the vendor-provided worktree label when present (legacy
	// camelCase summary schema). Fall back to the path-derived hint.
	if label := strings.TrimSpace(summary.WorktreeLabel); label != "" {
		return label, cwd
	}

	hint := strings.TrimSpace(projectHint)
	if decoded, err := url.PathUnescape(hint); err == nil && decoded != "" {
		hint = decoded
	}
	if hint != "" {
		if p := parser.ExtractProjectFromCwdWithBranchContext(ctx, hint, summary.HeadBranch); p != "" {
			return p, cwd
		}
		if p := parser.GetProjectName(hint); p != "" {
			return p, cwd
		}
	}
	return "", cwd
}

func parseGrokSignals(path string) (grokSignalMetrics, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return grokSignalMetrics{}, nil
	}
	if err != nil {
		return grokSignalMetrics{}, fmt.Errorf("read %s: %w", path, err)
	}
	if !gjson.ValidBytes(data) {
		return grokSignalMetrics{}, fmt.Errorf("decode %s: invalid json", path)
	}
	root := gjson.ParseBytes(data)
	metrics := grokSignalMetrics{
		TotalOutputTokens: grokFirstPositiveInt(
			data,
			"tokenUsage.totalOutputTokens",
			"usage.totalOutputTokens",
			"outputTokens",
			"totalOutputTokens",
		),
		PeakContextTokens: grokFirstPositiveInt(
			data,
			"tokenUsage.peakContextTokens",
			"usage.peakContextTokens",
			"peakContextTokens",
		),
	}
	if userCount := root.Get("userMessageCount"); userCount.Exists() {
		metrics.HasUserMessages = true
		if n := int(userCount.Int()); n > 0 {
			metrics.UserMessageCount = n
		}
	}
	return metrics, nil
}

func grokFirstPositiveInt(data []byte, paths ...string) int {
	for _, path := range paths {
		value := gjson.GetBytes(data, path)
		if !value.Exists() {
			continue
		}
		if n := int(value.Int()); n > 0 {
			return n
		}
	}
	return 0
}

func grokParseTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	ts, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return ts
}

func grokEndedAt(summary grokSummaryFields) time.Time {
	for _, value := range []string{
		summary.LastActiveAt,
		summary.UpdatedAt,
		summary.CreatedAt,
	} {
		if ts := grokParseTime(value); !ts.IsZero() {
			return ts
		}
	}
	return time.Time{}
}
