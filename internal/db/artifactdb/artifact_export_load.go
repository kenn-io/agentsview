package artifactdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

// ErrArtifactExportLimit identifies a deterministic session-shape violation
// encountered before the complete export object graph is materialized.
var ErrArtifactExportLimit = errors.New("artifact export load limit exceeded")

// ArtifactExportLoadLimits bounds the source rows and raw string bytes that
// may be materialized for one artifact export.
type ArtifactExportLoadLimits struct {
	Messages            int
	UsageEvents         int
	MessageToolCalls    int
	ToolResultEvents    int
	SessionToolCalls    int
	SessionResultEvents int
	MessageBytes        int64
	UsageBytes          int64
}

// ArtifactExportData is one session's export-visible transcript and usage data
// loaded from a single SQLite read snapshot.
type ArtifactExportData struct {
	Messages                []db.Message
	UsageEvents             []db.UsageEvent
	PlanUsage               *db.SessionPlanUsage // nil when the session has none
	ExternalParentSessionID *string
	SessionTotal            *db.SessionUsageTotal
	// CodexCloudAccount is the stored account of a Codex cloud chat, loaded
	// only for a push. Received and imported chats keep no source path to
	// derive it from.
	CodexCloudAccount string
}

// Dialogue no longer than content may be encoded as ranges. Excluding it here
// bounds loaded message bytes to twice this limit; the encoded export is still
// checked against the exact limit before publication.
const artifactMessageRawBytesSQL = `
	length(CAST(role AS BLOB)) +
	length(CAST(content AS BLOB)) +
	length(CAST(CASE WHEN role = 'user' AND dialogue_text <> content
		AND length(CAST(dialogue_text AS BLOB)) > length(CAST(content AS BLOB))
		THEN dialogue_text ELSE '' END AS BLOB)) +
	length(CAST(thinking_text AS BLOB)) +
	length(CAST(COALESCE(timestamp, '') AS BLOB)) +
	length(CAST(model AS BLOB)) +
	length(CAST(token_usage AS BLOB)) +
	length(CAST(claude_message_id AS BLOB)) +
	length(CAST(claude_request_id AS BLOB)) +
	length(CAST(source_type AS BLOB)) +
	length(CAST(source_subtype AS BLOB)) +
	length(CAST(source_uuid AS BLOB)) +
	length(CAST(source_parent_uuid AS BLOB)) +
	length(CAST(prompt_source AS BLOB)) + length(CAST(direct_skills AS BLOB))`

const artifactToolCallRawBytesSQL = `
	length(CAST(tool_name AS BLOB)) +
	length(CAST(category AS BLOB)) +
	length(CAST(COALESCE(tool_use_id, '') AS BLOB)) +
	length(CAST(COALESCE(input_json, '') AS BLOB)) +
	length(CAST(COALESCE(skill_name, '') AS BLOB)) +
	length(CAST(COALESCE(result_content, '') AS BLOB)) +
	length(CAST(COALESCE(subagent_session_id, '') AS BLOB)) +
	length(CAST(COALESCE(file_path, '') AS BLOB)) +
	length(CAST(COALESCE(repository_touches, '') AS BLOB))`

const artifactResultEventRawBytesSQL = `
	length(CAST(COALESCE(tool_use_id, '') AS BLOB)) +
	length(CAST(COALESCE(agent_id, '') AS BLOB)) +
	length(CAST(COALESCE(subagent_session_id, '') AS BLOB)) +
	length(CAST(source AS BLOB)) +
	length(CAST(status AS BLOB)) +
	length(CAST(content AS BLOB)) +
	length(CAST(COALESCE(timestamp, '') AS BLOB))`

const artifactUsageRawBytesSQL = `
	length(CAST(source AS BLOB)) +
	length(CAST(model AS BLOB)) +
	length(CAST(cost_status AS BLOB)) +
	length(CAST(cost_source AS BLOB)) +
	length(CAST(COALESCE(occurred_at, '') AS BLOB)) +
	length(CAST(dedup_key AS BLOB))`

// LoadArtifactExportData preflights and materializes one session from the same
// read transaction so concurrent writes cannot invalidate the bounds.
func (store *Artifact) LoadArtifactExportData(
	ctx context.Context, sessionID string, limits ArtifactExportLoadLimits,
) (ArtifactExportData, error) {
	_, data, err := store.loadArtifactExportData(ctx, sessionID, limits, false)
	return data, err
}

