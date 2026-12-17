package db

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/secrets"
)

// StripImagesFilter scopes the existing rows changed by image cleanup.
type StripImagesFilter struct {
	Project string
	Before  string
}

// StripImagesProjectReport contains image cleanup totals for one project.
type StripImagesProjectReport struct {
	Project      string `json:"project"`
	Sessions     int    `json:"sessions"`
	Changed      int    `json:"changed"`
	Payloads     int64  `json:"payloads"`
	StoredBytes  int64  `json:"stored_bytes"`
	DecodedBytes int64  `json:"decoded_bytes"`
}

// StripImagesReport separates stored column bytes from decoded image bytes.
type StripImagesReport struct {
	Sessions     int                        `json:"sessions"`
	Changed      int                        `json:"changed"`
	Payloads     int64                      `json:"payloads"`
	StoredBytes  int64                      `json:"stored_bytes"`
	DecodedBytes int64                      `json:"decoded_bytes"`
	Projects     []StripImagesProjectReport `json:"projects"`
}

type stripImageSession struct {
	id      string
	project string
}

// PreviewStripToolImages reports selected stored rows without writing them.
func (db *DB) PreviewStripToolImages(
	ctx context.Context, filter StripImagesFilter,
) (StripImagesReport, error) {
	return db.scanToolImages(ctx, filter, countStrippable, true, nil)
}

