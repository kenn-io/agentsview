package grok

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"google.golang.org/protobuf/proto"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/grokpb"
)

const (
	grokAgentHostBlobPrefix       = "agentKv:blob:"
	grokAgentHostEmptyBlobHex     = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	grokAgentHostCompactionPrefix = "[Previous conversation summary]:"
	grokAgentHostSQLiteChunkSize  = 500
)

type grokAgentHostMeta struct {
	Origin         string   `json:"origin"`
	CreatedAtMs    int64    `json:"createdAtMs"`
	UpdatedAtMs    int64    `json:"updatedAtMs"`
	Title          string   `json:"title"`
	WorkspacePaths []string `json:"workspacePaths"`
}

type grokAgentHostUsageMeta struct {
	Available    bool
	UpdatedAt    time.Time
	LatestTurnAt time.Time
	TurnCount    int
}

// ParseGrokAgentHostSession parses a Grok CLI 2.x ("unified") session
// directory anchored by meta.json, reading usage.json and session.sqlite when
// present.
func ParseGrokAgentHostSession(
	ctx context.Context, metaPath, machine string, roots ...string,
) (parser.ParseResult, error) {
	info, err := os.Stat(metaPath)
	if err != nil {
		return parser.ParseResult{}, fmt.Errorf("stat %s: %w", metaPath, err)
	}
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return parser.ParseResult{}, fmt.Errorf("read %s: %w", metaPath, err)
	}

	rawID := filepath.Base(filepath.Dir(metaPath))
	if !parser.IsValidSessionID(rawID) {
		return parser.ParseResult{}, fmt.Errorf("invalid grok agent-host session id for %s", metaPath)
	}

	var meta grokAgentHostMeta
	if err := json.Unmarshal(data, &meta, jsontext.AllowInvalidUTF8(true)); err != nil {
		return parser.ParseResult{}, fmt.Errorf("decode %s: %w", metaPath, err)
	}

	sessionID := "grok:" + rawID
	sessionDir := filepath.Dir(metaPath)

	startedAt := parser.MillisToTime(meta.CreatedAtMs).UTC()
	endedAt := parser.MillisToTime(meta.UpdatedAtMs).UTC()

	usageEvents, usageMeta, err := parseGrokAgentHostUsageFile(
		filepath.Join(sessionDir, "usage.json"), sessionID, startedAt, endedAt,
	)
	if err != nil {
		return parser.ParseResult{}, err
	}

	legacyTurns := 0
	var undeducted []string
	keepLegacyUsage := meta.Origin == "migrated-from-renderer-cas"
	keepLegacyTurns := keepLegacyUsage
	legacy := grokMigratedDir(ctx, roots, rawID, data)
	if legacy != "" {
		previous, oldMeta, err := parseGrokAgentHostUsageFile(
			filepath.Join(legacy, "usage.json"), sessionID, startedAt, endedAt,
		)
		if err != nil {
			return parser.ParseResult{}, err
		}
		// Older 1.x builds recorded turn usage in updates.jsonl.
		if len(previous) == 0 {
			summary, err := os.ReadFile(filepath.Join(legacy, "summary.json"))
			if err != nil {
				return parser.ParseResult{}, err
			}
			previous, undeducted, err = parseGrokUsageEvents(
				ctx, filepath.Join(legacy, "updates.jsonl"), sessionID,
				decodeGrokSummary(summary).ModelID, startedAt, endedAt,
			)
			if err != nil {
				return parser.ParseResult{}, err
			}
		}
		keepLegacyTurns = !oldMeta.Available
		keepLegacyUsage = keepLegacyTurns && len(previous) == 0
		legacyTurns = oldMeta.TurnCount
		if keepLegacyTurns {
			turns := make(map[string]struct{})
			for _, event := range previous {
				turns[strings.TrimSuffix(event.DedupKey, ":"+event.Model)] = struct{}{}
			}
			legacyTurns = len(turns)
		}
		for i := range previous {
			// The unified store starts its turn numbering over at one.
			previous[i].DedupKey = "legacy:" + previous[i].DedupKey
			if ts := grokParseTime(previous[i].OccurredAt); !ts.IsZero() && (startedAt.IsZero() || ts.Before(startedAt)) {
				startedAt = ts
			}
		}
		usageEvents = append(previous, usageEvents...)
	}

	messages, hasCompaction, err := parseGrokAgentHostSQLite(
		ctx, filepath.Join(sessionDir, "session.sqlite"), startedAt,
	)
	if err != nil {
		return parser.ParseResult{}, err
	}

	endedAt = parser.LaterTime(endedAt, startedAt)
	endedAt = parser.LaterTime(endedAt, parser.LaterTime(usageMeta.UpdatedAt, usageMeta.LatestTurnAt))
	var firstPrompt string
	userMessageCount := 0
	for _, msg := range messages {
		endedAt = parser.LaterTime(endedAt, msg.Timestamp)
		if msg.Role == parser.RoleUser && !msg.IsSystem && strings.TrimSpace(msg.Content) != "" {
			userMessageCount++
			if firstPrompt == "" {
				firstPrompt = strings.TrimSpace(msg.Content)
			}
		}
	}

	cwd := ""
	for _, p := range meta.WorkspacePaths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			cwd = trimmed
			break
		}
	}
	project := ""
	if cwd != "" {
		project = parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
		if project == "" {
			project = parser.GetProjectName(cwd)
		}
	}

	sessionName := strings.TrimSpace(meta.Title)
	firstPrompt = cmp.Or(firstPrompt, sessionName)
	messageCount := len(messages)
	countsAuthoritative := messageCount == 0
	signalOutput := 0
	if legacy != "" && (keepLegacyUsage || (countsAuthoritative && keepLegacyTurns)) {
		signals, err := parseGrokSignals(filepath.Join(legacy, "signals.json"))
		if err != nil {
			return parser.ParseResult{}, err
		}
		if keepLegacyUsage {
			signalOutput = signals.TotalOutputTokens
		}
		if signals.HasUserMessages {
			legacyTurns = signals.UserMessageCount
			keepLegacyTurns = false
		}
	}
	transcriptFidelity := parser.TranscriptFidelityFull
	sourceVersion := "grok-agent-host-v1"
	replacesStored := messageCount > 0 && !hasCompaction
	if countsAuthoritative {
		transcriptFidelity = parser.TranscriptFidelitySummary
		sourceVersion = "grok-agent-host-summary-v1"
		userMessageCount = legacyTurns + usageMeta.TurnCount
		messageCount = 2 * userMessageCount
		if userMessageCount == 0 && firstPrompt != "" {
			userMessageCount, messageCount = 1, 1
		}
		if firstPrompt != "" {
			messages = []parser.ParsedMessage{{
				Ordinal:       0,
				Role:          parser.RoleUser,
				Content:       firstPrompt,
				ContentLength: len(firstPrompt),
				Timestamp:     startedAt,
			}}
		}
	}

	result := parser.ParseResult{
		Session: parser.ParsedSession{
			ID:                  sessionID,
			Project:             project,
			Machine:             machine,
			Agent:               parser.AgentGrok,
			Cwd:                 cwd,
			SourceSessionID:     rawID,
			SourceVersion:       sourceVersion,
			TranscriptFidelity:  transcriptFidelity,
			FirstMessage:        parser.Truncate(strings.ReplaceAll(firstPrompt, "\n", " "), 300),
			SessionName:         sessionName,
			StartedAt:           startedAt,
			EndedAt:             endedAt,
			MessageCount:        messageCount,
			UserMessageCount:    userMessageCount,
			CountsAuthoritative: countsAuthoritative,
			File: parser.FileInfo{
				Path:  metaPath,
				Size:  info.Size(),
				Mtime: info.ModTime().UnixNano(),
			},
		},
		Messages:       messages,
		UsageEvents:    usageEvents,
		ReplacesStored: replacesStored,
	}

	if countsAuthoritative {
		result.Session.GrokLegacyTurns = legacyTurns
	}
	result.Session.GrokUndeductedPrompts = undeducted
	if keepLegacyUsage || !usageMeta.Available || (countsAuthoritative && keepLegacyTurns) {
		result.Session.GrokMissingUsage = &parser.GrokMissingUsage{
			Legacy: keepLegacyUsage, LegacyTurns: keepLegacyTurns, SignalOutput: signalOutput,
			Unified: !usageMeta.Available, UnifiedTurns: usageMeta.TurnCount,
		}
	}
	totalOutput, _, _, _ := parser.UsageEventTokenAggregate(result.UsageEvents)
	result.Session.TotalOutputTokens = totalOutput + signalOutput
	result.Session.HasTotalOutputTokens = result.Session.TotalOutputTokens > 0
	result.Session.AggregateTokenPresenceKnown = result.Session.HasTotalOutputTokens
	return result, nil
}

