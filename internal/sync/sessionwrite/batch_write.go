package sessionwrite

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime"
	"slices"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

const MaxWorkers = 8

// Mode says how a pass writes its sessions.
type Mode int

const (
	ModeDefault Mode = iota
	ModeBatched
	ModeBulk
	ModeFirstImport
)

var ErrSessionPreserved = errors.New("session preserved")

func IsIntentionalSessionSkip(err error) bool {
	return errors.Is(err, db.ErrSessionExcluded) ||
		errors.Is(err, db.ErrSessionTrashed) ||
		errors.Is(err, db.ErrSessionPushConflict) ||
		errors.Is(err, db.ErrLongerCopyStored)
}

func (w *Writer) WorkerCount() int {
	workers := runtime.NumCPU()
	if w.WorkerCountOverride > 0 {
		workers = w.WorkerCountOverride
	}
	return min(max(workers, 2), MaxWorkers)
}

// LinkSubagentSessions links subagent sessions to their parents in the whole
// archive, and remembers a failure so that a later pass retries it.
func (w *Writer) LinkSubagentSessions(ctx context.Context) (int, error) {
	if runtimeMetrics := ReconciliationRuntimeMetricsFor(ctx); runtimeMetrics != nil {
		runtimeMetrics.globalLinkPass()
	}
	updated, err := w.DB.LinkSubagentSessionsContext(ctx)
	w.SubagentLinkPending = err != nil
	if err != nil {
		return 0, err
	}
	return updated, nil
}

// BatchOutcome counts what a batch did and names the sessions it wrote.
type BatchOutcome struct {
	Err             error
	WrittenSessions int
	WrittenMessages int
	FailedSessions  int
	CwdFiltered     int
	Written         []bool
	Preserved       []bool
	// resolved includes actual writes plus user-excluded or trashed sessions.
	// It stays separate from written so stats and baselines count real writes.
	Resolved []bool

	ImageCleanupFailed bool
}

// MarkStaleFailedMemberWrite demotes the stored data version of an omnigent
// session whose write failed. Shared-container members have no per-file mtime
// to invalidate, so without the demotion a partial write (session row updated,
// messages not) would compare as unchanged and never be repaired.
func (w *Writer) MarkStaleFailedMemberWrite(ctx context.Context, pw PendingWrite) {
	if pw.SourceReserved || pw.Sess.Agent != parser.AgentOmnigent || pw.Sess.ID == "" {
		return
	}
	// Sessions are stored under the remote-sync prefixed ID
	// (applyRemoteRewrites in PrepareSessionWrite), so the demotion must
	// target the same row.
	id := ApplyIDPrefixToID(w.IDPrefix, pw.Sess.ID)
	staleVersion := max(db.CurrentDataVersion()-1, 0)
	if w.DB.GetSessionDataVersion(ctx, id) > staleVersion {
		if err := w.DB.SetSessionDataVersion(ctx, id, staleVersion); err != nil {
			log.Printf("mark failed member write stale for %s: %v", id, err)
		}
	}
}

// markPreservedForFullReparse marks a preserved session
// stale so the next sync performs a full replacing parse instead of
// incrementally appending from the old file_size offset after an in-place
// rewrite grows past the original file length.
func (w *Writer) markPreservedForFullReparse(
	ctx context.Context, sessionID string,
) error {
	if w.ForceParse || w.ArchiveStore != nil || sessionID == "" {
		return nil
	}
	staleVersion := max(db.CurrentDataVersion()-1, 0)
	if w.DB.GetSessionDataVersion(ctx, sessionID) > staleVersion {
		if err := w.DB.SetSessionDataVersion(ctx, sessionID, staleVersion); err != nil {
			return fmt.Errorf(
				"mark preserved session %s stale: %w", sessionID, err,
			)
		}
	}
	return nil
}

