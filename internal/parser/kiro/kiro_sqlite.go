package kiro

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
)

const kiroSQLiteDBName = "data.sqlite3"

// KiroSQLiteSessionMeta is lightweight per-conversation metadata
// used to detect changed Kiro SQLite sessions without parsing the
// entire JSON payload on every sync.
type KiroSQLiteSessionMeta struct {
	SessionID   string
	VirtualPath string
	FileMtime   int64
}

type kiroSQLiteRow struct {
	key            string
	conversationID string
	value          string
	createdAt      int64
	updatedAt      int64
}

// KiroSQLiteStore keeps one read-only SQLite handle open while a
// caller performs multiple Kiro conversation lookups from the same DB.
type KiroSQLiteStore struct {
	dbPath string
	db     *sql.DB
}

// OpenKiroSQLiteStore opens a read-only current-store Kiro SQLite DB.
func OpenKiroSQLiteStore(dbPath string) (*KiroSQLiteStore, error) {
	info, err := os.Lstat(dbPath)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("kiro sqlite db not found: %s", dbPath)
	}
	if err != nil {
		return nil, fmt.Errorf("stat kiro sqlite db %s: %w", dbPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlinked kiro sqlite db: %s", dbPath)
	}
	db, err := openKiroSQLiteDB(dbPath)
	if err != nil {
		return nil, err
	}
	return &KiroSQLiteStore{dbPath: dbPath, db: db}, nil
}

// Close releases the underlying SQLite handle.
func (s *KiroSQLiteStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func kiroSQLiteDBPathChecked(dir string) (string, error) {
	if dir == "" {
		return "", nil
	}
	path := filepath.Join(dir, kiroSQLiteDBName)
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("stat Kiro SQLite DB %s: %w", path, err)
	}
	if info.IsDir() {
		return "", nil
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", nil //nolint:nilerr // Unresolvable optional companion paths provide no metadata hint.
	}
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", nil //nolint:nilerr // Unresolvable optional companion paths provide no metadata hint.
	}
	if _, ok := parser.RelUnder(resolvedDir, resolvedPath); !ok {
		return "", nil
	}
	return path, nil
}

// KiroSQLiteVirtualPath gives each conversation inside the shared
// Kiro DB a stable source identity for the AgentsView archive.
func KiroSQLiteVirtualPath(dbPath, sessionID string) string {
	return parser.VirtualSourcePath(dbPath, sessionID)
}

// kiroSQLiteVirtualPathParts splits a virtual Kiro SQLite source
// path back into its database path and raw session ID.
func kiroSQLiteVirtualPathParts(path string) (string, string, bool) {
	return parser.ParseVirtualSourcePathForBase(path, kiroSQLiteDBName)
}

// KiroSQLiteSessionExists reports whether the current Kiro DB has
// at least one row for sessionID.
func KiroSQLiteSessionExists(ctx context.Context, dbPath, sessionID string) bool {
	exists, _ := KiroSQLiteSessionExistsWithError(ctx, dbPath, sessionID)
	return exists
}

func KiroSQLiteSessionExistsWithError(ctx context.Context, dbPath, sessionID string) (bool, error) {
	if dbPath == "" || sessionID == "" {
		return false, nil
	}
	store, err := OpenKiroSQLiteStore(dbPath)
	if err != nil {
		return false, err
	}
	defer store.Close()
	return store.sessionExists(ctx, sessionID)
}

// KiroSQLiteSessionMetaForID returns metadata for one logical conversation
// without enumerating the rest of the database.
func KiroSQLiteSessionMetaForID(ctx context.Context,
	dbPath, sessionID string,
) (KiroSQLiteSessionMeta, bool, error) {
	if dbPath == "" || sessionID == "" {
		return KiroSQLiteSessionMeta{}, false, nil
	}
	store, err := OpenKiroSQLiteStore(dbPath)
	if err != nil {
		return KiroSQLiteSessionMeta{}, false, err
	}
	defer store.Close()
	return store.sessionMetaForID(ctx, sessionID)
}

// SessionExists reports whether the current Kiro DB has at least one
// row for sessionID.
func (s *KiroSQLiteStore) SessionExists(ctx context.Context, sessionID string) bool {
	exists, _ := s.sessionExists(ctx, sessionID)
	return exists
}

