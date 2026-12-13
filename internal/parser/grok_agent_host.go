package parser

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

const (
	grokAgentHostBlobPrefix           = "agentKv:blob:"
	grokAgentHostEmptyBlobHex         = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	grokAgentHostCompactionPrefix     = "[Previous conversation summary]:"
	grokAgentHostSQLiteChunkSize      = 500
	grokAgentHostRootMessagesField    = 1
	grokAgentHostRootTurnsField       = 8
	grokAgentHostRootCompactionsField = 13
)

type grokAgentHostMeta struct {
	CreatedAtMs    int64    `json:"createdAtMs"`
	UpdatedAtMs    int64    `json:"updatedAtMs"`
	Title          string   `json:"title"`
	WorkspacePaths []string `json:"workspacePaths"`
}

type grokAgentHostUsageMeta struct {
	UpdatedAt    time.Time
	LatestTurnAt time.Time
	TurnCount    int
}

type grokAgentHostStepThought struct {
	Text      string
	StartedMs int64
}

type grokAgentHostCallTiming struct {
	StartedMs   int64
	CompletedMs int64
}

type grokAgentHostTiming struct {
	Prompts  map[string]int64
	Texts    map[string]int64
	Calls    map[string]grokAgentHostCallTiming
	Thinking map[string][]grokAgentHostStepThought
}

func newGrokAgentHostTiming() grokAgentHostTiming {
	return grokAgentHostTiming{
		Prompts:  make(map[string]int64),
		Texts:    make(map[string]int64),
		Calls:    make(map[string]grokAgentHostCallTiming),
		Thinking: make(map[string][]grokAgentHostStepThought),
	}
}

