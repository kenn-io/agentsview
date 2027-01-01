package piebald

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/stringutil"
)

// PiebaldDBFilename is the Piebald session store filename inside its data dir.
const PiebaldDBFilename = "app.db"

// PiebaldSessionMeta is lightweight metadata for a Piebald chat.
type PiebaldSessionMeta struct {
	SessionID   string
	VirtualPath string
	FileMtime   int64
}

// piebaldDBPath returns the Piebald SQLite database path when present.
func piebaldDBPath(dir string) string {
	if dir == "" {
		return ""
	}
	path := filepath.Join(dir, PiebaldDBFilename)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return ""
	}
	return path
}

// ListPiebaldSessionMeta returns lightweight metadata for all non-empty chats.
func ListPiebaldSessionMeta(dbPath string) ([]PiebaldSessionMeta, error) {
	var metas []PiebaldSessionMeta
	err := ForEachPiebaldSessionMeta(
		context.Background(), dbPath, false,
		func(meta PiebaldSessionMeta) error {
			metas = append(metas, meta)
			return nil
		},
	)
	return metas, err
}

func ForEachPiebaldSessionMeta(
	ctx context.Context, dbPath string, stableSnapshot bool, yield func(PiebaldSessionMeta) error,
) error {
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil
	}

	db, err := openPiebaldDB(dbPath, stableSnapshot)
	if err != nil {
		return err
	}
	defer db.Close()

	rows, err := db.QueryContext(ctx, `
		SELECT id,
		       COALESCE(updated_at, created_at)
		FROM chats
		WHERE COALESCE(is_deleted, 0) = 0
		  AND message_count > 0
	`)
	if err != nil {
		return fmt.Errorf("listing piebald chats: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id int64
		var updatedAt string
		if err := rows.Scan(&id, &updatedAt); err != nil {
			return fmt.Errorf("scanning piebald chat meta: %w", err)
		}
		parser.ObserveStreamingDiscoveryBuffer(ctx, 1)
		if err := yield(PiebaldSessionMeta{
			SessionID:   strconv.FormatInt(id, 10),
			VirtualPath: fmt.Sprintf("%s#%d", dbPath, id),
			FileMtime:   parsePiebaldTimestamp(updatedAt).UnixNano(),
		}); err != nil {
			return err
		}
	}
	return rows.Err()
}

func piebaldSessionMeta(
	ctx context.Context, dbPath, sessionID string, stableSnapshot bool,
) (PiebaldSessionMeta, bool, error) {
	db, err := openPiebaldDB(dbPath, stableSnapshot)
	if err != nil {
		return PiebaldSessionMeta{}, false, err
	}
	defer db.Close()
	var id int64
	var updatedAt string
	err = db.QueryRowContext(ctx, `
		SELECT id, COALESCE(updated_at, created_at)
		FROM chats
		WHERE id = ? AND COALESCE(is_deleted, 0) = 0 AND message_count > 0
	`, sessionID).Scan(&id, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PiebaldSessionMeta{}, false, nil
	}
	if err != nil {
		return PiebaldSessionMeta{}, false, err
	}
	idString := strconv.FormatInt(id, 10)
	return PiebaldSessionMeta{
		SessionID: idString, VirtualPath: parser.VirtualSourcePath(dbPath, idString),
		FileMtime: parsePiebaldTimestamp(updatedAt).UnixNano(),
	}, true, nil
}

// parsePiebaldSessionResults parses a single Piebald chat and any large
// message-DAG branches as fork child sessions.
func parsePiebaldSessionResults(
	ctx context.Context, dbPath, chatID, machine string, stableSnapshot bool,
) ([]parser.ParseResult, error) {
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return nil, fmt.Errorf("piebald db not found: %s", dbPath)
	}

	db, err := openPiebaldDB(dbPath, stableSnapshot)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	c, err := loadOnePiebaldChat(ctx, db, chatID)
	if err != nil {
		return nil, fmt.Errorf("loading piebald chat %s: %w", chatID, err)
	}
	return buildPiebaldSessionResults(ctx, db, c, dbPath, machine)
}

func openPiebaldDB(dbPath string, stableSnapshot bool) (*sql.DB, error) {
	db, err := parser.OpenSQLite(dbPath, parser.SqliteReadOptions{
		StableSnapshot: stableSnapshot,
		BusyTimeoutMS:  3000,
	})
	if err != nil {
		return nil, fmt.Errorf("opening piebald db %s: %w", dbPath, err)
	}
	return db, nil
}

