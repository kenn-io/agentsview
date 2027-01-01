package sessionwrite

import (
	"context"
	"fmt"
	"log"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
)

// WriteIncremental appends new messages and partially updates
// session metadata without overwriting columns that are not
// recomputed during incremental parsing (e.g. parent_session_id,
// relationship_type). Codex refreshes file_hash because parse-diff
// uses it as the transcript fingerprint for raced-skew detection;
// Claude refreshes it so providerSingleSessionFresh can use the
// stored hash as a content fingerprint against same-size in-place
// rewrites. Other agents pass an empty hash, which COALESCE leaves
// untouched.
//
// A suffix-replacement delta (SuffixReplace) replaces only the stored
// rows from replaceFromOrdinal onward. The database adjusts the session
// aggregates by what the removed and inserted rows contribute, so the
// count and token fields computed here are ignored on that path.
func (w *Writer) WriteIncremental(ctx context.Context,
	inc *IncrementalUpdate,
) error {
	ctx = w.DB.WithToolPayloadCutoff(ctx, time.Now())
	// The full path vetoes filtered sessions in PrepareSessionWrite;
	// this is the equivalent veto at the incremental write seam, so
	// no producer can append to a session outside the cwd allow-list.
	// tryIncrementalJSONL already refuses such sessions — this guard
	// keeps the seam safe for any future producer.
	if !w.CwdFilter.Allows(inc.Cwd) {
		log.Printf(
			"incremental %s: cwd %q outside the configured "+
				"allow-list, skipping append",
			inc.SessionID, inc.Cwd,
		)
		return nil
	}

	w.CaptureT3Images(ctx, parser.ParsedSession{ID: inc.SessionID, Agent: inc.Agent, Machine: inc.Machine}, inc.Msgs)
	dbMsgs, err := toDBMessagesContext(
		ctx,
		PendingWrite{
			Sess: parser.ParsedSession{ID: inc.SessionID, Agent: inc.Agent},
			Msgs: inc.Msgs,
		},
		w.BlockedResultCategories,
	)
	if err != nil {
		return err
	}
	var dbLateHooks []db.Message
	if len(inc.LateHookMsgs) > 0 {
		dbLateHooks, err = toDBMessagesContext(
			ctx,
			PendingWrite{
				Sess: parser.ParsedSession{ID: inc.SessionID, Agent: inc.Agent},
				Msgs: inc.LateHookMsgs,
			},
			w.BlockedResultCategories,
		)
		if err != nil {
			return err
		}
		hookSanitizeStats, err := validateAndSanitizeContext(ctx, nil, dbLateHooks, nil)
		if err != nil {
			return err
		}
		w.Anomalies.RecordSanitize(hookSanitizeStats)
	}
	session := db.Session{ID: inc.SessionID, Agent: string(inc.Agent), Machine: inc.Machine, Cwd: inc.Cwd}
	if err := w.ObserveRepositoryTouches(ctx, session, dbMsgs); err != nil {
		return err
	}
	// The incremental append path bypasses PrepareSessionWrite, so run
	// the central validation/sanitization pass on the new message rows
	// here to keep coverage uniform across write paths. The fix counts
	// feed the sync summary's anomaly section.
	//
	// Deliberately only sanitize fixes are recorded here, not malformed-line
	// counts. A malformed JSONL line appended to an actively-syncing file is
	// skipped by the incremental reader, and incrementalParseFunc carries no
	// malformed-line count, so surfacing it on this path would require
	// threading a new return value through the incremental parser API across
	// every append-only agent. That is intentionally out of scope for this
	// best-effort, only-when-nonzero diagnostic: the value is still parsed and
	// persisted, and the next full sync (the periodic pass, or any
	// parser-version bump that forces a full resync) re-derives the
	// malformed-line count for the file. The incremental path therefore
	// under-reports a brand-new summary signal by at most one full-sync
	// interval; it never loses stored data and is not a regression on any
	// prior behavior (no malformed-line count was surfaced anywhere before
	// this feature). Full malformed-line coverage on the incremental path is a
	// deferred follow-up.
	sanitizeStats, err := validateAndSanitizeContext(ctx, nil, dbMsgs, nil)
	if err != nil {
		return err
	}
	w.Anomalies.RecordSanitize(sanitizeStats)

	// Adjust counts for blocked-category filtering.
	newTotal, newUser, err := postFilterCountsContext(ctx, dbMsgs)
	if err != nil {
		return err
	}
	filtered := len(inc.Msgs) - newTotal
	msgCount := inc.MsgCount - filtered
	userFiltered := CountUserMsgs(inc.Msgs) - newUser
	userMsgCount := inc.UserMsgCount - userFiltered
	var endedAt *string
	if !inc.EndedAt.IsZero() {
		s := inc.EndedAt.Format(time.RFC3339Nano)
		endedAt = &s
	}
	// Run the appended ended_at through the same timestamp plausibility
	// check the full path applies in sanitizeSession, so an implausible
	// appended timestamp is blanked here instead of persisting via the
	// incremental path while a full sync of the same file would blank it
	// (an incremental-vs-full parity divergence). The session token
	// aggregates (TotalOutputTokens/peakContextTokens) are accumulated from
	// per-message values already clamped to the per-message bound (see the
	// ClampedTokens calls feeding this update), so a corrupt new message
	// cannot inflate them past what the stored rows justify -- parity with
	// the full path, which re-derives message-derived totals from the
	// clamped rows. The sum itself is not clamped to the per-message bound,
	// since a long session legitimately exceeds it.
	endedAt, _ = blankImplausibleTimestampPtr(endedAt)

	subagentLinks := make([]db.ToolCallSubagentLink, len(inc.Links))
	for i, link := range inc.Links {
		subagentLinks[i] = db.ToolCallSubagentLink{
			ToolUseID: link.ToolUseID,
			SubagentSessionID: ApplyIDPrefixToID(
				w.IDPrefix, link.SubagentSessionID,
			),
			HasResult:        link.HasResult,
			ResultContentLen: link.ResultContentLen,
		}
		toolCall := db.ToolCall{
			ResultContent: parser.DecodedToolResultContent(
				link.ResultContentText, link.ResultContentRaw,
			),
			ResultContentLength: link.ResultContentLen,
		}
		if link.HasResult {
			event := db.ToolResultEvent{
				ToolUseID: link.ToolUseID, Source: "tool_result", Status: link.ResultStatus,
				Content: toolCall.ResultContent, ContentLength: link.ResultContentLen,
				Timestamp: timeutil.Format(link.ResultTimestamp),
			}
			db.PrepareToolResultEvent(&event)
			toolCall.ResultEvents = []db.ToolResultEvent{event}
		}
		w.Anomalies.RecordSanitize(db.SanitizeToolCall(&toolCall))
		subagentLinks[i].ResultContent = toolCall.ResultContent
		subagentLinks[i].ResultContentLen = toolCall.ResultContentLength
		subagentLinks[i].ResultEvents = toolCall.ResultEvents
	}
	toolCallResultUpdates := make(
		[]db.ToolCallResultUpdate, len(inc.ToolCallUpdates),
	)
	for i, update := range inc.ToolCallUpdates {
		resultEvents, err := convertToolResultEventsContext(
			ctx, update.ResultEvents,
		)
		if err != nil {
			return err
		}
		toolCall := db.ToolCall{ResultEvents: resultEvents}
		for j := range toolCall.ResultEvents {
			db.PrepareToolResultEvent(&toolCall.ResultEvents[j])
			toolCall.ResultEvents[j].SubagentSessionID = ApplyIDPrefixToID(
				w.IDPrefix, toolCall.ResultEvents[j].SubagentSessionID,
			)
		}
		// The database sanitizes after resolving the target category, preserving
		// raw identity and blocked-output lengths until then.
		toolCallResultUpdates[i] = db.ToolCallResultUpdate{
			ToolUseID: update.ToolUseID,
			Position: db.ToolCallPosition{
				MessageOrdinal: update.MessageOrdinal,
				CallIndex:      update.CallIndex,
			},
			Events: toolCall.ResultEvents,
		}
	}
	messageUsageUpdates := make(
		[]db.MessageTokenUsageUpdate, len(inc.MessageUsageUpdates),
	)
	for i, update := range inc.MessageUsageUpdates {
		messageUsageUpdates[i] = db.MessageTokenUsageUpdate{
			Ordinal:              update.Ordinal,
			TokenUsage:           append([]byte(nil), update.TokenUsage...),
			ContextTokens:        ClampedTokens(update.ContextTokens),
			OutputTokens:         ClampedTokens(update.OutputTokens),
			HasContextTokens:     update.HasContextTokens,
			HasOutputTokens:      update.HasOutputTokens,
			ReplaceExistingUsage: update.ReplaceExistingUsage,
		}
	}

	var replaceFromOrdinal *int
	if inc.SuffixReplace {
		replaceFromOrdinal = new(inc.ReplaceFromOrdinal)
	}
	var signalsMaintained bool
	var maintainer db.SignalMaintainer
	// Fold checkpoint-backed Codex deltas transactionally. Other append paths
	// retain their debounced recompute instead of paying for state reads and
	// signal writes on every streamed assistant message.
	if IsCodexFormatAgent(inc.Agent) && inc.Checkpoint != nil && !w.DisableSignalRecompute &&
		!inc.SuffixReplace && inc.LateHookSpliceFrom == nil &&
		!inc.hasSubstantiveUserMessage() &&
		!inc.hasCompactBoundary() &&
		!inc.hasResultSubagentLink() {
		preRev, err := w.DB.TranscriptRevision(ctx, inc.SessionID)
		if err == nil {
			var preSecrets string
			if preSecrets, err = w.DB.SessionSecretsRulesVersion(ctx,
				inc.SessionID,
			); err == nil {
				maintainer = w.newIncrementalSignalMaintainer(
					inc, messageUsageUpdates, preRev, preSecrets,
				)
			}
		}
	}
	signalsMaintained, err = w.DB.WriteSessionIncrementalWithToolResultImages(ctx,
		inc.SessionID,
		dbMsgs,
		db.IncrementalSessionUpdate{
			EndedAt:                  endedAt,
			TerminationStatus:        inc.TerminationStatus,
			MsgCount:                 msgCount,
			UserMsgCount:             userMsgCount,
			FileSize:                 inc.FileSize,
			FileMtime:                inc.FileMtime,
			FileHash:                 StrPtr(inc.FileHash),
			NextOrdinal:              inc.NextOrdinal,
			LastEntryUUID:            inc.LastEntryUUID,
			TotalOutputTokens:        inc.TotalOutputTokens,
			PeakContextTokens:        inc.PeakContextTokens,
			HasTotalOutputTokens:     inc.HasTotalOutputTokens,
			HasPeakContextTokens:     inc.HasPeakContextTokens,
			PRLinks:                  inc.PRLinks,
			SubagentLinks:            subagentLinks,
			PRLinks:                  inc.PRLinks,
			ToolCallResultUpdates:    toolCallResultUpdates,
			MessageTokenUsageUpdates: messageUsageUpdates,
			LateHookMessages:         dbLateHooks,
			LateHookSpliceFrom:       inc.LateHookSpliceFrom,
			SessionTotal:             ingest.ConvertSessionTotal(inc.SessionTotal),
			Checkpoint:               inc.Checkpoint,
			CheckpointBlobs:          inc.CheckpointBlobs,
			BlockedResultCategories:  w.BlockedResultCategories,
			SignalMaintainer:         maintainer,
			ReplaceFromOrdinal:       replaceFromOrdinal,
		},
		w.ToolResultImages,
	)
	if err != nil {
		return fmt.Errorf(
			"incremental write %s: %w",
			inc.SessionID, err,
		)
	}
	if w.IncrementalCommittedHook != nil {
		w.IncrementalCommittedHook(inc.SessionID)
	}

	// The write has committed the new file size and offset, so a later sync
	// sees no change and will not redo the project mapping or signal
	// recompute below. Finish them even if the caller cancels now. The work
	// covers this one session.
	ctx = context.WithoutCancel(ctx)
	finalProject, err := w.applyWorktreeMappingToSingleSession(
		ctx, inc.SessionID,
	)
	if err != nil {
		return err
	}
	identitySession := db.Session{
		ID:      inc.SessionID,
		Project: finalProject,
		Machine: inc.Machine,
		Cwd:     inc.Cwd,
	}
	// Appended lines hold no start cwd, so a Claude or Codex append could only
	// guess from today's checkout. The full parse already stored the evidence.
	if inc.Agent != parser.AgentClaude && inc.Agent != parser.AgentCodex {
		if err := w.writeProjectIdentityObservationWithSnapshotProject(
			ctx,
			identitySession,
			inc.SourceProject,
			inc.RecordedGitRemote,
		); err != nil {
			log.Printf(
				"incremental project identity observation %s: %v",
				inc.SessionID, err,
			)
		}
	}

	// Duplicate-prompt detection needs prior prompts. Rewrites, old tool
	// results and stale state also need a fresh snapshot. Keep those reads
	// outside both the sync lock and the archive write transaction.
	if !signalsMaintained && !w.DisableSignalRecompute {
		if maintainsSignals(inc.Agent) {
			w.SignalSched.Schedule(ctx, inc.SessionID)
		} else {
			w.SignalSched.MarkDirty(ctx, inc.SessionID)
		}
	}
	if inc.ProviderStatHash != nil {
		w.RecordProviderStatHash(
			ctx, *inc.ProviderStatHash,
		)
	}

	return nil
}
