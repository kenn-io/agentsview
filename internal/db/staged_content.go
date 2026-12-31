package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"time"

	"github.com/mattn/go-sqlite3"
	"go.kenn.io/agentsview/internal/config"
)

// StagedToolResults is the publish-side handle for tool-result rows staged
// during a streaming parse. The staged write inserts event rows straight
// from the handle and resolves per-call result summaries with transient
// memory, so neither the event contents nor the summaries ever live as one
// full in-memory session slice.
type StagedToolResults interface {
	// PublishToolResultImages runs under the archive writer lock before ATTACH.
	PublishToolResultImages(ctx context.Context) error
	// ResolveSummary returns the stored result summary and its length for
	// one tool call. A summary identical to its sole event is omitted,
	// while its length and the content-failure verdict retain the full text.
	ResolveSummary(
		ctx context.Context, q SessionExportQuerier, toolUseID string,
	) (string, int, error)
	// InsertEventsTx inserts the staged rows for the whole session into
	// tool_result_events within tx, keyed by tool_use_id through the
	// final message coordinates in positions. The scratch database is
	// already attached to the tx's connection by the caller.
	InsertEventsTx(
		ctx context.Context,
		tx StagedWriteTx,
		sessionID string,
		positions map[string]StagedToolCallPosition,
	) error
	// Path returns the staging storage path for ATTACH-based publishing.
	Path() string
	// Close releases the staging storage.
	Close() error
}

// StagedToolVerdict carries the two classifiers' facts while real content is available.
type StagedToolVerdict struct {
	Failure bool
	Outcome string
}

// StagedSignalsFunc computes the final signal update and secret findings
// for a staged session once every per-call summary has been resolved in
// the publish transaction. verdicts carries the per-call content-failure
// verdicts the summary resolution recorded, so the returned values can be
// persisted atomically with the message, tool-call, and event rows instead
// of being recomputed after commit. A nil function skips signal and secret
// recomputation.
type StagedSignalsFunc func(
	verdicts map[string]StagedToolVerdict,
) (SessionSignalUpdate, []SecretFinding, error)

// StagedToolCallPosition identifies one tool call's final coordinates.
type StagedToolCallPosition struct {
	ToolUseID string
	Ordinal   int
	CallIndex int
}

// StagedToolCallKey returns the internal staging key for one occurrence of a
// provider call ID. Provider call IDs are not guaranteed unique within a
// transcript, so staged rows use occurrence identity while the published
// tool_use_id remains unchanged.
func StagedToolCallKey(toolUseID string, occurrence int) string {
	// Use a printable, length-prefixed key. Embedded NUL bytes are legal in
	// Go strings but are not a safe SQLite TEXT identity across every
	// go-sqlite3 binding path: a bound value may be observed only up to the
	// first NUL on a later connection. The byte length keeps the encoding
	// unambiguous even when the provider call ID itself contains colons.
	return strconv.Itoa(len(toolUseID)) + ":" + toolUseID + ":" +
		strconv.Itoa(occurrence)
}

// stagedAttachName is the schema name the scratch database is attached
// under for the publish transaction.
const stagedAttachName = "codex_staging"

type transcriptSchema string

const (
	archiveSchema    transcriptSchema = ""
	comparisonSchema transcriptSchema = stagedAttachName + "."
)

// StagedWriteTx directs event inserts to the same database as the messages.
type StagedWriteTx struct {
	*sql.Tx
	schema transcriptSchema
}

func (tx StagedWriteTx) ToolResultEventsTable() string {
	return string(tx.schema) + "tool_result_events"
}

// ReplaceSessionContentStaged replaces a session's content from a
// streaming parse: messages and tool-call metadata arrive as the (small)
// in-memory slice whose result events carry placeholders, while the event
// rows and per-call summaries come from the staged handle. Blocked
// categories are blanked exactly like the legacy write path. This is the
// atomic publish of the staged cold-import path; it mirrors
// ReplaceSessionContent's transaction sequence with the event/summary
// inserts replaced by staged sources.
//
// The scratch database is attached to the writer connection before the
// transaction begins and detached after it settles, so consecutive staged
// publishes on the same single-connection writer pool never collide with
// a leftover attachment. signalsFn runs inside the transaction after all
// summaries are resolved, so the persisted signals and findings carry the
// real content-failure verdicts in the same atomic commit as the rows
// they describe.
func (db *DB) ReplaceSessionContentStaged(
	ctx context.Context,
	sessionID string, msgs []Message,
	staged StagedToolResults, blocked map[string]bool,
	signalsFn StagedSignalsFunc,
) error {
	return db.replaceSessionContentStaged(
		ctx, sessionID, msgs, staged, blocked, signalsFn, nil, nil, nil,
	)
}

