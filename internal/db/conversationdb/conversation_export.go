package conversationdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/secrets"
)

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

type ConversationExportResult struct {
	TextMode      string `json:"text_mode,omitempty"`
	SchemaVersion int    `json:"schema_version"`
	ArchiveID     string `json:"archive_id"`
	DatabaseID    string `json:"database_id"`
	// LocalMachineID is this installation's machine identity, present only
	// when machine IDs were requested.
	LocalMachineID string                  `json:"local_machine_id,omitempty"`
	Changes        []db.ConversationChange `json:"changes"`
	NextCursor     string                  `json:"next_cursor"`
	Checkpoint     string                  `json:"checkpoint"`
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
	db.ConversationChange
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

func scanConversationChange(row db.RowScanner, change *db.ConversationChange) error {
	return row.Scan(&change.SessionID, &change.MessageID, &change.Revision,
		&change.Ordinal, &change.Role, &change.Timestamp, &change.Deleted,
		&change.Gap, &change.Digest, &change.TextBytes)
}

// ExportConversationChanges reads compact latest state. Each page has one
// snapshot; rows changed beyond the cycle's upper bound appear next cycle.
func (store *Conversation) ExportConversationChanges(ctx context.Context, opts ConversationExportOptions) (ConversationExportResult, error) {
	var result ConversationExportResult
	mode, err := ConversationTextMode(opts.TextMode)
	if err != nil {
		return result, err
	}
	result.TextMode = mode
	if opts.Checkpoint != "" && opts.Cursor != "" {
		return result, errors.New("checkpoint and cursor are mutually exclusive")
	}
	if opts.Limit == 0 {
		opts.Limit = db.MaxSessionLimit
	}
	if opts.Limit < 1 || opts.Limit > db.MaxSessionLimit {
		return result, fmt.Errorf("limit must be between 1 and %d", db.MaxSessionLimit)
	}
	var position conversationPosition
	encoded, kind := opts.Checkpoint, "checkpoint"
	if opts.Cursor != "" {
		encoded, kind = opts.Cursor, "cursor"
	}
	if encoded != "" {
		data, err := base64.RawURLEncoding.DecodeString(encoded)
		if err != nil {
			return result, fmt.Errorf("%w: malformed conversation position", listingdb.ErrInvalidCursor)
		}
		if err := json.Unmarshal(data, &position, json.RejectUnknownMembers(true)); err != nil {
			return result, fmt.Errorf("%w: malformed conversation position", listingdb.ErrInvalidCursor)
		}
		if position.TextMode != mode || position.Version != 1 || position.Kind != kind || position.DatabaseID == "" || position.After < 0 || position.Through < position.After || kind == "checkpoint" && position.After != position.Through || kind == "cursor" && position.Repositories != opts.Repositories {
			return result, fmt.Errorf("%w: invalid conversation position", listingdb.ErrInvalidCursor)
		}
	}
	if err := store.PrepareConversationExport(ctx, mode); err != nil {
		return result, err
	}
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := RequireConversationTextSchema(ctx, tx, mode); err != nil {
		return result, err
	}
	result.SchemaVersion, result.Changes = 1, []db.ConversationChange{}
	result.ArchiveID, result.DatabaseID, err = ConversationArchiveIdentity(ctx, tx)
	if err != nil {
		return result, err
	}
	// After the identity check: a cold archive gains the journal from the
	// writable open that builds its index.
	if opts.ToolSummaries {
		if err := RequireConversationToolSchema(ctx, tx); err != nil {
			return result, err
		}
	}
	var current int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key = ?), 0)`, db.ConversationRevisionKey).Scan(&current); err != nil {
		return result, err
	}
	pruned, err := db.ArchiveJournalRevision(ctx, tx, conversationPrunedRevisionKey, "conversation pruned")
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
	rows, err := tx.QueryContext(ctx, `SELECT 'message',`+ConversationColumnsForMode(mode)+`,revision AS publication_revision
		FROM conversation_messages WHERE revision > ? AND revision <= ?
		UNION ALL SELECT 'session',session_id,'',CAST(revision AS TEXT),0,'',NULL,deleted,gap,'',0,revision
		FROM conversation_session_changes WHERE revision > ? AND revision <= ?
		ORDER BY publication_revision LIMIT ?`, position.After, position.Through, position.After, position.Through, opts.Limit+1)
	if err != nil {
		return result, fmt.Errorf("reading conversation changes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var change db.ConversationChange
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
			position.ToolThrough, err = db.ArchiveJournalRevision(ctx, tx, db.ConversationToolRevisionKey, "conversation tool")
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
	fields, err := ConversationSessionFieldsTx(ctx, tx, mode, opts.Machines, opts.DisplayNames)
	if err != nil {
		return result, err
	}
	if fields.Machines != nil {
		result.LocalMachineID = fields.Machines.Local
	}
	if err := store.AttachConversationMetadata(ctx, tx, result.ArchiveID, result.Changes, mode, fields); err != nil {
		return result, err
	}
	if err := AttachConversationToolSummaries(ctx, tx, result.Changes, time.Now().UTC(), opts.Repositories); err != nil {
		return result, err
	}
	if opts.Locality {
		ids := make([]string, 0, len(result.Changes))
		for _, change := range result.Changes {
			ids = append(ids, change.SessionID)
		}
		values, err := ConversationLocalities(ctx, tx, store, result.ArchiveID, ids)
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

// PrepareConversationExport builds the index on demand and asks read-only
// callers to initialize a pending visible projection through the writer owner.
func (store *Conversation) PrepareConversationExport(ctx context.Context, mode string) error {
	if store.ReadOnly() {
		if mode != "visible" {
			return nil
		}
		pending, err := db.ConversationVisiblePending(ctx, store.Reader())
		if err == nil && pending {
			err = ErrConversationInitializationRequired
		}
		return err
	}
	if mode != "visible" {
		active, err := store.ConversationExportActive(ctx)
		if err != nil || active {
			return err
		}
	}
	_, err := store.EnsureConversationExportInitialized(ctx)
	return err
}

func ConversationLocalities(ctx context.Context, tx *sql.Tx, store *Conversation, archiveID string, sessionIDs []string) (map[string]string, error) {
	identities, err := db.LoadMachineIdentities(ctx, tx)
	if err != nil {
		return nil, err
	}
	values := make(map[string]string, len(sessionIDs))
	for _, id := range sessionIDs {
		values[id] = "unknown"
	}
	err = db.QueryChunked(sessionIDs, func(chunk []string) error {
		return readChangeStreamSessionMachinesTx(ctx, tx, chunk, func(id, machine, agent string, live bool) {
			if live {
				values[id] = identities.Locality(agent, machine, archiveID, store.ReportingMachine)
			}
		})
	})
	return values, err
}

func ConversationArchiveIdentity(ctx context.Context, tx *sql.Tx) (string, string, error) {
	for _, table := range []string{"conversation_messages", "conversation_session_changes"} {
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?
		)`, table).Scan(&present); err != nil {
			return "", "", fmt.Errorf("checking conversation export schema: %w", err)
		}
		if !present {
			return "", "", &db.SchemaUpgradeRequiredError{Table: table, Column: "session_id"}
		}
	}
	if _, err := db.SessionExportMetadataValue(ctx, tx, "conversation_export_initialized",
		ErrConversationInitializationRequired, "conversation export initialization"); err != nil {
		return "", "", err
	}
	archiveID, err := db.SessionExportMetadataValue(ctx, tx, db.ArchiveMetadataArchiveIDKey, db.ErrArchiveIDMissing, "archive id")
	if err != nil {
		return "", "", err
	}
	databaseID, err := db.SessionExportMetadataValue(ctx, tx, db.ArchiveMetadataDatabaseIDKey, db.ErrDatabaseIDMissing, "database id")
	return archiveID, databaseID, err
}