// WriteBatch writes parsed sessions and returns how many it wrote, how many
// messages they hold, how many failed, and how many the cwd filter dropped.
func (w *Writer) WriteBatch(
	batch []PendingWrite,
	writeMode Mode,
	forceReplace bool,
) (writtenSessions, writtenMessages, failedSessions, cwdFiltered int) {
	outcome := w.WriteBatchWithOutcome(batch, writeMode, forceReplace)
	return outcome.WrittenSessions, outcome.WrittenMessages,
		outcome.FailedSessions, outcome.CwdFiltered
}

func (w *Writer) WriteBatchWithOutcome(
	batch []PendingWrite,
	writeMode Mode,
	forceReplace bool,
) BatchOutcome {
	return w.WriteBatchContext(
		context.Background(), batch, writeMode, forceReplace,
	)
}

// A live reparse can erase the only asset reference before maintenance
// sees it. Rebuilds share the live directory and clean up only at swap.
func (w *Writer) expiredToolImages(ctx context.Context, batch []PendingWrite) (func(context.Context) error, error) {
	if w.DB.ToolPayloadRetentionDays == 0 || w.ArchiveStore != nil || w.DB.AssetsDir() == "" || len(batch) == 0 {
		return nil, nil
	}
	ids := make([]string, len(batch))
	for i := range batch {
		ids[i] = ApplyIDPrefixToID(w.IDPrefix, batch[i].Sess.ID)
	}
	return w.DB.ExpiredToolImageCleanup(ctx, w.DB.ToolPayloadWriteCutoff(ctx), ids...)
}

// A cancelled parse may already have committed the replacement and erased
// the last image reference. Finish the reference check while we have it.
func finishToolImageCleanup(ctx context.Context, cleanup func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	return cleanup(ctx)
}

