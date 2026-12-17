package db

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/secrets"
)

const conversationRevisionKey = "conversation_publication_revision"

var (
	ErrConversationReconciliationRequired = errors.New("conversation reconciliation required")
	ErrConversationRevisionChanged        = errors.New("conversation message revision changed")
	ErrConversationInitializationRequired = errors.New("conversation export initialization is incomplete")
)

type ConversationExportOptions struct {
	Locality   bool
	TextMode   string
	Checkpoint string
	Cursor     string
	Limit      int
	// ToolSummaries adds a tool_summary change for each session whose tool
	// calls changed.
	ToolSummaries bool
	// Repositories adds first-touch references to live tool summaries; requires ToolSummaries.
	Repositories bool
	// Machines adds each session's originating machine and the archive's
	// local machine identity; requires visible text mode.
	Machines bool
	// DisplayNames adds each session's display name; requires visible text
	// mode.
	DisplayNames bool
}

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

type ConversationExportResult struct {
	TextMode      string `json:"text_mode,omitempty"`
	SchemaVersion int    `json:"schema_version"`
	ArchiveID     string `json:"archive_id"`
	DatabaseID    string `json:"database_id"`
	// LocalMachineID is this installation's machine identity, present only
	// when machine IDs were requested.
	LocalMachineID string               `json:"local_machine_id,omitempty"`
	Changes        []ConversationChange `json:"changes"`
	NextCursor     string               `json:"next_cursor"`
	Checkpoint     string               `json:"checkpoint"`
}

type ConversationMessageOptions struct {
	Images     bool
	TextMode   string
	DatabaseID string
	SessionID  string
	MessageID  string
	Revision   string
	Offset     int64
	MaxBytes   int
	// RevealSecrets returns the stored text unchanged. By default every
	// secret-shaped span is masked as the UI masks it, and offsets index the
	// masked text.
	RevealSecrets bool
}

type ConversationMessage struct {
	Images   []ConversationImage `json:"images,omitzero"`
	TextMode string              `json:"text_mode,omitempty"`
	ConversationChange
	SchemaVersion int    `json:"schema_version"`
	ArchiveID     string `json:"archive_id"`
	DatabaseID    string `json:"database_id"`
	Offset        int64  `json:"offset"`
	NextOffset    int64  `json:"next_offset"`
	// Redacted reports that secrets were masked, so the text and TextBytes
	// differ from the stored message the Digest identifies.
	Redacted bool    `json:"redacted,omitzero"`
	Text     *string `json:"text"`
}

type conversationPosition struct {
	TextMode   string `json:"text_mode,omitempty"`
	Version    int    `json:"version"`
	Kind       string `json:"kind"`
	DatabaseID string `json:"database_id"`
	After      int64  `json:"after,string"`
	Through    int64  `json:"through,string"`
	// Pruned is the tombstone floor when this position was issued.
	Pruned int64 `json:"pruned,string,omitempty"`
	// ToolAfter and ToolThrough are this walk's place in the tool journal,
	// which has its own revisions. A position issued without tool summaries
	// has neither, so the first walk that asks for them starts from the
	// beginning of the journal.
	ToolAfter    int64 `json:"tool_summary_after,string,omitzero"`
	ToolThrough  int64 `json:"tool_summary_through,string,omitzero"`
	Repositories bool  `json:"repositories,omitzero"`
}

const conversationChangeColumns = `session_id, message_id, CAST(revision AS TEXT), ordinal,
	role, NULLIF(timestamp,''), deleted, gap, digest, text_bytes`

func scanConversationChange(row rowScanner, change *ConversationChange) error {
	return row.Scan(&change.SessionID, &change.MessageID, &change.Revision,
		&change.Ordinal, &change.Role, &change.Timestamp, &change.Deleted,
		&change.Gap, &change.Digest, &change.TextBytes)
}