func (s *KiroSQLiteStore) sessionMetaForID(ctx context.Context,
	sessionID string,
) (KiroSQLiteSessionMeta, bool, error) {
	if s == nil || s.db == nil {
		return KiroSQLiteSessionMeta{}, false, errors.New("kiro sqlite store is closed")
	}
	var id string
	var updatedAt int64
	err := s.db.QueryRowContext(ctx, `
		SELECT conversation_id, MAX(updated_at)
		  FROM conversations_v2
		 WHERE conversation_id = ?
		 GROUP BY conversation_id
	`, sessionID).Scan(&id, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return KiroSQLiteSessionMeta{}, false, nil
	}
	if err != nil {
		return KiroSQLiteSessionMeta{}, false, fmt.Errorf(
			"finding kiro sqlite session meta: %w", err,
		)
	}
	return KiroSQLiteSessionMeta{
		SessionID:   id,
		VirtualPath: KiroSQLiteVirtualPath(s.dbPath, id),
		FileMtime:   updatedAt * 1_000_000,
	}, true, nil
}

func (s *KiroSQLiteStore) sessionExists(ctx context.Context, sessionID string) (bool, error) {
	if s == nil || s.db == nil || sessionID == "" {
		return false, nil
	}
	var found int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1
		   FROM conversations_v2
		  WHERE conversation_id = ?
		  LIMIT 1`,
		sessionID,
	).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ListKiroSQLiteSessionMeta returns one metadata row per logical
// conversation. Kiro's schema permits the same conversation_id
// under multiple cwd keys, so the newest row is canonical.
func ListKiroSQLiteSessionMeta(
	ctx context.Context, dbPath string,
) ([]KiroSQLiteSessionMeta, error) {
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, nil
	}
	store, err := OpenKiroSQLiteStore(dbPath)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	return store.ListSessionMeta(ctx)
}

// ListSessionMeta returns one metadata row per logical conversation
// using the store's existing SQLite handle.
func (s *KiroSQLiteStore) ListSessionMeta(ctx context.Context) ([]KiroSQLiteSessionMeta, error) {
	var metas []KiroSQLiteSessionMeta
	err := s.ForEachSessionMeta(ctx, func(meta KiroSQLiteSessionMeta) error {
		metas = append(metas, meta)
		return nil
	})
	return metas, err
}

// ForEachSessionMeta streams one metadata row per logical conversation using
// the store's existing SQLite handle. The query orders rows so callers never
// need an archive-sized Go slice or membership map.
func (s *KiroSQLiteStore) ForEachSessionMeta(
	ctx context.Context, yield func(KiroSQLiteSessionMeta) error,
) error {
	if s == nil || s.db == nil {
		return errors.New("kiro sqlite store is closed")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT conversation_id, MAX(updated_at)
		  FROM conversations_v2
		 GROUP BY conversation_id
		 ORDER BY conversation_id
	`)
	if err != nil {
		return fmt.Errorf(
			"listing kiro sqlite sessions: %w", err,
		)
	}
	defer rows.Close()

	for rows.Next() {
		var id string
		var updatedAt int64
		if err := rows.Scan(&id, &updatedAt); err != nil {
			return fmt.Errorf(
				"scanning kiro sqlite session meta: %w", err,
			)
		}
		if id == "" {
			continue
		}
		parser.ObserveStreamingDiscoveryBuffer(ctx, 1)
		if err := yield(KiroSQLiteSessionMeta{
			SessionID:   id,
			VirtualPath: KiroSQLiteVirtualPath(s.dbPath, id),
			FileMtime:   updatedAt * 1_000_000,
		}); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return nil
}

// KiroSQLiteSourceMtime resolves the canonical per-session
// updated_at timestamp for a virtual SQLite source path.
func KiroSQLiteSourceMtime(ctx context.Context, path string) (int64, error) {
	dbPath, sessionID, ok := kiroSQLiteVirtualPathParts(path)
	if !ok {
		return 0, fmt.Errorf("not a kiro sqlite virtual path: %s", path)
	}
	row, err := loadKiroSQLiteRow(ctx, dbPath, sessionID)
	if err != nil {
		return 0, err
	}
	return row.updatedAt * 1_000_000, nil
}

// parseKiroSQLiteSession parses one current-store Kiro CLI conversation
// into normal AgentsView session/message records.
func parseKiroSQLiteSession(
	ctx context.Context, dbPath, sessionID, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	store, err := OpenKiroSQLiteStore(dbPath)
	if err != nil {
		return nil, nil, err
	}
	defer store.Close()
	return store.ParseSession(ctx, sessionID, machine)
}

