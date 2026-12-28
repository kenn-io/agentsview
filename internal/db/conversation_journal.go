package db

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"strings"

	"go.kenn.io/agentsview/internal/export"
)

const ConversationRevisionKey = "conversation_publication_revision"

// ConversationSession describes the session independently of optional usage summaries.
// MachineID and DisplayName are present only when requested. MachineID uses
// the change stream's originating machine identities; DisplayName is the
// session's name as the session list shows it, with secrets masked, and is
// empty when the session has none.
type ConversationSession struct {
	Agent       string `json:"agent"`
	Automation  string `json:"automation"`
	MachineID   string `json:"machine_id,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

type ConversationChange struct {
	Locality  string                  `json:"locality,omitempty"`
	Session   *ConversationSession    `json:"session,omitempty"`
	Type      string                  `json:"type"`
	SessionID string                  `json:"session_id"`
	MessageID string                  `json:"message_id"`
	Revision  string                  `json:"revision"`
	Ordinal   int                     `json:"ordinal"`
	Role      string                  `json:"role"`
	Timestamp *string                 `json:"timestamp"`
	Deleted   bool                    `json:"deleted"`
	Gap       string                  `json:"gap,omitempty"`
	Digest    string                  `json:"digest"`
	TextBytes int64                   `json:"text_bytes"`
	Project   export.ProjectReference `json:"project"`
	// ToolSummary is set on a live tool_summary change whose calls are stored.
	ToolSummary  *ConversationToolSummary  `json:"tool_summary,omitempty"`
	Repositories []export.ProjectReference `json:"repositories,omitzero"`
}

const ConversationChangeColumns = `session_id, message_id, CAST(revision AS TEXT), ordinal,
	role, NULLIF(timestamp,''), deleted, gap, digest, text_bytes`

type conversationRow struct {
	ConversationChange
	sourceID         string
	body             *string
	hasStoredBody    bool
	visibleDigest    string
	visibleTextBytes int64
	visibleGap       string
}

// conversationRowsFromTx returns the live projection rows at or after
// fromOrdinal.
func conversationRowsFromTx(tx transactionQueries, sessionID string, fromOrdinal int) ([]conversationRow, error) {
	rows, err := tx.Query(`SELECT `+ConversationChangeColumns+`, source_id,visible_digest,visible_text_bytes,visible_gap,body IS NOT NULL FROM conversation_messages WHERE session_id = ? AND removed = 0 AND ordinal >= ? ORDER BY ordinal`, sessionID, fromOrdinal)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []conversationRow
	for rows.Next() {
		var row conversationRow
		if err := rows.Scan(&row.SessionID, &row.MessageID, &row.Revision, &row.Ordinal, &row.Role, &row.Timestamp, &row.Deleted, &row.Gap, &row.Digest, &row.TextBytes, &row.sourceID, &row.visibleDigest, &row.visibleTextBytes, &row.visibleGap, &row.hasStoredBody); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func conversationRowFromMessage(m Message) (conversationRow, bool) {
	if m.IsSystem || m.Role != "user" && m.Role != "assistant" || m.SourceSubtype == "tool_result" {
		return conversationRow{}, false
	}
	row := conversationRow{Type: "message", SessionID: m.SessionID, Ordinal: m.Ordinal, Role: m.Role, Timestamp: OptionalStringPtr(m.Timestamp), sourceID: m.SourceUUID}
	switch {
	case m.DialogueText == nil:
		row.visibleGap = "visible_text_unavailable"
	case *m.DialogueText == "":
		row.visibleGap = "no_visible_text"
	default:
		visible := SanitizeUTF8(*m.DialogueText)
		sum := sha256.Sum256([]byte(visible))
		row.visibleDigest, row.visibleTextBytes = hex.EncodeToString(sum[:]), int64(len(visible))
	}
	if m.Content == "" {
		row.Gap = "visible_text_unavailable"
	} else {
		row.body = new(SanitizeUTF8(m.Content))
		digest := sha256.Sum256([]byte(*row.body))
		row.Digest, row.TextBytes = hex.EncodeToString(digest[:]), int64(len(*row.body))
		if row.sourceID == "" {
			row.Gap = "identity_unavailable"
		}
	}
	return row, true
}

// ReconcileConversationMessagesTx runs before physical row replacement. Only
// native source identity or an unchanged complete projection preserves IDs;
// content digests are equality evidence, never logical message identifiers.
func ReconcileConversationMessagesTx(tx transactionQueries, sessionID string, msgs []Message, replace, usageOnly bool) error {
	return reconcileConversationRangeTx(tx, sessionID, msgs, replace, usageOnly, math.MinInt)
}

// reconcileConversationRangeTx reconciles the projection for a replacement
// of only the rows at or after fromOrdinal; rows below it are kept as
// stored. The whole-session reconciler is the same call with no lower bound.
func reconcileConversationRangeTx(tx transactionQueries, sessionID string, msgs []Message, replace, usageOnly bool, fromOrdinal int) error {
	if replace {
		if err := fillPendingConversationUsageKeysTx(tx, sessionID, fromOrdinal); err != nil {
			return err
		}
	}
	if replace && usageOnly {
		// Usage storage omits messages and text, so its projection cannot prove
		// deletion or changed identity. Preserve existing IDs as policy gaps;
		// the session gap covers activity without retained message records.
		return ClearUsageOnlyConversationTx(tx, sessionID)
	}
	active, err := ConversationExportActiveTx(tx)
	if err != nil {
		return err
	}
	if active {
		if err := projectConversationMessagesTx(tx, sessionID, msgs, replace, usageOnly, fromOrdinal); err != nil {
			return err
		}
	}
	if replace && !usageOnly {
		var hadGap, deleted bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM conversation_session_changes WHERE session_id=? AND gap='archive_content_excluded'),
		 COALESCE((SELECT deleted_at IS NOT NULL FROM sessions WHERE id=?),1)`, sessionID, sessionID).Scan(&hadGap, &deleted); err != nil {
			return err
		}
		if hadGap {
			return PutConversationSessionChangeTx(tx, sessionID, "", deleted)
		}
	}
	return nil
}