// LoadSessionPushData loads exact live session metadata and its bounded graph
// from one read snapshot. A missing or trashed ID returns a nil session.
func (store *Artifact) LoadSessionPushData(
	ctx context.Context, sessionID string, limits ArtifactExportLoadLimits,
) (*db.Session, ArtifactExportData, error) {
	return store.loadArtifactExportData(ctx, sessionID, limits, true)
}

func (store *Artifact) loadArtifactExportData(
	ctx context.Context, sessionID string, limits ArtifactExportLoadLimits,
	includeSession bool,
) (_ *db.Session, _ ArtifactExportData, retErr error) {
	if sessionID == "" {
		return nil, ArtifactExportData{}, errors.New("artifact export session id is required")
	}
	if err := validateArtifactExportLoadLimits(limits); err != nil {
		return nil, ArtifactExportData{}, err
	}
	store.ConnMu.RLock()
	reader := store.RawReader()
	if reader == nil {
		store.ConnMu.RUnlock()
		return nil, ArtifactExportData{}, errors.New("database is closed")
	}
	tx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	store.ConnMu.RUnlock()
	if err != nil {
		return nil, ArtifactExportData{}, fmt.Errorf("beginning artifact export snapshot: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			retErr = errors.Join(retErr, tx.Rollback())
		}
	}()

	var session *db.Session
	var externalParent *string
	var codexCloudAccount string
	if includeSession {
		cols := db.ArtifactExportSessionCols()
		session, err = db.ScanSessionFullRow(tx.QueryRowContext(ctx,
			"SELECT "+cols+" FROM sessions WHERE id = ? AND deleted_at IS NULL", sessionID), sessionID)
		if err != nil || session == nil {
			return nil, ArtifactExportData{}, err
		}
		// Like an export, a push carries only parser-recorded links; the
		// receiver derives prompt links from the pushed messages.
		var structured string
		if err := tx.QueryRowContext(ctx, `SELECT structured_pr_links FROM sessions WHERE id = ?`, sessionID).Scan(&structured); err != nil {
			return nil, ArtifactExportData{}, err
		}
		session.PRLinks = db.DecodePRLinks(structured)
		err = tx.QueryRowContext(ctx, `SELECT account_key FROM codex_cloud_accounts WHERE session_id = ?`, sessionID).Scan(&codexCloudAccount)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, ArtifactExportData{}, err
		}
	}

	if err := preflightArtifactExportTx(ctx, tx, sessionID, limits); err != nil {
		return nil, ArtifactExportData{}, err
	}
	// Artifact exchange carries only prompt dialogue. A push also carries reply
	// dialogue because its receiver cannot reparse the session to restore it.
	dialogueCols := `CASE WHEN role = 'user' THEN dialogue_text ELSE NULL END,
		CASE WHEN role = 'user' THEN dialogue_is_content ELSE 0 END, `
	if includeSession {
		dialogueCols = `dialogue_text, dialogue_is_content, `
	}
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT %s FROM messages
		WHERE session_id = ?
		ORDER BY ordinal ASC
		LIMIT ?`, `id, session_id, ordinal, role, content, thinking_text,
		`+dialogueCols+db.SelectMessageMetadataCols), sessionID, limits.Messages+1)
	if err != nil {
		return nil, ArtifactExportData{}, fmt.Errorf("loading artifact export messages: %w", err)
	}
	defer rows.Close()
	messages, scanErr := db.ScanMessages(rows)
	closeErr := rows.Close()
	if scanErr != nil || closeErr != nil {
		return nil, ArtifactExportData{}, errors.Join(scanErr, closeErr)
	}
	if len(messages) > limits.Messages {
		return nil, ArtifactExportData{}, artifactExportLimitf(
			"session %s message count exceeds %d", sessionID, limits.Messages,
		)
	}
	if err := attachArtifactNestedCollectionsTx(
		ctx, tx, sessionID, messages, limits,
	); err != nil {
		return nil, ArtifactExportData{}, err
	}
	usage, err := db.UsageEventsWithQuerier(
		ctx, tx, sessionID, limits.UsageEvents+1,
	)
	if err != nil {
		return nil, ArtifactExportData{}, err
	}
	if len(usage) > limits.UsageEvents {
		return nil, ArtifactExportData{}, artifactExportLimitf(
			"session %s usage count exceeds %d", sessionID, limits.UsageEvents,
		)
	}
	planUsage, err := db.SessionPlanUsageWithQuerier(ctx, tx, sessionID)
	if err != nil {
		return nil, ArtifactExportData{}, err
	}
	err = tx.QueryRowContext(ctx, `SELECT parent_session_id FROM session_external_parents WHERE session_id = ?`, sessionID).Scan(&externalParent)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, ArtifactExportData{}, err
	}
	sessionTotal, err := usagedb.SessionUsageTotalWithQuerier(ctx, tx, sessionID)
	if err != nil {
		return nil, ArtifactExportData{}, err
	}
	if err := tx.Commit(); err != nil {
		return nil, ArtifactExportData{}, fmt.Errorf("committing artifact export snapshot: %w", err)
	}
	committed = true
	return session, ArtifactExportData{
		Messages: messages, UsageEvents: usage, PlanUsage: planUsage, ExternalParentSessionID: externalParent,
		SessionTotal: sessionTotal, CodexCloudAccount: codexCloudAccount,
	}, nil
}

func attachArtifactNestedCollectionsTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	messages []db.Message,
	limits ArtifactExportLoadLimits,
) error {
	if len(messages) == 0 {
		return nil
	}
	messageByID := make(map[int64]int, len(messages))
	messageByOrdinal := make(map[int]int, len(messages))
	for i, message := range messages {
		messageByID[message.ID] = i
		messageByOrdinal[message.Ordinal] = i
	}

	type toolCallRow struct {
		rowID int64
		call  db.ToolCall
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, message_id, session_id, tool_name, category,
			tool_use_id, input_json, skill_name,
			result_content_length, result_content, subagent_session_id,
			file_path, call_index, repository_touches
		FROM tool_calls
		WHERE session_id = ?
		LIMIT ?`, sessionID, limits.SessionToolCalls+1)
	if err != nil {
		return fmt.Errorf("loading bounded artifact tool calls: %w", err)
	}
	defer rows.Close()
	toolCalls := make([]toolCallRow, 0)
	for rows.Next() {
		var row toolCallRow
		var toolUseID, inputJSON, skillName sql.NullString
		var subagentSessionID, resultContent sql.NullString
		var filePath sql.NullString
		var touches sql.NullString
		var resultLen sql.NullInt64
		var callIndex sql.NullInt64
		if err := rows.Scan(
			&row.rowID, &row.call.MessageID, &row.call.SessionID,
			&row.call.ToolName, &row.call.Category,
			&toolUseID, &inputJSON, &skillName,
			&resultLen, &resultContent, &subagentSessionID,
			&filePath, &callIndex, &touches,
		); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scanning bounded artifact tool call: %w", err)
		}
		if toolUseID.Valid {
			row.call.ToolUseID = toolUseID.String
		}
		if inputJSON.Valid {
			row.call.InputJSON = inputJSON.String
		}
		if skillName.Valid {
			row.call.SkillName = skillName.String
		}
		if resultLen.Valid {
			row.call.ResultContentLength = int(resultLen.Int64)
		}
		if resultContent.Valid {
			row.call.ResultContent = resultContent.String
		}
		if subagentSessionID.Valid {
			row.call.SubagentSessionID = subagentSessionID.String
		}
		if filePath.Valid {
			row.call.FilePath = filePath.String
		}
		if callIndex.Valid {
			row.call.CallIndex = int(callIndex.Int64)
		}
		if row.call.RepositoryTouches, err = projectdb.DecodeArtifactRepositoryTouches(touches.String); err != nil {
			_ = rows.Close()
			return fmt.Errorf("loading artifact repository touches: %w", err)
		}
		// Older peers would charge a reply to repositories named only in command text.
		row.call.RepositoryTouches, _ = db.SplitShellTouches(row.call.RepositoryTouches)
		toolCalls = append(toolCalls, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterating bounded artifact tool calls: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing bounded artifact tool calls: %w", err)
	}
	if len(toolCalls) > limits.SessionToolCalls {
		return artifactExportLimitf(
			"session %s tool call count exceeds %d",
			sessionID, limits.SessionToolCalls,
		)
	}
	sort.Slice(toolCalls, func(i, j int) bool {
		if toolCalls[i].call.MessageID != toolCalls[j].call.MessageID {
			return toolCalls[i].call.MessageID < toolCalls[j].call.MessageID
		}
		if toolCalls[i].call.CallIndex != toolCalls[j].call.CallIndex {
			return toolCalls[i].call.CallIndex < toolCalls[j].call.CallIndex
		}
		return toolCalls[i].rowID < toolCalls[j].rowID
	})
	for _, row := range toolCalls {
		if messageIndex, ok := messageByID[row.call.MessageID]; ok {
			messages[messageIndex].ToolCalls = append(
				messages[messageIndex].ToolCalls, row.call,
			)
		}
	}

	type resultEventRow struct {
		rowID          int64
		messageOrdinal int
		callIndex      int
		event          db.ToolResultEvent
	}
	rows, err = tx.QueryContext(ctx, `
		SELECT id, tool_call_message_ordinal, call_index,
			tool_use_id, agent_id, subagent_session_id,
			source, status, content, content_length,
			timestamp, event_index
		FROM tool_result_events
		WHERE session_id = ?
		LIMIT ?`, sessionID, limits.SessionResultEvents+1)
	if err != nil {
		return fmt.Errorf("loading bounded artifact result events: %w", err)
	}
	defer rows.Close()
	resultEvents := make([]resultEventRow, 0)
	for rows.Next() {
		var row resultEventRow
		var toolUseID, agentID, subagentSessionID, timestamp sql.NullString
		if err := rows.Scan(
			&row.rowID, &row.messageOrdinal, &row.callIndex,
			&toolUseID, &agentID, &subagentSessionID,
			&row.event.Source, &row.event.Status, &row.event.Content,
			&row.event.ContentLength, &timestamp, &row.event.EventIndex,
		); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scanning bounded artifact result event: %w", err)
		}
		if toolUseID.Valid {
			row.event.ToolUseID = toolUseID.String
		}
		if agentID.Valid {
			row.event.AgentID = agentID.String
		}
		if subagentSessionID.Valid {
			row.event.SubagentSessionID = subagentSessionID.String
		}
		if timestamp.Valid {
			row.event.Timestamp = timestamp.String
		}
		resultEvents = append(resultEvents, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterating bounded artifact result events: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing bounded artifact result events: %w", err)
	}
	if len(resultEvents) > limits.SessionResultEvents {
		return artifactExportLimitf(
			"session %s result event count exceeds %d",
			sessionID, limits.SessionResultEvents,
		)
	}
	sort.Slice(resultEvents, func(i, j int) bool {
		if resultEvents[i].messageOrdinal != resultEvents[j].messageOrdinal {
			return resultEvents[i].messageOrdinal < resultEvents[j].messageOrdinal
		}
		if resultEvents[i].callIndex != resultEvents[j].callIndex {
			return resultEvents[i].callIndex < resultEvents[j].callIndex
		}
		if resultEvents[i].event.EventIndex != resultEvents[j].event.EventIndex {
			return resultEvents[i].event.EventIndex < resultEvents[j].event.EventIndex
		}
		return resultEvents[i].rowID < resultEvents[j].rowID
	})
	for _, row := range resultEvents {
		messageIndex, ok := messageByOrdinal[row.messageOrdinal]
		if !ok {
			continue
		}
		tc := db.FindToolCallByIndex(messages[messageIndex].ToolCalls, row.callIndex)
		if tc == nil {
			continue
		}
		tc.ResultEvents = append(tc.ResultEvents, row.event)
	}
	return nil
}