// parseGrokAgentHostUsageFile reads Grok CLI 2.x's per-session usage.json.
// Each entry in turns holds per-turn token deltas and per-model usage; turns
// with an empty modelUsage object carry no model attribution and are skipped.
func parseGrokAgentHostUsageFile(
	path, sessionID string, startedAt, endedAt time.Time,
) ([]parser.ParsedUsageEvent, grokAgentHostUsageMeta, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, grokAgentHostUsageMeta{}, nil
	}
	if err != nil {
		return nil, grokAgentHostUsageMeta{}, fmt.Errorf("read %s: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, grokAgentHostUsageMeta{}, nil
	}
	if !gjson.ValidBytes(data) {
		return nil, grokAgentHostUsageMeta{}, fmt.Errorf("decode %s: invalid json", path)
	}

	root := gjson.ParseBytes(data)
	meta := grokAgentHostUsageMeta{
		Available: true,
		UpdatedAt: grokParseTime(root.Get("updatedAt").Str),
		TurnCount: int(root.Get("session.turnCount").Int()),
	}

	fallbackTime := parser.TimeString(meta.UpdatedAt, endedAt)
	if fallbackTime == "" {
		fallbackTime = parser.TimeString(startedAt, time.Time{})
	}
	turns := root.Get("turns").Array()
	if meta.TurnCount == 0 {
		meta.TurnCount = len(turns)
	}
	var events []parser.ParsedUsageEvent
	for i, turn := range turns {
		ended := grokParseTime(turn.Get("endedAt").Str)
		if ended.After(meta.LatestTurnAt) {
			meta.LatestTurnAt = ended
		}
		turnNum := int(turn.Get("turnNumber").Int())
		if turnNum <= 0 {
			turnNum = i + 1
		}
		turnKey := fmt.Sprintf("turn-%d", turnNum)
		occurredAt := cmp.Or(parser.TimeString(ended, time.Time{}), fallbackTime)
		models := turn.Get("modelUsage").Map()
		for _, model := range slices.Sorted(maps.Keys(models)) {
			usage := models[model]
			if strings.TrimSpace(model) == "" || !usage.IsObject() {
				continue
			}
			ev, err := grokUsageEvent(sessionID, model, turnKey, usage, occurredAt)
			if err != nil {
				return nil, grokAgentHostUsageMeta{}, err
			}
			if creation := int(usage.Get("cacheCreationTokens").Int()); creation > 0 {
				ev.CacheCreationInputTokens = creation
				ev.InputTokens = max(ev.InputTokens-creation, 0)
			}
			events = append(events, ev)
		}
	}
	return events, meta, nil
}