// GetConversationMessage reads a byte-bounded, revision-pinned stored text chunk.
// Project evidence and the body are resolved in the same archive snapshot.
func (store *Conversation) GetConversationMessage(ctx context.Context, opts ConversationMessageOptions) (ConversationMessage, error) {
	var result ConversationMessage
	mode, err := ConversationTextMode(opts.TextMode)
	if err != nil {
		return result, err
	}
	result.TextMode = mode
	if store.UsageOnlyStorage() {
		return result, fmt.Errorf("%w: conversation text is unavailable under archive_content=usage", db.ErrArchiveContentExcluded)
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
		if err := store.PrepareConversationExport(ctx, mode); err != nil {
			return result, err
		}
	}
	tx, err := store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return result, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := RequireConversationTextSchema(ctx, tx, mode); err != nil {
		return result, err
	}
	result.ArchiveID, result.DatabaseID, err = ConversationArchiveIdentity(ctx, tx)
	if err != nil {
		return result, err
	}
	if result.DatabaseID != opts.DatabaseID {
		return ConversationMessage{}, ErrConversationReconciliationRequired
	}
	result.SchemaVersion, result.Type = 1, "message"
	err = scanConversationChange(tx.QueryRowContext(ctx, `SELECT `+ConversationColumnsForMode(mode)+` FROM conversation_messages WHERE session_id = ? AND message_id = ?`, opts.SessionID, opts.MessageID), &result.ConversationChange)
	if errors.Is(err, sql.ErrNoRows) {
		// A revision at or below the pruned floor was listed, then removed and
		// pruned; report it as superseded, as its tombstone would have.
		pruned, perr := db.ArchiveJournalRevision(ctx, tx, conversationPrunedRevisionKey, "conversation pruned")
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
	changes := []db.ConversationChange{result.ConversationChange}
	if err := store.AttachConversationMetadata(ctx, tx, result.ArchiveID, changes, mode, conversationSessionFields{}); err != nil {
		return ConversationMessage{}, err
	}
	result.Project, result.Session = changes[0].Project, changes[0].Session
	result.Offset, result.NextOffset = opts.Offset, opts.Offset
	content, images, err := store.ReadConversationMessageBody(ctx, tx, mode, opts.SessionID, &result.ConversationChange, opts.Images)
	if errors.Is(err, sql.ErrNoRows) {
		return ConversationMessage{}, ErrConversationRevisionChanged
	} else if err != nil {
		return ConversationMessage{}, err
	}
	result.Images = images
	if result.Digest != "" {
		text := db.SanitizeUTF8(content)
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

func (store *Conversation) AttachConversationMetadata(ctx context.Context, tx *sql.Tx, archiveID string, changes []db.ConversationChange, mode string, fields conversationSessionFields) error {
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
	scope, err := db.LoadExportArchiveScope(ctx, tx)
	if err != nil {
		return err
	}
	memo := make(map[export.ProjectIdentityObservation]export.ProjectReference, 32)
	refs, err := projectdb.LoadExportProjectReferences(ctx, tx, ids, scope, memo)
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
			ref = projectdb.ResolveExportProjectRef(obs, scope, memo)
			refs[changes[i].SessionID] = ref
		}
		changes[i].Project = ref
	}
	return nil
}