// ReplaceSessionContentStagedWithCheckpoint is the staged publish plus an
// in-transaction parser checkpoint upsert, so content and resume state
// commit atomically.
func (db *DB) ReplaceSessionContentStagedWithCheckpoint(
	ctx context.Context,
	sessionID string, msgs []Message,
	staged StagedToolResults, blocked map[string]bool,
	signalsFn StagedSignalsFunc,
	cp *ParserCheckpoint, blobs *ParserCheckpointBlobs,
) error {
	return db.replaceSessionContentStaged(
		ctx, sessionID, msgs, staged, blocked, signalsFn, cp, blobs, nil,
	)
}

func writeStagedDigestString(h interface{ Write([]byte) (int, error) }, value string) {
	var size [8]byte
	binary.LittleEndian.PutUint64(size[:], uint64(len(value)))
	_, _ = h.Write(size[:])
	_, _ = h.Write([]byte(value))
}

func writeStagedDigestInt(h interface{ Write([]byte) (int, error) }, value int64) {
	var encoded [8]byte
	binary.LittleEndian.PutUint64(encoded[:], uint64(value))
	_, _ = h.Write(encoded[:])
}

// stagedSessionContentDigestTx hashes every parser-owned transcript field while
// ignoring SQLite row IDs. It lets a forced staged verification prove that the
// normalized content is unchanged and avoid delete/reinsert revision churn.
func (schema transcriptSchema) stagedSessionContentDigestTx(ctx context.Context,
	tx *sql.Tx, sessionID string,
) ([sha256.Size]byte, error) {
	h := sha256.New()
	rows, err := tx.QueryContext(ctx, `
		SELECT ordinal, role, content, thinking_text,
		       dialogue_text IS NOT NULL OR dialogue_is_content, COALESCE(`+sqliteDialogueExprBare+`, ''), COALESCE(timestamp, ''),
		       has_thinking, has_tool_use, content_length, is_system, model,
		       reasoning_effort, token_usage, context_tokens, output_tokens,
		       has_context_tokens, has_output_tokens,
		       claude_message_id, claude_request_id, source_type,
		       source_subtype, prompt_source, direct_skills, source_uuid,
		       source_parent_uuid, is_sidechain, is_compact_boundary
		FROM `+string(schema)+`messages WHERE session_id = ? ORDER BY ordinal`, sessionID)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var ordinal, hasThinking, hasToolUse, contentLength, isSystem int64
		var contextTokens, outputTokens, hasContext, hasOutput int64
		var isSidechain, isCompact, hasDialogue int64
		var role, content, thinking, dialogue, timestamp, model, reasoningEffort, tokenUsage string
		var claudeMessageID, claudeRequestID, sourceType, sourceSubtype string
		var promptSource, directSkills, sourceUUID, sourceParentUUID string
		if err := rows.Scan(
			&ordinal, &role, &content, &thinking, &hasDialogue, &dialogue, &timestamp,
			&hasThinking, &hasToolUse, &contentLength, &isSystem, &model,
			&reasoningEffort, &tokenUsage, &contextTokens, &outputTokens,
			&hasContext, &hasOutput,
			&claudeMessageID, &claudeRequestID, &sourceType, &sourceSubtype,
			&promptSource, &directSkills, &sourceUUID, &sourceParentUUID, &isSidechain, &isCompact,
		); err != nil {
			rows.Close()
			return [sha256.Size]byte{}, err
		}
		writeStagedDigestString(h, "message")
		for _, value := range []int64{
			ordinal, hasThinking, hasToolUse, contentLength, isSystem,
			contextTokens, outputTokens, hasContext, hasOutput,
			isSidechain, isCompact, hasDialogue,
		} {
			writeStagedDigestInt(h, value)
		}
		for _, value := range []string{
			role, content, thinking, dialogue, timestamp, model, reasoningEffort, tokenUsage,
			claudeMessageID, claudeRequestID, sourceType, sourceSubtype,
			promptSource, directSkills, sourceUUID, sourceParentUUID,
		} {
			writeStagedDigestString(h, value)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return [sha256.Size]byte{}, err
	}
	if err := rows.Close(); err != nil {
		return [sha256.Size]byte{}, err
	}

	rows, err = tx.QueryContext(ctx, `
		SELECT m.ordinal, COALESCE(tc.call_index, 0), tc.tool_name, tc.category,
		       COALESCE(tc.tool_use_id, ''), COALESCE(tc.input_json, ''),
		       COALESCE(tc.skill_name, ''),
		       COALESCE(tc.result_content_length, 0),
		       COALESCE(tc.result_content, ''),
		       COALESCE(tc.subagent_session_id, ''), COALESCE(tc.file_path, '')
		FROM `+string(schema)+`tool_calls tc JOIN `+string(schema)+`messages m ON m.id = tc.message_id
		WHERE tc.session_id = ?
		ORDER BY m.ordinal, COALESCE(tc.call_index, 0), tc.rowid`, sessionID)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var ordinal, callIndex, resultLength int64
		var toolName, category, toolUseID, inputJSON, skillName string
		var resultContent, subagentSessionID, filePath string
		if err := rows.Scan(
			&ordinal, &callIndex, &toolName, &category, &toolUseID,
			&inputJSON, &skillName, &resultLength, &resultContent,
			&subagentSessionID, &filePath,
		); err != nil {
			rows.Close()
			return [sha256.Size]byte{}, err
		}
		writeStagedDigestString(h, "tool_call")
		writeStagedDigestInt(h, ordinal)
		writeStagedDigestInt(h, callIndex)
		writeStagedDigestInt(h, resultLength)
		for _, value := range []string{
			toolName, category, toolUseID, inputJSON, skillName,
			resultContent, subagentSessionID, filePath,
		} {
			writeStagedDigestString(h, value)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return [sha256.Size]byte{}, err
	}
	if err := rows.Close(); err != nil {
		return [sha256.Size]byte{}, err
	}

	rows, err = tx.QueryContext(ctx, `
		SELECT tool_call_message_ordinal, call_index,
		       COALESCE(tool_use_id, ''), COALESCE(agent_id, ''),
		       COALESCE(subagent_session_id, ''), source, status, content,
		       content_length, COALESCE(timestamp, ''), event_index,
		       COALESCE(raw_content_digest, X''),
		       COALESCE(summary_participates, -1)
		FROM `+string(schema)+`tool_result_events WHERE session_id = ?
		ORDER BY tool_call_message_ordinal, call_index, event_index, rowid`, sessionID)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var ordinal, callIndex, contentLength, eventIndex, summaryParticipates int64
		var rawContentDigest []byte
		var toolUseID, agentID, subagentID, source, status, content, timestamp string
		if err := rows.Scan(
			&ordinal, &callIndex, &toolUseID, &agentID, &subagentID,
			&source, &status, &content, &contentLength, &timestamp, &eventIndex,
			&rawContentDigest, &summaryParticipates,
		); err != nil {
			rows.Close()
			return [sha256.Size]byte{}, err
		}
		writeStagedDigestString(h, "event")
		writeStagedDigestInt(h, ordinal)
		writeStagedDigestInt(h, callIndex)
		writeStagedDigestInt(h, contentLength)
		writeStagedDigestInt(h, eventIndex)
		writeStagedDigestInt(h, summaryParticipates)
		writeStagedDigestString(h, string(rawContentDigest))
		for _, value := range []string{
			toolUseID, agentID, subagentID, source, status, content, timestamp,
		} {
			writeStagedDigestString(h, value)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return [sha256.Size]byte{}, err
	}
	if err := rows.Close(); err != nil {
		return [sha256.Size]byte{}, err
	}

	var digest [sha256.Size]byte
	copy(digest[:], h.Sum(nil))
	return digest, nil
}