// ParseGrokAgentHostSession parses a Grok CLI 2.x ("unified") session
// directory anchored by meta.json, reading usage.json and session.sqlite when
// present.
func ParseGrokAgentHostSession(
	ctx context.Context, metaPath, machine string, roots ...string,
) (ParseResult, error) {
	info, err := os.Stat(metaPath)
	if err != nil {
		return ParseResult{}, fmt.Errorf("stat %s: %w", metaPath, err)
	}
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return ParseResult{}, fmt.Errorf("read %s: %w", metaPath, err)
	}

	rawID := filepath.Base(filepath.Dir(metaPath))
	if !IsValidSessionID(rawID) {
		return ParseResult{}, fmt.Errorf("invalid grok agent-host session id for %s", metaPath)
	}

	var meta grokAgentHostMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return ParseResult{}, fmt.Errorf("decode %s: %w", metaPath, err)
	}

	sessionID := "grok:" + rawID
	sessionDir := filepath.Dir(metaPath)

	startedAt := grokAgentHostTimeFromMs(meta.CreatedAtMs)
	endedAt := grokAgentHostTimeFromMs(meta.UpdatedAtMs)

	usageEvents, usageMeta, err := parseGrokAgentHostUsageFile(
		filepath.Join(sessionDir, "usage.json"), sessionID, startedAt, endedAt,
	)
	if err != nil {
		return ParseResult{}, err
	}

	if legacy := grokMigratedDir(ctx, roots, rawID, data); legacy != "" {
		previous, oldMeta, err := parseGrokAgentHostUsageFile(
			filepath.Join(legacy, "usage.json"), sessionID, startedAt, endedAt,
		)
		if err != nil {
			return ParseResult{}, err
		}
		// Older 1.x builds recorded turn usage in updates.jsonl.
		if len(previous) == 0 {
			previous, err = parseGrokUsageEvents(ctx, filepath.Join(legacy, "updates.jsonl"), sessionID, "", startedAt, endedAt)
			if err != nil {
				return ParseResult{}, err
			}
		}
		for i := range previous {
			// The unified store starts its turn numbering over at one.
			previous[i].DedupKey = "legacy:" + previous[i].DedupKey
			if ts := grokParseTime(previous[i].OccurredAt); !ts.IsZero() && (startedAt.IsZero() || ts.Before(startedAt)) {
				startedAt = ts
			}
		}
		usageEvents = append(previous, usageEvents...)
		usageMeta.TurnCount += oldMeta.TurnCount
	}

	messages, hasCompaction, err := parseGrokAgentHostSQLite(
		ctx, filepath.Join(sessionDir, "session.sqlite"), startedAt,
	)
	if err != nil {
		return ParseResult{}, err
	}

	for _, candidate := range []time.Time{
		usageMeta.UpdatedAt,
		usageMeta.LatestTurnAt,
		startedAt,
	} {
		if candidate.After(endedAt) {
			endedAt = candidate
		}
	}
	for _, msg := range messages {
		if msg.Timestamp.After(endedAt) {
			endedAt = msg.Timestamp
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
		project = ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
		if project == "" {
			project = GetProjectName(cwd)
		}
	}

	sessionName := strings.TrimSpace(meta.Title)
	firstPrompt := ""
	for _, msg := range messages {
		if msg.Role == RoleUser && !msg.IsSystem &&
			strings.TrimSpace(msg.Content) != "" {
			firstPrompt = strings.TrimSpace(msg.Content)
			break
		}
	}
	if firstPrompt == "" {
		firstPrompt = sessionName
	}

	userMessageCount := 0
	messageCount := 0
	countsAuthoritative := false
	transcriptFidelity := TranscriptFidelityFull
	sourceVersion := "grok-agent-host-v1"
	// Compaction replaces the root's message list with a summary plus retained
	// prompts; avoid replacing stored pre-compaction history when a compaction
	// boundary is present.
	replacesStored := len(messages) > 0 && !hasCompaction

	if len(messages) > 0 {
		for _, msg := range messages {
			messageCount++
			if msg.Role == RoleUser && !msg.IsSystem &&
				strings.TrimSpace(msg.Content) != "" {
				userMessageCount++
			}
		}
	} else {
		transcriptFidelity = TranscriptFidelitySummary
		sourceVersion = "grok-agent-host-summary-v1"
		countsAuthoritative = true
		switch {
		case usageMeta.TurnCount > 0:
			userMessageCount = usageMeta.TurnCount
		case firstPrompt != "":
			userMessageCount = 1
		}
		messageCount = max(usageMeta.TurnCount*2, userMessageCount)
		if firstPrompt != "" {
			messages = []ParsedMessage{{
				Ordinal:       0,
				Role:          RoleUser,
				Content:       firstPrompt,
				ContentLength: len(firstPrompt),
				Timestamp:     startedAt,
			}}
		}
	}

	result := ParseResult{
		Session: ParsedSession{
			ID:                  sessionID,
			Project:             project,
			Machine:             machine,
			Agent:               AgentGrok,
			Cwd:                 cwd,
			SourceSessionID:     rawID,
			SourceVersion:       sourceVersion,
			TranscriptFidelity:  transcriptFidelity,
			FirstMessage:        truncate(strings.ReplaceAll(firstPrompt, "\n", " "), 300),
			SessionName:         sessionName,
			StartedAt:           startedAt,
			EndedAt:             endedAt,
			MessageCount:        messageCount,
			UserMessageCount:    userMessageCount,
			CountsAuthoritative: countsAuthoritative,
			File: FileInfo{
				Path:  metaPath,
				Size:  info.Size(),
				Mtime: info.ModTime().UnixNano(),
			},
		},
		Messages:       messages,
		UsageEvents:    usageEvents,
		replacesStored: replacesStored,
	}

	totalOutput, hasOutput, _, _ := UsageEventTokenAggregate(result.UsageEvents)
	if hasOutput {
		result.Session.TotalOutputTokens = totalOutput
		result.Session.HasTotalOutputTokens = true
	}
	result.Session.aggregateTokenPresenceKnown = result.Session.HasTotalOutputTokens
	return result, nil
}