// StripToolImages transforms selected sessions one at a time. The caller owns
// the archive write lock before invoking this method.
func (db *DB) StripToolImages(
	ctx context.Context, filter StripImagesFilter,
) (StripImagesReport, error) {
	if err := db.requireWritable(); err != nil {
		return StripImagesReport{}, err
	}
	report, err := db.scanToolImages(ctx, filter, countStrippable, true, func(
		ctx context.Context, session stripImageSession,
	) (bool, error) {
		changed, err := db.stripStoredToolResultRows(ctx, session.id)
		if err != nil {
			return false, fmt.Errorf(
				"stripping tool results for %s: %w", session.id, err,
			)
		}
		return changed, nil
	})
	if err != nil {
		return report, err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	return report, db.removeUnreferencedAssets(ctx)
}

// StripToolImagesForSessions projects only the supplied copied sessions during
// resync. The caller owns the archive write lock; an empty list does no work.
func (db *DB) StripToolImagesForSessions(ctx context.Context, sessionIDs []string) error {
	if err := db.requireWritable(); err != nil {
		return err
	}
	for _, id := range sessionIDs {
		stats, err := db.toolImageStats(ctx, id, countStrippable, true)
		if err != nil {
			return err
		}
		if stats.Payloads == 0 {
			continue
		}
		if _, err := db.stripStoredToolResultRows(ctx, id); err != nil {
			return fmt.Errorf("stripping copied tool results for %s: %w", id, err)
		}
	}
	return nil
}

// storedToolResultProjection transforms one stored result-content string.
// A returned error aborts the session transaction.
type storedToolResultProjection func(string) (string, error)

// stripStoredToolResultRows is a wrapper over rewriteStoredToolResultRows
// that applies the strip projection: StripToolResultImages, discarding stats.
func (db *DB) stripStoredToolResultRows(
	ctx context.Context, sessionID string,
) (bool, error) {
	return db.rewriteStoredToolResultRows(ctx, sessionID, func(content string) (string, error) {
		projected, _ := StripToolResultImages(content)
		return projected, nil
	}, true)
}

func soleProjectedToolResultContent(contents []string) (string, bool) {
	var sole string
	for _, content := range contents {
		if content == "" {
			continue
		}
		if sole != "" {
			return "", false
		}
		sole = content
	}
	return sole, sole != ""
}

// rewriteStoredToolResultRows rewrites both stored tool-result tables in one
// transaction using the given projection. Direct row updates preserve event
// coordinates and metadata. The projection is called once per stored content
// string; a projection error closes the open Rows and aborts the transaction.
func (db *DB) rewriteStoredToolResultRows(
	ctx context.Context, sessionID string, project storedToolResultProjection, stripPrompts bool,
) (bool, error) {
	db.mu.Lock()
	defer db.mu.Unlock()

	tx, err := db.getWriter().BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("beginning tool result strip: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	oldHashes, err := tx.QueryContext(ctx, `SELECT DISTINCT image_hash FROM image_text_occurrences WHERE session_id=?`, sessionID)
	if err != nil {
		return false, err
	}
	hashes, err := scanStrings(oldHashes)
	if err != nil {
		return false, err
	}
	queueGenerationBefore, queueExistedBefore, err := artifactExportGenerationTx(
		tx, sessionID,
	)
	if err != nil {
		return false, err
	}
	var pendingRecallRevocations recallEvidenceRevocationEvents

	type storedToolResultKey struct {
		messageOrdinal int
		callIndex      int
	}
	type contentUpdate struct {
		id      int64
		content string
		length  int
		key     storedToolResultKey
	}
	calls := make([]contentUpdate, 0)
	allCalls := make([]contentUpdate, 0)
	eventContents := make(map[storedToolResultKey][]string)
	callRows, err := tx.QueryContext(ctx, `
		SELECT tc.id, COALESCE(tc.result_content, ''),
		       COALESCE(tc.result_content_length, 0),
		       COALESCE((SELECT ordinal FROM messages WHERE id = tc.message_id), -1),
		       COALESCE(tc.call_index, 0)
		FROM tool_calls tc
		WHERE session_id = ?`, sessionID)
	if err != nil {
		return false, fmt.Errorf("reading tool calls: %w", err)
	}
	defer callRows.Close()
	for callRows.Next() {
		var update contentUpdate
		if err := callRows.Scan(
			&update.id, &update.content, &update.length,
			&update.key.messageOrdinal, &update.key.callIndex,
		); err != nil {
			callRows.Close()
			return false, fmt.Errorf("scanning tool call: %w", err)
		}
		allCalls = append(allCalls, update)
		projected, err := project(update.content)
		if err != nil {
			callRows.Close()
			return false, err
		}
		if projected != update.content {
			update.content = projected
			update.length = ResolveResultContentLength(projected, update.length)
			calls = append(calls, update)
		}
	}
	if err := callRows.Err(); err != nil {
		callRows.Close()
		return false, fmt.Errorf("iterating tool calls: %w", err)
	}
	callRows.Close()

	eventRows, err := tx.QueryContext(ctx, `
		SELECT rowid, tool_call_message_ordinal, call_index,
		       content, content_length
		FROM tool_result_events
		WHERE session_id = ?`, sessionID)
	if err != nil {
		return false, fmt.Errorf("reading tool result events: %w", err)
	}
	defer eventRows.Close()
	events := make([]contentUpdate, 0)
	for eventRows.Next() {
		var update contentUpdate
		if err := eventRows.Scan(
			&update.id, &update.key.messageOrdinal, &update.key.callIndex,
			&update.content, &update.length,
		); err != nil {
			eventRows.Close()
			return false, fmt.Errorf("scanning tool result event: %w", err)
		}
		projected, err := project(update.content)
		if err != nil {
			eventRows.Close()
			return false, err
		}
		eventContents[update.key] = append(
			eventContents[update.key], projected,
		)
		if projected != update.content {
			update.content = projected
			update.length = ResolveResultContentLength(projected, update.length)
			events = append(events, update)
		}
	}
	if err := eventRows.Err(); err != nil {
		eventRows.Close()
		return false, fmt.Errorf("iterating tool result events: %w", err)
	}
	eventRows.Close()
	for i := range calls {
		if calls[i].content == "" {
			continue
		}
		sole, ok := soleProjectedToolResultContent(eventContents[calls[i].key])
		if ok && calls[i].content == sole {
			calls[i].length = len(calls[i].content)
			calls[i].content = ""
		}
	}
	callIndexes := make(map[int64]int, len(calls))
	for i := range calls {
		callIndexes[calls[i].id] = i
	}
	for _, call := range allCalls {
		sole, ok := soleProjectedToolResultContent(eventContents[call.key])
		if call.content != "" || !ok {
			continue
		}
		length := len(sole)
		if call.length == length {
			continue
		}
		call.length = length
		if i, ok := callIndexes[call.id]; ok {
			calls[i] = call
		} else {
			callIndexes[call.id] = len(calls)
			calls = append(calls, call)
		}
	}

	type promptUpdate struct {
		id      int64
		message Message
	}
	prompts := make([]promptUpdate, 0)
	if stripPrompts {
		rows, err := tx.QueryContext(ctx, `SELECT id, content, dialogue_text FROM messages WHERE session_id = ? AND role = 'user'`, sessionID)
		if err != nil {
			return false, err
		}
		for rows.Next() {
			var update promptUpdate
			update.message.Role = "user"
			if err := rows.Scan(&update.id, &update.message.Content, &update.message.DialogueText); err != nil {
				rows.Close()
				return false, err
			}
			projected := stripUserMessageImages([]Message{update.message})[0]
			if projected.Content != update.message.Content || (projected.DialogueText != nil && update.message.DialogueText != nil && *projected.DialogueText != *update.message.DialogueText) {
				update.message = projected
				prompts = append(prompts, update)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return false, err
		}
		rows.Close()
	}
	for _, update := range prompts {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET content = ?, content_length = ?, dialogue_text = ? WHERE id = ?`, update.message.Content, update.message.ContentLength, update.message.DialogueText, update.id); err != nil {
			return false, err
		}
	}
	if len(calls) == 0 && len(events) == 0 && len(prompts) == 0 {
		return false, nil
	}
	for _, update := range calls {
		if _, err := tx.ExecContext(ctx, `
			UPDATE tool_calls
			SET result_content = ?, result_content_length = ?
			WHERE id = ?`, update.content, update.length, update.id); err != nil {
			return false, fmt.Errorf("updating orphaned tool call: %w", err)
		}
	}
	for _, update := range events {
		if _, err := tx.ExecContext(ctx, `
			UPDATE tool_result_events
			SET content = ?, content_length = ?
			WHERE rowid = ?`, update.content, update.length, update.id); err != nil {
			return false, fmt.Errorf("updating orphaned tool result event: %w", err)
		}
	}
	for _, update := range events {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tool_call_occurrence_agent_state WHERE session_id=? AND message_ordinal=? AND call_index=?`, sessionID, update.key.messageOrdinal, update.key.callIndex); err != nil {
			return false, fmt.Errorf("invalidating tool result coordinates: %w", err)
		}
	}
	if err := bumpTranscriptRevisionTx(tx, sessionID); err != nil {
		return false, err
	}
	if err := refreshImageTextOccurrencesTx(tx, sessionID); err != nil {
		return false, err
	}
	if err := reconcileRecallEvidenceForSessionTx(
		ctx, tx, sessionID, &pendingRecallRevocations,
	); err != nil {
		return false, err
	}
	if err := resetIncrementalMarkerTx(tx, sessionID); err != nil {
		return false, err
	}
	if err := updateSessionAutomationFromMessagesTx(tx, sessionID); err != nil {
		return false, err
	}
	// Re-scan the projected transcript inside the same transaction. Keeping
	// old offsets would make --reveal point at the wrong bytes; clearing all
	// findings would hide detections in text that image removal preserved.
	findings, leakCount, err := scanStoredSecretFindingsTx(ctx, tx, sessionID)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := replaceSecretFindingsTx(tx, sessionID, findings, leakCount, secrets.RulesVersion()); err != nil {
		return false, err
	}
	if err := invalidateSessionSignalsTx(ctx, tx, sessionID); err != nil {
		return false, err
	}
	if err := enqueueArtifactExportIfGenerationUnchangedTx(
		tx, sessionID, queueGenerationBefore, queueExistedBefore,
	); err != nil {
		return false, err
	}
	for _, hash := range hashes {
		if _, err := tx.ExecContext(ctx, `DELETE FROM image_text_cache WHERE image_hash=? AND NOT EXISTS (SELECT 1 FROM image_text_occurrences WHERE image_hash=?)`, hash, hash); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("committing tool result strip: %w", err)
	}
	db.notifyUsageSessions([]string{sessionID})
	pendingRecallRevocations.flush()
	return true, nil
}

func (db *DB) scanToolImages(
	ctx context.Context,
	filter StripImagesFilter,
	count func(string) ToolImageStats,
	prompts bool,
	apply func(context.Context, stripImageSession) (bool, error),
) (StripImagesReport, error) {
	sessions, err := db.stripImageSessions(ctx, filter, prompts)
	if err != nil {
		return StripImagesReport{}, err
	}
	report := StripImagesReport{
		Projects: make([]StripImagesProjectReport, 0),
	}
	byProject := make(map[string]*StripImagesProjectReport)
	for _, session := range sessions {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		stats, err := db.toolImageStats(ctx, session.id, count, prompts)
		if err != nil {
			return report, err
		}
		if stats.Payloads == 0 {
			continue
		}
		changed := true
		if apply != nil {
			changed, err = apply(ctx, session)
			if err != nil {
				return report, err
			}
		}
		// Only include sessions whose transaction succeeded in partial reports.
		project := byProject[session.project]
		if project == nil {
			report.Projects = append(report.Projects, StripImagesProjectReport{
				Project: session.project,
			})
			project = &report.Projects[len(report.Projects)-1]
			byProject[session.project] = project
		}
		project.Sessions++
		report.Sessions++
		if changed {
			project.Changed++
			report.Changed++
		}
		project.Payloads += stats.Payloads
		project.StoredBytes += stats.StoredBytes
		project.DecodedBytes += stats.DecodedBytes
		report.Payloads += stats.Payloads
		report.StoredBytes += stats.StoredBytes
		report.DecodedBytes += stats.DecodedBytes
	}
	sort.Slice(report.Projects, func(i, j int) bool {
		return report.Projects[i].Project < report.Projects[j].Project
	})
	return report, nil
}

func (db *DB) stripImageSessions(
	ctx context.Context, filter StripImagesFilter, prompts bool,
) ([]stripImageSession, error) {
	if filter.Before != "" {
		if _, err := time.Parse("2006-01-02", filter.Before); err != nil {
			return nil, fmt.Errorf(
				"invalid --before date %q, expected YYYY-MM-DD",
				filter.Before,
			)
		}
	}
	where := `(EXISTS (SELECT 1 FROM tool_calls tc
		WHERE tc.session_id = s.id
		  AND tc.result_content IS NOT NULL
		  AND tc.result_content <> '')
		OR EXISTS (SELECT 1 FROM tool_result_events ev
		WHERE ev.session_id = s.id
		  AND ev.content IS NOT NULL
		  AND ev.content <> ''))`
	if prompts {
		where = "(" + where + " OR EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id AND m.role = 'user' AND (m.content LIKE '![image](asset://%' OR m.content LIKE '![image](data:image/%' OR m.content LIKE '[image unavailable]%' OR m.dialogue_text LIKE '![image](asset://%' OR m.dialogue_text LIKE '![image](data:image/%' OR m.dialogue_text LIKE '[image unavailable]%')))"
	}
	args := []any{}
	if filter.Project != "" {
		where += ` AND s.project LIKE ? ESCAPE '\'`
		args = append(args, "%"+escapeLike(filter.Project)+"%")
	}
	if filter.Before != "" {
		where += " AND COALESCE(NULLIF(s.ended_at, ''), NULLIF(s.started_at, ''), s.created_at) < ?"
		args = append(args, filter.Before)
	}
	query := `SELECT s.id, s.project
		FROM sessions s
		WHERE ` + where + `
		ORDER BY s.project, s.id`
	rows, err := db.getReader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("finding image cleanup sessions: %w", err)
	}
	defer rows.Close()
	var sessions []stripImageSession
	for rows.Next() {
		var session stripImageSession
		if err := rows.Scan(&session.id, &session.project); err != nil {
			return nil, fmt.Errorf("scanning image cleanup session: %w", err)
		}
		sessions = append(sessions, session)
	}
	return sessions, rows.Err()
}

func (db *DB) toolImageStats(
	ctx context.Context, sessionID string, count func(string) ToolImageStats, prompts bool,
) (ToolImageStats, error) {
	var stats ToolImageStats
	rows, err := db.getReader().QueryContext(ctx, `
		SELECT COALESCE(result_content, '')
		FROM tool_calls
		WHERE session_id = ?
		UNION ALL
		SELECT content
		FROM tool_result_events
		WHERE session_id = ?`, sessionID, sessionID)
	if err != nil {
		return ToolImageStats{}, fmt.Errorf("reading tool result bytes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			return ToolImageStats{}, fmt.Errorf("scanning tool result bytes: %w", err)
		}
		found := count(content)
		stats.Payloads += found.Payloads
		stats.StoredBytes += found.StoredBytes
		stats.DecodedBytes += found.DecodedBytes
	}
	if err := rows.Err(); err != nil {
		return ToolImageStats{}, fmt.Errorf("iterating tool result bytes: %w", err)
	}
	if prompts {
		rows, err := db.getReader().QueryContext(ctx, `SELECT content, dialogue_text FROM messages WHERE session_id = ? AND role = 'user'`, sessionID)
		if err != nil {
			return ToolImageStats{}, err
		}
		defer rows.Close()
		for rows.Next() {
			var content string
			var dialogue *string
			if err := rows.Scan(&content, &dialogue); err != nil {
				return ToolImageStats{}, err
			}
			_, count := parser.StripUserImageLines(content)
			if count == 0 && dialogue != nil {
				content = *dialogue
				_, count = parser.StripUserImageLines(content)
			}
			stats.Payloads += int64(count)
			_, lines := parser.SplitUserImageLines(content)
			for line := range strings.SplitSeq(lines, "\n") {
				if _, count := parser.StripUserImageLines(line); count == 0 {
					continue
				}
				if uri, ok := strings.CutPrefix(line, "![image](data:"); ok && strings.HasSuffix(uri, ")") {
					uri = "data:" + strings.TrimSuffix(uri, ")")
					_, decoded, stored, ok := decodeInlineImageURL(jsontext.Value(strconv.Quote(uri)))
					if ok {
						stats.StoredBytes += stored
						stats.DecodedBytes += decoded
					}
				}
			}
		}
		if err := rows.Err(); err != nil {
			return ToolImageStats{}, err
		}
	}
	return stats, nil
}

func countStrippable(content string) ToolImageStats {
	_, stats := StripToolResultImages(content)
	return stats
}

// ProjectToolImagesForSessions rewrites copied sessions before replacement publication.
func (db *DB) ProjectToolImagesForSessions(ctx context.Context, sessionIDs []string) error {
	if db.ToolResultImages() == config.ToolResultImagesDrop {
		return db.StripToolImagesForSessions(ctx, sessionIDs)
	}
	if db.ArchiveContent().OmitsToolContent() {
		return nil
	}
	switch db.ToolResultImages() {
	case config.ToolResultImagesKeep:
		return nil
	case config.ToolResultImagesOffload:
		if err := db.requireWritable(); err != nil {
			return err
		}
		for _, id := range sessionIDs {
			if _, err := db.rewriteStoredToolResultRows(ctx, id, func(content string) (string, error) {
				return ProjectToolResultImageContent(content, db.ToolResultImages(), db.AssetsDir()), nil
			}, false); err != nil {
				return err
			}
		}
	}
	return nil
}