type piebaldChatRow struct {
	id               int64
	title            string
	createdAt        string
	updatedAt        string
	messageCount     int
	currentDirectory string
	worktreePath     string
	branchName       string
	projectDirectory string
	projectName      string
}

func loadOnePiebaldChat(
	ctx context.Context, db *sql.DB, chatID string,
) (piebaldChatRow, error) {
	currentDirectoryPresent, err := piebaldChatHasCurrentDirectory(ctx, db)
	if err != nil {
		return piebaldChatRow{}, fmt.Errorf("checking piebald chats schema: %w", err)
	}
	row := db.QueryRowContext(ctx, piebaldChatSelect(currentDirectoryPresent, `
		WHERE c.id = ?
		  AND COALESCE(c.is_deleted, 0) = 0
	`), chatID)
	return scanPiebaldChat(row)
}

func piebaldChatHasCurrentDirectory(ctx context.Context, db *sql.DB) (bool, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(chats)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid          int
			name         string
			columnType   string
			notNull      int
			defaultValue any
			primaryKey   int
		)
		if err := rows.Scan(
			&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey,
		); err != nil {
			return false, err
		}
		if strings.EqualFold(name, "current_directory") {
			return true, nil
		}
	}
	return false, rows.Err()
}

func piebaldChatSelect(currentDirectoryPresent bool, where string) string {
	currentDirectory := "''"
	if currentDirectoryPresent {
		currentDirectory = "COALESCE(c.current_directory, '')"
	}
	return `
		SELECT c.id,
		       COALESCE(c.title, ''),
		       c.created_at,
		       COALESCE(c.updated_at, c.created_at),
		       c.message_count,
		       ` + currentDirectory + `,
		       COALESCE(c.worktree_path, ''),
		       COALESCE(c.branch_name, ''),
		       COALESCE(p.directory, ''),
		       COALESCE(p.name, '')
		FROM chats c
		LEFT JOIN projects p ON p.id = c.project_id
	` + where
}

func scanPiebaldChat(scanner parser.GooseRowScanner) (piebaldChatRow, error) {
	var c piebaldChatRow
	err := scanner.Scan(
		&c.id, &c.title, &c.createdAt, &c.updatedAt,
		&c.messageCount, &c.currentDirectory, &c.worktreePath,
		&c.branchName, &c.projectDirectory, &c.projectName,
	)
	return c, err
}

type piebaldMessageRow struct {
	id               int64
	parentChatID     int64
	parentMessageID  sql.NullInt64
	isEnabled        int
	role             string
	model            string
	createdAt        string
	updatedAt        string
	inputTokens      sql.NullInt64
	outputTokens     sql.NullInt64
	reasoningTokens  sql.NullInt64
	cacheReadTokens  sql.NullInt64
	cacheWriteTokens sql.NullInt64
	status           string
	finishReason     string
	errorText        string
}

type piebaldPartRow struct {
	id        int64
	partType  string
	partIndex int
}

type piebaldToolCallRow struct {
	providerToolUseID string
	toolName          string
	toolInput         string
	toolResult        sql.NullString
	toolError         sql.NullString
	toolState         string
	subAgentChatID    sql.NullInt64
}