// WriteBatchContext writes parsed sessions in the given mode and reports the
// outcome per session.
func (w *Writer) WriteBatchContext(
	ctx context.Context,
	batch []PendingWrite,
	writeMode Mode,
	forceReplace bool,
) (outcome BatchOutcome) {
	ctx = w.DB.WithToolPayloadCutoff(ctx, time.Now())
	outcome = BatchOutcome{
		Written:  make([]bool, len(batch)),
		Resolved: make([]bool, len(batch)),
	}
	if ctx.Err() != nil {
		return outcome
	}
	cleanup, err := w.expiredToolImages(ctx, batch)
	if err != nil {
		outcome.Err, outcome.FailedSessions = err, len(batch)
		return outcome
	}
	if cleanup != nil {
		defer func() {
			// Content can commit before a later usage write fails.
			if err := finishToolImageCleanup(ctx, cleanup); err != nil {
				log.Printf("removing expired tool images: %v", err)
				outcome.ImageCleanupFailed = true
				outcome.Err = errors.Join(outcome.Err, err)
			}
		}()
	}
	batch, err = w.normalizePendingWriteMachines(
		ctx, batch,
	)
	if err != nil {
		if ctx.Err() != nil {
			return outcome
		}
		log.Printf("normalize pending write machines: %v", err)
		outcome := BatchOutcome{
			Written:  make([]bool, len(batch)),
			Resolved: make([]bool, len(batch)),
		}
		for _, pw := range batch {
			w.MarkStaleFailedMemberWrite(ctx, pw)
		}
		outcome.FailedSessions = len(batch)
		return outcome
	}
	batch, err = w.PreserveUnavailableSourceProjects(
		ctx, batch,
	)
	if err != nil {
		if ctx.Err() != nil {
			return outcome
		}
		log.Printf("preserve unavailable source projects: %v", err)
		outcome := BatchOutcome{
			Written:  make([]bool, len(batch)),
			Resolved: make([]bool, len(batch)),
		}
		for _, pw := range batch {
			w.MarkStaleFailedMemberWrite(ctx, pw)
		}
		outcome.FailedSessions = len(batch)
		return outcome
	}
	if ctx.Err() != nil {
		return outcome
	}
	if writeMode == ModeBulk || writeMode == ModeBatched || writeMode == ModeFirstImport || w.DiscardWritesOnCancel {
		return w.WriteBatchBulkWithOutcomeContext(ctx, batch, forceReplace)
	}
	resolveWorktreeProject := w.LoadWorktreeProjectResolverContext(ctx)
	var touchObserver batchTouchObserver
	for i, pw := range batch {
		if pw.SourceReserved {
			outcome.Resolved[i] = true
			continue
		}
		if ctx.Err() != nil {
			return outcome
		}
		claudeSources, err := w.claudeSubagentWriteSources(ctx, pw)
		if err != nil {
			outcome.Err = err
			outcome.FailedSessions++
			return outcome
		}
		if pw.requiresAtomicWrite(claudeSources) || revisesEarlierMessages(pw.Sess.Agent) {
			version := w.DB.GetSessionDataVersion(ctx, ApplyIDPrefixToID(w.IDPrefix, pw.Sess.ID))
			stale := version > 0 && version < db.CurrentDataVersion()
			written := w.WriteBatchBulkWithOutcomeContext(ctx, batch[i:i+1], forceReplace || stale)
			outcome.WrittenSessions += written.WrittenSessions
			outcome.WrittenMessages += written.WrittenMessages
			outcome.FailedSessions += written.FailedSessions
			outcome.CwdFiltered += written.CwdFiltered
			outcome.Written[i] = written.Written[0]
			outcome.Resolved[i] = written.Resolved[0]
			if written.Err != nil {
				outcome.Err = errors.Join(outcome.Err, written.Err)
			}
			continue
		}
		prepared, verdict, prepErr := w.prepareSessionNormalizedWithObserverContext(
			ctx, pw, resolveWorktreeProject, true, &touchObserver, true,
		)
		if prepErr != nil {
			outcome.Err = prepErr
			outcome.FailedSessions++
			return outcome
		}
		if verdict != OK {
			switch verdict {
			case OK, sessionWritePreserved, sessionWritePreservedFromArchive:
			case SessionWriteCwdFiltered:
				outcome.CwdFiltered++
			case sessionWriteLongerCopyKept:
				outcome.Resolved[i] = true
				w.CacheLongerCopyKept(pw)
			case sessionWritePreservedNeedsFullReparse:
				if err := w.markPreservedForFullReparse(
					ctx, ApplyIDPrefixToID(w.IDPrefix, pw.Sess.ID),
				); err != nil {
					outcome.Err = err
					outcome.FailedSessions++
					return outcome
				}
			}
			continue
		}
		s, msgs := prepared.Session, prepared.Messages
		// Detect stale parser version BEFORE UpsertSession
		// overwrites it. Existing message rows from an
		// older parser lack new metadata columns, and newly
		// emitted compact-boundary messages can shift the
		// ordinal stream — both demand a full rewrite
		// rather than the append-only writeMessages path.
		stale := false
		if existing := w.DB.GetSessionDataVersion(ctx, s.ID); existing > 0 &&
			existing < db.CurrentDataVersion() {
			stale = true
		}
		if ctx.Err() != nil {
			return outcome
		}

		// The session row must exist before messages can be inserted (FK
		// constraint), but a row stays source-missing until every
		// dependent write succeeds below. For incremental updates
		// (WriteIncremental), messages are written first since the session
		// already exists.
		revivingSourceMissing, err := w.upsertSessionPendingContentForWrite(ctx, pw, s)
		if err != nil {
			if ctx.Err() != nil {
				return outcome
			}
			if IsIntentionalSessionSkip(err) {
				outcome.Resolved[i] = true
				if pw.Sess.File.Path != "" {
					w.CacheSkip(
						pw.Sess.File.Path,
						pw.Sess.File.Mtime,
						pw.Sess.File.Hash,
					)
				}
				continue
			}
			log.Printf("upsert session %s: %v", s.ID, err)
			w.MarkStaleFailedMemberWrite(ctx, pw)
			outcome.FailedSessions++
			continue
		}
		replaceMessages := shouldReplaceFullParseMessages(
			pw, forceReplace, stale, revivingSourceMissing,
		)

		update := prepared.Signals
		findings := prepared.Findings
		var werr error
		if replaceMessages && pw.Staged != nil {
			// The staged sink owns this parse's tool-result rows, and only the
			// staged write publishes them, so it runs even when signal
			// recomputation is disabled.
			werr = w.writeStagedFullParse(ctx, s, msgs, pw, nil)
		} else if replaceMessages && !w.DisableSignalRecompute {
			update, werr = w.attachFullSignalState(s, msgs, update, nil)
			if werr != nil {
				log.Printf("compute full signals %s: %v", s.ID, werr)
				outcome.FailedSessions++
				continue
			}
			if ctx.Err() != nil {
				return outcome
			}
			if IsCodexFormatAgent(pw.Sess.Agent) {
				cp, blobs, cpErr := w.buildCodexFullParseCheckpoint(
					pw.Sess.File.Path, pw,
				)
				if cpErr != nil {
					log.Printf(
						"checkpoint build %s: %v",
						pw.Sess.File.Path, cpErr,
					)
					cp, blobs = nil, nil
				}
				werr = w.DB.ReplaceSessionContentWithCheckpointAndToolResultImages(ctx,
					s.ID, msgs, update, findings, cp, blobs,
					prepared.imagePolicy,
				)
			} else {
				werr = w.DB.ReplaceSessionContentWithToolResultImages(ctx,
					s.ID, msgs, update, findings, prepared.imagePolicy,
				)
			}
		} else if replaceMessages {
			if msgs == nil {
				msgs = []db.Message{}
			}
			werr = w.DB.ReplaceSessionMessagesWithToolResultImages(ctx,
				s.ID, msgs, prepared.imagePolicy,
			)
		} else {
			if !w.DisableSignalRecompute && ctx.Err() != nil {
				return outcome
			}
			werr = w.writeMessages(ctx, s.ID, msgs)
		}
		if werr != nil {
			if ctx.Err() != nil {
				return outcome
			}
			log.Printf(
				"write messages for %s: %v",
				s.ID, werr,
			)
			w.MarkStaleFailedMemberWrite(ctx, pw)
			outcome.FailedSessions++
			continue
		}

		if ctx.Err() != nil {
			return outcome
		}
		if err := w.DB.ReplaceSessionUsageEvents(ctx,
			s.ID, prepared.UsageEvents,
		); err != nil {
			if ctx.Err() != nil {
				return outcome
			}
			log.Printf(
				"write usage events for %s: %v",
				s.ID, err,
			)
			w.MarkStaleFailedMemberWrite(ctx, pw)
			outcome.FailedSessions++
			continue
		}
		if err := w.DB.ReplaceSessionPlanUsage(ctx,
			s.ID, prepared.PlanUsage,
		); err != nil {
			if ctx.Err() != nil {
				return outcome
			}
			log.Printf(
				"write plan usage for %s: %v",
				s.ID, err,
			)
			w.MarkStaleFailedMemberWrite(ctx, pw)
			outcome.FailedSessions++
			continue
		}
		if err := w.DB.ReplaceSessionUsageTotal(ctx,
			s.ID, prepared.SessionTotal,
		); err != nil {
			if ctx.Err() != nil {
				return outcome
			}
			log.Printf(
				"write session total for %s: %v",
				s.ID, err,
			)
			w.MarkStaleFailedMemberWrite(ctx, pw)
			outcome.FailedSessions++
			continue
		}
		if ctx.Err() != nil {
			return outcome
		}

		// Advance data_version only after the message and usage writes
		// succeeded. The pending upsert deliberately does not touch this
		// column, and source-missing state is cleared only after this
		// succeeds, so an old current version cannot hide a failed rewrite.
		if err := w.DB.SetSessionDataVersion(ctx,
			s.ID, dataVersionForWrite(pw),
		); err != nil {
			if ctx.Err() != nil {
				return outcome
			}
			log.Printf(
				"set data_version for %s: %v", s.ID, err,
			)
			w.MarkStaleFailedMemberWrite(ctx, pw)
			outcome.FailedSessions++
			continue
		}
		if ctx.Err() != nil {
			return outcome
		}

		if !replaceMessages && !w.DisableSignalRecompute {
			if ctx.Err() != nil {
				return outcome
			}
			// Same ordering contract as RecomputeSignalsFromDB: the
			// version-advancing signals update only runs after findings
			// persisted, so a partial failure leaves the session below
			// the current version for the startup backfill to retry.
			if err := w.DB.ReplaceSessionSecretFindings(ctx,
				s.ID, findings, update.SecretLeakCount,
				update.SecretsRulesVersion); err != nil {
				log.Printf("secrets: persist %s: %v", s.ID, err)
			} else if err := w.DB.UpdateSessionSignals(ctx, s.ID, update); err != nil {
				log.Printf("signals: update %s: %v", s.ID, err)
			}
		}
		if ctx.Err() != nil {
			return outcome
		}
		if err := w.DB.ClearSessionSourceMissing(ctx, s.ID); err != nil {
			if ctx.Err() != nil {
				return outcome
			}
			log.Printf("clear source-missing state for session %s: %v", s.ID, err)
			outcome.FailedSessions++
			continue
		}
		outcome.WrittenSessions++
		outcome.WrittenMessages += len(msgs)
		outcome.Written[i] = true
		outcome.Resolved[i] = true
	}
	return outcome
}

