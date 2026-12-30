package sessionwrite

import (
	"context"
	"fmt"
	"log"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// RecomputeSignalsFromDB loads a session's full message history
// and stored metadata, runs the pure in-memory signal compute
// over them, and persists the result. Used when callers don't
// already have the message slice in memory (legacy backfill,
// incremental writes).
func (w *Writer) RecomputeSignalsFromDB(
	ctx context.Context, sessionID string,
) (int, error) {
	if w.DB.ArchiveContent().UsageOnly() {
		return 0, w.DB.SettleUsageOnlySignals(ctx, sessionID)
	}
	if w.DisableSignalRecompute {
		return 0, nil
	}
	return w.RecomputeSignalsFromDBWithHook(ctx, sessionID, nil)
}

// RecomputeSignalsFromDBWithHook retries a full recompute when the transcript
// changes after its revision token is captured. beforePublish is a deterministic
// test seam invoked after the snapshot has been computed and before the
// conditional write; production callers pass nil.
func (w *Writer) RecomputeSignalsFromDBWithHook(
	ctx context.Context,
	sessionID string,
	beforePublish func(attempt int),
) (int, error) {
	const maxSnapshotAttempts = 3
	for attempt := range maxSnapshotAttempts {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		sess, err := w.DB.GetSessionFull(ctx, sessionID)
		if err != nil {
			return 0, fmt.Errorf(
				"loading session %s: %w", sessionID, err,
			)
		}
		if sess == nil {
			return 0, nil
		}
		// Capture every session-row input consumed by the signal compute before
		// loading transcript rows. The conditional transaction below rejects
		// transcript changes and metadata-only races alike.
		expectedInputs, err := db.SignalInputSnapshot(*sess)
		if err != nil {
			return 0, err
		}
		msgs, err := w.DB.GetAllMessages(ctx, sessionID)
		if err != nil {
			log.Printf(
				"signals: load messages %s: %v",
				sessionID, err,
			)
			return 0, fmt.Errorf(
				"loading messages %s: %w", sessionID, err,
			)
		}
		// Honor an explicit archive restriction immediately. Age alone
		// must not shift offsets before the sweep changes the stored text.
		projectedSession, msgs := db.ProjectSessionForStoragePolicy(*sess, msgs, w.DB.ArchiveContent())
		update, findings := ComputeSignalsAndSecrets(projectedSession, msgs)
		heapBytes := recomputeHeapBytes(msgs, findings)
		var state db.SessionSignalState
		if IsCodexFormatAgent(parser.AgentType(sess.Agent)) {
			state, err = buildSignalStateFromRows(
				sessionID, msgs, extractToolCallRows(msgs),
				expectedInputs.TranscriptRevision,
			)
			if err != nil {
				return 0, err
			}
		}
		if beforePublish != nil {
			beforePublish(attempt)
		}
		applied, err := w.DB.ReplaceSessionSignalsIfInputsMatch(ctx,
			sessionID, expectedInputs, findings, update, state,
		)
		if err != nil {
			return 0, fmt.Errorf(
				"publishing signal snapshot %s: %w", sessionID, err,
			)
		}
		if applied {
			return heapBytes, nil
		}
	}
	return 0, fmt.Errorf(
		"session %s changed during %d signal recompute attempts",
		sessionID, maxSnapshotAttempts,
	)
}