// projectConversationMessagesTx writes the message rows of an active archive
// at or after fromOrdinal.
func projectConversationMessagesTx(tx transactionQueries, sessionID string, msgs []Message, replace, usageOnly bool, fromOrdinal int) error {
	incoming := make([]conversationRow, 0)
	counts := map[string]int{}
	for _, msg := range msgs {
		msg.SessionID = sessionID
		row, ok := conversationRowFromMessage(msg)
		if !ok || usageOnly && IsUsageReplyBoundary(msg) {
			continue
		}
		incoming = append(incoming, row)
		if row.sourceID != "" {
			counts[row.sourceID]++
		}
	}
	var old []conversationRow
	var err error
	if replace {
		old, err = conversationRowsFromTx(tx, sessionID, fromOrdinal)
		if err != nil {
			return err
		}
	}
	// A gained source ID proves identity only if no live row or tombstone
	// already owns it.
	matches := func(previous, row conversationRow) (bool, error) {
		if conversationRowsEqual(previous, row) {
			return true, nil
		}
		if !conversationRowGainsSourceID(previous, row, counts) {
			return false, nil
		}
		var held bool
		err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM conversation_messages WHERE session_id=? AND source_id=?)`,
			sessionID, row.sourceID).Scan(&held)
		return !held, err
	}
	oldByOrdinal := make(map[int]conversationRow, len(old))
	oldSourceCounts := map[string]int{}
	for _, row := range old {
		oldByOrdinal[row.Ordinal] = row
		if row.sourceID != "" {
			oldSourceCounts[row.sourceID]++
		}
	}
	// An unchanged prefix proves a pure append and avoids native-ID lookups.
	equal := replace && len(old) <= len(incoming)
	for i := range old {
		if !equal {
			break
		}
		same, err := matches(old[i], incoming[i])
		if err != nil {
			return err
		}
		if !same || len(old) < len(incoming) && old[i].sourceID != "" && counts[old[i].sourceID] != oldSourceCounts[old[i].sourceID] {
			equal = false
		}
	}
	// Tombstones are absent from old, so only the table can prove a session is new.
	fresh := len(old) == 0
	if fresh {
		if err := tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM conversation_messages WHERE session_id=?)`, sessionID).Scan(&fresh); err != nil {
			return err
		}
	}
	retained := map[string]bool{}
	for i := range incoming {
		row := &incoming[i]
		previous, exists := oldByOrdinal[row.Ordinal]
		keep := equal && i < len(old)
		if !equal && exists && (row.sourceID == "" || previous.sourceID == "") {
			var err error
			keep, err = matches(previous, *row)
			if err != nil {
				return err
			}
		}
		if keep {
			keepConversationIdentity(row, previous)
		} else if row.sourceID != "" && fresh {
			// No stored rows to match, so only in-batch duplicates are ambiguous.
			if counts[row.sourceID] > 1 {
				row.Gap = "identity_ambiguous"
			}
		} else if row.sourceID != "" {
			var count int
			var id string
			var removed bool
			err := tx.QueryRow(`SELECT COUNT(*),COALESCE(MAX(message_id),''),COALESCE(MAX(removed),0)
			 FROM conversation_messages WHERE session_id=? AND source_id=?`, sessionID, row.sourceID).Scan(&count, &id, &removed)
			if err != nil {
				return err
			}
			// A kept row below the range that shares this source ID is an
			// occurrence the whole-session replace would also have counted.
			var kept int
			if fromOrdinal != math.MinInt {
				if err := tx.QueryRow(`SELECT COUNT(*) FROM conversation_messages
				 WHERE session_id=? AND source_id=? AND removed=0 AND ordinal < ?`, sessionID, row.sourceID, fromOrdinal).Scan(&kept); err != nil {
					return err
				}
			}
			if count == 1 && counts[row.sourceID]+kept == 1 && (replace || removed) {
				row.MessageID = id
			} else if count > 0 || counts[row.sourceID]+kept > 1 {
				// A native ID can restore its sole tombstone, but a reused source
				// ID cannot identify which occurrence survived a replacement. A kept
				// occurrence below the range is just as ambiguous.
				if !replace || kept > 0 {
					if _, err := tx.Exec(`UPDATE conversation_messages SET gap='identity_ambiguous' WHERE session_id=? AND source_id=? AND removed=0`, sessionID, row.sourceID); err != nil {
						return err
					}
				}
				row.Gap = "identity_ambiguous"
			}
		}
		if row.MessageID == "" && row.body != nil && replace && len(old) > 0 && row.sourceID == "" && !equal {
			row.Gap = "identity_ambiguous"
		}
		if row.MessageID == "" {
			var id [16]byte
			if _, err := rand.Read(id[:]); err != nil {
				return err
			}
			row.MessageID = hex.EncodeToString(id[:])
		}
		if usageOnly {
			row.Gap = "archive_content_excluded"
		}
		retained[row.MessageID] = true
	}
	for _, row := range old {
		if !retained[row.MessageID] {
			if _, err := tx.Exec(`UPDATE conversation_messages SET deleted = 1, removed = 1, body = NULL WHERE session_id = ? AND message_id = ?`, sessionID, row.MessageID); err != nil {
				return err
			}
		}
	}
	toWrite := incoming
	if replace && len(old) > 0 && len(incoming) > 0 {
		var sessionDeleted bool
		if err := tx.QueryRow(`SELECT COALESCE((SELECT deleted_at IS NOT NULL FROM sessions WHERE id = ?), 0)`, sessionID).Scan(&sessionDeleted); err != nil {
			return err
		}
		toWrite = make([]conversationRow, 0, len(incoming))
		for _, row := range incoming {
			previous, exists := oldByOrdinal[row.Ordinal]
			if exists && previous.MessageID == row.MessageID &&
				!previous.hasStoredBody &&
				previous.Deleted == sessionDeleted &&
				conversationRowsPersistedEqual(previous, row) {
				continue
			}
			toWrite = append(toWrite, row)
		}
	}
	return putConversationRowsTx(tx, toWrite, fresh)
}

