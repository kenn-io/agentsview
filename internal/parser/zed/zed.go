package zed

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/klauspost/compress/zstd"
	_ "github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/jsonutil"
	"go.kenn.io/agentsview/internal/parser"
)

const (
	zedIDPrefix         = "zed:"
	ZedThreadsDBRelPath = "threads/threads.db"
	zedThreadsDBRelPath = ZedThreadsDBRelPath
)

// ZedSQLiteSessionExists reports whether a top-level Zed thread row
// with the given ID exists in threads.db.
func ZedSQLiteSessionExists(ctx context.Context, dbPath, sessionID string) bool {
	if dbPath == "" || sessionID == "" {
		return false
	}
	if !parser.IsRegularFile(dbPath) {
		return false
	}
	db, err := openZedDB(dbPath)
	if err != nil {
		return false
	}
	defer db.Close()
	shape, err := inspectZedSchema(ctx, db)
	if err != nil {
		return false
	}
	var found int
	err = db.QueryRowContext(ctx, fmt.Sprintf(`SELECT 1 FROM threads WHERE id = ? %s LIMIT 1`, shape.parentFilter()), sessionID).Scan(&found)
	return err == nil
}

// ZedSQLiteSourceMtimeContext resolves the per-thread updated_at timestamp
// for a virtual Zed SQLite source path.
func ZedSQLiteSourceMtimeContext(ctx context.Context, path string) (int64, error) {
	dbPath, sessionID, ok := parseZedVirtualPath(path)
	if !ok {
		return 0, fmt.Errorf("not a zed sqlite virtual path: %s", path)
	}
	db, err := openZedDB(dbPath)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	shape, err := inspectZedSchema(ctx, db)
	if err != nil {
		return 0, err
	}
	var updatedAt string
	err = db.QueryRowContext(ctx, fmt.Sprintf(`SELECT COALESCE(updated_at, '') FROM threads WHERE id = ? %s LIMIT 1`, shape.parentFilter()), sessionID).Scan(&updatedAt)
	if err != nil {
		return 0, fmt.Errorf("loading zed thread mtime %s: %w", sessionID, err)
	}
	return parser.ParseTimestamp(updatedAt).UnixNano(), nil
}

// ZedThreadMeta holds lightweight per-thread metadata used by the sync
// engine for per-session skip detection without loading the data payload.
type ZedThreadMeta struct {
	RawID       string
	VirtualPath string
	FileMtime   int64
}

// ListZedThreadMetas queries thread IDs and updated_at timestamps using an
// already-open connection. Used by the Zed provider to check per-session
// mtimes before deciding whether to parse, sharing the same connection as the
// subsequent parseZedThreadFromDB loop to avoid a second DB open.
func ListZedThreadMetas(conn *sql.DB, dbPath string) ([]ZedThreadMeta, error) {
	var metas []ZedThreadMeta
	err := ForEachZedThreadMeta(context.Background(), conn, dbPath, func(meta ZedThreadMeta) error {
		metas = append(metas, meta)
		return nil
	})
	return metas, err
}

func ForEachZedThreadMeta(
	ctx context.Context, conn *sql.DB, dbPath string,
	yield func(ZedThreadMeta) error,
) error {
	shape, err := inspectZedSchema(ctx, conn)
	if err != nil {
		return wrapZedListingError(err)
	}
	return forEachZedThreadMeta(ctx, conn, dbPath, shape, yield)
}

type zedSchema struct {
	hasParent, hasFolderPaths, hasCreatedAt bool
}

const (
	zedListingError = "listing zed thread metas"
	zedLoadingError = "loading zed thread"
)

func wrapZedListingError(err error) error {
	return fmt.Errorf("%s: %w", zedListingError, err)
}

func wrapZedLoadingError(rawID string, err error) error {
	return fmt.Errorf("%s %s: %w", zedLoadingError, rawID, err)
}