func buildPiebaldSessionResults(
	ctx context.Context, db *sql.DB, c piebaldChatRow, dbPath, machine string,
) ([]parser.ParseResult, error) {
	messageRows, err := loadPiebaldMessages(ctx, db, c.id)
	if err != nil {
		return nil, err
	}
	if len(messageRows) == 0 {
		return nil, nil
	}

	branches := splitPiebaldBranches(messageRows)
	if len(branches) == 0 {
		return nil, nil
	}

	var results []parser.ParseResult
	baseID := fmt.Sprintf("piebald:%d", c.id)
	for i, b := range branches {
		messages, firstMsg, realUserCount, err := buildPiebaldMessages(ctx, db, b.rows)
		if err != nil {
			return nil, err
		}
		if len(messages) == 0 {
			continue
		}

		startedAt := parsePiebaldTimestamp(c.createdAt)
		if startedAt.IsZero() || i > 0 {
			startedAt = messages[0].Timestamp
		}
		endedAt := parsePiebaldTimestamp(c.updatedAt)
		if endedAt.IsZero() || i > 0 {
			endedAt = messages[len(messages)-1].Timestamp
		}

		sess := buildPiebaldSessionMeta(c, dbPath, machine)
		sess.ID = baseID
		if i > 0 {
			sess.ID = fmt.Sprintf("%s-%d", baseID, b.firstRowID)
			sess.ParentSessionID = b.parentID
			if sess.ParentSessionID == "" {
				sess.ParentSessionID = baseID
			}
			sess.RelationshipType = parser.RelFork
		}
		sess.FirstMessage = firstMsg
		sess.StartedAt = startedAt
		sess.EndedAt = endedAt
		sess.MessageCount = len(messages)
		sess.UserMessageCount = realUserCount
		parser.AccumulateMessageTokenUsage(&sess, messages)

		results = append(results, parser.ParseResult{Session: sess, Messages: messages})
	}
	return results, nil
}

func buildPiebaldMessages(
	ctx context.Context, db *sql.DB, rows []piebaldMessageRow,
) ([]parser.ParsedMessage, string, int, error) {
	var (
		messages      []parser.ParsedMessage
		firstMsg      string
		realUserCount int
	)
	for _, mr := range rows {
		msg, ok, err := buildPiebaldMessage(ctx, db, mr, len(messages))
		if err != nil {
			return nil, "", 0, err
		}
		if !ok {
			continue
		}
		if firstMsg == "" && msg.Role == parser.RoleUser && strings.TrimSpace(msg.Content) != "" {
			firstMsg = parser.Truncate(strings.ReplaceAll(msg.Content, "\n", " "), 300)
		}
		if msg.Role == parser.RoleUser && len(msg.ToolResults) == 0 {
			realUserCount++
		}
		messages = append(messages, msg)
	}
	return messages, firstMsg, realUserCount, nil
}

func buildPiebaldSessionMeta(c piebaldChatRow, dbPath, machine string) parser.ParsedSession {
	cwd := firstNonEmptyPiebald(c.worktreePath, c.currentDirectory, c.projectDirectory)
	project := c.projectName
	if project == "" && c.projectDirectory != "" {
		project = filepath.Base(c.projectDirectory)
	}
	if project == "" && cwd != "" {
		project = filepath.Base(cwd)
	}
	if project == "" {
		project = "piebald"
	}

	return parser.ParsedSession{
		Project:         project,
		Machine:         machine,
		Agent:           parser.AgentPiebald,
		Cwd:             cwd,
		GitBranch:       c.branchName,
		SourceSessionID: strconv.FormatInt(c.id, 10),
		SourceVersion:   "piebald-appdb-v1",
		SessionName:     c.title,
		File: parser.FileInfo{
			Path:  fmt.Sprintf("%s#%d", dbPath, c.id),
			Mtime: parsePiebaldTimestamp(c.updatedAt).UnixNano(),
		},
	}
}