func conversationRowsPersistedEqual(a, b conversationRow) bool {
	return conversationRowsEqual(a, b) &&
		a.TextBytes == b.TextBytes &&
		a.Gap == b.Gap &&
		a.visibleDigest == b.visibleDigest &&
		a.visibleTextBytes == b.visibleTextBytes &&
		a.visibleGap == b.visibleGap
}

// keepConversationIdentity retains identity gaps while refreshing policy gaps.
func keepConversationIdentity(row *conversationRow, old conversationRow) {
	row.MessageID = old.MessageID
	gainedSourceID := old.Gap == "identity_unavailable" && row.sourceID != ""
	if old.Gap != "archive_content_excluded" && !gainedSourceID {
		row.Gap = old.Gap
	}
}

// conversationRowGainsSourceID reports whether incoming is the stored row
// with a native source ID it lacked before, unique within the projection.
// Every other projected field must match, so the unchanged projection still
// proves the identity.
func conversationRowGainsSourceID(old, incoming conversationRow, counts map[string]int) bool {
	if old.sourceID != "" || incoming.sourceID == "" || counts[incoming.sourceID] != 1 {
		return false
	}
	old.sourceID = incoming.sourceID
	return conversationRowsEqual(old, incoming)
}

func conversationRowsEqual(a, b conversationRow) bool {
	sameTime := a.Timestamp == nil && b.Timestamp == nil || a.Timestamp != nil && b.Timestamp != nil && *a.Timestamp == *b.Timestamp
	return a.Ordinal == b.Ordinal && a.Role == b.Role && sameTime && a.sourceID == b.sourceID && a.Digest == b.Digest
}