func (w *Writer) upsertSessionPendingContentForWrite(ctx context.Context,
	pw PendingWrite,
	s db.Session,
) (bool, error) {
	obs, ok := w.projectIdentityObservationForFullParse(ctx, pw, s)
	if !ok {
		return w.DB.UpsertSessionPendingContent(ctx, s)
	}
	return w.DB.UpsertSessionPendingContentWithProjectIdentity(ctx,
		s, obs, w.snapshotProjectForWrite(ctx, pw, s),
	)
}

// revisesEarlierMessages reports whether an agent's later records change
// messages it already wrote: Gemini completes a reply by repeating its ID,
// and the others attach tool results to earlier calls.
func hasCompactBoundary(messages []parser.ParsedMessage) bool {
	return slices.ContainsFunc(messages, func(m parser.ParsedMessage) bool { return m.IsCompactBoundary })
}

func revisesEarlierMessages(agent parser.AgentType) bool {
	return slices.Contains([]parser.AgentType{
		parser.AgentGemini, parser.AgentPi, parser.AgentOMP, parser.AgentOMO,
		parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentQwen,
		parser.AgentZencoder, parser.AgentKimi, parser.AgentIflow, parser.AgentAmp,
		parser.AgentQClaw, parser.AgentHermes, parser.AgentDeepSeekTUI,
		parser.AgentPositAssistant, parser.AgentOpenHands, parser.AgentPiRoam,
	}, agent)
}