// ExportConversationChanges reads compact latest state. Each page has one
// snapshot; rows changed beyond the cycle's upper bound appear next cycle.
func (db *DB) ExportConversationChanges(ctx context.Context, opts ConversationExportOptions) (ConversationExportResult, error) {
	var result ConversationExportResult
	mode, err := conversationTextMode(opts.TextMode)
	if err != nil {
		return result, err
	}
	result.TextMode = mode
	if opts.Checkpoint != "" && opts.Cursor != "" {
		return result, errors.New("checkpoint and cursor are mutually exclusive")
	}
	if opts.Limit == 0 {
		opts.Limit = MaxSessionLimit
	}
	if opts.Limit < 1 || opts.Limit > MaxSessionLimit {
		return result, fmt.Errorf("limit must be between 1 and %d", MaxSessionLimit)
	}
	var position conversationPosition
	encoded, kind := opts.Checkpoint, "checkpoint"
	if opts.Cursor != "" {
		encoded, kind = opts.Cursor, "cursor"
	}
	if encoded != "" {
		data, err := base64.RawURLEncoding.DecodeString(encoded)
		if err != nil {
			return result, fmt.Errorf("%w: malformed conversation position", ErrInvalidCursor)
		}
		if err := json.Unmarshal(data, &position, json.RejectUnknownMembers(true)); err != nil {
			return result, fmt.Errorf("%w: malformed conversation position", ErrInvalidCursor)
		}
		if position.TextMode != mode || position.Version != 1 || position.Kind != kind || position.DatabaseID == "" || position.After < 0 || position.Through < position.After || kind == "checkpoint" && position.After != position.Through || kind == "cursor" && position.Repositories != opts.Repositories {
			return result, fmt.Errorf("%w: invalid conversation position", ErrInvalidCursor)
		}
	}
	if err := db.prepareConversationExport(ctx, mode); err != nil {
		return result, err
	}
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := requireConversationTextSchema(ctx, tx, mode); err != nil {
		return result, err
	}
	result.SchemaVersion, result.Changes = 1, []ConversationChange{}
	result.ArchiveID, result.DatabaseID, err = conversationArchiveIdentity(ctx, tx)
	if err != nil {
		return result, err
	}
	// After the identity check: a cold archive gains the journal from the
	// writable open that builds its index.
	if opts.ToolSummaries {
		if err := requireConversationToolSchema(ctx, tx); err != nil {
			return result, err
		}
	}
	var current int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key = ?), 0)`, conversationRevisionKey).Scan(&current); err != nil {
		return result, err
	}
	pruned, err := archiveJournalRevision(ctx, tx, conversationPrunedRevisionKey, "conversation pruned")
	if err != nil {
		return result, err
	}
	// A position issued before the latest pruning that has not read through
	// its floor may have missed deletions whose tombstones are gone.
	if position.DatabaseID != "" && (position.DatabaseID != result.DatabaseID || position.Through > current ||
		position.Pruned < pruned && position.After < pruned) {
		return result, ErrConversationReconciliationRequired
	}
	if opts.Cursor == "" {
		position.Through = current
	}
	rows, err := tx.QueryContext(ctx, `SELECT 'message',`+conversationColumnsForMode(mode)+`,revision AS publication_revision
		FROM conversation_messages WHERE revision > ? AND revision <= ?
		UNION ALL SELECT 'session',session_id,'',CAST(revision AS TEXT),0,'',NULL,deleted,gap,'',0,revision
		FROM conversation_session_changes WHERE revision > ? AND revision <= ?
		ORDER BY publication_revision LIMIT ?`, position.After, position.Through, position.After, position.Through, opts.Limit+1)
	if err != nil {
		return result, fmt.Errorf("reading conversation changes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var change ConversationChange
		var revision int64
		if err := rows.Scan(&change.Type, &change.SessionID, &change.MessageID, &change.Revision, &change.Ordinal, &change.Role, &change.Timestamp, &change.Deleted, &change.Gap, &change.Digest, &change.TextBytes, &revision); err != nil {
			return result, err
		}
		result.Changes = append(result.Changes, change)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return result, err
	}
	more := len(result.Changes) > opts.Limit
	if more {
		result.Changes = result.Changes[:opts.Limit]
	}
	position.Version, position.DatabaseID, position.TextMode, position.Pruned = 1, result.DatabaseID, mode, pruned
	if more {
		position.After, err = strconv.ParseInt(result.Changes[len(result.Changes)-1].Revision, 10, 64)
		if err != nil {
			return result, err
		}
	} else {
		position.After = position.Through
	}
	if opts.Repositories && !position.Repositories {
		position.ToolAfter, position.ToolThrough = 0, 0
	}
	position.Repositories = opts.Repositories
	if !opts.ToolSummaries {
		position.ToolAfter, position.ToolThrough = 0, 0
	} else {
		// A walk that starts asking, or starts over, reads the journal through
		// its current head.
		if opts.Cursor == "" || position.ToolThrough == 0 {
			position.ToolThrough, err = archiveJournalRevision(ctx, tx, conversationToolRevisionKey, "conversation tool")
			if err != nil {
				return result, err
			}
		}
		// Summaries follow the walk's message and session changes.
		if !more {
			summaries, remaining, err := conversationToolChangesTx(ctx, tx, position.ToolAfter, position.ToolThrough, opts.Limit-len(result.Changes))
			if err != nil {
				return result, err
			}
			if len(summaries) > 0 {
				position.ToolAfter, err = strconv.ParseInt(summaries[len(summaries)-1].Revision, 10, 64)
				if err != nil {
					return result, err
				}
			}
			result.Changes, more = append(result.Changes, summaries...), remaining
		}
	}
	fields, err := conversationSessionFieldsTx(ctx, tx, mode, opts.Machines, opts.DisplayNames)
	if err != nil {
		return result, err
	}
	if fields.machines != nil {
		result.LocalMachineID = fields.machines.local
	}
	if err := db.attachConversationMetadata(ctx, tx, result.ArchiveID, result.Changes, mode, fields); err != nil {
		return result, err
	}
	if err := attachConversationToolSummaries(ctx, tx, result.Changes, time.Now().UTC(), opts.Repositories); err != nil {
		return result, err
	}
	if opts.Locality {
		ids := make([]string, 0, len(result.Changes))
		for _, change := range result.Changes {
			ids = append(ids, change.SessionID)
		}
		values, err := conversationLocalities(ctx, tx, db, result.ArchiveID, ids)
		if err != nil {
			return result, err
		}
		for i := range result.Changes {
			result.Changes[i].Locality = values[result.Changes[i].SessionID]
		}
	}
	position.Kind = "checkpoint"
	if more {
		position.Kind = "cursor"
	}
	data, err := json.Marshal(position)
	if err != nil {
		return result, err
	}
	token := base64.RawURLEncoding.EncodeToString(data)
	if more {
		result.NextCursor = token
	} else {
		result.Checkpoint = token
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	return result, nil
}

// prepareConversationExport builds the index on demand and asks read-only
// callers to initialize a pending visible projection through the writer owner.
func (db *DB) prepareConversationExport(ctx context.Context, mode string) error {
	if db.readOnly {
		if mode != "visible" {
			return nil
		}
		pending, err := conversationVisiblePending(ctx, db.getReader())
		if err == nil && pending {
			err = ErrConversationInitializationRequired
		}
		return err
	}
	if mode != "visible" {
		active, err := db.ConversationExportActive(ctx)
		if err != nil || active {
			return err
		}
	}
	_, err := db.EnsureConversationExportInitialized(ctx)
	return err
}

func conversationLocalities(ctx context.Context, tx *sql.Tx, db *DB, archiveID string, sessionIDs []string) (map[string]string, error) {
	identities, err := loadMachineIdentities(ctx, tx)
	if err != nil {
		return nil, err
	}
	values := make(map[string]string, len(sessionIDs))
	for _, id := range sessionIDs {
		values[id] = "unknown"
	}
	err = queryChunked(sessionIDs, func(chunk []string) error {
		return readChangeStreamSessionMachinesTx(ctx, tx, chunk, func(id, machine, agent string, live bool) {
			if live {
				values[id] = identities.locality(agent, machine, archiveID, db.reportingMachine)
			}
		})
	})
	return values, err
}

func conversationArchiveIdentity(ctx context.Context, tx *sql.Tx) (string, string, error) {
	for _, table := range []string{"conversation_messages", "conversation_session_changes"} {
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?
		)`, table).Scan(&present); err != nil {
			return "", "", fmt.Errorf("checking conversation export schema: %w", err)
		}
		if !present {
			return "", "", &SchemaUpgradeRequiredError{Table: table, Column: "session_id"}
		}
	}
	if _, err := sessionExportMetadataValue(ctx, tx, "conversation_export_initialized",
		ErrConversationInitializationRequired, "conversation export initialization"); err != nil {
		return "", "", err
	}
	archiveID, err := sessionExportMetadataValue(ctx, tx, archiveMetadataArchiveIDKey, ErrArchiveIDMissing, "archive id")
	if err != nil {
		return "", "", err
	}
	databaseID, err := sessionExportMetadataValue(ctx, tx, archiveMetadataDatabaseIDKey, ErrDatabaseIDMissing, "database id")
	return archiveID, databaseID, err
}