func (db *DB) commitStagedDerivedStateAndCheckpoint(
	ctx context.Context, conn *sql.Conn, sessionID string,
	signals *SessionSignalUpdate, findings []SecretFinding,
	cp *ParserCheckpoint, blobs *ParserCheckpointBlobs,
	msgs []Message,
	write *SessionBatchWrite,
) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := db.publishStagedSessionMetadataTx(ctx, tx, sessionID, write); err != nil {
		return err
	}

	if err := carryRepositoryTouches(tx, sessionID, msgs); err != nil {
		return err
	}
	if err := ReconcileConversationMessagesTx(tx, sessionID, msgs, true, false); err != nil {
		return err
	}
	// The staged transcript is byte-for-byte identical, so preserve every
	// message/tool row and the transcript revision. Metadata, detector rules,
	// and prior failed post-processing may still have changed; refresh every
	// derived projection in one transaction with the checkpoint.
	if !db.UsageOnlyStorage() {
		if err := RefreshSessionPromptPRLinksTx(ctx, tx, sessionID); err != nil {
			return err
		}
	}
	if err := ResetIncrementalMarkerTx(tx, sessionID); err != nil {
		return err
	}
	if err := UpdateSessionAutomationFromMessagesTx(tx, sessionID); err != nil {
		return err
	}
	if signals != nil {
		if err := updateSessionSignalsTx(tx, sessionID, *signals); err != nil {
			return err
		}
		if err := ReplaceSecretFindingsTx(
			tx, sessionID, findings,
			signals.SecretLeakCount, signals.SecretsRulesVersion,
		); err != nil {
			return err
		}
	}
	if cp == nil || blobs == nil {
		if err := deleteParserCheckpointTx(ctx, tx, sessionID); err != nil {
			return err
		}
	} else {
		c := *cp
		b := *blobs
		c.SessionID = sessionID
		b.SessionID = sessionID
		if err := db.upsertParserCheckpointTx(ctx, tx, c, b); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) replaceSessionContentStaged(
	ctx context.Context,
	sessionID string, msgs []Message,
	staged StagedToolResults, blocked map[string]bool,
	signalsFn StagedSignalsFunc,
	cp *ParserCheckpoint, blobs *ParserCheckpointBlobs,
	write *SessionBatchWrite,
) error {
	if db.ArchiveContent().OmitsToolContent() {
		// The in-memory rows contain all retained metadata. Staged output is
		// excluded by this policy, so publish through the regular projection.
		var update SessionSignalUpdate
		var findings []SecretFinding
		if signalsFn != nil {
			var err error
			update, findings, err = signalsFn(nil)
			if err != nil {
				return err
			}
		}
		if write != nil {
			projected := *write
			projected.Signals, projected.Findings = update, findings
			_, err := db.WriteSessionBatchAtomic(ctx, []SessionBatchWrite{projected})
			return err
		}
		return db.ReplaceSessionContentWithCheckpoint(
			ctx, sessionID, msgs, update, findings, cp, blobs,
		)
	}

	db.Mu.Lock()
	defer db.Mu.Unlock()

	// Cleanup checks committed references under Mu. Keep the inline bytes
	// until we own that lock, then hold it through the reference commit.
	cutoff := db.ToolPayloadWriteCutoff(ctx)
	if write != nil {
		*write = db.storageSessionBatchWrite(*write, cutoff)
		msgs = write.Messages
	} else {
		msgs = db.ProjectToolPayloads(msgs, cutoff)
		assetsDir := db.AssetsDir()
		if db.ToolResultImages() == config.ToolResultImagesDrop {
			assetsDir = ""
		}
		msgs = PublishUserImages(msgs, assetsDir)
	}
	if err := staged.PublishToolResultImages(ctx); err != nil {
		return err
	}

	conn, err := db.Writer().Conn(ctx)
	if err != nil {
		return fmt.Errorf("pinning writer connection: %w", err)
	}
	defer conn.Close()
	if err := attachStagedConn(ctx, conn, staged.Path()); err != nil {
		return err
	}
	defer detachStagedConn(ctx, conn)

	err = db.publishStagedContent(ctx, conn, sessionID, msgs, staged, blocked, signalsFn, cp, blobs, write, cutoff, false)
	// SQLite may defer writing comparison pages until commit. Retry the
	// whole transaction once without allocating any comparison pages.
	if sqliteErr, ok := errors.AsType[sqlite3.Error](err); ok && sqliteErr.Code == sqlite3.ErrFull {
		return db.publishStagedContent(ctx, conn, sessionID, msgs, staged, blocked, signalsFn, cp, blobs, write, cutoff, true)
	}
	return err
}