// parseGrokAgentHostUsageFile reads Grok CLI 2.x's per-session usage.json.
// Each entry in turns holds per-turn token deltas and per-model usage; turns
// with an empty modelUsage object carry no model attribution and are skipped.
func parseGrokAgentHostUsageFile(
	path, sessionID string, startedAt, endedAt time.Time,
) ([]ParsedUsageEvent, grokAgentHostUsageMeta, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, grokAgentHostUsageMeta{}, nil
	}
	if err != nil {
		return nil, grokAgentHostUsageMeta{}, fmt.Errorf("read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, grokAgentHostUsageMeta{}, nil
	}
	if !gjson.ValidBytes(data) {
		return nil, grokAgentHostUsageMeta{}, fmt.Errorf("decode %s: invalid json", path)
	}

	root := gjson.ParseBytes(data)
	meta := grokAgentHostUsageMeta{
		UpdatedAt: grokParseTime(root.Get("updatedAt").Str),
		TurnCount: int(root.Get("session.turnCount").Int()),
	}

	fallbackTime := timeString(meta.UpdatedAt, endedAt)
	if fallbackTime == "" {
		fallbackTime = timeString(startedAt, time.Time{})
	}

	turns := root.Get("turns")
	if !turns.IsArray() {
		return nil, meta, nil
	}

	var events []ParsedUsageEvent
	var parseErr error
	turnIdx := 0
	turns.ForEach(func(_, turn gjson.Result) bool {
		turnIdx++
		if !turn.IsObject() {
			return true
		}
		ended := grokParseTime(turn.Get("endedAt").Str)
		if ended.After(meta.LatestTurnAt) {
			meta.LatestTurnAt = ended
		}

		modelUsage := turn.Get("modelUsage")
		if !modelUsage.IsObject() {
			return true
		}

		// Sort model keys for deterministic event ordering.
		var models []string
		modelUsage.ForEach(func(model, modelData gjson.Result) bool {
			if strings.TrimSpace(model.Str) != "" && modelData.IsObject() {
				models = append(models, model.Str)
			}
			return true
		})
		if len(models) == 0 {
			return true
		}
		sort.Strings(models)

		turnNum := int(turn.Get("turnNumber").Int())
		if turnNum <= 0 {
			turnNum = turnIdx
		}
		turnKey := fmt.Sprintf("turn-%d", turnNum)

		occurredAt := timeString(ended, time.Time{})
		if occurredAt == "" {
			occurredAt = fallbackTime
		}

		for _, model := range models {
			modelData := modelUsage.Get(gjson.Escape(model))
			ev, err := grokAgentHostUsageEvent(sessionID, model, turnKey, modelData, occurredAt)
			if err != nil {
				parseErr = err
				return false
			}
			events = append(events, ev)
		}
		return true
	})
	if parseErr != nil {
		return nil, grokAgentHostUsageMeta{}, parseErr
	}
	if meta.TurnCount == 0 && turnIdx > 0 {
		meta.TurnCount = turnIdx
	}
	return events, meta, nil
}

func grokAgentHostUsageEvent(
	sessionID, model, turnKey string, usage gjson.Result, occurredAt string,
) (ParsedUsageEvent, error) {
	ev, err := grokUsageEvent(sessionID, model, turnKey, usage, occurredAt)
	if err != nil {
		return ParsedUsageEvent{}, err
	}
	if cacheCreation := int(usage.Get("cacheCreationTokens").Int()); cacheCreation > 0 {
		ev.CacheCreationInputTokens = cacheCreation
		ev.InputTokens = max(ev.InputTokens-cacheCreation, 0)
	}
	return ev, nil
}