// ParseSession parses one current-store Kiro CLI conversation using
// the store's existing SQLite handle.
func (s *KiroSQLiteStore) ParseSession(
	ctx context.Context, sessionID, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	row, err := s.loadRow(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	if !gjson.Valid(row.value) {
		return nil, nil, fmt.Errorf(
			"kiro sqlite session %s has malformed payload",
			sessionID,
		)
	}

	var messages []parser.ParsedMessage
	var firstMessage string
	var cwd string
	ordinal := 0

	gjson.Get(row.value, "history").ForEach(
		func(_, turn gjson.Result) bool {
			user := turn.Get("user")
			if cwd == "" {
				cwd = user.Get(
					"env_context.env_state.current_working_directory",
				).Str
			}
			content := user.Get("content")
			prompt := strings.TrimSpace(content.Get("Prompt.prompt").Str)
			results := content.Get("ToolUseResults.tool_use_results")
			if cancelled := content.Get("CancelledToolUses"); cancelled.Exists() {
				prompt = strings.TrimSpace(cancelled.Get("prompt").Str)
				results = cancelled.Get("tool_use_results")
			}
			toolResults := kiroSQLiteToolResults(results)
			if prompt != "" || len(toolResults) > 0 {
				if firstMessage == "" && prompt != "" {
					firstMessage = parser.Truncate(
						strings.ReplaceAll(prompt, "\n", " "),
						300,
					)
				}
				messages = append(messages, parser.ParsedMessage{
					Ordinal:       ordinal,
					Role:          parser.RoleUser,
					Content:       prompt,
					ContentLength: len(prompt),
					ToolResults:   toolResults,
					Timestamp: parser.ParseTimestamp(
						user.Get("timestamp").Str,
					),
				})
				ordinal++
			}

			if assistant, ok := parseKiroSQLiteAssistant(
				turn.Get("assistant"),
				turn.Get("request_metadata.stream_end_timestamp_ms").Int(),
				ordinal,
			); ok {
				messages = append(messages, assistant)
				ordinal++
			}
			return true
		},
	)

	hasContent := false
	for _, msg := range messages {
		if msg.Content != "" {
			hasContent = true
			break
		}
	}
	if !hasContent {
		return nil, nil, nil
	}

	if row.key != "" {
		cwd = row.key
	}
	project := parser.ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
	if project == "" {
		project = "unknown"
	}

	userCount := 0
	for _, msg := range messages {
		if msg.Role == parser.RoleUser && msg.Content != "" {
			userCount++
		}
	}

	sess := &parser.ParsedSession{
		ID:               "kiro:" + row.conversationID,
		Project:          project,
		Machine:          machine,
		Agent:            parser.AgentKiro,
		Cwd:              cwd,
		FirstMessage:     firstMessage,
		StartedAt:        time.UnixMilli(row.createdAt).UTC(),
		EndedAt:          time.UnixMilli(row.updatedAt).UTC(),
		MessageCount:     len(messages),
		UserMessageCount: userCount,
		File: parser.FileInfo{
			Path:  KiroSQLiteVirtualPath(s.dbPath, row.conversationID),
			Size:  int64(len(row.value)),
			Mtime: row.updatedAt * 1_000_000,
		},
	}
	return sess, messages, nil
}

func openKiroSQLiteDB(dbPath string) (*sql.DB, error) {
	db, err := parser.OpenSQLite(dbPath, parser.SqliteReadOptions{BusyTimeoutMS: 3000})
	if err != nil {
		return nil, fmt.Errorf(
			"opening kiro sqlite db %s: %w", dbPath, err,
		)
	}
	return db, nil
}

func loadKiroSQLiteRow(ctx context.Context,
	dbPath, sessionID string,
) (kiroSQLiteRow, error) {
	store, err := OpenKiroSQLiteStore(dbPath)
	if err != nil {
		return kiroSQLiteRow{}, err
	}
	defer store.Close()
	return store.loadRow(ctx, sessionID)
}

func (s *KiroSQLiteStore) loadRow(ctx context.Context,
	sessionID string,
) (kiroSQLiteRow, error) {
	if s == nil || s.db == nil {
		return kiroSQLiteRow{}, errors.New("kiro sqlite store is closed")
	}
	var row kiroSQLiteRow
	err := s.db.QueryRowContext(ctx, `
		SELECT key, conversation_id, value,
		       created_at, updated_at
		  FROM conversations_v2
		 WHERE conversation_id = ?
		 ORDER BY updated_at DESC, created_at DESC, key DESC
		 LIMIT 1
	`, sessionID).Scan(
		&row.key, &row.conversationID, &row.value,
		&row.createdAt, &row.updatedAt,
	)
	if err != nil {
		return kiroSQLiteRow{}, fmt.Errorf(
			"loading kiro sqlite session %s: %w",
			sessionID, err,
		)
	}
	return row, nil
}

func parseKiroSQLiteAssistant(
	assistant gjson.Result, streamEndMS int64, ordinal int,
) (parser.ParsedMessage, bool) {
	timestamp := time.Time{}
	if streamEndMS > 0 {
		timestamp = time.UnixMilli(streamEndMS).UTC()
	}

	if response := assistant.Get("Response"); response.Exists() {
		content := strings.TrimSpace(response.Get("content").Str)
		if content == "" {
			return parser.ParsedMessage{}, false
		}
		return parser.ParsedMessage{
			Ordinal:       ordinal,
			Role:          parser.RoleAssistant,
			Content:       content,
			ContentLength: len(content),
			Timestamp:     timestamp,
		}, true
	}

	toolUse := assistant.Get("ToolUse")
	if !toolUse.Exists() {
		return parser.ParsedMessage{}, false
	}
	text := strings.TrimSpace(toolUse.Get("content").Str)
	toolCalls := kiroSQLiteToolCalls(toolUse.Get("tool_uses"))
	hasToolUse := len(toolCalls) > 0
	displayContent := text
	if displayContent == "" && hasToolUse {
		displayContent = kiroFormatToolCalls(toolCalls)
	}
	if displayContent == "" && !hasToolUse {
		return parser.ParsedMessage{}, false
	}
	return parser.ParsedMessage{
		Ordinal:       ordinal,
		Role:          parser.RoleAssistant,
		Content:       displayContent,
		ContentLength: len(displayContent),
		Timestamp:     timestamp,
		HasToolUse:    hasToolUse,
		ToolCalls:     toolCalls,
	}, true
}

func kiroSQLiteToolResults(results gjson.Result) []parser.ParsedToolResult {
	var parsed []parser.ParsedToolResult
	results.ForEach(func(_, result gjson.Result) bool {
		parsed = append(parsed, kiroToolResult(result.Get("tool_use_id").Str, result))
		return true
	})
	return parsed
}

// kiroToolResult reads a result from a SQLite or legacy JSONL session. SQLite
// writes the status as "Success" and a block as {"Text": ...}; JSONL writes
// "success" and {"kind": "text", "data": ...}.
func kiroToolResult(id string, result gjson.Result) parser.ParsedToolResult {
	var parts []string
	var shellFailed bool
	result.Get("content").ForEach(func(_, block gjson.Result) bool {
		text, value := block.Get("Text"), block.Get("Json")
		switch block.Get("kind").Str {
		case "text":
			text = block.Get("data")
		case "json":
			value = block.Get("data")
		}
		if text.Exists() {
			parts = append(parts, text.Str)
		} else if value.Exists() {
			stdout, stderr := value.Get("stdout"), value.Get("stderr")
			if exit := value.Get("exit_status"); exit.Exists() && stdout.Type == gjson.String && stderr.Type == gjson.String {
				// SQLite holds the code. JSONL holds Rust's text for it, such as
				// "exit status: 1", or "exit code: 1" on Windows.
				code := exit.String()
				shellFailed = shellFailed || code[strings.LastIndexByte(code, ' ')+1:] != "0"
				output := stdout.Str
				if output != "" && stderr.Str != "" && !strings.HasSuffix(output, "\n") {
					output += "\n"
				}
				parts = append(parts, output+stderr.Str)
			} else {
				parts = append(parts, value.Raw)
			}
		}
		return true
	})
	output := strings.Join(parts, "\n")
	tr := parser.ParsedToolResult{
		ToolUseID: id, Source: "tool_result",
		ContentText: output, ContentLength: len(output),
	}
	// Kiro calls a command that ran a success, whatever its exit status.
	switch status := result.Get("status").Str; {
	case shellFailed, status == "Error", status == "error":
		tr.Status = "errored"
	case status == "Success", status == "success":
		tr.Status = "completed"
	}
	return tr
}

func kiroSQLiteToolCalls(
	toolUses gjson.Result,
) []parser.ParsedToolCall {
	var calls []parser.ParsedToolCall
	toolUses.ForEach(func(_, toolUse gjson.Result) bool {
		name := toolUse.Get("name").Str
		if name == "" {
			return true
		}
		displayName := name
		category := parser.NormalizeToolCategory(name)
		if name == "write" {
			if toolUse.Get("args.command").Str == "strReplace" {
				displayName = "Edit"
				category = "Edit"
			} else {
				displayName = "Write"
			}
		}
		calls = append(calls, parser.ParsedToolCall{
			ToolUseID: toolUse.Get("id").Str,
			ToolName:  displayName,
			Category:  category,
			InputJSON: toolUse.Get("args").Raw,
		})
		return true
	})
	return calls
}