func attachStagedConn(ctx context.Context, conn *sql.Conn, path string) error {
	if _, err := conn.ExecContext(ctx, "ATTACH DATABASE ? AS "+stagedAttachName, path); err != nil {
		return fmt.Errorf("attaching codex staging db: %w", err)
	}
	// The parser's synchronous setting belongs to its own connection.
	// Only the disposable comparison rows are written to this schema.
	if _, err := conn.ExecContext(ctx, "PRAGMA codex_staging.synchronous=OFF"); err != nil {
		detachStagedConn(ctx, conn)
		return fmt.Errorf("configuring codex staging db: %w", err)
	}
	return nil
}

func (db *DB) publishStagedContent(
	ctx context.Context, conn *sql.Conn, sessionID string, msgs []Message,
	staged StagedToolResults, blocked map[string]bool, signalsFn StagedSignalsFunc,
	cp *ParserCheckpoint, blobs *ParserCheckpointBlobs, write *SessionBatchWrite,
	cutoff time.Time, compareInArchive bool,
) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := db.publishStagedSessionMetadataTx(ctx, tx, sessionID, write); err != nil {
		return err
	}

	queueGenerationBefore, queueExistedBefore, err := ArtifactExportGenerationTx(
		tx, sessionID,
	)
	if err != nil {
		return err
	}
	var storedCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, sessionID).Scan(&storedCount); err != nil {
		return fmt.Errorf("counting stored messages for %s: %w", sessionID, err)
	}
	if err := carryRepositoryTouches(tx, sessionID, msgs); err != nil {
		return err
	}
	// A different message count proves the transcript changed without
	// reading either copy of its tool output.
	contentUnchanged, rewritten := false, false
	if storedCount > 0 && storedCount == len(msgs) {
		before, err := archiveSchema.stagedSessionContentDigestTx(ctx, tx, sessionID)
		if err != nil {
			return fmt.Errorf("fingerprinting stored staged content: %w", err)
		}
		var proposed [sha256.Size]byte
		// Expiry runs on archive rows, so compare after stripping old outputs.
		if compareInArchive || (!cutoff.IsZero() && slices.ContainsFunc(msgs, func(m Message) bool {
			return len(m.ToolCalls) > 0 && ToolPayloadExpired(m.Timestamp, cutoff)
		})) {
			if err := rewriteStagedContentTx(ctx, tx, sessionID, msgs, staged, blocked, write, storedCount, cutoff); err != nil {
				return err
			}
			rewritten = true
			proposed, err = archiveSchema.stagedSessionContentDigestTx(ctx, tx, sessionID)
		} else {
			proposed, err = proposedStagedContentDigestTx(ctx, tx, sessionID, msgs, staged, blocked, write)
		}
		if err != nil {
			return fmt.Errorf("fingerprinting proposed staged content: %w", err)
		}
		contentUnchanged = before == proposed
	}
	if contentUnchanged {
		// Keep the existing row identities, transcript revision, and recall
		// evidence. The session row may have received metadata-only updates
		// before this publish, and detector rules may have advanced, so derived
		// state still has to be refreshed from the verified staged snapshot.
		var signals *SessionSignalUpdate
		var findings []SecretFinding
		if signalsFn != nil {
			update, computedFindings, err := signalsFn(contentFailureVerdicts(staged))
			if err != nil {
				return fmt.Errorf("computing unchanged staged signals for %s: %w", sessionID, err)
			}
			signals, findings = &update, computedFindings
		}
		if err := tx.Rollback(); err != nil {
			return err
		}
		return db.commitStagedDerivedStateAndCheckpoint(
			ctx, conn, sessionID, signals, findings, cp, blobs, msgs, write,
		)
	}
	if !rewritten {
		if err := rewriteStagedContentTx(ctx, tx, sessionID, msgs, staged, blocked, write, storedCount, cutoff); err != nil {
			return err
		}
	}
	// Summary resolution above recorded per-call content-failure
	// verdicts; fold them into the final signal update and findings now,
	// inside the same transaction as the rows they describe.
	var signals SessionSignalUpdate
	var findings []SecretFinding
	if signalsFn != nil {
		signals, findings, err = signalsFn(contentFailureVerdicts(staged))
		if err != nil {
			return fmt.Errorf("computing staged signals for %s: %w", sessionID, err)
		}
	}
	if err := BumpTranscriptRevisionTx(tx, sessionID); err != nil {
		return err
	}
	if !db.UsageOnlyStorage() {
		if err := RefreshSessionPromptPRLinksTx(ctx, tx, sessionID); err != nil {
			return err
		}
	}
	if err := RefreshImageTextOccurrencesTx(tx, sessionID); err != nil {
		return err
	}
	var pendingRecallRevocations RecallEvidenceRevocationEvents
	if err := ReconcileRecallEvidenceForSessionTx(
		ctx, tx, sessionID, &pendingRecallRevocations,
	); err != nil {
		return err
	}
	if err := ResetIncrementalMarkerTx(tx, sessionID); err != nil {
		return err
	}
	if err := UpdateSessionAutomationFromMessagesTx(tx, sessionID); err != nil {
		return err
	}
	if signalsFn != nil {
		if err := updateSessionSignalsTx(tx, sessionID, signals); err != nil {
			return err
		}
		if err := ReplaceSecretFindingsTx(tx, sessionID, findings,
			signals.SecretLeakCount, signals.SecretsRulesVersion); err != nil {
			return err
		}
	} else {
		// Changed content cannot retain findings or signal freshness from the
		// previous transcript, even when this import skips recomputation.
		if err := ReplaceSecretFindingsTx(tx, sessionID, nil, 0, ""); err != nil {
			return err
		}
		if err := InvalidateSessionSignalsTx(ctx, tx, sessionID); err != nil {
			return err
		}
	}
	if err := EnqueueArtifactExportIfGenerationUnchangedTx(
		tx, sessionID, queueGenerationBefore, queueExistedBefore,
	); err != nil {
		return err
	}
	if cp == nil || blobs == nil {
		if err := deleteParserCheckpointTx(ctx, tx, sessionID); err != nil {
			return err
		}
	} else {
		c := *cp
		b := *blobs
		// The checkpoint row is keyed by session id just like the blobs;
		// an idPrefix-rewritten publish must not strand the row under the
		// parser-native id or collide with a local session sharing it.
		c.SessionID = sessionID
		b.SessionID = sessionID
		if err := db.upsertParserCheckpointTx(ctx, tx, c, b); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	pendingRecallRevocations.Flush()
	return nil
}