func validateArtifactExportLoadLimits(limits ArtifactExportLoadLimits) error {
	if limits.Messages < 1 || limits.UsageEvents < 1 ||
		limits.MessageToolCalls < 1 || limits.ToolResultEvents < 1 ||
		limits.SessionToolCalls < 1 || limits.SessionResultEvents < 1 ||
		limits.MessageBytes < 1 || limits.UsageBytes < 1 {
		return errors.New("artifact export load limits must all be positive")
	}
	if limits.Messages == math.MaxInt || limits.UsageEvents == math.MaxInt ||
		limits.SessionToolCalls == math.MaxInt ||
		limits.SessionResultEvents == math.MaxInt {
		return errors.New("artifact export load limits must permit a limit-plus-one probe")
	}
	return nil
}

func preflightArtifactExportTx(
	ctx context.Context, tx *sql.Tx, sessionID string, limits ArtifactExportLoadLimits,
) error {
	messageBytes, err := preflightArtifactMessagesTx(ctx, tx, sessionID, limits)
	if err != nil {
		return err
	}
	nestedBytes, err := preflightArtifactToolCallsTx(ctx, tx, sessionID, limits)
	if err != nil {
		return err
	}
	resultBytes, err := preflightArtifactResultEventsTx(ctx, tx, sessionID, limits)
	if err != nil {
		return err
	}
	totalBytes, exceeded := addArtifactExportBytes(0, messageBytes, limits.MessageBytes)
	if !exceeded {
		totalBytes, exceeded = addArtifactExportBytes(
			totalBytes, nestedBytes, limits.MessageBytes,
		)
	}
	if !exceeded {
		_, exceeded = addArtifactExportBytes(
			totalBytes, resultBytes, limits.MessageBytes,
		)
	}
	if exceeded {
		return artifactExportLimitf(
			"session %s raw message bytes exceed %d", sessionID, limits.MessageBytes,
		)
	}
	return preflightArtifactUsageTx(ctx, tx, sessionID, limits)
}