func parseGrokAgentHostSQLite(
	ctx context.Context, sqlitePath string, metaStartedAt time.Time,
) ([]parser.ParsedMessage, bool, error) {
	if _, err := os.Stat(sqlitePath); errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, fmt.Errorf("stat %s: %w", sqlitePath, err)
	}

	conn, err := parser.OpenSQLite(sqlitePath, parser.SqliteReadOptions{BusyTimeoutMS: 3000})
	if err != nil {
		return nil, false, fmt.Errorf("open %s: %w", sqlitePath, err)
	}
	defer conn.Close()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, fmt.Errorf("begin snapshot %s: %w", sqlitePath, err)
	}
	defer func() { _ = tx.Rollback() }()

	var tables int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema
		WHERE type = 'table' AND name IN ('cursorDiskKV', 'ItemTable')`).Scan(&tables); err != nil {
		return nil, false, fmt.Errorf("inspect schema %s: %w", sqlitePath, err)
	}
	if tables < 2 {
		return nil, false, nil
	}

	manifest, err := readGrokAgentHostItemJSON(ctx, tx, "agentHost:sessionManifest")
	if err != nil {
		return nil, false, fmt.Errorf("read sessionManifest from %s: %w", sqlitePath, err)
	}
	turnModel, err := readGrokAgentHostItemJSON(ctx, tx, "agentHost:turnModel")
	if err != nil {
		return nil, false, fmt.Errorf("read turnModel from %s: %w", sqlitePath, err)
	}

	rootHex := strings.ToLower(strings.TrimSpace(manifest.Get("latestRootBlobIdHex").Str))
	if len(rootHex) != 64 || rootHex == grokAgentHostEmptyBlobHex {
		return nil, false, nil
	}
	if _, err := hex.DecodeString(rootHex); err != nil {
		return nil, false, nil
	}

	rootBlobs, err := readGrokAgentHostBlobs(ctx, tx, []string{rootHex})
	if err != nil {
		return nil, false, fmt.Errorf("read root blob %s from %s: %w", rootHex, sqlitePath, err)
	}
	rootBlob, ok := rootBlobs[rootHex]
	if !ok || len(rootBlob) == 0 {
		return nil, false, nil
	}

	var root grokpb.ConversationStateStructure
	if err := grokProto.Unmarshal(rootBlob, &root); err != nil {
		return nil, false, fmt.Errorf("decode root blob %s from %s: %w", rootHex, sqlitePath, err)
	}

	msgIDs := grokBlobIDs(root.RootPromptMessagesJson)
	turnIDs := grokBlobIDs(root.Turns)
	compactionIDs := grokBlobIDs(root.SummaryArchives)
	if len(msgIDs) == 0 {
		return nil, false, nil
	}

	// Each summary archive holds the messages replaced by one compaction.
	// The live message list already includes the most recent summary.
	if len(compactionIDs) > 0 {
		records, err := readGrokAgentHostBlobs(ctx, tx, compactionIDs)
		if err != nil {
			return nil, false, err
		}
		var prefix []string
		for i, id := range compactionIDs {
			var record grokpb.ConversationSummaryArchive
			if err := grokProto.Unmarshal(records[id], &record); err != nil {
				return nil, false, fmt.Errorf("decode compaction %s: %w", id, err)
			}
			prefix = append(prefix, grokBlobIDs(record.SummarizedMessages)...)
			summary := grokBlobID(record.SummaryMessage)
			if summary == "" {
				return nil, false, fmt.Errorf("missing Grok compaction summary in %s", id)
			}
			if i < len(compactionIDs)-1 {
				prefix = append(prefix, summary)
			}
		}
		msgIDs = append(prefix, msgIDs...)
	}

	timing, err := loadGrokAgentHostTiming(ctx, tx, turnIDs)
	if err != nil {
		return nil, false, fmt.Errorf("read turn timings from %s: %w", sqlitePath, err)
	}

	msgBlobs, err := readGrokAgentHostBlobs(ctx, tx, msgIDs)
	if err != nil {
		return nil, false, fmt.Errorf("read message blobs from %s: %w", sqlitePath, err)
	}

	fallbackModel := strings.TrimSpace(turnModel.Get("modelId").Str)
	return buildGrokAgentHostMessages(ctx, msgIDs, msgBlobs, timing, fallbackModel, metaStartedAt)
}

func readGrokAgentHostItemJSON(
	ctx context.Context, tx *sql.Tx, key string,
) (gjson.Result, error) {
	var raw []byte
	err := tx.QueryRowContext(
		ctx, `SELECT value FROM ItemTable WHERE key = ?`, key,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return gjson.Result{}, nil
	}
	if err != nil {
		return gjson.Result{}, err
	}
	if !gjson.ValidBytes(raw) {
		return gjson.Result{}, nil
	}
	return gjson.ParseBytes(raw), nil
}

var grokProto = proto.UnmarshalOptions{DiscardUnknown: true}

func grokBlobID(hash []byte) string {
	if len(hash) != 32 {
		return ""
	}
	return hex.EncodeToString(hash)
}

func grokBlobIDs(hashes [][]byte) []string {
	ids := make([]string, len(hashes))
	for i, hash := range hashes {
		ids[i] = grokBlobID(hash)
	}
	return ids
}

func readGrokAgentHostBlobs(
	ctx context.Context, tx *sql.Tx, hexIDs []string,
) (map[string][]byte, error) {
	out := make(map[string][]byte, len(hexIDs))
	for chunk := range slices.Chunk(hexIDs, grokAgentHostSQLiteChunkSize) {
		if err := readGrokAgentHostBlobChunk(ctx, tx, chunk, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func readGrokAgentHostBlobChunk(
	ctx context.Context, tx *sql.Tx, chunk []string, out map[string][]byte,
) error {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
	args := make([]any, len(chunk))
	for i, id := range chunk {
		args[i] = grokAgentHostBlobPrefix + id
	}
	rows, err := tx.QueryContext(
		ctx,
		`SELECT key, value FROM cursorDiskKV WHERE key IN (`+placeholders+`)`,
		args...,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var val []byte
		if err := rows.Scan(&key, &val); err != nil {
			return err
		}
		out[strings.TrimPrefix(key, grokAgentHostBlobPrefix)] = val
	}
	return rows.Err()
}

// JSON messages have no timestamps. Grok stores them alongside the turn's
// protobuf steps. Calls have IDs, but identical replies within one request
// can only be distinguished by their order.
type grokReplyKey struct{ request, text string }

type grokStep struct {
	start, end time.Time
	thoughts   []*grokpb.ThinkingMessage
}

type grokTimeline struct {
	prompts map[string]time.Time
	replies map[grokReplyKey][]grokStep
	calls   map[string]grokStep
}

func loadGrokAgentHostTiming(
	ctx context.Context, tx *sql.Tx, turnIDs []string,
) (grokTimeline, error) {
	blobs, err := readGrokAgentHostBlobs(ctx, tx, turnIDs)
	if err != nil {
		return grokTimeline{}, err
	}
	var turns []*grokpb.AgentConversationTurnStructure
	var ids []string
	for _, id := range turnIDs {
		var turn grokpb.ConversationTurnStructure
		if err := grokProto.Unmarshal(blobs[id], &turn); err != nil || turn.AgentConversationTurn == nil {
			continue
		}
		agent := turn.AgentConversationTurn
		turns = append(turns, agent)
		ids = append(ids, grokBlobID(agent.UserMessage))
		ids = append(ids, grokBlobIDs(agent.Steps)...)
	}
	records, err := readGrokAgentHostBlobs(ctx, tx, ids)
	if err != nil {
		return grokTimeline{}, err
	}
	timeline := grokTimeline{
		prompts: make(map[string]time.Time),
		replies: make(map[grokReplyKey][]grokStep),
		calls:   make(map[string]grokStep),
	}
	for _, turn := range turns {
		var prompt grokpb.UserMessage
		if turn.RequestId != "" && grokProto.Unmarshal(records[grokBlobID(turn.UserMessage)], &prompt) == nil {
			timeline.prompts[turn.RequestId] = grokStepTime(cmp.Or(prompt.StartedAtMs, prompt.CompletedAtMs))
		}
		var pending []*grokpb.ThinkingMessage
		for _, hash := range turn.Steps {
			var step grokpb.ConversationStep
			if err := grokProto.Unmarshal(records[grokBlobID(hash)], &step); err != nil {
				continue
			}
			if thought := step.GetThinkingMessage(); thought != nil {
				pending = append(pending, thought)
				continue
			}
			if reply := step.GetAssistantMessage(); reply != nil && strings.TrimSpace(reply.Text) != "" {
				key := grokReplyKey{turn.RequestId, reply.Text}
				timeline.replies[key] = append(timeline.replies[key], grokStep{
					start: grokStepTime(reply.StartedAtMs), thoughts: pending,
				})
			} else if call := step.GetToolCall(); call != nil {
				timeline.calls[call.ToolCallId] = grokStep{
					start: grokStepTime(call.StartedAtMs), end: grokStepTime(call.CompletedAtMs), thoughts: pending,
				}
			} else {
				continue
			}
			pending = nil
		}
	}
	return timeline, nil
}

func grokStepTime(ms uint64) time.Time {
	return parser.MillisToTime(int64(ms)).UTC()
}

func buildGrokAgentHostMessages(
	ctx context.Context, ids []string, blobs map[string][]byte,
	timeline grokTimeline, fallbackModel string, startedAt time.Time,
) ([]parser.ParsedMessage, bool, error) {
	messages := make([]parser.ParsedMessage, 0, len(ids))
	calls := make(map[string]*parser.ParsedToolCall)
	seenPrompts := make(map[string]int)
	occurrences := make(map[string]int)
	var request string
	segment := 0
	last := startedAt
	add := func(msg parser.ParsedMessage, id string) {
		msg.Ordinal = len(messages)
		msg.Timestamp = cmp.Or(msg.Timestamp, last)
		last = msg.Timestamp
		if id != "" {
			occurrences[id]++
			msg.SourceUUID = id
			if n := occurrences[id]; n > 1 {
				msg.SourceUUID += fmt.Sprintf("#%d", n)
			}
		}
		messages = append(messages, msg)
	}

	for _, id := range ids {
		// A partial message list would replace a complete archived transcript.
		blob := blobs[id]
		if id == "" || !gjson.ValidBytes(blob) {
			return nil, false, fmt.Errorf("missing or invalid Grok message blob %q", id)
		}
		root := gjson.ParseBytes(blob)
		switch root.Get("role").Str {
		case "":
			return nil, false, fmt.Errorf("missing role in Grok message blob %q", id)
		case "user":
			content, summary := grokAgentHostUserContent(root.Get("content"))
			if summary {
				segment++
				add(parser.CompactBoundary(content, last), id)
				continue
			}
			if content == "" {
				continue
			}
			request = root.Get("providerOptions.cursor.requestId").Str
			// A summary replays the previous prompt with the same blob ID.
			if previous, seen := seenPrompts[id]; seen && previous < segment {
				continue
			}
			seenPrompts[id] = segment
			add(parser.ParsedMessage{
				Role: parser.RoleUser, Content: content, ContentLength: len(content),
				Timestamp: timeline.prompts[request],
			}, id)
		case "assistant":
			msg, ok := buildGrokAgentHostAssistantMessage(ctx, root, timeline, request, fallbackModel)
			if !ok {
				continue
			}
			for i := range msg.ToolCalls {
				call := &msg.ToolCalls[i]
				calls[call.ToolUseID] = call
			}
			add(msg, id)
		case "tool":
			for _, part := range root.Get("content").Array() {
				callID := part.Get("toolCallId").Str
				if part.Get("type").Str != "tool-result" || callID == "" {
					continue
				}
				text := grokAgentHostToolResultText(part.Get("result"))
				step := timeline.calls[callID]
				at := cmp.Or(step.end, step.start, last)
				if call := calls[callID]; call != nil {
					status := "completed"
					if grokAgentHostToolResultFailed(root, part) {
						status = "errored"
					}
					call.ResultEvents = append(call.ResultEvents, parser.ParsedToolResultEvent{
						ToolUseID: callID, Source: "tool_execution", Status: status, Content: text, Timestamp: at,
					})
				}
				add(parser.ParsedMessage{
					Role: parser.RoleUser, ContentLength: len(text), Timestamp: at,
					ToolResults: []parser.ParsedToolResult{{ToolUseID: callID, ContentText: text, ContentLength: len(text)}},
				}, "")
			}
		}
	}
	grokAttachSpawnedSubagents(messages)
	return messages, segment > 0, nil
}

func buildGrokAgentHostAssistantMessage(
	ctx context.Context, root gjson.Result, timeline grokTimeline, request, fallbackModel string,
) (parser.ParsedMessage, bool) {
	model := root.Get("providerOptions.cursor.modelName").Str
	var texts, reasoning []string
	var calls []parser.ParsedToolCall
	var thoughts []*grokpb.ThinkingMessage
	var at time.Time
	for _, part := range root.Get("content").Array() {
		if model == "" {
			model = part.Get("providerOptions.cursor.modelName").Str
		}
		var step grokStep
		kind, raw := part.Get("type").Str, part.Get("text").Str
		if part.Type == gjson.String {
			kind, raw = "text", part.Str
		}
		switch kind {
		case "text":
			if text := strings.TrimSpace(raw); text != "" {
				texts = append(texts, text)
			}
			key := grokReplyKey{request, raw}
			if replies := timeline.replies[key]; len(replies) > 0 {
				step, timeline.replies[key] = replies[0], replies[1:]
			}
		case "reasoning":
			if text := strings.TrimSpace(raw); text != "" {
				reasoning = append(reasoning, text)
			}
		case "tool-call":
			name := part.Get("toolName").Str
			callID := part.Get("toolCallId").Str
			input := grokRawInputJSON(part.Get("args"))
			call := parser.ParsedToolCall{
				ToolUseID: callID, ToolName: name, Category: parser.NormalizeToolCategory(name),
				InputJSON: input, SkillName: parser.InferToolSkillName(ctx, name, input),
			}
			step = timeline.calls[callID]
			if !step.start.IsZero() {
				call.ResultEvents = []parser.ParsedToolResultEvent{{
					ToolUseID: callID, Source: "tool_execution", Status: "started", Timestamp: step.start,
				}}
			}
			calls = append(calls, call)
		}
		at = parser.EarlierTime(at, step.start)
		thoughts = append(thoughts, step.thoughts...)
	}
	if len(reasoning) == 0 {
		for _, thought := range thoughts {
			if text := strings.TrimSpace(thought.Text); text != "" {
				reasoning = append(reasoning, text)
				at = parser.EarlierTime(at, grokStepTime(thought.StartedAtMs))
			}
		}
	}
	if len(texts)+len(reasoning)+len(calls) == 0 {
		return parser.ParsedMessage{}, false
	}
	msg := grokAssistantMessage(strings.Join(texts, "\n"), strings.Join(reasoning, "\n\n"), cmp.Or(model, fallbackModel), calls)
	msg.Timestamp = at
	return msg, true
}

func grokAgentHostToolResultText(resVal gjson.Result) string {
	if !resVal.Exists() || resVal.Type == gjson.Null {
		return ""
	}
	if decoded := parser.DecodeContentValue(resVal); decoded != "" {
		return decoded
	}
	if resVal.Type == gjson.String {
		return resVal.Str
	}
	return resVal.Raw
}

func grokAgentHostToolResultFailed(root, part gjson.Result) bool {
	if part.Get("isError").Bool() {
		return true
	}
	high := root.Get("providerOptions.cursor.highLevelToolCallResult")
	if high.Get("isError").Bool() {
		return true
	}
	output := high.Get("outputDigest")
	if !output.Exists() || output.Type == gjson.Null {
		output = high.Get("output")
	}
	if output.IsObject() {
		for _, errKey := range []string{
			"failure", "error", "timeout", "rejected", "spawnError", "permissionDenied",
		} {
			if output.Get(errKey).Exists() {
				return true
			}
		}
	}
	return false
}

// Grok wraps typed prompts in user_query and injects context as other
// text parts. A summary is a separate system boundary, never a prompt.
func grokAgentHostUserContent(content gjson.Result) (string, bool) {
	var queries []string
	for _, part := range content.Array() {
		text := part.Str
		if part.Get("type").Str == "text" {
			text = part.Get("text").Str
		}
		if rest, ok := strings.CutPrefix(strings.TrimSpace(text), grokAgentHostCompactionPrefix); ok {
			return strings.TrimSpace(rest), true
		}
		if q, ok := grokAgentHostUserQuery(text); ok && q != "" {
			queries = append(queries, q)
		}
	}
	return strings.Join(queries, "\n"), false
}

func grokAgentHostUserQuery(text string) (string, bool) {
	const openTag = "<user_query>"
	const closeTag = "</user_query>"
	start := strings.Index(text, openTag)
	if start < 0 {
		return "", false
	}
	end := strings.LastIndex(text, closeTag)
	contentStart := start + len(openTag)
	if end < contentStart {
		return "", false
	}
	before := strings.TrimSpace(text[:start])
	onlyTime := before == "" ||
		(strings.HasPrefix(before, "<timestamp>") && strings.HasSuffix(before, "</timestamp>"))
	if !onlyTime || strings.TrimSpace(text[end+len(closeTag):]) != "" {
		return "", false
	}
	return strings.TrimSpace(strings.Trim(text[contentStart:end], "\n")), true
}