// contentFailureVerdicts reads the per-call verdicts a staging handle
// captured during summary resolution. Handles that do not expose them
// yield nil, which signalsFn treats as an empty verdict set.
func contentFailureVerdicts(staged StagedToolResults) map[string]StagedToolVerdict {
	if v, ok := staged.(interface {
		ContentFailures() map[string]StagedToolVerdict
	}); ok {
		return v.ContentFailures()
	}
	return nil
}

// detachStagedConn detaches the scratch database from the writer
// connection. It runs after the transaction settles (deferred), so the
// connection returns to the pool clean. A failed detach would poison the
// single-connection writer pool for every later publish, so the
// connection is discarded instead.
func detachStagedConn(ctx context.Context, conn *sql.Conn) {
	if _, err := conn.ExecContext(
		context.WithoutCancel(ctx), "DETACH DATABASE "+stagedAttachName,
	); err != nil {
		log.Printf("detaching codex staging db: %v", err)
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
}

// Keep the proposed rows on the staging drive, where the parser checked
// capacity. CREATE AS drops primary keys, so rowid breaks ties in both schemas.
func proposedStagedContentDigestTx(
	ctx context.Context, tx *sql.Tx, sessionID string, msgs []Message,
	staged StagedToolResults, blocked map[string]bool, write *SessionBatchWrite,
) ([sha256.Size]byte, error) {
	if _, err := tx.ExecContext(ctx, `
		CREATE TABLE codex_staging.messages AS SELECT * FROM main.messages LIMIT 0;
		CREATE TABLE codex_staging.tool_calls AS SELECT * FROM main.tool_calls LIMIT 0;
		CREATE TABLE codex_staging.tool_result_events AS SELECT * FROM main.tool_result_events LIMIT 0;
		CREATE INDEX codex_staging.staged_message_order ON messages(session_id, ordinal);
		CREATE UNIQUE INDEX codex_staging.staged_message_id ON messages(id);
		CREATE INDEX codex_staging.staged_event_order ON tool_result_events(tool_call_message_ordinal, call_index, event_index);
	`); err != nil {
		return [sha256.Size]byte{}, err
	}
	if err := comparisonSchema.insertStagedSessionRowsTx(ctx, tx, sessionID, msgs, staged, blocked, write); err != nil {
		return [sha256.Size]byte{}, err
	}
	return comparisonSchema.stagedSessionContentDigestTx(ctx, tx, sessionID)
}

func rewriteStagedContentTx(
	ctx context.Context, tx *sql.Tx, sessionID string, msgs []Message,
	staged StagedToolResults, blocked map[string]bool, write *SessionBatchWrite, storedCount int, cutoff time.Time,
) error {
	// The floor compares message rows only; loading tool content would undo
	// the bounded memory staging exists for.
	var stored []Message
	active, err := ConversationExportActiveTx(tx)
	if err != nil {
		return err
	}
	if storedCount > 0 && active {
		if stored, err = sessionMessageRowsTx(ctx, tx, sessionID); err != nil {
			return err
		}
	}
	if err := reconcileRewrittenConversationTx(tx, sessionID, stored, msgs, false); err != nil {
		return err
	}
	pins, err := savePinsTx(tx, sessionID, msgs)
	if err != nil {
		return err
	}
	if err := deleteSessionMessagesTx(tx, sessionID); err != nil {
		return err
	}
	if err := archiveSchema.insertStagedSessionRowsTx(ctx, tx, sessionID, msgs, staged, blocked, write); err != nil {
		return err
	}
	if err := RestorePinsTx(tx, sessionID, pins); err != nil {
		return err
	}
	// Staging streams results straight from scratch, bypassing the ordinary
	// message projection. Apply retention before fingerprinting or publishing.
	if !cutoff.IsZero() {
		if _, err := ExpireToolPayloadsTx(ctx, tx, sessionID, cutoff); err != nil {
			return err
		}
	}
	return nil
}

func (schema transcriptSchema) insertStagedSessionRowsTx(
	ctx context.Context, tx *sql.Tx, sessionID string, msgs []Message,
	staged StagedToolResults, blocked map[string]bool, write *SessionBatchWrite,
) error {
	if len(msgs) == 0 {
		return nil
	}

	ids, err := schema.insertMessagesTx(tx, msgs)
	if err != nil {
		return err
	}

	positions := make(map[string]StagedToolCallPosition)
	callOccurrences := make(map[string]int)
	chunk := make([]ToolCall, 0, toolCallInsertRowsPerStmt)
	var chunkBytes int64
	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		if err := schema.insertToolCallsChunkTx(tx, chunk); err != nil {
			return err
		}
		chunk = chunk[:0]
		chunkBytes = 0
		return nil
	}
	var retainedMessages []Message
	for i, m := range msgs {
		var retainedMessage Message
		if write != nil && write.CodexForkState != nil {
			retainedMessage = m
			retainedMessage.ToolCalls = slices.Clone(m.ToolCalls)
		}
		for callIdx := range m.ToolCalls {
			tc := ToolCall{
				payloadStripped:   m.ToolCalls[callIdx].payloadStripped,
				MessageID:         ids[i],
				SessionID:         m.SessionID,
				ToolName:          m.ToolCalls[callIdx].ToolName,
				Category:          m.ToolCalls[callIdx].Category,
				ToolUseID:         m.ToolCalls[callIdx].ToolUseID,
				InputJSON:         m.ToolCalls[callIdx].InputJSON,
				SkillName:         m.ToolCalls[callIdx].SkillName,
				SubagentSessionID: m.ToolCalls[callIdx].SubagentSessionID,
				FilePath:          m.ToolCalls[callIdx].FilePath,
				CallIndex:         ResolvedToolCallIndex(callIdx, m.ToolCalls[callIdx]),
				RepositoryTouches: m.ToolCalls[callIdx].RepositoryTouches, usageTouchCandidate: m.ToolCalls[callIdx].usageTouchCandidate, usageRebuildTouch: m.ToolCalls[callIdx].usageRebuildTouch, usageTouchReadOnly: m.ToolCalls[callIdx].usageTouchReadOnly,
			}
			occurrence := callOccurrences[tc.ToolUseID]
			callOccurrences[tc.ToolUseID] = occurrence + 1
			stageKey := StagedToolCallKey(tc.ToolUseID, occurrence)
			forkCall, retained := false, false
			if write != nil && write.CodexForkState != nil {
				originalKey, mapped := write.StagedToolKeys[stageKey]
				forkCall, retained = mapped, !mapped
				if mapped {
					stageKey = originalKey
				}
			}
			// Archive-only calls use occurrence keys even without a provider ID.
			if tc.ToolUseID != "" || forkCall {
				if !retained {
					if retainedMessage.ToolCalls != nil {
						retainedMessage.ToolCalls[callIdx].ResultEvents = nil
					}
					positions[stageKey] = StagedToolCallPosition{
						ToolUseID: tc.ToolUseID,
						Ordinal:   m.Ordinal,
						CallIndex: tc.CallIndex,
					}
					summary, length, err := staged.ResolveSummary(
						ctx, tx, stageKey,
					)
					if err != nil {
						return fmt.Errorf(
							"resolving staged summary for %s/%s: %w",
							sessionID, tc.ToolUseID, err,
						)
					}
					tc.ResultContentLength = length
					if !blocked[tc.Category] {
						tc.ResultContent = summary
					}
				} else {
					tc.ResultContent = m.ToolCalls[callIdx].ResultContent
					tc.ResultContentLength = m.ToolCalls[callIdx].ResultContentLength
				}
				chunkBytes += int64(len(tc.ResultContent))
			}
			chunk = append(chunk, tc)
			// Flush by byte budget as well as count: resolved summaries
			// are the largest per-call strings, and a count-only bound
			// (toolCallInsertRowsPerStmt) would still accumulate up to
			// count * max-summary-size bytes of resolved content before
			// the insert.
			if len(chunk) >= toolCallInsertRowsPerStmt ||
				chunkBytes >= toolCallStagedChunkBytes {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		if retainedMessage.ToolCalls != nil {
			retainedMessages = append(retainedMessages, retainedMessage)
		}
	}
	if err := flush(); err != nil {
		return err
	}

	if err := staged.InsertEventsTx(
		ctx, StagedWriteTx{tx, schema}, sessionID, positions,
	); err != nil {
		return err
	}
	// Retained archive rows carry their complete result events in memory.
	// Parsed rows carry placeholders and get their events from scratch above.
	return schema.insertToolResultEventsTx(tx, resolveToolResultEvents(retainedMessages))
}

// toolCallStagedChunkBytes bounds resolved summary content in addition to
// the shared SQL parameter limit, since one summary can dwarf ordinary rows.
const toolCallStagedChunkBytes = 16 << 20

// WriteSessionBatchStaged publishes metadata and ownership in the same transaction
// as the streamed transcript, including unchanged-content retries.
func (db *DB) WriteSessionBatchStaged(ctx context.Context, write SessionBatchWrite,
	staged StagedToolResults, blocked map[string]bool, signals StagedSignalsFunc,
) error {
	if err := db.RequireWritable(); err != nil {
		return err
	}
	sanitized, err := SanitizeSessionBatchWriteContext(ctx, write)
	if err != nil {
		return err
	}
	ctx = db.WithToolPayloadCutoff(ctx, time.Now())
	if err := db.replaceSessionContentStaged(ctx, sanitized.Session.ID, sanitized.Messages, staged, blocked, signals,
		sanitized.Checkpoint, sanitized.CheckpointBlobs, &sanitized); err != nil {
		return err
	}
	db.NotifyUsageSessions([]string{write.Session.ID})
	return nil
}

func (db *DB) publishStagedSessionMetadataTx(ctx context.Context, tx *sql.Tx, sessionID string, write *SessionBatchWrite) error {
	if write == nil {
		return CheckSessionPushReservationTx(ctx, tx, sessionID)
	}
	result, err := db.upsertSessionBatchTx(ctx, tx, *write)
	if err != nil {
		return err
	}
	queries := ContextTransaction{Ctx: ctx, Tx: tx}
	if err := db.writeSessionBatchMetadataTx(ctx, tx, queries, *write, result); err != nil {
		return err
	}
	if write.DataVersion > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version=? WHERE id=?`, write.DataVersion, write.Session.ID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET source_missing_at=NULL WHERE id=?`, write.Session.ID)
	return err
}