const ConversationRowsPerStmt = 35 // 15 params per row

// putConversationRowsTx upserts rows in multi-row statements. A fresh session
// takes its revisions from one counter reservation instead of the insert
// trigger; existing sessions keep trigger-assigned revisions so an unchanged
// rewrite leaves the publication counter alone.
func putConversationRowsTx(tx transactionQueries, rows []conversationRow, fresh bool) error {
	if len(rows) == 0 {
		return nil
	}
	var revision int64
	if fresh {
		if err := tx.QueryRow(`INSERT INTO archive_metadata(key,value) VALUES(?,?)
		 ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+CAST(excluded.value AS INTEGER) RETURNING CAST(value AS INTEGER)`, ConversationRevisionKey, len(rows)).Scan(&revision); err != nil {
			return err
		}
		revision -= int64(len(rows))
	}
	for start := 0; start < len(rows); start += ConversationRowsPerStmt {
		chunk := rows[start:min(start+ConversationRowsPerStmt, len(rows))]
		var sb strings.Builder
		sb.WriteString(`INSERT INTO conversation_messages (session_id,message_id,ordinal,role,timestamp,source_id,body,digest,text_bytes,gap,visible_digest,visible_text_bytes,visible_gap,deleted,revision) VALUES `)
		args := make([]any, 0, len(chunk)*15)
		for i, row := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(`(?,?,?,?,COALESCE(?,''),?,?,?,?,?,?,?,?,COALESCE((SELECT deleted_at IS NOT NULL FROM sessions WHERE id = ?),0),?)`)
			var rev int64
			if fresh {
				rev = revision + int64(start+i) + 1
			}
			// Text stays in messages; a NULL body also retires any copy an older version stored.
			args = append(args, row.SessionID, row.MessageID, row.Ordinal, row.Role, row.Timestamp, row.sourceID, nil, row.Digest, row.TextBytes, row.Gap, row.visibleDigest, row.visibleTextBytes, row.visibleGap, row.SessionID, rev)
		}
		sb.WriteString(` ON CONFLICT(session_id,message_id) DO UPDATE SET ordinal=excluded.ordinal,role=excluded.role,timestamp=excluded.timestamp,source_id=excluded.source_id,
		body=NULL,digest=excluded.digest,text_bytes=excluded.text_bytes,gap=excluded.gap,
		visible_digest=excluded.visible_digest,visible_text_bytes=excluded.visible_text_bytes,visible_gap=excluded.visible_gap,deleted=excluded.deleted,removed=0
		WHERE ordinal IS NOT excluded.ordinal OR role IS NOT excluded.role OR timestamp IS NOT excluded.timestamp OR source_id IS NOT excluded.source_id
		OR visible_digest IS NOT excluded.visible_digest OR visible_text_bytes IS NOT excluded.visible_text_bytes OR visible_gap IS NOT excluded.visible_gap
		OR digest IS NOT excluded.digest OR text_bytes IS NOT excluded.text_bytes OR gap IS NOT excluded.gap OR deleted IS NOT excluded.deleted OR removed != 0`)
		if _, err := tx.Exec(sb.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

func PutConversationSessionChangeTx(tx transactionQueries, sessionID, gap string, deleted bool) error {
	var equal bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM conversation_session_changes WHERE session_id=? AND gap=? AND deleted=?)`, sessionID, gap, deleted).Scan(&equal); err != nil {
		return err
	}
	if equal {
		return nil
	}
	var revision int64
	if err := tx.QueryRow(`INSERT INTO archive_metadata(key,value) VALUES(?,'1')
	 ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1 RETURNING CAST(value AS INTEGER)`, ConversationRevisionKey).Scan(&revision); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO conversation_session_changes(session_id,revision,gap,deleted) VALUES(?,?,?,?)
	 ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision,gap=excluded.gap,deleted=excluded.deleted`, sessionID, revision, gap, deleted)
	return err
}

func ClearUsageOnlyConversationTx(tx transactionQueries, sessionID string) error {
	if _, err := tx.Exec(`UPDATE conversation_messages SET body=NULL,digest='',text_bytes=0,gap='archive_content_excluded',visible_digest='',visible_text_bytes=0,visible_gap='archive_content_excluded' WHERE session_id=? AND removed=0`, sessionID); err != nil {
		return err
	}
	var deleted bool
	if err := tx.QueryRow(`SELECT deleted_at IS NOT NULL FROM sessions WHERE id=?`, sessionID).Scan(&deleted); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	return PutConversationSessionChangeTx(tx, sessionID, "archive_content_excluded", deleted)
}