func artifactDialogueIsSubsequence(content, dialogue string) bool {
	pos := 0
	for i := range len(dialogue) {
		if pos >= len(content) || content[pos] != dialogue[i] {
			offset := strings.IndexByte(content[pos:], dialogue[i])
			if offset < 0 {
				return false
			}
			pos += offset
		}
		pos++
	}
	return true
}

func preflightArtifactMessagesTx(
	ctx context.Context, tx *sql.Tx, sessionID string, limits ArtifactExportLoadLimits,
) (int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, ordinal, `+artifactMessageRawBytesSQL+`,
		CASE WHEN role = 'user' AND dialogue_text <> content
			AND length(CAST(dialogue_text AS BLOB)) <= length(CAST(content AS BLOB))
			AND length(CAST(content AS BLOB)) <= ? THEN content END,
		CASE WHEN role = 'user' AND dialogue_text <> content
			AND length(CAST(dialogue_text AS BLOB)) <= length(CAST(content AS BLOB))
			AND length(CAST(content AS BLOB)) <= ? THEN dialogue_text END
		FROM messages WHERE session_id = ? LIMIT ?`,
		limits.MessageBytes, limits.MessageBytes, sessionID, limits.Messages+1,
	)
	if err != nil {
		return 0, fmt.Errorf("preflighting artifact messages: %w", err)
	}
	defer rows.Close()
	var count int
	var totalBytes int64
	for rows.Next() {
		var id int64
		var ordinal int
		var rawBytes int64
		var content, dialogue sql.NullString
		if err := rows.Scan(&id, &ordinal, &rawBytes, &content, &dialogue); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scanning artifact message preflight: %w", err)
		}
		count++
		if count > limits.Messages {
			return 0, closeArtifactPreflightAtLimit(rows, artifactExportLimitf(
				"session %s message count exceeds %d", sessionID, limits.Messages,
			))
		}
		if dialogue.Valid && !artifactDialogueIsSubsequence(content.String, dialogue.String) {
			rawBytes += int64(len(dialogue.String))
		}
		var exceeded bool
		totalBytes, exceeded = addArtifactExportBytes(
			totalBytes, rawBytes, limits.MessageBytes,
		)
		if exceeded {
			return 0, closeArtifactPreflightAtLimit(rows, artifactExportLimitf(
				"session %s raw message bytes exceed %d",
				sessionID, limits.MessageBytes,
			))
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("iterating artifact message preflight: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("closing artifact message preflight: %w", err)
	}
	return totalBytes, nil
}

func preflightArtifactToolCallsTx(
	ctx context.Context, tx *sql.Tx, sessionID string, limits ArtifactExportLoadLimits,
) (int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT message_id, `+artifactToolCallRawBytesSQL+`
		FROM tool_calls WHERE session_id = ? LIMIT ?`,
		sessionID, limits.SessionToolCalls+1,
	)
	if err != nil {
		return 0, fmt.Errorf("preflighting artifact tool calls: %w", err)
	}
	defer rows.Close()
	perMessage := make(map[int64]int)
	var count int
	var totalBytes int64
	for rows.Next() {
		var messageID int64
		var rawBytes int64
		if err := rows.Scan(&messageID, &rawBytes); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scanning artifact tool call preflight: %w", err)
		}
		count++
		perMessage[messageID]++
		if count > limits.SessionToolCalls {
			return 0, closeArtifactPreflightAtLimit(rows, artifactExportLimitf(
				"session %s tool call count exceeds %d",
				sessionID, limits.SessionToolCalls,
			))
		}
		if perMessage[messageID] > limits.MessageToolCalls {
			return 0, closeArtifactPreflightAtLimit(rows, artifactExportLimitf(
				"session %s message tool call count exceeds %d",
				sessionID, limits.MessageToolCalls,
			))
		}
		var exceeded bool
		totalBytes, exceeded = addArtifactExportBytes(
			totalBytes, rawBytes, limits.MessageBytes,
		)
		if exceeded {
			return 0, closeArtifactPreflightAtLimit(rows, artifactExportLimitf(
				"session %s raw message bytes exceed %d",
				sessionID, limits.MessageBytes,
			))
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("iterating artifact tool call preflight: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("closing artifact tool call preflight: %w", err)
	}
	return totalBytes, nil
}