func inspectZedSchema(ctx context.Context, conn *sql.DB) (zedSchema, error) {
	var shape zedSchema
	var table int
	if err := conn.QueryRowContext(ctx, `SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'threads'`).Scan(&table); err != nil {
		if err == sql.ErrNoRows {
			return shape, errors.New("missing Zed threads table")
		}
		return shape, fmt.Errorf("inspecting Zed threads table: %w", err)
	}
	required := map[string]bool{"id": false, "summary": false, "updated_at": false, "data_type": false, "data": false}
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(threads)`)
	if err != nil {
		return shape, fmt.Errorf("inspecting Zed threads schema: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			return shape, fmt.Errorf("scanning Zed threads schema: %w", err)
		}
		switch name {
		case "parent_id":
			shape.hasParent = true
		case "folder_paths":
			shape.hasFolderPaths = true
		case "created_at":
			shape.hasCreatedAt = true
		}
		if _, ok := required[name]; ok {
			required[name] = true
		}
	}
	if err := rows.Err(); err != nil {
		return shape, fmt.Errorf("reading Zed threads schema: %w", err)
	}
	for name, present := range required {
		if !present {
			return shape, fmt.Errorf("missing required Zed threads column %s", name)
		}
	}
	return shape, nil
}

func (s zedSchema) parentFilter() string {
	if s.hasParent {
		return ` AND COALESCE(parent_id, '') = ''`
	}
	return ""
}

func (s zedSchema) parentExpr() string {
	if s.hasParent {
		return `COALESCE(parent_id, '')`
	}
	return `''`
}

func (s zedSchema) folderExpr() string {
	if s.hasFolderPaths {
		return `COALESCE(folder_paths, '')`
	}
	return `''`
}

func (s zedSchema) createdExpr() string {
	if s.hasCreatedAt {
		return `COALESCE(created_at, '')`
	}
	return `''`
}

func forEachZedThreadMeta(ctx context.Context, conn *sql.DB, dbPath string, shape zedSchema, yield func(ZedThreadMeta) error) error {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`SELECT id, COALESCE(updated_at, '') FROM threads WHERE 1=1%s ORDER BY updated_at, id`, shape.parentFilter()))
	if err != nil {
		return wrapZedListingError(err)
	}
	defer rows.Close()

	for rows.Next() {
		var id, updatedAt string
		if err := rows.Scan(&id, &updatedAt); err != nil {
			return fmt.Errorf("scanning zed thread meta: %w", err)
		}
		if !parser.IsValidSessionID(id) {
			continue
		}
		parser.ObserveStreamingDiscoveryBuffer(ctx, 1)
		if err := yield(ZedThreadMeta{
			RawID:       id,
			VirtualPath: ZedSQLiteVirtualPath(dbPath, id),
			FileMtime:   parser.ParseTimestamp(updatedAt).UnixNano(),
		}); err != nil {
			return err
		}
	}
	return rows.Err()
}

// parseZedThreadFromDB queries and parses one thread using an already-open
// connection. Callers that parse multiple threads should open the DB once and
// call this in a loop to avoid repeated open/close overhead.
func parseZedThreadFromDB(
	conn *sql.DB, dbPath, rawID, machine string, dbInfo os.FileInfo,
) (*parser.ParseResult, error) {
	shape, err := inspectZedSchema(context.Background(), conn)
	if err != nil {
		return nil, wrapZedLoadingError(rawID, err)
	}
	return parseZedThreadFromDBWithSchema(context.Background(), conn, dbPath, rawID, machine, dbInfo, shape)
}

func parseZedThreadFromDBWithSchema(
	ctx context.Context, conn *sql.DB, dbPath, rawID, machine string, dbInfo os.FileInfo, shape zedSchema,
) (*parser.ParseResult, error) {
	var row zedThreadRow
	row.id = rawID
	err := conn.QueryRowContext(ctx, fmt.Sprintf(
		`SELECT COALESCE(summary, ''), COALESCE(updated_at, ''), COALESCE(data_type, ''), data, %s, %s, %s FROM threads WHERE id = ?%s`,
		shape.parentExpr(), shape.folderExpr(), shape.createdExpr(), shape.parentFilter()),
		rawID,
	).Scan(
		&row.summary, &row.updatedAt, &row.dataType, &row.data,
		&row.parentID, &row.folderPaths, &row.createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, wrapZedLoadingError(rawID, err)
	}
	result, ok, err := buildZedParseResult(ctx, row, dbPath, dbInfo, machine)
	if err != nil {
		return nil, wrapZedLoadingError(rawID, err)
	}
	if !ok {
		return nil, nil
	}
	return &result, nil
}

// OpenZedDB opens the Zed threads.db file read-only.
// Callers are responsible for calling Close on the returned *sql.DB.
func OpenZedDB(dbPath string) (*sql.DB, error) {
	return openZedDB(dbPath)
}

func openZedDB(dbPath string) (*sql.DB, error) {
	db, err := parser.OpenSQLite(dbPath, parser.SqliteReadOptions{BusyTimeoutMS: 3000})
	if err != nil {
		return nil, fmt.Errorf("opening zed db %s: %w", dbPath, err)
	}
	return db, nil
}

type zedThreadRow struct {
	id          string
	summary     string
	updatedAt   string
	dataType    string
	data        []byte
	parentID    string
	folderPaths string
	createdAt   string
}

func buildZedParseResult(
	ctx context.Context,
	row zedThreadRow,
	dbPath string,
	info os.FileInfo,
	machine string,
) (parser.ParseResult, bool, error) {
	if !parser.IsValidSessionID(row.id) {
		return parser.ParseResult{}, false, nil
	}
	payload, ok := decodeZedThreadPayload(row.dataType, row.data)
	if !ok {
		return parser.ParseResult{}, false, nil
	}

	if err := validateZedToolIDs(payload); err != nil {
		if errors.Is(err, jsonutil.ErrInvalidStrictString) {
			return parser.ParseResult{}, false, err
		}
		return parser.ParseResult{}, false, nil
	}

	doc, ok := unmarshalZedThreadDoc(payload)
	if !ok {
		return parser.ParseResult{}, false, nil
	}

	meta := extractZedDocMeta(doc)
	messages := parseZedMessagesFromDoc(doc)
	for i := range messages {
		messages[i].Ordinal = i
		if messages[i].Role == parser.RoleAssistant && meta.model != "" {
			messages[i].Model = meta.model
		}
	}

	startedAt := parser.ParseTimestamp(row.createdAt)
	endedAt := parser.ParseTimestamp(row.updatedAt)
	if startedAt.IsZero() {
		startedAt = endedAt
	} else if endedAt.IsZero() {
		endedAt = startedAt
	}

	project := zedProjectFromFolderPaths(ctx, row.folderPaths)
	var firstMessage string
	var userCount int
	for _, msg := range messages {
		if msg.Role == parser.RoleUser {
			userCount++
			if firstMessage == "" && strings.TrimSpace(msg.Content) != "" {
				firstMessage = parser.Truncate(
					strings.ReplaceAll(msg.Content, "\n", " "), 300,
				)
			}
		}
	}
	if firstMessage == "" {
		firstMessage = parser.Truncate(row.summary, 300)
	}

	sessionID := zedIDPrefix + row.id
	sess := parser.ParsedSession{
		ID:                   sessionID,
		Project:              project,
		Machine:              machine,
		Agent:                parser.AgentZed,
		ParentSessionID:      zedParentSessionID(row.parentID),
		RelationshipType:     zedRelationshipType(row.parentID),
		Cwd:                  zedFirstFolderPath(row.folderPaths),
		FirstMessage:         firstMessage,
		SessionName:          row.summary,
		StartedAt:            startedAt,
		EndedAt:              endedAt,
		MessageCount:         len(messages),
		UserMessageCount:     userCount,
		TotalOutputTokens:    meta.totalOutputTokens,
		PeakContextTokens:    meta.peakContextTokens,
		HasTotalOutputTokens: meta.hasTokenUsage,
		HasPeakContextTokens: meta.hasTokenUsage,
		File: parser.FileInfo{
			Path:  ZedSQLiteVirtualPath(dbPath, row.id),
			Size:  info.Size(),
			Mtime: endedAt.UnixNano(),
		},
	}
	var usageEvents []parser.ParsedUsageEvent
	if meta.hasTokenUsage && meta.model != "" {
		usageEvents = []parser.ParsedUsageEvent{{
			SessionID:    sessionID,
			Source:       "session",
			Model:        meta.model,
			InputTokens:  meta.totalInputTokens,
			OutputTokens: meta.totalOutputTokens,
			OccurredAt:   parser.TimeString(endedAt, startedAt),
			DedupKey:     "session:" + sessionID,
		}}
	}
	return parser.ParseResult{Session: sess, Messages: messages, UsageEvents: usageEvents}, true, nil
}

func decodeZedThreadPayload(dataType string, data []byte) ([]byte, bool) {
	payload, err := decodeZedThreadData(dataType, data)
	if err != nil {
		return nil, false
	}
	return payload, true
}

func unmarshalZedThreadDoc(payload []byte) (map[string]any, bool) {
	var doc map[string]any
	if err := jsonutil.Unmarshal(payload, &doc); err != nil {
		return nil, false
	}
	return doc, true
}

func decodeZedThreadData(dataType string, data []byte) ([]byte, error) {
	switch strings.ToLower(dataType) {
	case "json", "":
		return data, nil
	case "zstd":
		decoder, err := zstd.NewReader(nil)
		if err != nil {
			return nil, err
		}
		defer decoder.Close()
		return decoder.DecodeAll(data, nil)
	default:
		return nil, fmt.Errorf("unsupported data_type %q", dataType)
	}
}

func parseZedMessagesFromDoc(doc map[string]any) []parser.ParsedMessage {
	items, ok := doc["messages"].([]any)
	if !ok {
		return nil
	}

	var messages []parser.ParsedMessage
	for _, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if user, ok := obj["User"]; ok {
			rawContent := zedMessageContent(user)
			content := strings.TrimSpace(zedUserText(rawContent))
			// Drop only when there is truly no content at all.
			// Messages with structured blocks (attachments, images) but
			// no display text are kept with empty content so conversation
			// continuity is preserved.
			if content == "" && !zedHasContent(rawContent) {
				continue
			}
			messages = append(messages, parser.ParsedMessage{
				Role:          parser.RoleUser,
				Content:       content,
				ContentLength: len(content),
			})
			continue
		}
		if agent, ok := obj["Agent"]; ok {
			content := strings.TrimSpace(zedExtractText(zedMessageContent(agent)))
			thinking := strings.TrimSpace(zedExtractThinking(agent))
			toolCalls := zedExtractToolCalls(agent)
			toolResults := zedExtractToolResults(agent)
			if content == "" && thinking == "" &&
				len(toolCalls) == 0 && len(toolResults) == 0 {
				continue
			}
			messages = append(messages, parser.ParsedMessage{
				Role:          parser.RoleAssistant,
				Content:       content,
				ThinkingText:  thinking,
				HasThinking:   thinking != "",
				HasToolUse:    len(toolCalls) > 0,
				ContentLength: len(content),
				ToolCalls:     toolCalls,
				ToolResults:   toolResults,
			})
		}
	}
	return messages
}

// zedHasContent reports whether v contains any non-empty content structure.
// Used to distinguish "no content" (drop) from "content without Text blocks" (keep).
func zedHasContent(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

func zedMessageContent(v any) any {
	obj, ok := v.(map[string]any)
	if !ok {
		return v
	}
	if content, ok := obj["content"]; ok && content != nil {
		return content
	}
	return v
}

type zedIDWalkMode uint8

const (
	zedIDWalkNormal zedIDWalkMode = iota
	zedIDWalkToolUse
	zedIDWalkStrictKeys
)

// validateZedToolIDs rejects raw invalid UTF-8 bytes or lone UTF-16 surrogates
// in ToolUse.id values and ID-keyed maps (tool_results, request_token_usage)
// before tolerant decoding maps distinct damaged identifiers to U+FFFD and
// misattributes tool results or drops token usage records.
func validateZedToolIDs(payload []byte) error {
	dec := jsonutil.NewDecoder(
		bytes.NewReader(payload),
		jsontext.AllowDuplicateNames(true),
	)
	return walkZedToolIDs(dec, zedIDWalkNormal)
}

func walkZedToolIDs(dec *jsontext.Decoder, mode zedIDWalkMode) error {
	switch dec.PeekKind() {
	case '{':
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		seen := make(map[string]struct{})
		for dec.PeekKind() != '}' {
			rawKey, err := dec.ReadValue()
			if err != nil {
				return err
			}
			preserved, ok := jsonutil.UnescapeJSONStringPreservingInvalid(rawKey)
			if !ok {
				return errors.New("invalid zed object key")
			}
			if _, dup := seen[preserved]; dup {
				return fmt.Errorf("duplicate zed object key %q", preserved)
			}
			seen[preserved] = struct{}{}
			if mode == zedIDWalkStrictKeys && !rawKey.IsValid() {
				return jsonutil.ErrInvalidStrictString
			}
			var key string
			if err := jsonutil.Unmarshal(rawKey, &key); err != nil {
				return err
			}
			switch {
			case mode == zedIDWalkToolUse && key == "id" && dec.PeekKind() == '"':
				rawVal, err := dec.ReadValue()
				if err != nil {
					return err
				}
				if !rawVal.IsValid() {
					return jsonutil.ErrInvalidStrictString
				}
			case key == "ToolUse" && dec.PeekKind() == '{':
				if err := walkZedToolIDs(dec, zedIDWalkToolUse); err != nil {
					return err
				}
			case (key == "tool_results" || key == "request_token_usage") && dec.PeekKind() == '{':
				if err := walkZedToolIDs(dec, zedIDWalkStrictKeys); err != nil {
					return err
				}
			default:
				if err := walkZedToolIDs(dec, zedIDWalkNormal); err != nil {
					return err
				}
			}
		}
		_, err := dec.ReadToken()
		return err
	case '[':
		if _, err := dec.ReadToken(); err != nil {
			return err
		}
		for dec.PeekKind() != ']' {
			if err := walkZedToolIDs(dec, zedIDWalkNormal); err != nil {
				return err
			}
		}
		_, err := dec.ReadToken()
		return err
	default:
		return dec.SkipValue()
	}
}