func loadPiebaldMessages(
	ctx context.Context, db *sql.DB, chatID int64,
) ([]piebaldMessageRow, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id,
		       parent_chat_id,
		       parent_message_id,
		       enabled,
		       role,
		       COALESCE(model, ''),
		       created_at,
		       COALESCE(updated_at, created_at),
		       input_tokens,
		       output_tokens,
		       reasoning_tokens,
		       cache_read_tokens,
		       cache_write_tokens,
		       COALESCE(status, ''),
		       COALESCE(finish_reason, ''),
		       COALESCE(error, '')
		FROM messages
		WHERE parent_chat_id = ?
		ORDER BY created_at, id
	`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []piebaldMessageRow
	for rows.Next() {
		var m piebaldMessageRow
		if err := rows.Scan(
			&m.id, &m.parentChatID, &m.parentMessageID, &m.isEnabled,
			&m.role, &m.model, &m.createdAt, &m.updatedAt,
			&m.inputTokens, &m.outputTokens, &m.reasoningTokens,
			&m.cacheReadTokens, &m.cacheWriteTokens, &m.status,
			&m.finishReason, &m.errorText,
		); err != nil {
			return nil, err
		}
		messages = append(messages, m)
	}
	return messages, rows.Err()
}

type piebaldBranch struct {
	rows       []piebaldMessageRow
	parentID   string
	firstRowID int64
}

func splitPiebaldBranches(rows []piebaldMessageRow) []piebaldBranch {
	rowByID := make(map[int64]piebaldMessageRow, len(rows))
	children := make(map[int64][]piebaldMessageRow, len(rows))
	for _, row := range rows {
		rowByID[row.id] = row
		if row.parentMessageID.Valid {
			children[row.parentMessageID.Int64] = append(children[row.parentMessageID.Int64], row)
		}
	}

	var roots []piebaldMessageRow
	for _, row := range rows {
		if _, ok := rowByID[row.parentMessageID.Int64]; !row.parentMessageID.Valid || !ok {
			roots = append(roots, row)
		}
	}
	// With one root, only a repeated ID can lead the walk back to itself.
	if len(roots) != 1 || len(rowByID) != len(rows) {
		return []piebaldBranch{{rows: rows}}
	}

	var forkBranches []piebaldBranch
	var walk func(row piebaldMessageRow, ownerID string) []piebaldMessageRow
	walk = func(row piebaldMessageRow, ownerID string) []piebaldMessageRow {
		path := []piebaldMessageRow{row}
		current := row
		for {
			delete(rowByID, current.id)
			kids := children[current.id]
			if len(kids) == 0 {
				break
			}
			if len(kids) == 1 {
				current = kids[0]
				path = append(path, current)
				continue
			}

			mainIdx := len(kids) - 1
			for i, v := range slices.Backward(kids) {
				if v.enabled() {
					mainIdx = i
					break
				}
			}
			for i, kid := range kids {
				if i == mainIdx {
					continue
				}
				forkID := fmt.Sprintf("piebald:%d-%d", kid.parentChatID, kid.id)
				// Evaluate walk() before append so nested forks
				// added by the recursive call aren't lost to
				// unspecified Go evaluation order.
				branchRows := walk(kid, forkID)
				forkBranches = append(forkBranches, piebaldBranch{
					rows:       branchRows,
					parentID:   ownerID,
					firstRowID: kid.id,
				})
			}
			current = kids[mainIdx]
			path = append(path, current)
		}
		return path
	}

	mainParent := ""
	mainRows := walk(roots[0], mainParent)
	if len(rowByID) != 0 { // The walk never reached these rows.
		return []piebaldBranch{{rows: rows}}
	}
	branches := []piebaldBranch{{rows: mainRows}}
	branches = append(branches, forkBranches...)
	return branches
}

func (m piebaldMessageRow) enabled() bool {
	return m.isEnabled != 0
}

func buildPiebaldMessage(
	ctx context.Context, db *sql.DB, mr piebaldMessageRow, ordinal int,
) (parser.ParsedMessage, bool, error) {
	parts, err := loadPiebaldMessageParts(ctx, db, mr.id)
	if err != nil {
		return parser.ParsedMessage{}, false, err
	}

	var (
		contentParts []string
		thinking     []string
		toolCalls    []parser.ParsedToolCall
		toolResults  []parser.ParsedToolResult
	)
	for _, part := range parts {
		switch part.partType {
		case "text":
			text, isThinking, err := loadPiebaldTextPart(ctx, db, part.id)
			if err != nil {
				return parser.ParsedMessage{}, false, err
			}
			if strings.TrimSpace(text) == "" {
				continue
			}
			if isThinking {
				thinking = append(thinking, text)
			} else {
				contentParts = append(contentParts, text)
			}
		case "tool_call":
			call, result, err := loadPiebaldToolCall(ctx, db, part.id)
			if err != nil {
				return parser.ParsedMessage{}, false, err
			}
			if call.ToolUseID != "" {
				toolCalls = append(toolCalls, call)
			}
			if result.ToolUseID != "" {
				toolResults = append(toolResults, result)
			}
		}
	}

	content := strings.TrimSpace(strings.Join(contentParts, "\n"))
	thinkingText := strings.TrimSpace(strings.Join(thinking, "\n"))
	role := piebaldRole(mr.role)
	if content == "" && thinkingText == "" && len(toolCalls) == 0 && len(toolResults) == 0 {
		return parser.ParsedMessage{}, false, nil
	}

	msg := parser.ParsedMessage{
		Ordinal:       ordinal,
		Role:          role,
		Content:       content,
		ThinkingText:  thinkingText,
		Timestamp:     parsePiebaldTimestamp(mr.createdAt),
		HasThinking:   thinkingText != "",
		HasToolUse:    len(toolCalls) > 0,
		ContentLength: len(content) + len(thinkingText),
		ToolCalls:     toolCalls,
		ToolResults:   toolResults,
		Model:         mr.model,
		StopReason:    mr.finishReason,
	}
	applyPiebaldTokenUsage(&msg, mr)
	return msg, true, nil
}

func loadPiebaldMessageParts(
	ctx context.Context, db *sql.DB, messageID int64,
) ([]piebaldPartRow, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, part_type, part_index
		FROM message_parts
		WHERE parent_chat_message_id = ?
		ORDER BY part_index, id
	`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var parts []piebaldPartRow
	for rows.Next() {
		var p piebaldPartRow
		if err := rows.Scan(&p.id, &p.partType, &p.partIndex); err != nil {
			return nil, err
		}
		parts = append(parts, p)
	}
	return parts, rows.Err()
}