func shouldReplaceFullParseMessages(
	pw PendingWrite, forceReplace, stale, revivingSourceMissing bool,
) bool {
	return forceReplace || pw.ForceReplace || pw.NeedsRetry || pw.Sess.CodexFork != nil || stale ||
		revivingSourceMissing ||
		IsCodexFormatAgent(pw.Sess.Agent) ||
		// Kiro full parses rebuild the complete accepted message projection;
		// append semantics would retain rows removed or rewritten by the source.
		pw.Sess.Agent == parser.AgentKiro ||
		pw.Sess.Agent == parser.AgentCowork ||
		// Copilot execution start/completion records arrive after the
		// assistant tool-call message and attach result events to it. An
		// append would leave the persisted tool call without those events.
		pw.Sess.Agent == parser.AgentCopilot ||
		// VS Code-format replies grow at an existing message position.
		pw.Sess.Agent == parser.AgentVSCodeCopilot ||
		pw.Sess.Agent == parser.AgentPositron ||
		IsOpenCodeFormatStorageAgent(pw.Sess.Agent) ||
		pw.Sess.Agent == parser.AgentVSCopilot ||
		pw.Sess.Agent == parser.AgentAntigravity ||
		pw.Sess.Agent == parser.AgentAntigravityCLI ||
		pw.Sess.Agent == parser.AgentQwenPaw ||
		pw.Sess.Agent == parser.AgentCortex ||
		// Vibe pairs later tool-result carrier records back to an
		// earlier assistant tool call. An incremental append would
		// only add the new ordinals and leave the existing tool call's
		// result_content empty, so force a full replace.
		pw.Sess.Agent == parser.AgentVibe ||
		// WorkBuddy pairs a later function_call_result record back to an
		// earlier function_call. An append would only add new ordinals and
		// leave the existing call's result_content empty, so force a full
		// replace.
		pw.Sess.Agent == parser.AgentWorkBuddy ||
		// RooCode pairs later command_output, MCP response, subtask
		// result, and error records back to earlier tool-call
		// messages, and strips embedded read results into them. An
		// append would leave the existing rows' result events stale.
		pw.Sess.Agent == parser.AgentRooCode ||
		pw.Sess.Agent == parser.AgentCline ||
		// Kilo Legacy pairs later command_output, MCP response,
		// and error records back to earlier tool-call messages,
		// similar to RooCode. An incremental append would leave
		// the existing rows' result events stale.
		pw.Sess.Agent == parser.AgentKiloLegacy ||
		// Poolside pairs tool_call.result back to earlier
		// tool_call.parsed messages via step_id, appending
		// ResultEvents. An incremental append would leave
		// existing tool calls without their results.
		pw.Sess.Agent == parser.AgentPoolside ||
		pw.Sess.Agent == parser.AgentReasonix ||
		// Resuming Command Code v2 rewrites it as v3 and merges tool/user
		// turns. Ordinals shrink, so appending would lose new turns.
		pw.Sess.Agent == parser.AgentCommandCode ||
		// A CodeWhale compaction shortens the source. Its archived messages
		// are merged back first, so appending by ordinal would lose new ones.
		(pw.Sess.Agent == parser.AgentDeepSeekTUI && hasCompactBoundary(pw.Msgs)) ||
		// Grok CLI 2.x (agent-host) sessions emit a complete reconciled
		// projection from ReconcileProviderHistory: summary-only refreshes and
		// compacted snapshots merge retained archive rows, while complete
		// transcripts and renamed summary stubs replace stored rows cleanly.
		(pw.Sess.Agent == parser.AgentGrok &&
			parser.IsGrokAgentHostSourcePath(pw.Sess.File.Path))
}

