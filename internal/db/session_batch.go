package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

// SessionBatchWrite is one full session rewrite for a bulk
// rebuild. Callers must provide a complete session row, the
// complete message set to store, the computed signal values,
// and the data version to stamp after messages are written.
type SessionBatchWrite struct {
	ArtifactImport          bool
	ExternalParentSessionID *string
	CodexForkState          *CodexForkState
	// StagedToolKeys maps final occurrence keys back to the parsed scratch keys.
	StagedToolKeys         map[string]string
	UsageTurnAliases       []UsageTurnAlias
	UsageTurnDigests       map[string]string
	GptmeTimestampEvidence GptmeTimestampEvidence
	ArchiveProvenance      *ArchiveSessionProvenance
	Session                Session
	Messages               []Message
	UsageEvents            []UsageEvent
	// PlanUsage replaces the session's plan usage row; nil removes it.
	PlanUsage *SessionPlanUsage
	// CodexCloudAccount records the Codex cloud account key of an imported
	// chat; empty leaves the stored key unchanged.
	CodexCloudAccount string
	// SessionTotal replaces the session's recorded total when
	// ReplaceSessionTotal is set; nil then removes it. Writes that are not
	// a full parse leave the stored total alone.
	SessionTotal        *SessionUsageTotal
	ReplaceSessionTotal bool
	IdentityObservation export.ProjectIdentityObservation
	// IdentitySnapshotProject distinguishes legacy omission (nil, use the
	// aggregate project) from an explicit empty parser source (omit snapshot).
	IdentitySnapshotProject *string
	Signals                 SessionSignalUpdate
	Findings                []SecretFinding
	// SkipSignalUpdates omits automatic quality-signal and secret-finding
	// persistence for bounded ingestion callers that do not consume it.
	SkipSignalUpdates bool
	DataVersion       int
	ReplaceMessages   bool
	// ReplaceIfStale promotes a complete transcript write to replacement when
	// the stored session has an older nonzero data_version. Leave false for
	// append, stored-row completion, and metadata-only writes so omitted rows
	// are never deleted.
	ReplaceIfStale bool
	// KeepTrashedCopyOnlyOnPinLoss keeps the previous session in Trash only if a replacement loses a pin or note.
	KeepTrashedCopyOnlyOnPinLoss bool
	// CompleteStoredRows preserves message IDs while completing text, usage, model, and source identity.
	// It adds missing calls and fills missing ChatGPT programs, empty results, and missing events on matching calls.
	CompleteStoredRows bool
	// RejectMessageCountDecrease prevents full replacement with fewer messages.
	RejectMessageCountDecrease bool
	// ReplaceOnlyUnder, when set, keeps a stored session whose source file is not
	// in this folder. An upload names its folder here, so it replaces an earlier
	// upload but never a session that comes from another source.
	// WriteSessionBatchAtomic checks it.
	ReplaceOnlyUnder string
	Checkpoint       *ParserCheckpoint
	CheckpointBlobs  *ParserCheckpointBlobs
	// ClaudeSubagentSources changes local provenance with the message write.
	// Nil leaves provenance unchanged; appends retain earlier contributors.
	ClaudeSubagentSources []string
	// ToolResultImages overrides the DB policy for this sync-engine write.
	ToolResultImages *config.ToolResultImages
	// ResultsFiltered marks messages already filtered by the sync engine.
	ResultsFiltered bool
}

func (db *DB) projectSessionBatchMessages(write SessionBatchWrite, cutoff time.Time) []Message {
	policy := db.ToolResultImages()
	if write.ToolResultImages != nil {
		policy = *write.ToolResultImages
	}
	messages := write.Messages
	if !write.ResultsFiltered {
		messages = db.FilterBlockedResults(messages)
	}
	projected, _ := db.ProjectToolResultImagesForWrite(messages, policy, cutoff)
	return projected
}

// SetBlockedResultFilter sets the startup policy and imported-session signal calculation.
func (db *DB) SetBlockedResultFilter(filter func([]Message) []Message, signals func(Session, []Message) (SessionSignalUpdate, []SecretFinding)) {
	db.blockedResultFilter = filter
	db.importedSignals = signals
}

// FilterBlockedResults applies the configured result filter to messages.
func (db *DB) FilterBlockedResults(messages []Message) []Message {
	if db.blockedResultFilter == nil {
		return messages
	}
	return db.blockedResultFilter(messages)
}

// storageSessionBatchWrite applies the archive's image, content, and usage-only policies to a sanitized write before the transaction writes it.
func (db *DB) storageSessionBatchWrite(write SessionBatchWrite, cutoff time.Time) SessionBatchWrite {
	write.Messages = db.projectSessionBatchMessages(write, cutoff)
	if db.ArchiveContent().OmitsToolContent() {
		write.Signals.ToolObservations = []ToolObservation{}
	}
	var digests map[string]string
	write.Session, write.Messages, digests = db.sessionMessagesAndDigestsForStorage(write.Session, write.Messages, cutoff)
	if len(digests) > 0 {
		if write.UsageTurnDigests == nil {
			write.UsageTurnDigests = digests
		} else {
			merged := maps.Clone(write.UsageTurnDigests)
			maps.Copy(merged, digests)
			write.UsageTurnDigests = merged
		}
	}
	if db.UsageOnlyStorage() {
		write.Signals = usageOnlySignalUpdate()
		write.Findings = nil
		write.SkipSignalUpdates = false
	}
	return write
}

func (db *DB) StorageImportedSessionBatchWrite(ctx context.Context, write SessionBatchWrite) SessionBatchWrite {
	cutoff := db.ToolPayloadWriteCutoff(ctx)
	expired := !cutoff.IsZero() && slices.ContainsFunc(write.Messages, func(m Message) bool {
		return (len(m.ToolCalls) > 0 || isToolOutputRow(m)) && ToolPayloadExpired(m.Timestamp, cutoff)
	})
	write = db.storageSessionBatchWrite(write, cutoff)
	if !db.UsageOnlyStorage() && (db.ArchiveContent().OmitsToolContent() || expired) {
		// The sender's signals were computed from content this archive discards.
		write.Signals = SessionSignalUpdate{}
		write.Findings = nil
		write.SkipSignalUpdates = false
	}
	if !db.UsageOnlyStorage() && db.importedSignals != nil {
		signals, findings := db.importedSignals(write.Session, write.Messages)
		if db.ArchiveContent().OmitsToolContent() {
			signals = SessionSignalUpdate{SecretLeakCount: signals.SecretLeakCount, SecretsRulesVersion: signals.SecretsRulesVersion}
		}
		write.Signals, write.Findings = signals, findings
	}
	return write
}

// SessionWouldShortenError reports a rejected message-count decrease.
type SessionWouldShortenError struct {
	SessionID        string
	ExistingMessages int
	IncomingMessages int
}

func (e *SessionWouldShortenError) Error() string {
	return fmt.Sprintf(
		"session %q would shrink from %d to %d messages",
		e.SessionID, e.ExistingMessages, e.IncomingMessages,
	)
}