func loadPiebaldTextPart(
	ctx context.Context, db *sql.DB, partID int64,
) (string, bool, error) {
	var isThinking bool
	if err := db.QueryRowContext(ctx, `
		SELECT COALESCE(is_thinking, 0)
		FROM message_part_text
		WHERE message_part_id = ?
	`, partID).Scan(&isThinking); err != nil {
		return "", false, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT COALESCE(mnt.content, '')
		FROM message_content_nodes mcn
		JOIN message_node_text mnt ON mnt.node_id = mcn.id
		WHERE mcn.parent_text_part_id = ?
		  AND mcn.node_type = 'text'
		ORDER BY mcn.node_index, mcn.id
	`, partID)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	var chunks []string
	for rows.Next() {
		var chunk string
		if err := rows.Scan(&chunk); err != nil {
			return "", false, err
		}
		chunks = append(chunks, chunk)
	}
	return strings.Join(chunks, ""), isThinking, rows.Err()
}

func loadPiebaldToolCall(
	ctx context.Context, db *sql.DB, partID int64,
) (parser.ParsedToolCall, parser.ParsedToolResult, error) {
	row := db.QueryRowContext(ctx, `
		SELECT provider_tool_use_id,
		       tool_name,
		       COALESCE(tool_input, ''),
		       tool_result,
		       tool_error,
		       COALESCE(tool_state, ''),
		       sub_agent_chat_id
		FROM message_part_tool_call
		WHERE message_part_id = ?
	`, partID)
	var t piebaldToolCallRow
	if err := row.Scan(
		&t.providerToolUseID, &t.toolName, &t.toolInput,
		&t.toolResult, &t.toolError, &t.toolState, &t.subAgentChatID,
	); err != nil {
		return parser.ParsedToolCall{}, parser.ParsedToolResult{}, err
	}
	call := parser.ParsedToolCall{
		ToolUseID: t.providerToolUseID,
		ToolName:  t.toolName,
		Category:  parser.NormalizeToolCategory(t.toolName),
		InputJSON: normalizeJSON(t.toolInput),
	}
	if t.subAgentChatID.Valid {
		call.SubagentSessionID = fmt.Sprintf("piebald:%d", t.subAgentChatID.Int64)
	}
	resultText, source, status := "", "", ""
	if t.toolResult.Valid {
		resultText = t.toolResult.String
	} else if t.toolError.String != "" {
		resultText, source, status = t.toolError.String, "tool_result", "errored"
	}
	if resultText == "" && t.toolState != "" && t.toolState != "completed" {
		resultText = "[" + t.toolState + "]"
	}
	if resultText == "" {
		return call, parser.ParsedToolResult{}, nil
	}
	return call, parser.ParsedToolResult{
		ToolUseID:     t.providerToolUseID,
		Source:        source,
		Status:        status,
		ContentLength: len(resultText),
		ContentRaw:    stringutil.QuoteJSON(resultText),
	}, nil
}

func applyPiebaldTokenUsage(msg *parser.ParsedMessage, mr piebaldMessageRow) {
	msg.TokenPresenceKnown = true

	inputTokens := 0
	outputTokens := 0
	cacheReadTokens := 0
	cacheWriteTokens := 0

	if mr.inputTokens.Valid {
		inputTokens = int(mr.inputTokens.Int64)
		msg.ContextTokens += inputTokens
		msg.HasContextTokens = true
	}
	if mr.cacheReadTokens.Valid {
		cacheReadTokens = int(mr.cacheReadTokens.Int64)
		msg.ContextTokens += cacheReadTokens
		msg.HasContextTokens = true
	}
	if mr.cacheWriteTokens.Valid {
		cacheWriteTokens = int(mr.cacheWriteTokens.Int64)
		msg.ContextTokens += cacheWriteTokens
		msg.HasContextTokens = true
	}
	if mr.outputTokens.Valid {
		outputTokens = int(mr.outputTokens.Int64)
		msg.OutputTokens += outputTokens
		msg.HasOutputTokens = true
	}
	if mr.reasoningTokens.Valid {
		outputTokens += int(mr.reasoningTokens.Int64)
		msg.OutputTokens += int(mr.reasoningTokens.Int64)
		msg.HasOutputTokens = true
	}

	if !msg.HasContextTokens && !msg.HasOutputTokens {
		return
	}

	normalized := map[string]int{
		"input_tokens":                inputTokens,
		"output_tokens":               outputTokens,
		"cache_read_input_tokens":     cacheReadTokens,
		"cache_creation_input_tokens": cacheWriteTokens,
	}
	j, err := json.Marshal(normalized, json.Deterministic(true))
	if err != nil {
		return
	}
	msg.TokenUsage = j
}

func piebaldRole(raw string) parser.RoleType {
	switch strings.ToLower(raw) {
	case "assistant":
		return parser.RoleAssistant
	default:
		return parser.RoleUser
	}
}

func parsePiebaldTimestamp(raw string) time.Time {
	return parser.ParseTimestamp(raw)
}

func normalizeJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || jsontext.Value([]byte(trimmed)).IsValid() {
		return trimmed
	}
	return stringutil.QuoteJSON(trimmed)
}

func firstNonEmptyPiebald(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func NewProviderFactory(def parser.AgentDef) parser.ProviderFactory {
	return sourceset.DBBackedProviderFactory{
		Def:  parser.CloneAgentDef(def),
		Spec: piebaldProviderSpec,
	}
}

func piebaldProviderSpec(stableSnapshot bool) sourceset.DBBackedProviderSpec {
	return sourceset.DBBackedProviderSpec{
		Agent:  parser.AgentPiebald,
		DBName: PiebaldDBFilename,
		FindDB: piebaldDBPath,
		StreamMeta: func(
			ctx context.Context, dbPath string, yield func(sourceset.DBBackedSessionMeta) error,
		) error {
			return ForEachPiebaldSessionMeta(ctx, dbPath, stableSnapshot, func(meta PiebaldSessionMeta) error {
				return yield(sourceset.DBBackedSessionMeta(meta))
			})
		},
		MetaForID: func(
			ctx context.Context, dbPath, id string,
		) (sourceset.DBBackedSessionMeta, bool, error) {
			meta, found, err := piebaldSessionMeta(ctx, dbPath, id, stableSnapshot)
			return sourceset.DBBackedSessionMeta(meta), found, err
		},
		Parse: func(
			ctx context.Context, dbPath, sessionID, machine string,
		) ([]parser.ParseResult, error) {
			return parsePiebaldSessionResults(ctx, dbPath, sessionID, machine, stableSnapshot)
		},
		NormalizeRaw: func(raw string) string {
			chatID, _, _ := strings.Cut(raw, "-")
			return chatID
		},
		Caps: piebaldProviderCapabilities(),
	}
}

func piebaldProviderCapabilities() parser.Capabilities {
	return parser.Capabilities{
		Source: sourceset.DBBackedSourceCapabilities(parser.CapabilitySupported),
		Content: parser.ContentCapabilities{
			FirstMessage:         parser.CapabilitySupported,
			SessionName:          parser.CapabilitySupported,
			Cwd:                  parser.CapabilitySupported,
			GitBranch:            parser.CapabilitySupported,
			Relationships:        parser.CapabilitySupported,
			ToolCalls:            parser.CapabilitySupported,
			ToolResults:          parser.CapabilitySupported,
			PerMessageTokenUsage: parser.CapabilitySupported,
			AggregateUsageEvents: parser.CapabilitySupported,
			Model:                parser.CapabilitySupported,
			StopReason:           parser.CapabilitySupported,
		},
	}
}