// writeSessionFull upserts a session and does a full
// delete+reinsert of its messages. Used by explicit
// single-session re-syncs where existing content may have
// changed (not just appended).
// writeSessionFull returns nil on success, a session skip
// sentinel for intentional skips, or another error for real
// failures.
func (w *Writer) writeSessionFull(pw PendingWrite) error {
	resolveWorktreeProject := w.LoadWorktreeProjectResolver()
	return w.WriteSessionFullWithResolver(context.Background(), pw, resolveWorktreeProject)
}

// WriteSessionFullWithResolver writes one completely parsed session.
func (w *Writer) WriteSessionFullWithResolver(
	ctx context.Context, pw PendingWrite,
	resolveWorktreeProject WorktreeProjectResolver,
) (err error) {
	ctx = w.DB.WithToolPayloadCutoff(ctx, time.Now())
	cleanup, err := w.expiredToolImages(ctx, []PendingWrite{pw})
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer func() {
			if cleanupErr := finishToolImageCleanup(ctx, cleanup); cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			}
		}()
	}
	normalized, err := w.normalizePendingWriteMachines(
		ctx, []PendingWrite{pw},
	)
	if err != nil {
		return err
	}
	preserved, err := w.PreserveUnavailableSourceProjects(
		ctx, normalized,
	)
	if err != nil {
		return err
	}
	pw = preserved[0]
	claudeSources, err := w.claudeSubagentWriteSources(ctx, pw)
	if err != nil {
		return err
	}
	if pw.requiresAtomicWrite(claudeSources) {
		outcome := w.WriteBatchBulkWithOutcomeContext(ctx, []PendingWrite{pw}, true)
		if outcome.Err != nil {
			return outcome.Err
		}
		if outcome.FailedSessions > 0 {
			return fmt.Errorf("write session %s", pw.Sess.ID)
		}
		if !outcome.Written[0] {
			return ErrSessionPreserved
		}
		w.RecordUnresolvedCodexForksAfterWrite([]PendingWrite{pw}, outcome.Written)
		return nil
	}
	prepared, verdict, err := w.PrepareSessionNormalizedContext(
		ctx, pw, resolveWorktreeProject, true,
	)
	if err != nil {
		return err
	}
	if verdict != OK {
		if verdict == sessionWritePreservedNeedsFullReparse {
			if err := w.markPreservedForFullReparse(
				ctx, ApplyIDPrefixToID(w.IDPrefix, pw.Sess.ID),
			); err != nil {
				return err
			}
		}
		return ErrSessionPreserved
	}
	s, msgs := prepared.Session, prepared.Messages
	_, err = w.upsertSessionPendingContentForWrite(ctx, pw, s)
	if err != nil {
		if IsIntentionalSessionSkip(err) {
			if pw.Sess.File.Path != "" {
				w.CacheSkip(
					pw.Sess.File.Path,
					pw.Sess.File.Mtime,
					pw.Sess.File.Hash,
				)
			}
			return err
		}
		log.Printf("upsert session %s: %v", s.ID, err)
		return err
	}
	if pw.Staged != nil {
		// The staged sink owns this parse's tool-result rows, and only the
		// staged write publishes them.
		if err := w.writeStagedFullParse(ctx, s, msgs, pw, nil); err != nil {
			log.Printf(
				"write staged session %s: %v",
				s.ID, err,
			)
			return err
		}
	} else if w.DisableSignalRecompute {
		if msgs == nil {
			msgs = []db.Message{}
		}
		if err := w.DB.ReplaceSessionMessagesWithToolResultImages(ctx,
			s.ID, msgs, prepared.imagePolicy,
		); err != nil {
			log.Printf(
				"replace messages for %s: %v",
				s.ID, err,
			)
			return err
		}
	} else {
		update, signalErr := w.attachFullSignalState(
			s, msgs, prepared.Signals, nil,
		)
		if signalErr != nil {
			return signalErr
		}
		var checkpoint *db.ParserCheckpoint
		var checkpointBlobs *db.ParserCheckpointBlobs
		if IsCodexFormatAgent(pw.Sess.Agent) {
			var checkpointErr error
			checkpoint, checkpointBlobs, checkpointErr = w.buildCodexFullParseCheckpoint(pw.Sess.File.Path, pw)
			if checkpointErr != nil {
				log.Printf(
					"checkpoint build %s: %v",
					pw.Sess.File.Path, checkpointErr,
				)
				checkpoint, checkpointBlobs = nil, nil
			}
		}
		if err := w.DB.ReplaceSessionContentWithCheckpointAndToolResultImages(ctx,
			s.ID, msgs, update, prepared.Findings, checkpoint, checkpointBlobs,
			prepared.imagePolicy,
		); err != nil {
			log.Printf(
				"replace messages for %s: %v",
				s.ID, err,
			)
			return err
		}
	}
	if err := w.DB.ReplaceSessionUsageEvents(ctx,
		s.ID, prepared.UsageEvents,
	); err != nil {
		log.Printf(
			"replace usage events for %s: %v",
			s.ID, err,
		)
		return err
	}
	if err := w.DB.ReplaceSessionPlanUsage(ctx,
		s.ID, prepared.PlanUsage,
	); err != nil {
		log.Printf(
			"replace plan usage for %s: %v",
			s.ID, err,
		)
		return err
	}
	if err := w.DB.ReplaceSessionUsageTotal(ctx,
		s.ID, prepared.SessionTotal,
	); err != nil {
		log.Printf(
			"replace session total for %s: %v",
			s.ID, err,
		)
		return err
	}

	// See WriteBatch for why data_version is bumped here
	// rather than inside UpsertSession.
	if err := w.DB.SetSessionDataVersion(ctx,
		s.ID, dataVersionForWrite(pw),
	); err != nil {
		log.Printf(
			"set data_version for %s: %v", s.ID, err,
		)
		return err
	}
	if err := w.DB.ClearSessionSourceMissing(ctx, s.ID); err != nil {
		log.Printf("clear source-missing state for session %s: %v", s.ID, err)
		return err
	}
	return nil
}