func parseGrokAgentHostSQLite(
	ctx context.Context, sqlitePath string, metaStartedAt time.Time,
) ([]ParsedMessage, bool, error) {
	if _, err := os.Stat(sqlitePath); errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, fmt.Errorf("stat %s: %w", sqlitePath, err)
	}

	conn, err := openSQLiteReadOnly(sqlitePath, sqliteReadOptions{busyTimeoutMS: 3000})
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

	rootFields, err := agProtoParse(rootBlob)
	if err != nil {
		return nil, false, fmt.Errorf("decode root blob %s from %s: %w", rootHex, sqlitePath, err)
	}

	var msgIDs []string
	var turnIDs, compactionIDs []string
	for _, f := range rootFields {
		if f.Wire != pbWireBytes || len(f.Bytes) != 32 {
			continue
		}
		switch f.Number {
		case grokAgentHostRootMessagesField:
			msgIDs = append(msgIDs, hex.EncodeToString(f.Bytes))
		case grokAgentHostRootTurnsField:
			turnIDs = append(turnIDs, hex.EncodeToString(f.Bytes))
		case grokAgentHostRootCompactionsField:
			compactionIDs = append(compactionIDs, hex.EncodeToString(f.Bytes))
		}
	}
	if len(msgIDs) == 0 {
		return nil, false, nil
	}

	// Each field-13 record holds the messages replaced by one compaction.
	// The live message list already includes the most recent summary.
	if len(compactionIDs) > 0 {
		records, err := readGrokAgentHostBlobs(ctx, tx, compactionIDs)
		if err != nil {
			return nil, false, err
		}
		var prefix []string
		for i, id := range compactionIDs {
			fields, err := agProtoParse(records[id])
			if err != nil {
				return nil, false, fmt.Errorf("decode compaction %s: %w", id, err)
			}
			var summary string
			for _, f := range fields {
				if f.Wire != pbWireBytes || len(f.Bytes) != 32 {
					continue
				}
				switch f.Number {
				case 1:
					prefix = append(prefix, hex.EncodeToString(f.Bytes))
				case 4:
					summary = hex.EncodeToString(f.Bytes)
				}
			}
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
	messages, hasCompaction := buildGrokAgentHostMessages(
		ctx, msgIDs, msgBlobs, timing, fallbackModel, metaStartedAt,
	)
	return messages, hasCompaction, nil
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

func readGrokAgentHostBlobs(
	ctx context.Context, tx *sql.Tx, hexIDs []string,
) (map[string][]byte, error) {
	if len(hexIDs) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(hexIDs))
	unique := make([]string, 0, len(hexIDs))
	for _, id := range hexIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	out := make(map[string][]byte, len(unique))
	for start := 0; start < len(unique); start += grokAgentHostSQLiteChunkSize {
		end := min(start+grokAgentHostSQLiteChunkSize, len(unique))
		if err := readGrokAgentHostBlobChunk(ctx, tx, unique[start:end], out); err != nil {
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

type grokAgentHostTurnPart struct {
	promptBlobID string
	stepBlobIDs  []string
	requestID    string
}

func loadGrokAgentHostTiming(
	ctx context.Context, tx *sql.Tx, turnIDs []string,
) (grokAgentHostTiming, error) {
	timing := newGrokAgentHostTiming()
	if len(turnIDs) == 0 {
		return timing, nil
	}

	turnBlobs, err := readGrokAgentHostBlobs(ctx, tx, turnIDs)
	if err != nil {
		return timing, err
	}

	var parts []grokAgentHostTurnPart
	var innerIDs []string
	for _, turnID := range turnIDs {
		part, ok := decodeGrokAgentHostTurnPart(turnBlobs[turnID])
		if !ok {
			continue
		}
		parts = append(parts, part)
		if part.promptBlobID != "" {
			innerIDs = append(innerIDs, part.promptBlobID)
		}
		innerIDs = append(innerIDs, part.stepBlobIDs...)
	}

	innerBlobs, err := readGrokAgentHostBlobs(ctx, tx, innerIDs)
	if err != nil {
		return timing, err
	}

	textCounts := make(map[string]int)
	for _, part := range parts {
		if part.promptBlobID != "" && part.requestID != "" {
			if ts := decodeGrokAgentHostPromptMs(innerBlobs[part.promptBlobID]); ts > 0 {
				timing.Prompts[part.requestID] = ts
			}
		}

		var pending []grokAgentHostStepThought
		for _, stepID := range part.stepBlobIDs {
			applyGrokAgentHostStep(
				&timing, part.requestID, innerBlobs[stepID], textCounts, &pending,
			)
		}
	}
	return timing, nil
}

func applyGrokAgentHostStep(
	timing *grokAgentHostTiming,
	requestID string,
	stepData []byte,
	textCounts map[string]int,
	pending *[]grokAgentHostStepThought,
) {
	if len(stepData) == 0 {
		return
	}
	stepFields, err := agProtoParse(stepData)
	if err != nil {
		return
	}

	if thought, ok := decodeGrokAgentHostThoughtStep(stepFields); ok {
		*pending = append(*pending, thought)
		return
	}

	stepKey := ""
	if said, tsMs, ok := decodeGrokAgentHostAssistantStep(stepFields); ok {
		baseKey := requestID + "\n" + said
		occ := textCounts[baseKey]
		textCounts[baseKey] = occ + 1
		stepKey = fmt.Sprintf("text:%d:%s", occ, said)
		if tsMs > 0 {
			timing.Texts[requestID+"\n"+stepKey] = tsMs
		}
	} else if callID, ct, ok := decodeGrokAgentHostToolStep(stepFields); ok {
		timing.Calls[callID] = ct
		stepKey = "call:" + callID
	}

	if stepKey != "" && len(*pending) > 0 {
		scoped := requestID + "\n" + stepKey
		timing.Thinking[scoped] = append(timing.Thinking[scoped], *pending...)
		*pending = nil
	}
}

func decodeGrokAgentHostThoughtStep(fields []agProtoField) (grokAgentHostStepThought, bool) {
	thoughtField, ok := agProtoFind(fields, 3)
	if !ok {
		return grokAgentHostStepThought{}, false
	}
	inner, ok := grokAgentHostNestedFields(thoughtField)
	if !ok {
		return grokAgentHostStepThought{}, false
	}
	textField, ok := agProtoFind(inner, 1)
	if !ok {
		return grokAgentHostStepThought{}, false
	}
	said, ok := agProtoString(textField)
	if !ok || strings.TrimSpace(said) == "" {
		return grokAgentHostStepThought{}, false
	}
	var startedMs int64
	if tsField, ok := agProtoFind(inner, 3); ok {
		if ts, ok := cursorStoreTimeMS(tsField.Varint); ok {
			startedMs = ts.UnixMilli()
		}
	}
	return grokAgentHostStepThought{Text: said, StartedMs: startedMs}, true
}

func decodeGrokAgentHostAssistantStep(fields []agProtoField) (string, int64, bool) {
	assistField, ok := agProtoFind(fields, 1)
	if !ok {
		return "", 0, false
	}
	inner, ok := grokAgentHostNestedFields(assistField)
	if !ok {
		return "", 0, false
	}
	said := ""
	if textField, ok := agProtoFind(inner, 1); ok {
		if s, ok := agProtoString(textField); ok {
			said = s
		}
	}
	var tsMs int64
	if tsField, ok := agProtoFind(inner, 2); ok {
		if ts, ok := cursorStoreTimeMS(tsField.Varint); ok {
			tsMs = ts.UnixMilli()
		}
	}
	return said, tsMs, true
}

func decodeGrokAgentHostToolStep(fields []agProtoField) (string, grokAgentHostCallTiming, bool) {
	toolField, ok := agProtoFind(fields, 2)
	if !ok {
		return "", grokAgentHostCallTiming{}, false
	}
	inner, ok := grokAgentHostNestedFields(toolField)
	if !ok {
		return "", grokAgentHostCallTiming{}, false
	}
	idField, ok := agProtoFind(inner, 57)
	if !ok {
		return "", grokAgentHostCallTiming{}, false
	}
	callID, ok := agProtoString(idField)
	if !ok || strings.TrimSpace(callID) == "" {
		return "", grokAgentHostCallTiming{}, false
	}
	var ct grokAgentHostCallTiming
	if startedField, ok := agProtoFind(inner, 59); ok {
		if ts, ok := cursorStoreTimeMS(startedField.Varint); ok {
			ct.StartedMs = ts.UnixMilli()
		}
	}
	if doneField, ok := agProtoFind(inner, 60); ok {
		if ts, ok := cursorStoreTimeMS(doneField.Varint); ok {
			ct.CompletedMs = ts.UnixMilli()
		}
	}
	return callID, ct, true
}

func decodeGrokAgentHostPromptMs(blob []byte) int64 {
	if len(blob) == 0 {
		return 0
	}
	fields, err := agProtoParse(blob)
	if err != nil {
		return 0
	}
	for _, fieldNum := range []int{25, 26} {
		if f, ok := agProtoFind(fields, fieldNum); ok {
			if ts, ok := cursorStoreTimeMS(f.Varint); ok {
				return ts.UnixMilli()
			}
		}
	}
	return 0
}

func decodeGrokAgentHostTurnPart(blob []byte) (grokAgentHostTurnPart, bool) {
	if len(blob) == 0 {
		return grokAgentHostTurnPart{}, false
	}
	fields, err := agProtoParse(blob)
	if err != nil {
		return grokAgentHostTurnPart{}, false
	}
	agentTurn, ok := agProtoFind(fields, 1)
	if !ok {
		return grokAgentHostTurnPart{}, false
	}
	turnFields, ok := grokAgentHostNestedFields(agentTurn)
	if !ok {
		return grokAgentHostTurnPart{}, false
	}
	var part grokAgentHostTurnPart
	for _, f := range turnFields {
		switch f.Number {
		case 1:
			if f.Wire == pbWireBytes && len(f.Bytes) == 32 && part.promptBlobID == "" {
				part.promptBlobID = hex.EncodeToString(f.Bytes)
			}
		case 2:
			if f.Wire == pbWireBytes && len(f.Bytes) == 32 {
				part.stepBlobIDs = append(part.stepBlobIDs, hex.EncodeToString(f.Bytes))
			}
		case 3:
			if s, ok := agProtoString(f); ok && strings.TrimSpace(s) != "" {
				part.requestID = s
			}
		}
	}
	if part.promptBlobID == "" && len(part.stepBlobIDs) == 0 && part.requestID == "" {
		return grokAgentHostTurnPart{}, false
	}
	return part, true
}

func grokAgentHostNestedFields(f agProtoField) ([]agProtoField, bool) {
	if f.Wire != pbWireBytes {
		return nil, false
	}
	if f.Nested != nil {
		return f.Nested, true
	}
	if len(f.Bytes) == 0 {
		return nil, false
	}
	fields, err := agProtoParse(f.Bytes)
	if err != nil {
		return nil, false
	}
	return fields, true
}

func buildGrokAgentHostMessages(
	ctx context.Context,
	msgIDs []string,
	msgBlobs map[string][]byte,
	timing grokAgentHostTiming,
	fallbackModel string,
	startedAt time.Time,
) ([]ParsedMessage, bool) {
	var (
		ordinal        int
		currentRequest string
		prevTimestamp  = startedAt
	)
	messages := make([]ParsedMessage, 0, len(msgIDs))
	callIndex := make(map[string]struct{ msgIdx, callIdx int })
	consumedTextCounts := make(map[string]int)
	userSegments := make(map[string]int)
	segment := 0
	blobCounts := make(map[string]int)
	blobSourceUUID := func(id string) string {
		blobCounts[id]++
		if blobCounts[id] == 1 {
			return id
		}
		return fmt.Sprintf("%s#%d", id, blobCounts[id])
	}

	clampTime := func(ts time.Time) time.Time {
		if ts.IsZero() {
			return prevTimestamp
		}
		if !prevTimestamp.IsZero() && ts.Before(prevTimestamp) {
			return prevTimestamp
		}
		prevTimestamp = ts
		return ts
	}

	for _, id := range msgIDs {
		blob, ok := msgBlobs[id]
		if !ok || !gjson.ValidBytes(blob) {
			continue
		}
		root := gjson.ParseBytes(blob)
		switch strings.TrimSpace(root.Get("role").Str) {
		case "system":
			continue

		case "user":
			reqID := strings.TrimSpace(root.Get("providerOptions.cursor.requestId").Str)
			var ts time.Time
			if reqID != "" {
				currentRequest = reqID
				ts = grokAgentHostTimeFromMs(timing.Prompts[reqID])
			}
			rawContent := root.Get("content")
			if summary, ok := grokAgentHostCompactionSummary(rawContent); ok {
				segment++
				boundary := grokCompactBoundary(summary, clampTime(ts))
				boundary.Ordinal = ordinal
				boundary.SourceUUID = blobSourceUUID(id)
				messages = append(messages, boundary)
				ordinal++
				continue
			}
			content := grokAgentHostUserContent(rawContent)
			if content == "" {
				continue
			}
			// Grok replays the previous prompt after each summary. A new
			// request with the same text has a different requestId and blob.
			if previous, seen := userSegments[id]; seen && previous < segment {
				continue
			}
			userSegments[id] = segment
			messages = append(messages, ParsedMessage{
				Ordinal:       ordinal,
				Role:          RoleUser,
				Content:       content,
				ContentLength: len(content),
				Timestamp:     clampTime(ts),
				SourceUUID:    blobSourceUUID(id),
			})
			ordinal++

		case "assistant":
			msg, ok := buildGrokAgentHostAssistantMessage(
				ctx, root, timing, consumedTextCounts, currentRequest, fallbackModel, clampTime,
			)
			if !ok {
				continue
			}
			msg.Ordinal = ordinal
			msg.SourceUUID = blobSourceUUID(id)
			msgIdx := len(messages)
			for ci := range msg.ToolCalls {
				if cid := strings.TrimSpace(msg.ToolCalls[ci].ToolUseID); cid != "" {
					callIndex[cid] = struct{ msgIdx, callIdx int }{msgIdx, ci}
				}
			}
			messages = append(messages, msg)
			ordinal++

		case "tool":
			results := buildGrokAgentHostToolResults(root, timing, clampTime)
			for _, tr := range results {
				if ref, exists := callIndex[tr.result.ToolUseID]; exists {
					call := &messages[ref.msgIdx].ToolCalls[ref.callIdx]
					call.ResultEvents = append(call.ResultEvents, ParsedToolResultEvent{
						ToolUseID: tr.result.ToolUseID,
						Source:    "tool_execution",
						Status:    tr.status,
						Content:   tr.result.DecodedContent(),
						Timestamp: tr.timestamp,
					})
				}
				messages = append(messages, ParsedMessage{
					Ordinal:       ordinal,
					Role:          RoleUser,
					ContentLength: tr.result.ContentLength,
					Timestamp:     tr.timestamp,
					ToolResults:   []ParsedToolResult{tr.result},
				})
				ordinal++
			}
		}
	}

	grokDropLoneStartEvents(messages)
	grokAttachSpawnedSubagents(messages)
	return messages, segment > 0
}

func buildGrokAgentHostAssistantMessage(
	ctx context.Context,
	root gjson.Result,
	timing grokAgentHostTiming,
	consumedTextCounts map[string]int,
	currentRequest, fallbackModel string,
	clampTime func(time.Time) time.Time,
) (ParsedMessage, bool) {
	model := strings.TrimSpace(root.Get("providerOptions.cursor.modelName").Str)
	var (
		textParts      []string
		thinkingParts  []string
		calls          []ParsedToolCall
		stepKeys       []string
		earliestStepMs int64
	)
	noteMs := func(ms int64) {
		if ms <= 0 {
			return
		}
		if earliestStepMs == 0 || ms < earliestStepMs {
			earliestStepMs = ms
		}
	}
	nextTextStepKey := func(raw string) string {
		baseKey := currentRequest + "\n" + raw
		occ := consumedTextCounts[baseKey]
		consumedTextCounts[baseKey] = occ + 1
		return fmt.Sprintf("text:%d:%s", occ, raw)
	}

	content := root.Get("content")
	switch {
	case content.Type == gjson.String:
		text := strings.TrimSpace(content.Str)
		if text != "" {
			textParts = append(textParts, text)
			key := nextTextStepKey(content.Str)
			noteMs(timing.Texts[currentRequest+"\n"+key])
			stepKeys = append(stepKeys, key)
		}
	case content.IsArray():
		content.ForEach(func(_, part gjson.Result) bool {
			if model == "" {
				model = strings.TrimSpace(part.Get("providerOptions.cursor.modelName").Str)
			}
			switch part.Get("type").Str {
			case "text":
				raw := part.Get("text").Str
				key := nextTextStepKey(raw)
				if ts := timing.Texts[currentRequest+"\n"+key]; ts > 0 {
					noteMs(ts)
				}
				stepKeys = append(stepKeys, key)
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					textParts = append(textParts, trimmed)
				}
			case "reasoning":
				if trimmed := strings.TrimSpace(part.Get("text").Str); trimmed != "" {
					thinkingParts = append(thinkingParts, trimmed)
				}
			case "tool-call":
				name := strings.TrimSpace(part.Get("toolName").Str)
				callID := strings.TrimSpace(part.Get("toolCallId").Str)
				inputJSON := grokAgentHostToolArgsJSON(part.Get("args"))
				call := ParsedToolCall{
					ToolUseID: callID,
					ToolName:  name,
					Category:  NormalizeToolCategory(name),
					InputJSON: inputJSON,
					SkillName: inferToolSkillName(ctx, name, inputJSON),
				}
				if callID != "" {
					stepKeys = append(stepKeys, "call:"+callID)
					if ct, ok := timing.Calls[callID]; ok && ct.StartedMs > 0 {
						noteMs(ct.StartedMs)
						call.ResultEvents = append(call.ResultEvents, ParsedToolResultEvent{
							ToolUseID: callID,
							Source:    "tool_execution",
							Status:    "started",
							Timestamp: grokAgentHostTimeFromMs(ct.StartedMs),
						})
					}
				}
				calls = append(calls, call)
			}
			return true
		})
	}

	if len(thinkingParts) == 0 {
		for _, key := range stepKeys {
			for _, thought := range timing.Thinking[currentRequest+"\n"+key] {
				if trimmed := strings.TrimSpace(thought.Text); trimmed != "" {
					thinkingParts = append(thinkingParts, trimmed)
				}
				noteMs(thought.StartedMs)
			}
		}
	}

	if model == "" {
		model = fallbackModel
	}
	text := strings.Join(textParts, "\n")
	thinking := strings.Join(thinkingParts, "\n\n")
	if text == "" && thinking == "" && len(calls) == 0 {
		return ParsedMessage{}, false
	}
	msg := grokAssistantMessage(text, thinking, model, calls)
	msg.Timestamp = clampTime(grokAgentHostTimeFromMs(earliestStepMs))
	return msg, true
}

type grokAgentHostParsedToolResult struct {
	result    ParsedToolResult
	status    string
	timestamp time.Time
}

func buildGrokAgentHostToolResults(
	root gjson.Result,
	timing grokAgentHostTiming,
	clampTime func(time.Time) time.Time,
) []grokAgentHostParsedToolResult {
	content := root.Get("content")
	if !content.IsArray() {
		return nil
	}
	var out []grokAgentHostParsedToolResult
	content.ForEach(func(_, part gjson.Result) bool {
		if part.Get("type").Str != "tool-result" {
			return true
		}
		callID := strings.TrimSpace(part.Get("toolCallId").Str)
		if callID == "" {
			return true
		}
		contentText := grokAgentHostToolResultText(part.Get("result"))

		status := "completed"
		if grokAgentHostToolResultFailed(root, part) {
			status = "errored"
		}

		var ts time.Time
		if ct, ok := timing.Calls[callID]; ok {
			if ct.CompletedMs > 0 {
				ts = grokAgentHostTimeFromMs(ct.CompletedMs)
			} else if ct.StartedMs > 0 {
				ts = grokAgentHostTimeFromMs(ct.StartedMs)
			}
		}

		out = append(out, grokAgentHostParsedToolResult{
			result: ParsedToolResult{
				ToolUseID:     callID,
				ContentText:   contentText,
				ContentLength: len(contentText),
			},
			status:    status,
			timestamp: clampTime(ts),
		})
		return true
	})
	return out
}

func grokAgentHostToolResultText(resVal gjson.Result) string {
	if !resVal.Exists() || resVal.Type == gjson.Null {
		return ""
	}
	if decoded := decodeContent(resVal); decoded != "" {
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

func grokAgentHostToolArgsJSON(args gjson.Result) string {
	if !args.Exists() || args.Type == gjson.Null {
		return ""
	}
	if args.Type == gjson.String {
		return args.Str
	}
	return args.Raw
}

func grokAgentHostCompactionSummary(content gjson.Result) (string, bool) {
	check := func(text string) (string, bool) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(text), grokAgentHostCompactionPrefix); ok {
			return strings.TrimSpace(rest), true
		}
		return "", false
	}
	if content.Type == gjson.String {
		return check(content.Str)
	}
	if content.IsArray() {
		var found string
		var ok bool
		content.ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").Str == "text" {
				if summary, matched := check(part.Get("text").Str); matched {
					found = summary
					ok = true
					return false
				}
			}
			return true
		})
		return found, ok
	}
	return "", false
}

func grokAgentHostUserContent(content gjson.Result) string {
	switch {
	case content.Type == gjson.String:
		q, _ := grokAgentHostUserQuery(content.Str)
		return q
	case content.IsArray():
		var queries []string
		content.ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").Str == "text" {
				if q, ok := grokAgentHostUserQuery(part.Get("text").Str); ok && q != "" {
					queries = append(queries, q)
				}
			}
			return true
		})
		return strings.Join(queries, "\n")
	default:
		return ""
	}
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

func grokAgentHostTimeFromMs(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}