func preflightArtifactResultEventsTx(
	ctx context.Context, tx *sql.Tx, sessionID string, limits ArtifactExportLoadLimits,
) (int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT tool_call_message_ordinal, call_index,
		       `+artifactResultEventRawBytesSQL+`
		FROM tool_result_events WHERE session_id = ? LIMIT ?`,
		sessionID, limits.SessionResultEvents+1,
	)
	if err != nil {
		return 0, fmt.Errorf("preflighting artifact result events: %w", err)
	}
	defer rows.Close()
	type callKey struct {
		messageOrdinal int
		callIndex      int
	}
	perCall := make(map[callKey]int)
	var count int
	var totalBytes int64
	for rows.Next() {
		var key callKey
		var rawBytes int64
		if err := rows.Scan(&key.messageOrdinal, &key.callIndex, &rawBytes); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scanning artifact result event preflight: %w", err)
		}
		count++
		perCall[key]++
		if count > limits.SessionResultEvents {
			return 0, closeArtifactPreflightAtLimit(rows, artifactExportLimitf(
				"session %s result event count exceeds %d",
				sessionID, limits.SessionResultEvents,
			))
		}
		if perCall[key] > limits.ToolResultEvents {
			return 0, closeArtifactPreflightAtLimit(rows, artifactExportLimitf(
				"session %s tool result event count exceeds %d",
				sessionID, limits.ToolResultEvents,
			))
		}
		var exceeded bool
		totalBytes, exceeded = addArtifactExportBytes(
			totalBytes, rawBytes, limits.MessageBytes,
		)
		if exceeded {
			return 0, closeArtifactPreflightAtLimit(rows, artifactExportLimitf(
				"session %s raw message bytes exceed %d",
				sessionID, limits.MessageBytes,
			))
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("iterating artifact result event preflight: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("closing artifact result event preflight: %w", err)
	}
	return totalBytes, nil
}

func preflightArtifactUsageTx(
	ctx context.Context, tx *sql.Tx, sessionID string, limits ArtifactExportLoadLimits,
) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+artifactUsageRawBytesSQL+`
		FROM usage_events WHERE session_id = ? LIMIT ?`,
		sessionID, limits.UsageEvents+1,
	)
	if err != nil {
		return fmt.Errorf("preflighting artifact usage events: %w", err)
	}
	defer rows.Close()
	var count int
	var totalBytes int64
	for rows.Next() {
		var rawBytes int64
		if err := rows.Scan(&rawBytes); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scanning artifact usage preflight: %w", err)
		}
		count++
		if count > limits.UsageEvents {
			return closeArtifactPreflightAtLimit(rows, artifactExportLimitf(
				"session %s usage event count exceeds %d",
				sessionID, limits.UsageEvents,
			))
		}
		var exceeded bool
		totalBytes, exceeded = addArtifactExportBytes(
			totalBytes, rawBytes, limits.UsageBytes,
		)
		if exceeded {
			return closeArtifactPreflightAtLimit(rows, artifactExportLimitf(
				"session %s raw usage bytes exceed %d",
				sessionID, limits.UsageBytes,
			))
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterating artifact usage preflight: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing artifact usage preflight: %w", err)
	}
	return nil
}

func closeArtifactPreflightAtLimit(rows *sql.Rows, limitErr error) error {
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing artifact preflight at limit: %w", err)
	}
	return limitErr
}

func addArtifactExportBytes(current, additional, limit int64) (int64, bool) {
	if current > limit || additional < 0 || additional > limit-current {
		return current, true
	}
	return current + additional, false
}

func artifactExportLimitf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrArtifactExportLimit, fmt.Sprintf(format, args...))
}