// GetConversationMessage reads a byte-bounded, revision-pinned stored text chunk.
// Project evidence and the body are resolved in the same archive snapshot.
func (db *DB) GetConversationMessage(ctx context.Context, opts ConversationMessageOptions) (ConversationMessage, error) {
	var result ConversationMessage
	mode, err := conversationTextMode(opts.TextMode)
	if err != nil {
		return result, err
	}
	result.TextMode = mode
	if db.usageOnlyStorage() {
		return result, fmt.Errorf("%w: conversation text is unavailable under archive_content=usage", ErrArchiveContentExcluded)
	}
	if opts.DatabaseID == "" || opts.SessionID == "" || opts.MessageID == "" || opts.Revision == "" {
		return result, errors.New("database id, session id, message id and revision are required")
	}
	if opts.MaxBytes == 0 {
		opts.MaxBytes = 64 << 10
	}
	if opts.Offset < 0 || opts.MaxBytes < utf8.UTFMax {
		return result, errors.New("offset must be nonnegative and max bytes must be at least 4")
	}
	if mode == "visible" {
		if err := db.prepareConversationExport(ctx, mode); err != nil {
			return result, err
		}
	}
	tx, err := db.getReader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := requireConversationTextSchema(ctx, tx, mode); err != nil {
		return result, err
	}
	result.ArchiveID, result.DatabaseID, err = conversationArchiveIdentity(ctx, tx)
	if err != nil {
		return result, err
	}
	if result.DatabaseID != opts.DatabaseID {
		return ConversationMessage{}, ErrConversationReconciliationRequired
	}
	result.SchemaVersion, result.Type = 1, "message"
	err = scanConversationChange(tx.QueryRowContext(ctx, `SELECT `+conversationColumnsForMode(mode)+` FROM conversation_messages WHERE session_id = ? AND message_id = ?`, opts.SessionID, opts.MessageID), &result.ConversationChange)
	if errors.Is(err, sql.ErrNoRows) {
		// A revision at or below the pruned floor was listed, then removed and
		// pruned; report it as superseded, as its tombstone would have.
		pruned, perr := archiveJournalRevision(ctx, tx, conversationPrunedRevisionKey, "conversation pruned")
		if perr != nil {
			return result, perr
		}
		if revision, perr := strconv.ParseInt(opts.Revision, 10, 64); perr == nil && revision > 0 && revision <= pruned {
			return ConversationMessage{}, ErrConversationRevisionChanged
		}
	}
	if err != nil {
		return result, err
	}
	if result.Deleted || result.Revision != opts.Revision {
		return ConversationMessage{}, ErrConversationRevisionChanged
	}
	changes := []ConversationChange{result.ConversationChange}
	if err := db.attachConversationMetadata(ctx, tx, result.ArchiveID, changes, mode, conversationSessionFields{}); err != nil {
		return ConversationMessage{}, err
	}
	result.Project, result.Session = changes[0].Project, changes[0].Session
	result.Offset, result.NextOffset = opts.Offset, opts.Offset
	if opts.Images && result.Gap != "archive_content_excluded" {
		var content string
		err := tx.QueryRowContext(ctx, `SELECT m.content FROM conversation_messages c JOIN messages m ON m.session_id = c.session_id AND m.ordinal = c.ordinal WHERE c.session_id = ? AND c.message_id = ?`, opts.SessionID, opts.MessageID).Scan(&content)
		if errors.Is(err, sql.ErrNoRows) {
			return ConversationMessage{}, ErrConversationRevisionChanged
		}
		if err != nil {
			return ConversationMessage{}, err
		}
		result.Images = conversationImages(ctx, db.assetsDir, content)
		if err := ctx.Err(); err != nil {
			return ConversationMessage{}, err
		}
	}
	if result.Digest != "" {
		// The projection holds the digest; the archived message holds the text.
		var content string
		err := tx.QueryRowContext(ctx, `SELECT `+conversationBodyColumn(mode)+` FROM conversation_messages c JOIN messages m ON m.session_id = c.session_id AND m.ordinal = c.ordinal
		 WHERE c.session_id = ? AND c.message_id = ?`, opts.SessionID, opts.MessageID).Scan(&content)
		if errors.Is(err, sql.ErrNoRows) {
			return ConversationMessage{}, ErrConversationRevisionChanged
		} else if err != nil {
			return ConversationMessage{}, err
		}
		text := SanitizeUTF8(content)
		if sum := sha256.Sum256([]byte(text)); hex.EncodeToString(sum[:]) != result.Digest {
			return ConversationMessage{}, ErrConversationRevisionChanged
		}
		if !opts.RevealSecrets {
			// Mask the whole message before chunking so a secret that spans
			// a chunk boundary is still recognized and every chunk indexes
			// the same masked text.
			if masked := secrets.Redact(text); masked != text {
				text, result.Redacted = masked, true
				result.TextBytes = int64(len(text))
			}
		}
		if opts.Offset > result.TextBytes {
			return ConversationMessage{}, errors.New("offset exceeds message text length")
		}
		chunk := text[opts.Offset : opts.Offset+min(int64(len(text))-opts.Offset, int64(opts.MaxBytes))]
		if len(chunk) > 0 && !utf8.RuneStart(chunk[0]) {
			return ConversationMessage{}, errors.New("offset is not a UTF-8 boundary")
		}
		for !utf8.ValidString(chunk) && len(chunk) > 0 {
			chunk = chunk[:len(chunk)-1]
		}
		// Clone so a small chunk does not pin the whole message in memory.
		result.Text, result.NextOffset = new(strings.Clone(chunk)), opts.Offset+int64(len(chunk))
	} else if opts.Offset > result.TextBytes {
		return ConversationMessage{}, errors.New("offset exceeds message text length")
	}
	if err := tx.Commit(); err != nil {
		return ConversationMessage{}, err
	}
	return result, nil
}

