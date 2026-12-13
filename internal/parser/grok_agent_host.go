package parser

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

const (
	grokAgentHostBlobPrefix        = "agentKv:blob:"
	grokAgentHostEmptyBlobHex      = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	grokAgentHostCompactionPrefix  = "[Previous conversation summary]:"
	grokAgentHostSQLiteChunkSize   = 500
	grokAgentHostRootMessagesField = 1
	grokAgentHostRootTurnsField    = 8
	grokAgentHostRootWorkspaceFld  = 9
	grokAgentHostRootStartedMSFld  = 26
)

type grokAgentHostMeta struct {
	SessionID           string   `json:"sessionId"`
	Origin              string   `json:"origin"`
	CreatedAtMs         int64    `json:"createdAtMs"`
	UpdatedAtMs         int64    `json:"updatedAtMs"`
	Title               string   `json:"title"`
	IsArchived          bool     `json:"isArchived"`
	WorkspacePaths      []string `json:"workspacePaths"`
	LatestRootBlobIDHex string   `json:"latestRootBlobIdHex"`
}

type grokAgentHostUsageMeta struct {
	UpdatedAt      time.Time
	EarliestTurnAt time.Time
	LatestTurnAt   time.Time
	PrimaryModelID string
	TurnCount      int
}

type grokAgentHostSQLiteData struct {
	Messages      []ParsedMessage
	Title         string
	ModelID       string
	WorkspacePath string
	StartedAtMs   int64
	HasRoot       bool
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
	ctx context.Context, metaPath, machine string,
) (ParseResult, error) {
	info, err := os.Stat(metaPath)
	if err != nil {
		return ParseResult{}, fmt.Errorf("stat %s: %w", metaPath, err)
	}
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return ParseResult{}, fmt.Errorf("read %s: %w", metaPath, err)
	}
	if !gjson.ValidBytes(data) {
		return ParseResult{}, fmt.Errorf("decode %s: invalid json", metaPath)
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

	fallbackModel := firstNonEmptyJSONLString(
		readGrokAgentHostTextFile(filepath.Join(sessionDir, "grok-session-model")),
		usageMeta.PrimaryModelID,
	)

	sqliteData, err := parseGrokAgentHostSQLite(
		ctx,
		filepath.Join(sessionDir, "session.sqlite"),
		strings.TrimSpace(meta.LatestRootBlobIDHex),
		fallbackModel,
		startedAt,
	)
	if err != nil {
		return ParseResult{}, err
	}

	if startedAt.IsZero() {
		startedAt = grokAgentHostTimeFromMs(sqliteData.StartedAtMs)
	}
	if startedAt.IsZero() {
		for _, msg := range sqliteData.Messages {
			if !msg.Timestamp.IsZero() {
				startedAt = msg.Timestamp
				break
			}
		}
	}
	if startedAt.IsZero() {
		startedAt = usageMeta.EarliestTurnAt
	}
	if startedAt.IsZero() {
		startedAt = usageMeta.UpdatedAt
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
	for _, msg := range sqliteData.Messages {
		if msg.Timestamp.After(endedAt) {
			endedAt = msg.Timestamp
		}
	}

	cwd := grokAgentHostWorkspace(meta.WorkspacePaths, sqliteData.WorkspacePath)
	project := ""
	if cwd != "" {
		project = ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
		if project == "" {
			project = GetProjectName(cwd)
		}
	}

	sessionName := firstNonEmptyJSONLString(
		strings.TrimSpace(meta.Title),
		strings.TrimSpace(sqliteData.Title),
	)

	messages := sqliteData.Messages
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
	replacesStored := false

	if len(messages) > 0 {
		replacesStored = true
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
		UpdatedAt:      grokParseTime(root.Get("updatedAt").Str),
		PrimaryModelID: strings.TrimSpace(root.Get("session.primaryModelId").Str),
		TurnCount:      int(root.Get("session.turnCount").Int()),
	}

	fallbackTime := timeString(meta.UpdatedAt, endedAt)
	if fallbackTime == "" {
		fallbackTime = timeString(startedAt, time.Time{})
	}

	var events []ParsedUsageEvent
	eventIndex := map[string]int{}
	emit := func(ev ParsedUsageEvent) {
		if i, ok := eventIndex[ev.DedupKey]; ok {
			events[i] = ev
			return
		}
		eventIndex[ev.DedupKey] = len(events)
		events = append(events, ev)
	}

	turns := root.Get("turns")
	if !turns.IsArray() {
		return nil, meta, nil
	}

	turnIdx := 0
	var parseErr error
	turns.ForEach(func(_, turn gjson.Result) bool {
		turnIdx++
		if !turn.IsObject() {
			return true
		}
		if ts := grokParseTime(turn.Get("endedAt").Str); !ts.IsZero() {
			if meta.EarliestTurnAt.IsZero() || ts.Before(meta.EarliestTurnAt) {
				meta.EarliestTurnAt = ts
			}
			if ts.After(meta.LatestTurnAt) {
				meta.LatestTurnAt = ts
			}
		}

		modelUsage := turn.Get("modelUsage")
		if !modelUsage.IsObject() {
			return true
		}

		// Collect and sort model keys for deterministic event ordering.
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

		turnKey := strings.TrimSpace(turn.Get("turnId").Str)
		if turnKey == "" {
			if num := int(turn.Get("turnNumber").Int()); num > 0 {
				turnKey = fmt.Sprintf("turn-%d", num)
			} else {
				turnKey = fmt.Sprintf("turn-idx-%d", turnIdx)
			}
		}

		occurredAt := timeString(grokParseTime(turn.Get("endedAt").Str), time.Time{})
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
			emit(ev)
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
	input := int(usage.Get("inputTokens").Int())
	cachedRead := int(usage.Get("cachedReadTokens").Int())
	cacheCreation := int(usage.Get("cacheCreationTokens").Int())
	cost, err := grokUsageCost(usage)
	if err != nil {
		return ParsedUsageEvent{}, err
	}
	return ParsedUsageEvent{
		SessionID:                sessionID,
		Source:                   "session",
		Model:                    model,
		InputTokens:              max(input-cachedRead-cacheCreation, 0),
		OutputTokens:             int(usage.Get("outputTokens").Int()),
		CacheCreationInputTokens: cacheCreation,
		CacheReadInputTokens:     cachedRead,
		ReasoningTokens:          int(usage.Get("reasoningTokens").Int()),
		Cost:                     cost,
		OccurredAt:               occurredAt,
		DedupKey:                 "session:" + sessionID + ":" + turnKey + ":" + model,
	}, nil
}

func parseGrokAgentHostSQLite(
	ctx context.Context,
	sqlitePath, metaRootHex, fallbackModel string,
	metaStartedAt time.Time,
) (grokAgentHostSQLiteData, error) {
	if _, err := os.Stat(sqlitePath); errors.Is(err, os.ErrNotExist) {
		return grokAgentHostSQLiteData{}, nil
	} else if err != nil {
		return grokAgentHostSQLiteData{}, fmt.Errorf("stat %s: %w", sqlitePath, err)
	}

	conn, err := openSQLiteReadOnly(sqlitePath, sqliteReadOptions{busyTimeoutMS: 3000})
	if err != nil {
		return grokAgentHostSQLiteData{}, fmt.Errorf("open %s: %w", sqlitePath, err)
	}
	defer conn.Close()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return grokAgentHostSQLiteData{}, fmt.Errorf("begin snapshot %s: %w", sqlitePath, err)
	}
	defer func() { _ = tx.Rollback() }()

	var tables int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema
		WHERE type = 'table' AND name IN ('cursorDiskKV', 'ItemTable')`).Scan(&tables); err != nil {
		return grokAgentHostSQLiteData{}, fmt.Errorf("inspect schema %s: %w", sqlitePath, err)
	}
	if tables < 2 {
		return grokAgentHostSQLiteData{}, nil
	}

	manifest, err := readGrokAgentHostItemJSON(ctx, tx, "agentHost:sessionManifest")
	if err != nil {
		return grokAgentHostSQLiteData{}, fmt.Errorf("read sessionManifest from %s: %w", sqlitePath, err)
	}
	listing, err := readGrokAgentHostItemJSON(ctx, tx, "agentHost:listingProjection")
	if err != nil {
		return grokAgentHostSQLiteData{}, fmt.Errorf("read listingProjection from %s: %w", sqlitePath, err)
	}
	turnModel, err := readGrokAgentHostItemJSON(ctx, tx, "agentHost:turnModel")
	if err != nil {
		return grokAgentHostSQLiteData{}, fmt.Errorf("read turnModel from %s: %w", sqlitePath, err)
	}

	out := grokAgentHostSQLiteData{
		Title:       strings.TrimSpace(listing.Get("title").Str),
		ModelID:     firstNonEmptyJSONLString(strings.TrimSpace(turnModel.Get("modelId").Str), fallbackModel),
		StartedAtMs: manifest.Get("createdAtMs").Int(),
	}

	rootHex := firstNonEmptyJSONLString(
		strings.TrimSpace(manifest.Get("latestRootBlobIdHex").Str),
		metaRootHex,
	)
	if !isGrokAgentHostHexBlobID(rootHex) || strings.EqualFold(rootHex, grokAgentHostEmptyBlobHex) {
		return out, nil
	}
	rootHex = strings.ToLower(rootHex)

	rootBlobs, err := readGrokAgentHostBlobs(ctx, tx, []string{rootHex})
	if err != nil {
		return grokAgentHostSQLiteData{}, fmt.Errorf("read root blob %s from %s: %w", rootHex, sqlitePath, err)
	}
	rootBlob, ok := rootBlobs[rootHex]
	if !ok || len(rootBlob) == 0 {
		return out, nil
	}
	out.HasRoot = true

	rootFields, err := agProtoParse(rootBlob)
	if err != nil {
		return out, nil
	}

	var msgIDs []string
	var turnIDs []string
	for _, f := range rootFields {
		switch f.Number {
		case grokAgentHostRootMessagesField:
			if f.Wire == pbWireBytes && len(f.Bytes) == 32 {
				msgIDs = append(msgIDs, hex.EncodeToString(f.Bytes))
			}
		case grokAgentHostRootTurnsField:
			if f.Wire == pbWireBytes && len(f.Bytes) == 32 {
				turnIDs = append(turnIDs, hex.EncodeToString(f.Bytes))
			}
		case grokAgentHostRootWorkspaceFld:
			if uri, ok := agProtoString(f); ok {
				if p, ok := grokAgentHostFileURIPath(uri); ok {
					out.WorkspacePath = p
				}
			}
		case grokAgentHostRootStartedMSFld:
			if f.Wire == pbWireVarint && f.Varint > 0 && out.StartedAtMs == 0 {
				if ts, ok := cursorStoreTimeMS(f.Varint); ok {
					out.StartedAtMs = ts.UnixMilli()
				}
			}
		}
	}

	if len(msgIDs) == 0 {
		return out, nil
	}

	timing, err := loadGrokAgentHostTiming(ctx, tx, turnIDs)
	if err != nil {
		return grokAgentHostSQLiteData{}, fmt.Errorf("read turn timings from %s: %w", sqlitePath, err)
	}

	msgBlobs, err := readGrokAgentHostBlobs(ctx, tx, msgIDs)
	if err != nil {
		return grokAgentHostSQLiteData{}, fmt.Errorf("read message blobs from %s: %w", sqlitePath, err)
	}

	startedAt := metaStartedAt
	if startedAt.IsZero() {
		startedAt = grokAgentHostTimeFromMs(out.StartedAtMs)
	}

	out.Messages = buildGrokAgentHostMessages(
		ctx, msgIDs, msgBlobs, timing, out.ModelID, startedAt,
	)
	return out, nil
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
		id = strings.ToLower(strings.TrimSpace(id))
		if !isGrokAgentHostHexBlobID(id) {
			continue
		}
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
		id := strings.TrimPrefix(key, grokAgentHostBlobPrefix)
		out[id] = slices.Clone(val)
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
		blob, ok := turnBlobs[turnID]
		if !ok || len(blob) == 0 {
			continue
		}
		part, ok := decodeGrokAgentHostTurnPart(blob)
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
			if promptData, ok := innerBlobs[part.promptBlobID]; ok {
				if fields, err := agProtoParse(promptData); err == nil {
					if ts := grokAgentHostPromptMs(fields); ts > 0 {
						timing.Prompts[part.requestID] = ts
					}
				}
			}
		}

		var pending []grokAgentHostStepThought
		for _, stepID := range part.stepBlobIDs {
			stepData, ok := innerBlobs[stepID]
			if !ok {
				continue
			}
			stepFields, err := agProtoParse(stepData)
			if err != nil {
				continue
			}

			if thoughtField, ok := agProtoFind(stepFields, 3); ok {
				inner, ok := grokAgentHostNestedFields(thoughtField)
				if !ok {
					continue
				}
				if textField, ok := agProtoFind(inner, 1); ok {
					if said, ok := agProtoString(textField); ok && strings.TrimSpace(said) != "" {
						var startedMs int64
						if tsField, ok := agProtoFind(inner, 3); ok {
							if ts, ok := cursorStoreTimeMS(tsField.Varint); ok {
								startedMs = ts.UnixMilli()
							}
						}
						pending = append(pending, grokAgentHostStepThought{
							Text:      said,
							StartedMs: startedMs,
						})
					}
				}
				continue
			}

			stepKey := ""
			if assistField, ok := agProtoFind(stepFields, 1); ok {
				inner, ok := grokAgentHostNestedFields(assistField)
				if !ok {
					continue
				}
				said := ""
				if textField, ok := agProtoFind(inner, 1); ok {
					if s, ok := agProtoString(textField); ok {
						said = s
					}
				}
				baseKey := part.requestID + "\n" + said
				occ := textCounts[baseKey]
				textCounts[baseKey] = occ + 1
				stepKey = fmt.Sprintf("text:%d:%s", occ, said)
				if tsField, ok := agProtoFind(inner, 2); ok {
					if ts, ok := cursorStoreTimeMS(tsField.Varint); ok {
						timing.Texts[part.requestID+"\n"+stepKey] = ts.UnixMilli()
					}
				}
			} else if toolField, ok := agProtoFind(stepFields, 2); ok {
				inner, ok := grokAgentHostNestedFields(toolField)
				if !ok {
					continue
				}
				idField, ok := agProtoFind(inner, 57)
				if !ok {
					continue
				}
				callID, ok := agProtoString(idField)
				if !ok || strings.TrimSpace(callID) == "" {
					continue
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
				timing.Calls[callID] = ct
				stepKey = "call:" + callID
			}

			if stepKey != "" && len(pending) > 0 {
				scoped := part.requestID + "\n" + stepKey
				timing.Thinking[scoped] = append(timing.Thinking[scoped], pending...)
				pending = nil
			}
		}
	}

	return timing, nil
}

func decodeGrokAgentHostTurnPart(blob []byte) (grokAgentHostTurnPart, bool) {
	fields, err := agProtoParse(blob)
	if err != nil {
		return grokAgentHostTurnPart{}, false
	}
	turnFields := fields
	if agentTurn, ok := agProtoFind(fields, 1); ok {
		if inner, ok := grokAgentHostNestedFields(agentTurn); ok {
			turnFields = inner
		}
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

func grokAgentHostPromptMs(fields []agProtoField) int64 {
	for _, fieldNum := range []int{25, 26} {
		if f, ok := agProtoFind(fields, fieldNum); ok {
			if ts, ok := cursorStoreTimeMS(f.Varint); ok {
				return ts.UnixMilli()
			}
		}
	}
	return 0
}

func buildGrokAgentHostMessages(
	ctx context.Context,
	msgIDs []string,
	msgBlobs map[string][]byte,
	timing grokAgentHostTiming,
	fallbackModel string,
	startedAt time.Time,
) []ParsedMessage {
	var (
		ordinal        int
		currentRequest string
		prevTimestamp  = startedAt
	)
	messages := make([]ParsedMessage, 0, len(msgIDs))
	callIndex := make(map[string]struct{ msgIdx, callIdx int })
	consumedTextCounts := make(map[string]int)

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
		role := strings.TrimSpace(root.Get("role").Str)
		switch role {
		case "system":
			continue

		case "user":
			if reqID := strings.TrimSpace(root.Get("providerOptions.cursor.requestId").Str); reqID != "" {
				currentRequest = reqID
			}
			var ts time.Time
			if reqID := strings.TrimSpace(root.Get("providerOptions.cursor.requestId").Str); reqID != "" {
				ts = grokAgentHostTimeFromMs(timing.Prompts[reqID])
			}
			if summary, ok := grokAgentHostCompactionSummary(root.Get("content")); ok {
				boundary := grokCompactBoundary(summary, clampTime(ts))
				boundary.Ordinal = ordinal
				messages = append(messages, boundary)
				ordinal++
				continue
			}
			content := grokAgentHostUserContent(root.Get("content"))
			if content == "" {
				continue
			}
			messages = append(messages, ParsedMessage{
				Ordinal:       ordinal,
				Role:          RoleUser,
				Content:       content,
				ContentLength: len(content),
				Timestamp:     clampTime(ts),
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
				if ref, exists := callIndex[tr.result.ToolUseID]; exists &&
					ref.msgIdx < len(messages) &&
					ref.callIdx < len(messages[ref.msgIdx].ToolCalls) {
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
	return messages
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
				if name == "" {
					return true
				}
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
		resVal := part.Get("result")
		if !resVal.Exists() || resVal.Type == gjson.Null {
			resVal = part.Get("experimental_content")
		}
		contentText := grokAgentHostToolResultText(resVal)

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
		return grokAgentHostNormalizeUserText(content.Str)
	case content.IsArray():
		var queries []string
		var fallback []string
		content.ForEach(func(_, part gjson.Result) bool {
			if part.Get("type").Str != "text" {
				return true
			}
			raw := part.Get("text").Str
			if strings.Contains(raw, "<user_query>") {
				if q := extractUserQuery(strings.Split(strings.TrimSpace(raw), "\n")); q != "" {
					queries = append(queries, q)
				}
				return true
			}
			if cleaned := grokAgentHostNormalizeUserText(raw); cleaned != "" {
				fallback = append(fallback, cleaned)
			}
			return true
		})
		if len(queries) > 0 {
			return strings.Join(queries, "\n")
		}
		return strings.Join(fallback, "\n")
	default:
		return ""
	}
}

func grokAgentHostNormalizeUserText(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if strings.Contains(text, "<user_query>") {
		return extractUserQuery(strings.Split(text, "\n"))
	}
	for _, tag := range []string{
		"user_info",
		"git_status",
		"system-reminder",
		"system_reminder",
		"agent_skills",
		"manually_attached_skills",
		"mcp_servers",
	} {
		text = grokStripXMLTagBlock(text, tag)
	}
	return strings.TrimSpace(text)
}

func grokAgentHostWorkspace(paths []string, fallback string) string {
	for _, p := range paths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			return trimmed
		}
	}
	return strings.TrimSpace(fallback)
}

func grokAgentHostFileURIPath(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "file" {
		return "", false
	}
	// url.Parse already percent-decodes u.Path; unescaping again would corrupt
	// literal '%' characters such as %2520 or 100%25done.
	p := u.Path
	if strings.TrimSpace(p) == "" {
		return "", false
	}
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.FromSlash(p), true
}

func grokAgentHostTimeFromMs(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

func readGrokAgentHostTextFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func isGrokAgentHostHexBlobID(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}