// SessionFromOtherSourceError reports a stored session that ReplaceOnlyUnder kept.
type SessionFromOtherSourceError struct{ SessionID string }

func (e *SessionFromOtherSourceError) Error() string {
	return fmt.Sprintf("session %q comes from another source", e.SessionID)
}

func checkReplaceOnlyUnder(ctx context.Context, tx *sql.Tx, write SessionBatchWrite) error {
	if write.ReplaceOnlyUnder == "" {
		return nil
	}
	var stored string
	var size int64
	err := tx.QueryRowContext(ctx, "SELECT COALESCE(file_path, ''), COALESCE(file_size, -1) FROM sessions WHERE id = ? AND deleted_at IS NULL",
		write.Session.ID).Scan(&stored, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading source of session %s: %w", write.Session.ID, err)
	}
	if !uploadedInto(write.ReplaceOnlyUnder, stored, size) {
		return &SessionFromOtherSourceError{SessionID: write.Session.ID}
	}
	return nil
}

// uploadedInto reports whether file is <dir>/<project>/<name>. dir can have
// another spelling, or its former place when the data folder was moved. A moved
// folder still has the uploaded file in it, with the size that the archive
// recorded. With another size, the session was read from a transcript that went
// on elsewhere.
func uploadedInto(dir, file string, size int64) bool {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(file) {
		// A data folder set as a relative path gave uploads relative paths. Other
		// sources store addresses, such as s3://bucket/key or host:/path, so the
		// path counts only if the file is there.
		if file, err = filepath.Abs(file); err != nil {
			return false
		}
		if info, err := os.Stat(file); err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	if rel, err := filepath.Rel(dir, file); err == nil && filepath.IsLocal(rel) {
		return true
	}
	storedDir := filepath.Dir(filepath.Dir(file))
	if filepath.Base(storedDir) != filepath.Base(dir) {
		return false
	}
	stored, err := os.Stat(storedDir)
	if errors.Is(err, os.ErrNotExist) {
		moved, err := os.Stat(filepath.Join(dir, filepath.Base(filepath.Dir(file)), filepath.Base(file)))
		if err != nil {
			return false
		}
		return moved.Size() == size
	}
	current, currentErr := os.Stat(dir)
	return err == nil && currentErr == nil && os.SameFile(stored, current)
}

// SessionBatchResult summarizes a WriteSessionBatch call.
type SessionBatchResult struct {
	WrittenSessions  int
	WrittenMessages  int
	WrittenIndexes   []int
	ExcludedSessions int
	ExcludedIDs      []string
	// ExcludedIndexes holds the write indexes behind ExcludedIDs. Callers
	// that may batch several writes for one session id use it to tell which
	// source was skipped.
	ExcludedIndexes []int
	FailedSessions  int
	FailedIDs       []string
	Errors          []error
}

type ContextTransaction struct {
	Ctx context.Context
	Tx  *sql.Tx
}

func (tx ContextTransaction) Exec(
	query string, args ...any,
) (sql.Result, error) {
	return tx.Tx.ExecContext(tx.Ctx, query, args...)
}

func (tx ContextTransaction) Query(
	query string, args ...any,
) (*sql.Rows, error) {
	return tx.Tx.QueryContext(tx.Ctx, query, args...)
}

func (tx ContextTransaction) QueryRow(
	query string, args ...any,
) *sql.Row {
	return tx.Tx.QueryRowContext(tx.Ctx, query, args...)
}

type transactionQueries interface {
	Exec(string, ...any) (sql.Result, error)
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

// WriteSessionBatch writes multiple complete sessions inside
// one transaction. Each session is wrapped in a savepoint so a
// single bad row rolls back only that session and does not
// poison the rest of the batch.
//
// This is intended for full-resync temp databases, where there
// are no user pins to preserve yet. Use ReplaceSessionMessages
// for ordinary single-session replacement on a live database.
func (db *DB) WriteSessionBatch(
	writes []SessionBatchWrite,
) (SessionBatchResult, error) {
	return db.WriteSessionBatchContext(context.Background(), writes)
}

// WriteSessionBatchContext writes a full-session batch while bounding every
// transaction query and write with ctx.
func (db *DB) WriteSessionBatchContext(
	ctx context.Context,
	writes []SessionBatchWrite,
) (SessionBatchResult, error) {
	var result SessionBatchResult
	if err := db.RequireWritable(); err != nil {
		return result, err
	}
	if len(writes) == 0 {
		return result, nil
	}
	ctx = db.WithToolPayloadCutoff(ctx, time.Now())

	db.Mu.Lock()
	defer db.Mu.Unlock()

	tx, err := db.Writer().BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("beginning batch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ctxTx := ContextTransaction{Ctx: ctx, Tx: tx}
	var pendingRecallRevocations RecallEvidenceRevocationEvents
	var writtenUsageIDs []string

	for i, write := range writes {
		write, err = SanitizeSessionBatchWriteContext(ctx, write)
		if err != nil {
			return result, err
		}
		write = db.storageSessionBatchWrite(write, db.ToolPayloadWriteCutoff(ctx))
		savepoint := fmt.Sprintf("session_batch_%d", i)
		if _, err := ctxTx.Exec("SAVEPOINT " + savepoint); err != nil {
			return result, fmt.Errorf(
				"creating savepoint %s: %w", savepoint, err,
			)
		}

		var sessionRecallRevocations RecallEvidenceRevocationEvents
		var reconciledCopies []string
		messagesWritten, copyID, err := db.writeSessionBatchPreservingPinsTx(ctx, tx, ctxTx, write, &sessionRecallRevocations, &reconciledCopies)
		switch {
		case err == nil:
			if _, err := ctxTx.Exec("RELEASE SAVEPOINT " + savepoint); err != nil {
				return result, fmt.Errorf(
					"releasing savepoint %s: %w",
					savepoint, err,
				)
			}
			pendingRecallRevocations = append(
				pendingRecallRevocations,
				sessionRecallRevocations...,
			)
			result.WrittenSessions++
			result.WrittenMessages += messagesWritten
			result.WrittenIndexes = append(result.WrittenIndexes, i)
			writtenUsageIDs = append(writtenUsageIDs, write.Session.ID)
			if copyID != "" {
				writtenUsageIDs = append(writtenUsageIDs, copyID)
			}
			writtenUsageIDs = append(writtenUsageIDs, reconciledCopies...)
		case errors.Is(err, ErrSessionExcluded),
			errors.Is(err, ErrSessionTrashed),
			errors.Is(err, ErrLongerCopyStored):
			if rerr := rollbackSavepoint(ctxTx, savepoint); rerr != nil {
				return result, rerr
			}
			result.ExcludedSessions++
			result.ExcludedIDs = append(
				result.ExcludedIDs,
				write.Session.ID,
			)
			result.ExcludedIndexes = append(result.ExcludedIndexes, i)
		default:
			if rerr := rollbackSavepoint(ctxTx, savepoint); rerr != nil {
				return result, rerr
			}
			result.FailedSessions++
			result.FailedIDs = append(result.FailedIDs, write.Session.ID)
			result.Errors = append(result.Errors, err)
		}
	}

	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("committing batch tx: %w", err)
	}
	db.NotifyUsageSessions(writtenUsageIDs)
	pendingRecallRevocations.Flush()
	return result, nil
}

func (db *DB) WriteSessionBatchPreservingPinsTx(ctx context.Context, tx *sql.Tx, queries ContextTransaction, write SessionBatchWrite, pending *RecallEvidenceRevocationEvents) (int, string, error) {
	return db.writeSessionBatchPreservingPinsTx(ctx, tx, queries, write, pending, nil)
}

func (db *DB) writeSessionBatchPreservingPinsTx(ctx context.Context, tx *sql.Tx, queries ContextTransaction, write SessionBatchWrite, pending *RecallEvidenceRevocationEvents, reconciledCopies *[]string) (int, string, error) {
	var count int
	if write.KeepTrashedCopyOnlyOnPinLoss {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pinned_messages WHERE session_id = ?`, write.Session.ID).Scan(&count); err != nil {
			return 0, "", err
		}
	}
	if count == 0 {
		n, err := db.writeOneSessionBatchTx(ctx, tx, queries, write, pending, db.UsageOnlyStorage(), nil, reconciledCopies)
		return n, "", err
	}
	var prior sessionCopyData
	n, err := db.writeOneSessionBatchTx(ctx, tx, queries, write, pending, db.UsageOnlyStorage(), &prior, reconciledCopies)
	if err != nil || len(prior.pins) == 0 {
		return n, "", err
	}
	var restored int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pinned_messages p JOIN messages m ON m.id = p.message_id WHERE p.session_id = ?`, write.Session.ID).Scan(&restored); err != nil {
		return 0, "", err
	}
	prior.pins = slices.DeleteFunc(prior.pins, func(pin savedPin) bool { return pin.messageFound == 0 })
	if restored >= len(prior.pins) {
		return n, "", nil
	}
	src, err := db.GetArtifactExportSession(ctx, write.Session.ID)
	if err != nil {
		return 0, "", fmt.Errorf("reading session for pin preservation: %w", err)
	}
	if src == nil {
		return 0, "", fmt.Errorf("session %s missing during pin preservation", write.Session.ID)
	}
	copyID, err := db.writeTrashedSessionCopyTx(ctx, tx, queries, *src, prior, pending)
	if err == nil {
		_, err = LinkSubagentSessionsForSessionsTx(ctx, tx, []string{write.Session.ID, copyID})
	}
	return n, copyID, err
}

// WriteSessionBatchAtomic writes all sessions in one
// transaction. Any rejected or failed row rolls back the whole
// batch.
func (db *DB) WriteSessionBatchAtomic(ctx context.Context,
	writes []SessionBatchWrite,
	beforeCommit ...func() error,
) (SessionBatchResult, error) {
	var result SessionBatchResult
	if err := db.RequireWritable(); err != nil {
		return result, err
	}
	if len(writes) == 0 {
		return result, nil
	}
	ctx = db.WithToolPayloadCutoff(ctx, time.Now())

	db.Mu.Lock()
	defer db.Mu.Unlock()

	tx, err := db.Writer().Begin(ctx)
	if err != nil {
		return result, fmt.Errorf("beginning batch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var pendingRecallRevocations RecallEvidenceRevocationEvents
	var writtenUsageIDs []string

	// First for all sessions, because a write also saves images to disk, which a
	// rollback does not remove.
	cutoff := db.ToolPayloadWriteCutoff(ctx)
	var replacing []string
	for _, write := range writes {
		if err := checkReplaceOnlyUnder(ctx, tx, write); err != nil {
			result.FailedSessions++
			result.Errors = append(result.Errors, err)
			return result, err
		}
		if !cutoff.IsZero() && (write.ReplaceMessages || write.ReplaceIfStale) {
			replacing = append(replacing, write.Session.ID)
		}
	}
	// Capture the old references once, before any member replaces its rows.
	var images map[string]bool
	if len(replacing) > 0 {
		images, err = db.ExpiredToolImageFiles(ctx, cutoff, replacing...)
		if err != nil {
			return result, err
		}
	}
	for i, write := range writes {
		sanitized, err := SanitizeSessionBatchWriteContext(ctx, write)
		var messagesWritten int
		var copyID string
		var reconciledCopies []string
		if err == nil {
			write = db.storageSessionBatchWrite(sanitized, cutoff)
			messagesWritten, copyID, err = db.writeSessionBatchPreservingPinsTx(ctx, tx, ContextTransaction{Ctx: ctx, Tx: tx}, write, &pendingRecallRevocations, &reconciledCopies)
		}
		if err != nil {
			result.WrittenSessions = 0
			result.WrittenMessages = 0
			result.WrittenIndexes = nil
			switch {
			case errors.Is(err, ErrSessionExcluded),
				errors.Is(err, ErrSessionTrashed),
				errors.Is(err, ErrLongerCopyStored):
				result.ExcludedSessions++
				result.ExcludedIDs = append(
					result.ExcludedIDs,
					write.Session.ID,
				)
				result.ExcludedIndexes = append(result.ExcludedIndexes, i)
			default:
				result.FailedSessions++
				result.Errors = append(result.Errors, err)
			}
			return result, err
		}
		result.WrittenSessions++
		result.WrittenMessages += messagesWritten
		result.WrittenIndexes = append(result.WrittenIndexes, i)
		writtenUsageIDs = append(writtenUsageIDs, write.Session.ID)
		if copyID != "" {
			writtenUsageIDs = append(writtenUsageIDs, copyID)
		}
		writtenUsageIDs = append(writtenUsageIDs, reconciledCopies...)
	}

	if _, err := LinkSubagentSessionsForSessionsTx(ctx, tx, writtenUsageIDs); err != nil {
		return result, err
	}

	if len(beforeCommit) > 0 && beforeCommit[0] != nil {
		if err := beforeCommit[0](); err != nil {
			result.WrittenSessions = 0
			result.WrittenMessages = 0
			result.WrittenIndexes = nil
			return result, err
		}
	}

	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("committing batch tx: %w", err)
	}
	db.RemoveExpiredToolImagesAfterCommit(ctx, images)
	db.NotifyUsageSessions(writtenUsageIDs)
	pendingRecallRevocations.Flush()
	return result, nil
}

func SanitizeSessionBatchWriteContext(
	ctx context.Context, write SessionBatchWrite,
) (SessionBatchWrite, error) {
	messages := write.Messages
	write.Messages = make([]Message, len(messages))
	for i := range write.Messages {
		if err := ctx.Err(); err != nil {
			return SessionBatchWrite{}, err
		}
		write.Messages[i] = messages[i]
	}
	usageEvents := write.UsageEvents
	write.UsageEvents = make([]UsageEvent, len(usageEvents))
	for i := range write.UsageEvents {
		if err := ctx.Err(); err != nil {
			return SessionBatchWrite{}, err
		}
		write.UsageEvents[i] = usageEvents[i]
	}

	msgTotal, msgHasOut, msgPeak, msgHasCtx, err := batchMessageTokenTotalsContext(ctx, write.Messages)
	if err != nil {
		return SessionBatchWrite{}, err
	}
	evtTotal, evtHasOut, evtPeak, evtHasCtx, err := batchUsageEventTokenTotalsContext(ctx, write.UsageEvents)
	if err != nil {
		return SessionBatchWrite{}, err
	}
	totalFromMsgs := write.Session.HasTotalOutputTokens == msgHasOut &&
		write.Session.TotalOutputTokens == msgTotal
	totalFromEvts := write.Session.HasTotalOutputTokens == evtHasOut &&
		write.Session.TotalOutputTokens == evtTotal
	peakFromMsgs := write.Session.HasPeakContextTokens == msgHasCtx &&
		write.Session.PeakContextTokens == msgPeak
	peakFromEvts := write.Session.HasPeakContextTokens == evtHasCtx &&
		write.Session.PeakContextTokens == evtPeak

	if _, err := ValidateAndSanitizeContext(
		ctx, &write.Session, write.Messages, write.UsageEvents,
	); err != nil {
		return SessionBatchWrite{}, err
	}

	if totalFromMsgs || peakFromMsgs {
		total, hasTotal, peak, hasPeak, err := batchMessageTokenTotalsContext(ctx, write.Messages)
		if err != nil {
			return SessionBatchWrite{}, err
		}
		if totalFromMsgs {
			write.Session.TotalOutputTokens = total
			write.Session.HasTotalOutputTokens = hasTotal
		}
		if peakFromMsgs {
			write.Session.PeakContextTokens = peak
			write.Session.HasPeakContextTokens = hasPeak
		}
	}
	eventTotalNeeded := totalFromEvts && !totalFromMsgs
	eventPeakNeeded := peakFromEvts && !peakFromMsgs
	if eventTotalNeeded || eventPeakNeeded {
		total, hasTotal, peak, hasPeak, err := batchUsageEventTokenTotalsContext(ctx, write.UsageEvents)
		if err != nil {
			return SessionBatchWrite{}, err
		}
		if eventTotalNeeded {
			write.Session.TotalOutputTokens = total
			write.Session.HasTotalOutputTokens = hasTotal
		}
		if eventPeakNeeded {
			write.Session.PeakContextTokens = peak
			write.Session.HasPeakContextTokens = hasPeak
		}
	}
	return write, nil
}

func batchMessageTokenTotalsContext(
	ctx context.Context, msgs []Message,
) (totalOut int, hasOut bool, peakCtx int, hasCtx bool, err error) {
	for _, msg := range msgs {
		if err := ctx.Err(); err != nil {
			return 0, false, 0, false, err
		}
		if msg.HasOutputTokens {
			hasOut = true
			totalOut += msg.OutputTokens
		}
		if msg.HasContextTokens {
			hasCtx = true
			if msg.ContextTokens > peakCtx {
				peakCtx = msg.ContextTokens
			}
		}
	}
	return totalOut, hasOut, peakCtx, hasCtx, ctx.Err()
}

func batchUsageEventTokenTotalsContext(
	ctx context.Context, events []UsageEvent,
) (totalOut int, hasOut bool, peakCtx int, hasCtx bool, err error) {
	for _, ev := range events {
		if err := ctx.Err(); err != nil {
			return 0, false, 0, false, err
		}
		if ev.Source == "session" {
			continue
		}
		if ev.OutputTokens > 0 {
			hasOut = true
			totalOut += ev.OutputTokens
		}
		context := ev.InputTokens +
			ev.CacheCreationInputTokens +
			ev.CacheReadInputTokens
		if context > 0 {
			hasCtx = true
			if context > peakCtx {
				peakCtx = context
			}
		}
	}
	return totalOut, hasOut, peakCtx, hasCtx, ctx.Err()
}

func rollbackSavepoint(tx transactionQueries, savepoint string) error {
	if _, err := tx.Exec("ROLLBACK TO SAVEPOINT " + savepoint); err != nil {
		return fmt.Errorf(
			"rolling back savepoint %s: %w", savepoint, err,
		)
	}
	if _, err := tx.Exec("RELEASE SAVEPOINT " + savepoint); err != nil {
		return fmt.Errorf(
			"releasing rolled back savepoint %s: %w",
			savepoint, err,
		)
	}
	return nil
}

func (db *DB) writeOneSessionBatchTx(
	ctx context.Context,
	tx *sql.Tx,
	queries transactionQueries,
	write SessionBatchWrite,
	pendingRecallRevocations *RecallEvidenceRevocationEvents,
	usageOnly bool,
	prior *sessionCopyData,
	reconciledCopies *[]string,
) (int, error) {
	start := time.Now()
	var (
		priorFileHash     string
		priorAgent        string
		priorDataVersion  int
		priorMessageCount int
	)
	if write.ReplaceMessages || write.ReplaceIfStale {
		var fh sql.NullString
		_ = tx.QueryRowContext(
			ctx,
			`SELECT file_hash, agent, data_version, message_count FROM sessions WHERE id = ?`,
			write.Session.ID,
		).Scan(&fh, &priorAgent, &priorDataVersion, &priorMessageCount)
		priorFileHash = fh.String
	}
	upsertResult, err := db.upsertSessionBatchTx(ctx, tx, write)
	if err != nil {
		return 0, err
	}
	replaceMessages := write.ReplaceMessages ||
		upsertResult.SourceMissing ||
		(write.ReplaceIfStale && upsertResult.stale)
	queueGenerationBefore, queueExistedBefore, err := ArtifactExportGenerationTx(
		queries, write.Session.ID,
	)
	if err != nil {
		return 0, err
	}
	sessionExists := !upsertResult.Inserted
	replacementTranscriptChanged := false
	var stored []Message
	if replaceMessages && sessionExists {
		stored, err = prior.read(ctx, tx, write.Session.ID)
		if err != nil {
			return 0, err
		}
		if write.RejectMessageCountDecrease &&
			len(write.Messages) < len(stored) {
			return 0, &SessionWouldShortenError{
				SessionID:        write.Session.ID,
				ExistingMessages: len(stored),
				IncomingMessages: len(write.Messages),
			}
		}
		replacementTranscriptChanged = !transcriptMessagesEqual(
			stored, write.Messages,
		)
	}

	if err := db.writeSessionBatchMetadataTx(ctx, tx, queries, write, upsertResult); err != nil {
		return 0, err
	}

	msgs := write.Messages
	var pins []savedPin
	filled, completed := 0, 0
	var imageDiff *messageDiffPlan
	useDiff := false
	var diffPlan messageDiffPlan
	if replaceMessages && sessionExists {
		if !write.SkipSignalUpdates {
			ApplyToolObservations(msgs, write.Signals.ToolObservations)
		}
		carry := carryRepositoryTouches
		if write.ArtifactImport {
			carry = SaveObservedRepositoryTouches
		}
		if err := carry(queries, write.Session.ID, msgs); err != nil {
			return 0, err
		}
		var hasPins int
		if err := tx.QueryRowContext(
			ctx,
			`SELECT EXISTS(SELECT 1 FROM pinned_messages WHERE session_id = ?)`,
			write.Session.ID,
		).Scan(&hasPins); err != nil {
			return 0, fmt.Errorf("checking session pins: %w", err)
		}
		diffPlan, useDiff = planSessionMessageRewrite(stored, msgs, hasPins != 0)
		if useDiff {
			needsPinRemap, err := messageDiffNeedsPinRemapTx(ctx, tx, diffPlan)
			if err != nil {
				return 0, err
			}
			if !needsPinRemap && hasPins != 0 &&
				priorAgent == string(parser.AgentGptme) &&
				priorDataVersion > 0 && priorDataVersion < 262 &&
				write.DataVersion >= 262 &&
				(priorFileHash == "" || write.Session.FileHash == nil || *write.Session.FileHash != priorFileHash) {
				// Pre-v262 gptme stored naive local timestamps as UTC; in a
				// non-UTC timezone a replaced naive turn shifted by the local
				// offset can produce the exact same UTC timestamp string as the
				// stored v261 row. Route pinned upgrades with a changed source
				// through full pin restoration so timestamp evidence can reject
				// raw naive collisions.
				needsPinRemap = true
			}
			if !needsPinRemap && usageOnly && write.KeepTrashedCopyOnlyOnPinLoss &&
				(priorFileHash == "" || write.Session.FileHash == nil || *write.Session.FileHash != priorFileHash) {
				// Usage-only storage clears message text, so a rewritten source
				// without message IDs or timestamps can project to identical
				// rows for an unrelated reply. Route through full pin identity
				// restoration whenever a pinned row has no UUID, timestamp, or
				// content and the source file hash changed (or is absent).
				var hasIdentitilessPin int
				if err := tx.QueryRowContext(ctx, `
					SELECT EXISTS (
						SELECT 1 FROM pinned_messages p
						JOIN messages m ON m.id = p.message_id
						WHERE p.session_id = ?
							AND COALESCE(m.source_uuid, '') = ''
							AND COALESCE(m.timestamp, '') = ''
							AND m.content = ''
					)`, write.Session.ID).Scan(&hasIdentitilessPin); err != nil {
					return 0, fmt.Errorf("checking usage-only identitiless pins: %w", err)
				}
				needsPinRemap = hasIdentitilessPin != 0
			}
			if needsPinRemap {
				useDiff = false
			}
		}
		if !write.SkipSignalUpdates && write.Signals.ToolObservations != nil {
			if !useDiff || retainedToolObservationsMatch(stored, msgs, diffPlan) {
				write.Signals.ToolObservations = nil
			}
		}
		if err := reconcileReplacedConversationTx(queries, write.Session.ID, msgs, diffPlan, useDiff, usageOnly); err != nil {
			return 0, err
		}
		if !useDiff {
			pins, err = savePinsTx(queries, write.Session.ID, msgs)
			if err != nil {
				return 0, err
			}
			if prior != nil {
				prior.pins = pins
			}
			if err := deleteSessionMessagesTx(queries, write.Session.ID); err != nil {
				return 0, err
			}
		} else {
			// The rows keep their pins, but a caller that copies the old
			// transcript still needs them for the copy. That includes a
			// usage-only replace whose retained rows are all unchanged.
			if prior != nil {
				snapshot, err := savePinsTx(queries, write.Session.ID, msgs)
				if err != nil {
					return 0, err
				}
				prior.pins = snapshot
			}
			if err := applySessionMessageDiffTx(ctx, tx, write.Session.ID, diffPlan); err != nil {
				return 0, err
			}
			imageDiff = &diffPlan
			msgs = nil
		}
	} else {
		maxOrd, err := maxOrdinalTx(queries, write.Session.ID)
		if err != nil {
			return 0, err
		}
		if write.CompleteStoredRows {
			filled, err = fillEmptyToolResultsTx(
				queries, write.Session.ID, msgs, maxOrd,
			)
			if err != nil {
				return 0, err
			}
			completed, err = completeStoredMessagesTx(
				queries, &write.Session, msgs, maxOrd,
			)
			if err != nil {
				return 0, err
			}
		}
		msgs = messagesAfterOrdinal(msgs, maxOrd)
		if err := ReconcileConversationMessagesTx(queries, write.Session.ID, msgs, false, usageOnly); err != nil {
			return 0, err
		}
	}
	transcriptChanged := len(msgs) > 0 || filled > 0 || completed > 0
	if replaceMessages && sessionExists {
		transcriptChanged = replacementTranscriptChanged
	}

	if len(msgs) > 0 {
		if !write.SkipSignalUpdates && (replaceMessages || !sessionExists) {
			ApplyToolObservations(msgs, write.Signals.ToolObservations)
			write.Signals.ToolObservations = nil
		}
		ids, err := insertMessagesTx(queries, msgs)
		if err != nil {
			return 0, err
		}
		toolCalls := resolveToolCalls(msgs, ids)
		if err := insertToolCallsTx(queries, toolCalls); err != nil {
			return 0, err
		}
		events := resolveToolResultEvents(msgs)
		if err := insertToolResultEventsTx(queries, events); err != nil {
			return 0, err
		}
	}
	if completed > 0 {
		active, err := ConversationExportActiveTx(queries)
		if err != nil {
			return 0, err
		}
		if active {
			if err := withdrawConversationRowsTx(ctx, tx, "session_id = ?", write.Session.ID); err != nil {
				return 0, err
			}
			if err := RefreshConversationMessagesFromArchiveTx(
				ctx, tx, "session_id = ?", write.Session.ID,
			); err != nil {
				return 0, err
			}
		}
	}
	if err := writeClaudeSubagentSourcesTx(ctx, tx, write.Session.ID,
		write.ClaudeSubagentSources, replaceMessages || !sessionExists); err != nil {
		return 0, err
	}
	if transcriptChanged {
		bump := BumpTranscriptRevisionTx
		if !sessionExists {
			bump = bumpInsertedTranscriptRevisionTx
		}
		if err := bump(queries, write.Session.ID); err != nil {
			return 0, err
		}
	} else if replaceMessages && sessionExists && dialogueMessagesChanged(stored, write.Messages) {
		if err := bumpSearchChangeRevisionTx(queries); err != nil {
			return 0, err
		}
	}
	if !usageOnly {
		if replaceMessages {
			if err := refreshSessionPromptPRLinksFromMessagesTx(ctx, queries, write.Session.ID, write.Messages); err != nil {
				return 0, err
			}
		} else if completed > 0 || upsertResult.StructuredPRLinksChanged {
			if err := RefreshSessionPromptPRLinksTx(ctx, queries, write.Session.ID); err != nil {
				return 0, err
			}
		} else if err := appendSessionPromptPRLinksTx(ctx, queries, write.Session.ID, msgs); err != nil {
			return 0, err
		}
	}
	if imageDiff != nil {
		err = refreshMessageDiffImageTextTx(queries, write.Session.ID, *imageDiff, true)
	} else if !sessionExists || replaceMessages || filled > 0 || completed > 0 {
		err = RefreshImageTextOccurrencesTx(queries, write.Session.ID)
	} else {
		err = refreshIncrementalImageTextOccurrencesTx(queries, write.Session.ID, msgs, nil)
	}
	if err != nil {
		return 0, err
	}
	_, diffWrites := diffPlan.firstWrittenOrdinal()
	if (replaceMessages && sessionExists && (!useDiff || diffWrites)) || filled > 0 || completed > 0 {
		if err := ReconcileRecallEvidenceForSessionTx(
			ctx,
			tx,
			write.Session.ID,
			pendingRecallRevocations,
		); err != nil {
			return 0, err
		}
	}
	isCopy, err := isReplacedSessionCopyTx(ctx, tx, write.Session.ID)
	if err != nil {
		return 0, err
	}
	if !isCopy && len(write.UsageTurnAliases) > 0 {
		if err := SaveUsageTurnAliasesTx(ctx, tx, write.Session.ID, write.UsageTurnAliases); err != nil {
			return 0, err
		}
	}
	if !isCopy && len(write.UsageTurnDigests) > 0 {
		if err := SaveUsageTurnDigestsTx(ctx, tx, write.Session.ID, write.UsageTurnDigests); err != nil {
			return 0, err
		}
	}
	var gptmeEvidence GptmeTimestampEvidence
	if !isCopy && (write.Session.Agent == string(parser.AgentGptme) || priorAgent == string(parser.AgentGptme)) {
		gptmeEvidence, err = SaveGptmeTimestampEvidenceTx(ctx, tx, write.Session.ID, write.GptmeTimestampEvidence)
		if err != nil {
			return 0, err
		}
	}
	if !isCopy && replaceMessages {
		if err := deleteLiveEstimateProvenanceTx(ctx, tx, write.Session.ID); err != nil {
			return 0, err
		}
	}
	if replaceMessages {
		unchangedSource := priorFileHash != "" && write.Session.FileHash != nil && *write.Session.FileHash == priorFileHash
		sameMessageCount := priorMessageCount == write.Session.MessageCount
		gptmeTZUpgrade := priorAgent == string(parser.AgentGptme) &&
			priorDataVersion > 0 && priorDataVersion < 262 &&
			write.DataVersion >= 262
		var usageTurnAliases UsageTurnAliasGraph
		if !isCopy {
			usageTurnAliases, err = LoadUsageTurnAliasesTx(ctx, tx, write.Session.ID)
			if err != nil {
				return 0, err
			}
		}
		archiveSalt := db.CachedArchiveSalt()
		if archiveSalt == "" {
			if err := tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, ArchiveMetadataArchiveSaltKey).Scan(&archiveSalt); err == nil && archiveSalt != "" {
				db.SetCachedArchiveSalt(archiveSalt)
			}
		}
		if err := restorePinsTx(
			queries, write.Session.ID, pins, pinRestoreContext{
				unchangedSource:      unchangedSource,
				sameMessageCount:     sameMessageCount,
				gptmeTimezoneUpgrade: gptmeTZUpgrade,
				gptmeEvidence:        gptmeEvidence,
				usageOnly:            usageOnly,
				storedMsgs:           stored,
				newMsgs:              write.Messages,
				archiveSalt:          archiveSalt,
				usageTurnAliases:     usageTurnAliases,
			},
		); err != nil {
			return 0, err
		}
		// A full message replacement re-normalizes every row, so this row is
		// no longer incremental-append skew. The append-only branch
		// (ReplaceMessages=false) deliberately leaves the marker untouched so
		// earlier incrementally written rows stay flagged for parse-diff.
		if err := ResetIncrementalMarkerTx(queries, write.Session.ID); err != nil {
			return 0, err
		}
	}
	if usageOnly {
		if err := clearUsageOnlyTextTx(queries, write.Session.ID); err != nil {
			return 0, err
		}
	} else if err := UpdateSessionAutomationFromMessagesTx(
		queries, write.Session.ID,
	); err != nil {
		return 0, err
	}

	if write.DataVersion > 0 {
		if _, err := queries.Exec(
			`UPDATE sessions SET
				data_version = ?,
				local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE id = ?`,
			write.DataVersion, write.Session.ID,
		); err != nil {
			return 0, fmt.Errorf(
				"setting data_version for %s: %w",
				write.Session.ID, err,
			)
		}
	}
	if !isCopy {
		changedCopies, err := db.reconcileReplacedFamilyTx(ctx, tx, write.Session.ID)
		if err != nil {
			return 0, err
		}
		if reconciledCopies != nil && len(changedCopies) > 0 {
			*reconciledCopies = append(*reconciledCopies, changedCopies...)
		}
	}

	if !write.SkipSignalUpdates {
		if err := updateSessionSignalsTx(queries, write.Session.ID, write.Signals); err != nil {
			return 0, err
		}
		if err := ReplaceSecretFindingsTx(queries, write.Session.ID, write.Findings,
			write.Signals.SecretLeakCount, write.Signals.SecretsRulesVersion); err != nil {
			return 0, err
		}
	}
	if replaceMessages {
		if write.Checkpoint == nil || write.CheckpointBlobs == nil {
			if err := deleteParserCheckpointTx(ctx, tx, write.Session.ID); err != nil {
				return 0, err
			}
		} else {
			checkpoint := *write.Checkpoint
			blobs := *write.CheckpointBlobs
			checkpoint.SessionID = write.Session.ID
			blobs.SessionID = write.Session.ID
			if err := db.upsertParserCheckpointTx(ctx, tx, checkpoint, blobs); err != nil {
				return 0, err
			}
		}
	}
	if err := EnqueueArtifactExportIfGenerationUnchangedTx(
		queries, write.Session.ID, queueGenerationBefore, queueExistedBefore,
	); err != nil {
		return 0, err
	}

	if elapsed := time.Since(start); elapsed > slowOpThreshold {
		mode, inserted := "append", len(msgs)
		switch {
		case !sessionExists:
			mode = "initial"
		case useDiff:
			mode, inserted = "diff", len(diffPlan.inserts)
		case replaceMessages:
			mode = "replace"
		}
		var size int64
		if write.Session.FileSize != nil {
			size = *write.Session.FileSize
		}
		log.Printf("db: session batch agent=%s mode=%s bytes=%d messages=%d inserted=%d updated=%d duration=%s",
			write.Session.Agent, mode, size, len(write.Messages), inserted, len(diffPlan.Updates), elapsed.Round(time.Millisecond))
	}
	if useDiff {
		return len(write.Messages), nil
	}
	return len(msgs), nil
}

func sessionMessagesTx(
	ctx context.Context, tx *sql.Tx, sessionID string,
) ([]Message, error) {
	msgs, err := sessionMessageRowsTx(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	if err := attachToolCallsWithQuerier(ctx, tx, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// sessionMessageRowsTx reads a session's message rows without their tool calls.
func sessionMessageRowsTx(
	ctx context.Context, tx *sql.Tx, sessionID string,
) ([]Message, error) {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT %s
		FROM messages
		WHERE session_id = ?
		ORDER BY ordinal ASC`, selectMessageCols), sessionID)
	if err != nil {
		return nil, fmt.Errorf(
			"querying stored batch messages for %s: %w",
			sessionID, err,
		)
	}
	defer rows.Close()
	msgs, scanErr := ScanMessages(rows)
	closeErr := rows.Close()
	if scanErr != nil {
		return nil, scanErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return msgs, nil
}

func maxOrdinalTx(tx transactionQueries, sessionID string) (int, error) {
	var n sql.NullInt64
	err := tx.QueryRow(
		"SELECT MAX(ordinal) FROM messages WHERE session_id = ?",
		sessionID,
	).Scan(&n)
	if err != nil {
		return -1, fmt.Errorf(
			"reading max ordinal for %s: %w", sessionID, err,
		)
	}
	if !n.Valid {
		return -1, nil
	}
	return int(n.Int64), nil
}

// fillEmptyToolResultsTx writes candidate results into stored calls at
// ordinals up to maxOrd whose stored result is still empty. It never
// touches message rows or calls that already hold a result.
func fillEmptyToolResultsTx(
	tx transactionQueries, sessionID string, msgs []Message, maxOrd int,
) (int, error) {
	filled := 0
	for _, m := range msgs {
		if m.Ordinal > maxOrd {
			continue
		}
		for j, tc := range m.ToolCalls {
			if tc.ResultContent == "" && tc.ResultContentLength == 0 {
				continue
			}
			res, err := tx.Exec(
				`UPDATE tool_calls
				 SET result_content = ?, result_content_length = ?
				 WHERE session_id = ? AND call_index = ?
				   AND message_id = (
				     SELECT id FROM messages
				     WHERE session_id = ? AND ordinal = ?)
				   AND COALESCE(tool_use_id, '') = ? AND COALESCE(result_content, '') = ''
				   AND COALESCE(result_content_length, 0) = 0`,
				tc.ResultContent,
				ResolveResultContentLength(tc.ResultContent, tc.ResultContentLength),
				sessionID, ResolvedToolCallIndex(j, tc), sessionID, m.Ordinal, tc.ToolUseID,
			)
			if err != nil {
				return 0, fmt.Errorf(
					"filling tool result for %s ordinal %d: %w",
					sessionID, m.Ordinal, err,
				)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return 0, err
			}
			filled += int(n)
		}
	}
	return filled, nil
}

// Complete archived ordinals in place so pins and notes keep their message IDs.
func completeStoredMessagesTx(
	tx transactionQueries, session *Session, msgs []Message, maxOrd int,
) (int, error) {
	sessionID := session.ID
	geminiOrQwen := session.Agent == "gemini" || session.Agent == "qwen"
	subagent := session.RelationshipType == "subagent" && (geminiOrQwen || session.Agent == "kimi")
	completed := 0
	for _, m := range msgs {
		if m.Ordinal > maxOrd {
			continue
		}
		var id int64
		var role, stored, thinking, model, sourceUUID, sourceParentUUID, subtype string
		var dialogue *string
		var dialogueIsContent, isSystem, hasToolUse bool
		var contentLength int
		var usage string
		var contextTokens, outputTokens int
		var hasContext, hasOutput bool
		err := tx.QueryRow(
			`SELECT id, role, content, content_length, thinking_text, model, source_uuid, source_parent_uuid,
			        dialogue_text, dialogue_is_content, is_system, has_tool_use, source_subtype,
			        token_usage, context_tokens, output_tokens, has_context_tokens, has_output_tokens
			 FROM messages
			 WHERE session_id = ? AND ordinal = ?`,
			sessionID, m.Ordinal,
		).Scan(&id, &role, &stored, &contentLength, &thinking, &model, &sourceUUID, &sourceParentUUID,
			&dialogue, &dialogueIsContent, &isSystem, &hasToolUse, &subtype,
			&usage, &contextTokens, &outputTokens, &hasContext, &hasOutput)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("completing message for %s ordinal %d: %w", sessionID, m.Ordinal, err)
		}
		replaceText := role == m.Role && (CompletesStoredText(stored, m) || stored == "" && m.Content != "")
		withdraw := m.SourceSubtype == parser.SourceSubtypeWithdrawn && subtype != m.SourceSubtype && role == m.Role && (stored == m.Content || replaceText)
		if withdraw {
			isSystem, subtype = true, m.SourceSubtype
		}
		sameSource := sourceUUID != "" && sourceUUID == m.SourceUUID
		matches := role == m.Role && (sameSource || stored == "" || stored == m.Content || replaceText)
		if !matches {
			m.ToolCalls, m.HasToolUse = nil, false
		}
		usageChanged := false
		fillThinking := false
		completeUsage := matches && (geminiOrQwen || subagent)
		if completeUsage && (sourceUUID == "" || m.SourceUUID == "" || sameSource) {
			fillThinking = subagent && m.ThinkingText != "" && (thinking == "" || IsTextExtension(thinking, m.ThinkingText))
			grows := m.ContextTokens > contextTokens || m.OutputTokens > outputTokens
			if len(m.TokenUsage) > 0 && usage != string(m.TokenUsage) && (usage == "" || m.ContextTokens >= contextTokens && m.OutputTokens >= outputTokens) {
				usage = string(m.TokenUsage)
				usageChanged = true
			}
			usageChanged = usageChanged || grows || m.HasContextTokens && !hasContext || m.HasOutputTokens && !hasOutput
			contextTokens, outputTokens = max(contextTokens, m.ContextTokens), max(outputTokens, m.OutputTokens)
			hasContext, hasOutput = hasContext || m.HasContextTokens, hasOutput || m.HasOutputTokens
		}
		added, err := completeStoredCallsTx(tx, id, m)
		if err != nil {
			return 0, fmt.Errorf("completing calls for %s ordinal %d: %w", sessionID, m.Ordinal, err)
		}
		toolUse := hasToolUse || m.HasToolUse || len(m.ToolCalls) > 0
		filledUUID := cmp.Or(sourceUUID, m.SourceUUID)
		filledParentUUID := cmp.Or(sourceParentUUID, m.SourceParentUUID)
		if !withdraw && !fillThinking && !usageChanged && !replaceText && toolUse == hasToolUse && model == cmp.Or(model, m.Model) && sourceUUID == filledUUID && sourceParentUUID == filledParentUUID {
			if added {
				completed++
			}
			continue
		}
		if subtype != parser.SourceSubtypeWithdrawn && stored == "" && (replaceText || subagent && matches) {
			isSystem = m.IsSystem
		}
		if fillThinking {
			thinking = m.ThinkingText
		}
		if replaceText {
			stored, contentLength = m.Content, m.ContentLength
			dialogue, dialogueIsContent = StoredDialogue(m.Content, thinking, m.DialogueText)
		}
		update := `UPDATE messages SET content = ?, content_length = ?, model = ?, source_uuid = ?, source_parent_uuid = ?,
			        dialogue_text = ?, dialogue_is_content = ?, is_system = ?, has_tool_use = ?, source_subtype = ?,
			        is_compact_boundary = CASE WHEN ? THEN 0 ELSE is_compact_boundary END`
		args := []any{
			stored, contentLength, cmp.Or(model, m.Model), filledUUID, filledParentUUID,
			dialogue, dialogueIsContent, isSystem, toolUse, subtype, withdraw,
		}
		if usageChanged {
			usageOutput, searches := storedMessageUsageCounters(usage)
			update += `, token_usage = ?, context_tokens = ?, output_tokens = ?, has_context_tokens = ?, has_output_tokens = ?,
			             usage_output_tokens = ?, usage_web_search_requests = ?`
			args = append(args, usage, contextTokens, outputTokens, hasContext, hasOutput, usageOutput, searches)
		}
		if fillThinking {
			update += `, thinking_text = ?, has_thinking = 1`
			args = append(args, thinking)
		}
		if _, err := tx.Exec(update+" WHERE id = ?", append(args, id)...); err != nil {
			return 0, fmt.Errorf("completing message for %s ordinal %d: %w", sessionID, m.Ordinal, err)
		}
		completed++
	}
	return completed, nil
}

func completeStoredCallsTx(tx transactionQueries, id int64, m Message) (bool, error) {
	var missing, withEvents []ToolCall
	var filledInput bool
	for i, call := range m.ToolCalls {
		call.CallIndex = ResolvedToolCallIndex(i, call)
		var storedID string
		err := tx.QueryRow(`SELECT COALESCE(tool_use_id, '') FROM tool_calls WHERE message_id = ? AND call_index = ?`, id, call.CallIndex).Scan(&storedID)
		if errors.Is(err, sql.ErrNoRows) {
			missing = append(missing, call)
		} else if err != nil {
			return false, err
		}
		if err == nil && storedID != call.ToolUseID {
			continue
		}
		if err == nil && strings.HasPrefix(m.SessionID, "chatgpt:") && call.InputJSON != "" {
			res, err := tx.Exec(`UPDATE tool_calls SET input_json = ?
				WHERE message_id = ? AND call_index = ? AND tool_name = ? AND COALESCE(input_json, '') = ''`, call.InputJSON, id, call.CallIndex, call.ToolName)
			if err != nil {
				return false, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return false, err
			}
			filledInput = filledInput || n > 0
		}
		if len(call.ResultEvents) == 0 {
			continue
		}
		var hasEvents bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tool_result_events
			WHERE session_id = ? AND tool_call_message_ordinal = ? AND call_index = ?)`,
			m.SessionID, m.Ordinal, call.CallIndex).Scan(&hasEvents); err != nil {
			return false, err
		}
		if !hasEvents {
			withEvents = append(withEvents, call)
		}
	}
	if len(missing) == 0 && len(withEvents) == 0 {
		return filledInput, nil
	}
	m.ToolCalls = missing
	if err := insertToolCallsTx(tx, resolveToolCalls([]Message{m}, []int64{id})); err != nil {
		return false, err
	}
	m.ToolCalls = withEvents
	return true, insertToolResultEventsTx(tx, resolveToolResultEvents([]Message{m}))
}

func messagesAfterOrdinal(msgs []Message, maxOrd int) []Message {
	if maxOrd < 0 {
		return msgs
	}
	for i, m := range msgs {
		if m.Ordinal > maxOrd {
			return msgs[i:]
		}
	}
	return nil
}

func (db *DB) upsertSessionBatchTx(ctx context.Context, tx *sql.Tx, write SessionBatchWrite) (SessionUpsertResult, error) {
	if err := db.CheckArchiveSessionProvenanceTx(ctx, tx, write); err != nil {
		return SessionUpsertResult{}, err
	}

	if strings.TrimSpace(write.Session.GitBranch) == "" {
		fallbackBranch := ""
		if write.IdentityObservation.Project != "" &&
			(write.IdentitySnapshotProject == nil || strings.TrimSpace(*write.IdentitySnapshotProject) != "") {
			fallbackBranch = strings.TrimSpace(write.IdentityObservation.GitBranch)
		}
		var err error
		if write.Session.GitBranch, err = ResolveSessionGitBranchTx(ctx, tx, write.Session.ID, write.Session.Agent, fallbackBranch); err != nil {
			return SessionUpsertResult{}, err
		}
	}

	upsertResult, err := UpsertSessionExec(ctx, tx,
		write.Session,
		true,
	)
	if err != nil {
		return SessionUpsertResult{}, err
	}
	if err := recordArchiveSessionProvenanceTx(ctx, tx, write); err != nil {
		return SessionUpsertResult{}, err
	}
	return upsertResult, nil
}

func (db *DB) writeSessionBatchMetadataTx(ctx context.Context, tx *sql.Tx, queries transactionQueries, write SessionBatchWrite, upsertResult SessionUpsertResult) error {
	if write.IdentityObservation.Project != "" {
		normalized, err := NormalizeProjectIdentityObservation(
			write.IdentityObservation,
		)
		if err != nil {
			return err
		}
		if normalized.SessionID == "" {
			normalized.SessionID = write.Session.ID
		}
		if normalized.SessionID != write.Session.ID {
			return fmt.Errorf(
				"identity observation session id %q does not match session id %q",
				normalized.SessionID, write.Session.ID,
			)
		}
		write.IdentityObservation = normalized
	}
	if write.IdentityObservation.Project != "" {
		snapshotProject := write.IdentityObservation.Project
		allowCorrection := false
		if write.IdentitySnapshotProject != nil {
			snapshotProject = *write.IdentitySnapshotProject
			allowCorrection = true
		}
		_, err := db.UpsertProjectIdentityObservationWithSnapshotProjectTxContext(
			ctx, tx, write.IdentityObservation, snapshotProject,
			upsertResult.Inserted, allowCorrection, write.Session.RecordedProject,
		)
		if err != nil {
			return err
		}
	}
	if err := upsertResult.ReconcileProjectIdentityTx(ctx, tx, write.Session, write.IdentityObservation.Project); err != nil {
		return err
	}
	if err := writeCodexForkStateTx(ctx, tx, write.Session.ID, write.CodexForkState); err != nil {
		return err
	}
	if write.CodexCloudAccount != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO codex_cloud_accounts(session_id, account_key) VALUES (?, ?)
		 ON CONFLICT(session_id) DO UPDATE SET account_key = excluded.account_key`,
			write.Session.ID, write.CodexCloudAccount); err != nil {
			return fmt.Errorf("recording Codex cloud account: %w", err)
		}
	}
	if err := ReplaceSessionUsageEventsTx(
		queries, write.Session.ID, write.UsageEvents, false,
	); err != nil {
		return err
	}
	if err := ReplaceSessionPlanUsageTx(
		queries, write.Session.ID, write.PlanUsage, false,
	); err != nil {
		return err
	}
	if write.ReplaceSessionTotal {
		if err := ReplaceSessionUsageTotalTx(
			queries, write.Session.ID, write.SessionTotal, false,
		); err != nil {
			return err
		}
	}

	return nil
}