func (db *DB) attachConversationMetadata(ctx context.Context, tx *sql.Tx, archiveID string, changes []ConversationChange, mode string, fields conversationSessionFields) error {
	if len(changes) == 0 {
		return nil
	}
	ids := make([]string, 0, len(changes))
	for _, change := range changes {
		if !change.Deleted {
			ids = append(ids, change.SessionID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if mode == "visible" {
		if err := attachConversationSessions(ctx, tx, archiveID, changes, fields); err != nil {
			return err
		}
	}
	scope, err := loadExportArchiveScope(ctx, tx)
	if err != nil {
		return err
	}
	memo := make(map[export.ProjectIdentityObservation]export.ProjectReference, 32)
	refs, err := loadExportProjectReferences(ctx, tx, ids, scope, memo)
	if err != nil {
		return err
	}
	for i := range changes {
		if changes[i].Deleted {
			continue
		}
		ref, ok := refs[changes[i].SessionID]
		if !ok {
			var obs export.ProjectIdentityObservation
			if err := tx.QueryRowContext(ctx, `SELECT project, machine FROM sessions WHERE id = ?`, changes[i].SessionID).Scan(&obs.Project, &obs.Machine); err != nil {
				return err
			}
			ref = resolveExportProjectRef(obs, scope, memo)
			refs[changes[i].SessionID] = ref
		}
		changes[i].Project = ref
	}
	return nil
}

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
	rows, err := tx.Query(`SELECT `+conversationChangeColumns+`, source_id,visible_digest,visible_text_bytes,visible_gap,body IS NOT NULL FROM conversation_messages WHERE session_id = ? AND removed = 0 AND ordinal >= ? ORDER BY ordinal`, sessionID, fromOrdinal)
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
	row := conversationRow{Type: "message", SessionID: m.SessionID, Ordinal: m.Ordinal, Role: m.Role, Timestamp: optionalStringPtr(m.Timestamp), sourceID: m.SourceUUID}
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

// reconcileConversationMessagesTx runs before physical row replacement. Only
// native source identity or an unchanged complete projection preserves IDs;
// content digests are equality evidence, never logical message identifiers.
func reconcileConversationMessagesTx(tx transactionQueries, sessionID string, msgs []Message, replace, usageOnly bool) error {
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
		return clearUsageOnlyConversationTx(tx, sessionID)
	}
	active, err := conversationExportActiveTx(tx)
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
			return putConversationSessionChangeTx(tx, sessionID, "", deleted)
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
		if !ok || usageOnly && isUsageReplyBoundary(msg) {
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

const conversationRowsPerStmt = 35 // 15 params per row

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
		 ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+CAST(excluded.value AS INTEGER) RETURNING CAST(value AS INTEGER)`, conversationRevisionKey, len(rows)).Scan(&revision); err != nil {
			return err
		}
		revision -= int64(len(rows))
	}
	for start := 0; start < len(rows); start += conversationRowsPerStmt {
		chunk := rows[start:min(start+conversationRowsPerStmt, len(rows))]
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

func putConversationSessionChangeTx(tx transactionQueries, sessionID, gap string, deleted bool) error {
	var equal bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM conversation_session_changes WHERE session_id=? AND gap=? AND deleted=?)`, sessionID, gap, deleted).Scan(&equal); err != nil {
		return err
	}
	if equal {
		return nil
	}
	var revision int64
	if err := tx.QueryRow(`INSERT INTO archive_metadata(key,value) VALUES(?,'1')
	 ON CONFLICT(key) DO UPDATE SET value=CAST(value AS INTEGER)+1 RETURNING CAST(value AS INTEGER)`, conversationRevisionKey).Scan(&revision); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO conversation_session_changes(session_id,revision,gap,deleted) VALUES(?,?,?,?)
	 ON CONFLICT(session_id) DO UPDATE SET revision=excluded.revision,gap=excluded.gap,deleted=excluded.deleted`, sessionID, revision, gap, deleted)
	return err
}

func clearUsageOnlyConversationTx(tx transactionQueries, sessionID string) error {
	if _, err := tx.Exec(`UPDATE conversation_messages SET body=NULL,digest='',text_bytes=0,gap='archive_content_excluded',visible_digest='',visible_text_bytes=0,visible_gap='archive_content_excluded' WHERE session_id=? AND removed=0`, sessionID); err != nil {
		return err
	}
	var deleted bool
	if err := tx.QueryRow(`SELECT deleted_at IS NOT NULL FROM sessions WHERE id=?`, sessionID).Scan(&deleted); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	return putConversationSessionChangeTx(tx, sessionID, "archive_content_excluded", deleted)
}
