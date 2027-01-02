package sessionwrite

import (
	"context"
	"errors"
	"log"
	"slices"
	gosync "sync"
	"sync/atomic"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

type batchSourceFile struct {
	path        string
	mtime       int64
	fingerprint string
}

// StagedToolCallPositions maps every occurrence-qualified staging key in the
// message model to its final message/call coordinates. Provider call IDs can
// repeat, so raw tool_use_id alone cannot identify a staged event target.
func StagedToolCallPositions(
	msgs []db.Message,
) map[string]db.StagedToolCallPosition {
	positions := make(map[string]db.StagedToolCallPosition)
	callOccurrences := make(map[string]int)
	for _, m := range msgs {
		for callIdx, tc := range m.ToolCalls {
			occurrence := callOccurrences[tc.ToolUseID]
			callOccurrences[tc.ToolUseID] = occurrence + 1
			stageKey := db.StagedToolCallKey(tc.ToolUseID, occurrence)
			positions[stageKey] = db.StagedToolCallPosition{
				ToolUseID: tc.ToolUseID,
				Ordinal:   m.Ordinal,
				CallIndex: db.ResolvedToolCallIndex(callIdx, tc),
			}
		}
	}
	return positions
}

// writeStagedFullParse publishes one staged streaming result. The publish
// transaction resolves every per-call summary once and runs the signals
// closure before commit, so the content-failure-aware signals and
// findings persist atomically with the message, tool-call, and event
// rows. The incremental signal state uses the same captured verdicts and
// commits with the content.
func (w *Writer) writeStagedFullParse(
	ctx context.Context, s db.Session, msgs []db.Message, pw PendingWrite,
	write *db.SessionBatchWrite,
) error {
	positions := StagedToolCallPositions(msgs)
	if cutoff := w.DB.ToolPayloadWriteCutoff(ctx); !cutoff.IsZero() {
		expired := make(map[int]bool)
		for _, m := range msgs {
			if db.ToolPayloadExpired(m.Timestamp, cutoff) {
				expired[m.Ordinal] = true
			}
		}
		for key, pos := range positions {
			if expired[pos.Ordinal] {
				delete(positions, key)
			}
		}
	}
	if write.CodexForkState != nil {
		sourcePositions := make(map[string]db.StagedToolCallPosition, len(write.StagedToolKeys))
		for final, source := range write.StagedToolKeys {
			if pos, ok := positions[final]; ok {
				sourcePositions[source] = pos
			}
		}
		positions = sourcePositions
	}
	pw.Staged.RetainedCalls = positions
	imagePolicy := *write.ToolResultImages
	var closure db.StagedSignalsFunc
	if !w.DisableSignalRecompute {
		closure = func(verdicts map[string]db.StagedToolVerdict) (
			db.SessionSignalUpdate, []db.SecretFinding, error,
		) {
			if w.DB.ToolPayloadRetentionDays > 0 {
				for key := range verdicts {
					if _, ok := positions[key]; !ok {
						delete(verdicts, key)
					}
				}
			}
			if write.CodexForkState != nil {
				finalVerdicts := make(map[string]db.StagedToolVerdict, len(verdicts))
				for final, source := range write.StagedToolKeys {
					if verdict, ok := verdicts[source]; ok {
						finalVerdicts[final] = verdict
					}
				}
				verdicts = finalVerdicts
			}
			update, findings, err := w.computeFullSignalsAndSecretsForStorage(ctx, s, msgs, verdicts, imagePolicy)
			if err != nil {
				return db.SessionSignalUpdate{}, nil, err
			}
			if w.DB.ArchiveContent().OmitsToolContent() {
				return update, findings, nil
			}
			combined := append(
				append([]db.SecretFinding(nil), findings...),
				pw.Staged.Findings(s.ID, positions)...,
			)
			update.SecretLeakCount = DefiniteFindingCount(combined)
			return update, combined, nil
		}
	}
	cp, blobs, cpErr := w.buildCodexFullParseCheckpoint(
		pw.Sess.File.Path, pw,
	)
	if pw.Sess.CodexFork != nil {
		cp, blobs = nil, nil
	}
	if cpErr != nil {
		log.Printf("checkpoint build %s: %v", pw.Sess.File.Path, cpErr)
		cp, blobs = nil, nil
	}
	write.Checkpoint, write.CheckpointBlobs = cp, blobs
	if err := w.DB.WriteSessionBatchStaged(ctx, *write, pw.Staged, w.BlockedResultCategories, closure); err != nil {
		return err
	}
	w.Anomalies.RecordSanitize(pw.Staged.ValidationStats())

	return nil
}

func (w *Writer) WriteBatchBulkWithOutcome(
	batch []PendingWrite, forceReplace bool,
) BatchOutcome {
	return w.WriteBatchBulkWithOutcomeContext(
		context.Background(), batch, forceReplace,
	)
}

func (w *Writer) WriteBatchBulkWithOutcomeContext(
	ctx context.Context, batch []PendingWrite, forceReplace bool,
) BatchOutcome {
	ctx = w.DB.WithToolPayloadCutoff(ctx, time.Now())
	return w.writeBatchWithResolver(ctx, batch, forceReplace, w.LoadWorktreeProjectResolverContext(ctx))
}

func canceledWrite(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (w *Writer) writeBatchWithResolver(
	ctx context.Context, batch []PendingWrite, forceReplace bool, resolveWorktreeProject WorktreeProjectResolver,
) BatchOutcome {
	outcome := BatchOutcome{
		Written:   make([]bool, len(batch)),
		Resolved:  make([]bool, len(batch)),
		Preserved: make([]bool, len(batch)),
	}
	writes := make([]db.SessionBatchWrite, 0, len(batch))
	pendingIndexes := make([]int, 0, len(batch))
	sources := make([]batchSourceFile, 0, len(batch))
	pendingByID := make(map[string]PendingWrite, len(batch))
	var touchObserver batchTouchObserver
	batchBytesLimit := w.RetentionBudget().writeBatchBytesLimit()
	var assembledBytes int64

	type primeParentReconcile struct {
		parentID string
		attr     parser.PrimeParentAttribution
	}
	var primeParents []primeParentReconcile
	flushWrites := func() bool {
		if len(writes) == 0 {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		tWrite := time.Now()
		result, err := w.DB.WriteSessionBatchContext(ctx, writes)
		w.PhaseStats.WriteNanos.Add(int64(time.Since(tWrite)))
		w.PhaseStats.Batches.Add(1)
		w.PhaseStats.WriteBatchSize.Add(int64(len(writes)))
		w.PhaseStats.BatchedWrites.Add(int64(result.WrittenSessions))
		if err != nil {
			outcome.Err = errors.Join(outcome.Err, err)
			if canceledWrite(err) {
				return false
			}
			log.Printf("write session batch: %v", err)
			for _, pw := range pendingByID {
				w.MarkStaleFailedMemberWrite(ctx, pw)
			}
			outcome.FailedSessions += len(writes)
			clear(writes)
			writes = writes[:0]
			pendingIndexes = pendingIndexes[:0]
			sources = sources[:0]
			clear(pendingByID)
			assembledBytes = 0
			return false
		}
		for _, writtenIndex := range result.WrittenIndexes {
			if writtenIndex >= 0 && writtenIndex < len(pendingIndexes) {
				pendingIndex := pendingIndexes[writtenIndex]
				outcome.Written[pendingIndex] = true
				outcome.Resolved[pendingIndex] = true
				if pw := batch[pendingIndex]; pw.Sess.Agent == parser.AgentPrimeAgent {
					if attr, ok := parser.ParsePrimeParentAttributionSourceVersion(writes[writtenIndex].Session.SourceVersion); ok &&
						attr.TotalDelta.NonZero() && len(attr.Entries) > 0 {
						if pw.Sess.PrimeAttribution != nil && len(pw.Sess.PrimeAttribution.DiskSiblings) > 0 {
							attr.DiskSiblings = pw.Sess.PrimeAttribution.DiskSiblings
						}
						if w.IDPrefix != "" && len(attr.DiskSiblings) > 0 {
							prefixed := make([]parser.PrimeChildUsageSummary, len(attr.DiskSiblings))
							for i, sib := range attr.DiskSiblings {
								if sib.ID != "" {
									sib.ID = ApplyIDPrefixToID(w.IDPrefix, sib.ID)
								}
								prefixed[i] = sib
							}
							attr.DiskSiblings = prefixed
						}
						primeParents = append(primeParents, primeParentReconcile{
							parentID: writes[writtenIndex].Session.ID,
							attr:     attr,
						})
					}
				}
			}
		}
		for _, id := range result.FailedIDs {
			if pw, ok := pendingByID[id]; ok {
				w.MarkStaleFailedMemberWrite(ctx, pw)
			}
		}
		// Resolve skips by write index: two sources in one batch can share a
		// session id, and each skipped source must be skip-cached.
		for _, excludedIndex := range result.ExcludedIndexes {
			if excludedIndex < 0 || excludedIndex >= len(pendingIndexes) {
				continue
			}
			pendingIndex := pendingIndexes[excludedIndex]
			outcome.Resolved[pendingIndex] = true
			if source := sources[excludedIndex]; source.path != "" {
				w.CacheSkip(
					source.path, source.mtime, source.fingerprint,
				)
			}
		}
		for _, err := range result.Errors {
			outcome.Err = errors.Join(outcome.Err, err)
			log.Printf("write session batch: %v", err)
		}
		outcome.WrittenSessions += result.WrittenSessions
		outcome.WrittenMessages += result.WrittenMessages
		outcome.FailedSessions += result.FailedSessions
		clear(writes)
		writes = writes[:0]
		pendingIndexes = pendingIndexes[:0]
		sources = sources[:0]
		clear(pendingByID)
		assembledBytes = 0
		return true
	}

	type preparedBatchItem struct {
		prepared   preparedSessionWrite
		verdict    Verdict
		provenance *db.ArchiveSessionProvenance
		write      db.SessionBatchWrite
		staged     bool
		skipFailed bool
		fatalErr   error
		prepNanos  int64
		scanNanos  int64
	}
	prepareOne := func(pw PendingWrite) preparedBatchItem {
		if pw.SourceReserved {
			return preparedBatchItem{}
		}
		tPrep := time.Now()
		prepared, verdict, prepErr := w.prepareSessionNormalizedWithObserverContext(
			ctx, pw, resolveWorktreeProject, true, &touchObserver, false,
		)
		if prepErr != nil {
			return preparedBatchItem{fatalErr: prepErr}
		}
		prepNanos := int64(time.Since(tPrep))
		if verdict != OK {
			return preparedBatchItem{
				verdict:   verdict,
				prepNanos: prepNanos,
			}
		}
		s, msgs := prepared.Session, prepared.Messages
		provenance, err := w.SessionArchiveProvenance(&s, pw.Sess.ID)
		if err != nil {
			return preparedBatchItem{fatalErr: err, prepNanos: prepNanos}
		}
		if pw.Staged != nil {
			return preparedBatchItem{
				prepared:   prepared,
				verdict:    verdict,
				provenance: provenance,
				staged:     true,
				prepNanos:  prepNanos,
			}
		}
		replaceMessages := shouldReplaceFullParseMessages(pw, forceReplace)
		update := prepared.Signals
		findings := prepared.Findings
		var scanNanos int64
		if !w.DisableSignalRecompute {
			tScan := time.Now()
			var signalErr error
			update, signalErr = w.attachFullSignalState(s, msgs, update, nil)
			if signalErr != nil {
				log.Printf("compute full signals %s: %v", s.ID, signalErr)
				return preparedBatchItem{
					verdict:    verdict,
					skipFailed: true,
					prepNanos:  prepNanos,
				}
			}
			if ctx.Err() != nil {
				return preparedBatchItem{prepNanos: prepNanos}
			}
			scanNanos = int64(time.Since(tScan))
		}
		snapshotProject := w.snapshotProjectForWrite(ctx, pw, s)
		var checkpoint *db.ParserCheckpoint
		var checkpointBlobs *db.ParserCheckpointBlobs
		if IsCodexFormatAgent(pw.Sess.Agent) && pw.Sess.CodexFork == nil {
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
		identityObservation, hasIdentityObservation := w.projectIdentityObservationForFullParse(ctx, pw, s)
		claudeSources, err := w.claudeSubagentWriteSources(ctx, pw)
		if err != nil {
			return preparedBatchItem{
				fatalErr:  err,
				prepNanos: prepNanos,
				scanNanos: scanNanos,
			}
		}
		return preparedBatchItem{
			prepared:   prepared,
			verdict:    verdict,
			provenance: provenance,
			prepNanos:  prepNanos,
			scanNanos:  scanNanos,
			write: db.SessionBatchWrite{
				CodexForkState:      prepared.codexForkState,
				StagedToolKeys:      prepared.stagedToolKeys,
				ArchiveProvenance:   provenance,
				Session:             s,
				Messages:            msgs,
				UsageEvents:         prepared.UsageEvents,
				PlanUsage:           prepared.PlanUsage,
				SessionTotal:        prepared.SessionTotal,
				ReplaceSessionTotal: true,
				ToolResultImages:    &prepared.imagePolicy,
				ResultsFiltered:     true,
				IdentityObservation: identityObservationOrZero(
					identityObservation, hasIdentityObservation,
				),
				IdentitySnapshotProject:      &snapshotProject,
				Signals:                      update,
				Findings:                     findings,
				SkipSignalUpdates:            w.DisableSignalRecompute,
				DataVersion:                  dataVersionForWrite(pw),
				ReplaceMessages:              replaceMessages,
				ReplaceIfStale:               true,
				CompleteStoredRows:           revisesEarlierMessages(pw.Sess.Agent),
				KeepTrashedCopyOnlyOnPinLoss: pw.OrdinalDrift || pw.Sess.Agent == parser.AgentClaude,
				Checkpoint:                   checkpoint,
				CheckpointBlobs:              checkpointBlobs,
				ClaudeSubagentSources:        claudeSources,
			},
		}
	}

	mayExpandOnPrepare := func(pw PendingWrite) bool {
		if pw.SourceReserved {
			return false
		}
		if pw.Staged != nil || pw.Sess.CodexFork != nil || pw.Sess.HasOpenClawStrippedNavigation {
			return true
		}
		agent := pw.Sess.Agent
		if ingest.RestoresPersistedToolResults(agent, pw.Sess.File.Path) &&
			hasUnresolvedPersistedToolResult(pw.Msgs) {
			return true
		}
		if agent == parser.AgentVSCopilot || ingest.IsOpenCodeFormatStorageAgent(agent) ||
			agent == parser.AgentQwenPaw && pw.Sess.SourceVersion == "qwenpaw-2" ||
			agent == parser.AgentPrimeAgent {
			return true
		}
		if len(pw.Msgs) == 0 && (agent == parser.AgentRooCode || agent == parser.AgentKiloLegacy || agent == parser.AgentCline) {
			return true
		}
		if agent == parser.AgentForge || agent == parser.AgentDeepSeekTUI {
			return hasCompactBoundary(pw.Msgs)
		}
		return agent == parser.AgentGrok &&
			parser.IsGrokAgentHostSourcePath(pw.Sess.File.Path) &&
			(pw.Sess.TranscriptFidelity == parser.TranscriptFidelitySummary || hasCompactBoundary(pw.Msgs))
	}

	prepWorkers := 1
	if len(batch) > 1 && w.ArchiveSessionPolicy == nil {
		prepWorkers = min(len(batch), w.WorkerCount())
	}
	maxChunkSize := 1
	if prepWorkers > 1 {
		maxChunkSize = min(len(batch), prepWorkers*2)
	}
	chunkItems := make([]preparedBatchItem, maxChunkSize)

	for chunkStart := 0; chunkStart < len(batch); {
		if ctx.Err() != nil {
			return outcome
		}
		// Sessions that may restore large archived tool payloads or fork history
		// prepare one at a time after flushing prior writes so restored bytes
		// never stack on top of an already-assembled batch or a parallel chunk.
		if len(writes) > 0 && mayExpandOnPrepare(batch[chunkStart]) {
			if !flushWrites() {
				return outcome
			}
		}
		chunkEnd := chunkStart + 1
		if prepWorkers > 1 && !mayExpandOnPrepare(batch[chunkStart]) {
			budgetLeft := max(batchBytesLimit-assembledBytes, int64(0))
			chunkBytes := ParseResultPayloadBytes(parser.ParseResult{
				Session:     batch[chunkStart].Sess,
				Messages:    batch[chunkStart].Msgs,
				UsageEvents: batch[chunkStart].UsageEvents,
			})
			limit := min(chunkStart+maxChunkSize, len(batch))
			for chunkEnd < limit && !mayExpandOnPrepare(batch[chunkEnd]) {
				nextBytes := ParseResultPayloadBytes(parser.ParseResult{
					Session:     batch[chunkEnd].Sess,
					Messages:    batch[chunkEnd].Msgs,
					UsageEvents: batch[chunkEnd].UsageEvents,
				})
				if chunkBytes+nextBytes > budgetLeft {
					break
				}
				chunkBytes += nextBytes
				chunkEnd++
			}
		}
		chunkLen := chunkEnd - chunkStart
		if prepWorkers > 1 && chunkLen > 1 {
			var nextIdx atomic.Int64
			workers := min(prepWorkers, chunkLen)
			var wg gosync.WaitGroup
			wg.Add(workers)
			for range workers {
				go func() {
					defer wg.Done()
					for {
						if ctx.Err() != nil {
							return
						}
						idx := int(nextIdx.Add(1) - 1)
						if idx >= chunkLen {
							return
						}
						chunkItems[idx] = prepareOne(batch[chunkStart+idx])
					}
				}()
			}
			wg.Wait()
		} else {
			for idx := range chunkLen {
				if ctx.Err() != nil {
					return outcome
				}
				chunkItems[idx] = prepareOne(batch[chunkStart+idx])
				if errors.Is(chunkItems[idx].fatalErr, context.Canceled) ||
					errors.Is(chunkItems[idx].fatalErr, context.DeadlineExceeded) {
					break
				}
			}
		}

		for idx := range chunkLen {
			pendingIndex := chunkStart + idx
			pw := batch[pendingIndex]
			item := chunkItems[idx]
			chunkItems[idx] = preparedBatchItem{}
			if pw.SourceReserved {
				outcome.Resolved[pendingIndex] = true
				continue
			}
			if ctx.Err() != nil {
				return outcome
			}
			if item.prepNanos > 0 {
				w.PhaseStats.PrepNanos.Add(item.prepNanos)
			}
			if item.scanNanos > 0 {
				w.PhaseStats.ScanNanos.Add(item.scanNanos)
			}
			if item.fatalErr != nil {
				outcome.Err = errors.Join(outcome.Err, item.fatalErr)
				if canceledWrite(item.fatalErr) {
					return outcome
				}
				outcome.FailedSessions++
				w.MarkStaleFailedMemberWrite(ctx, pw)
				// Commit already-prepared sessions before continuing so a
				// single preparation error never drops prior valid writes.
				if !flushWrites() {
					return outcome
				}
				continue
			}
			if item.verdict != OK {
				switch item.verdict {
				case sessionWritePreservedFromArchive:
					outcome.Preserved[pendingIndex] = true
				case OK, sessionWritePreserved:
				case SessionWriteCwdFiltered:
					outcome.CwdFiltered++
				case sessionWriteLongerCopyKept:
					outcome.Preserved[pendingIndex] = true
					outcome.Resolved[pendingIndex] = true
					w.CacheLongerCopyKept(pw)
				case sessionWritePreservedNeedsFullReparse:
					if err := w.markPreservedForFullReparse(
						ctx, ApplyIDPrefixToID(w.IDPrefix, pw.Sess.ID),
					); err != nil {
						outcome.Err = errors.Join(outcome.Err, err)
						if canceledWrite(err) {
							return outcome
						}
						outcome.FailedSessions++
						if !flushWrites() {
							return outcome
						}
					}
				}
				continue
			}
			w.recordPreparedSessionAnomalies(pw, item.prepared)
			if item.skipFailed {
				outcome.FailedSessions++
				continue
			}
			if item.staged {
				err := w.writeAttachedStaged(ctx, item.prepared, pw, item.provenance)
				if err != nil {
					if IsIntentionalSessionSkip(err) {
						if file := pw.Sess.File; file.Path != "" {
							w.CacheSkip(file.Path, file.Mtime, file.Hash)
						}
						outcome.Resolved[pendingIndex] = true
						continue
					}
					outcome.Err = errors.Join(outcome.Err, err)
					if canceledWrite(err) {
						return outcome
					}
					outcome.FailedSessions++
					continue
				}
				outcome.Written[pendingIndex], outcome.Resolved[pendingIndex] = true, true
				outcome.WrittenSessions++
				outcome.WrittenMessages += len(item.prepared.Messages)
				continue
			}
			// Restoring archived persisted tool results can expand small parsed
			// sessions back to multi-MiB payloads during prepare. Flush assembled
			// writes before this session pushes the batch past the byte bound.
			preparedBytes := preparedSessionPayloadBytes(item.write.Messages)
			if len(writes) > 0 && assembledBytes+preparedBytes > batchBytesLimit {
				if !flushWrites() {
					return outcome
				}
			}
			writes = append(writes, item.write)
			pendingIndexes = append(pendingIndexes, pendingIndex)
			pendingByID[item.write.Session.ID] = pw
			sources = append(sources, batchSourceFile{
				path:        pw.Sess.File.Path,
				mtime:       pw.Sess.File.Mtime,
				fingerprint: pw.Sess.File.Hash,
			})
			assembledBytes += preparedBytes
			if assembledBytes >= batchBytesLimit {
				if !flushWrites() {
					return outcome
				}
			}
		}
		chunkStart = chunkEnd
	}
	flushWrites()
	var fallbackStore archivedb.Store
	if hs := w.historyStore(); hs != w.DB {
		fallbackStore = hs
	}
	for _, pp := range primeParents {
		if err := ReconcilePrimeAttributedChildren(ctx, w.DB, fallbackStore, pp.parentID, pp.attr); err != nil {
			outcome.Err = errors.Join(outcome.Err, err)
			log.Printf("reconcile prime attributed children for %s: %v", pp.parentID, err)
			if canceledWrite(err) {
				break
			}
		}
	}
	return outcome
}

// ReconcilePrimeAttributedChildren suppresses duplicate token usage on archived
// Prime Agent subagent children when their parent records child_usage_attributed
// after a child's transcript has already been pruned or truncated on disk (or
// after a rebuild copies archived orphan children back into a new database).
// fallbackStore, when non-nil (such as origDB during resync rebuild), supplies
// read-only summaries for archived siblings not yet copied into store so
// survivor children are never over-suppressed mid-rebuild.
// Archived child messages remain intact.
func ReconcilePrimeAttributedChildren(
	ctx context.Context,
	store *archivedb.DB,
	fallbackStore archivedb.Store,
	parentID string,
	attr parser.PrimeParentAttribution,
) error {
	if !attr.TotalDelta.NonZero() || len(attr.Entries) == 0 {
		return nil
	}
	children, err := store.GetChildSessions(ctx, parentID)
	if err != nil {
		return err
	}
	type childRecord struct {
		session     db.Session
		messages    []db.Message
		priorOrds   map[int]bool
		priorUsage  parser.PrimeTokenUsage
		priorPerOrd map[int]parser.PrimeTokenUsage
	}
	var records []childRecord
	var summaries []parser.PrimeChildUsageSummary
	seenDBIDs := make(map[string]struct{}, len(children))
	seenDBPaths := make(map[string]struct{}, len(children))
	for _, child := range children {
		if child.Agent != string(parser.AgentPrimeAgent) ||
			child.RelationshipType != string(parser.RelSubagent) {
			continue
		}
		seenDBIDs[child.ID] = struct{}{}
		if child.FilePath != nil && *child.FilePath != "" {
			seenDBPaths[*child.FilePath] = struct{}{}
		}
		msgs, err := store.GetAllMessages(ctx, child.ID)
		if err != nil {
			return err
		}
		priorOrds, priorUsage, priorPerOrd, priorAll, _ := parser.ParsePrimeChildAttributionDetails(child.SourceVersion)
		records = append(records, childRecord{
			session:     child,
			messages:    msgs,
			priorOrds:   priorOrds,
			priorUsage:  priorUsage,
			priorPerOrd: priorPerOrd,
		})
		summary := parser.PrimeChildUsageSummary{
			ID:                            child.ID,
			AlreadyAttributed:             priorAll,
			AlreadyAttributedOrdinals:     priorOrds,
			AlreadyAttributedUsage:        priorUsage,
			AlreadyAttributedOrdinalUsage: priorPerOrd,
		}
		if child.FilePath != nil {
			summary.Path = *child.FilePath
		}
		for _, m := range msgs {
			if m.Role != "assistant" {
				continue
			}
			u := parser.ParsePrimeTokenUsageJSON(m.TokenUsage)
			if !u.NonZero() && !priorAll && !priorOrds[m.Ordinal] {
				continue
			}
			summary.Messages = append(summary.Messages, parser.PrimeChildMessageUsage{
				Ordinal:   m.Ordinal,
				Usage:     u,
				Timestamp: parser.ParseTimestamp(m.Timestamp),
			})
		}
		summaries = append(summaries, summary)
	}
	if len(records) == 0 {
		return nil
	}
	// During rebuild, archived siblings still sitting in origDB (not yet copied
	// to targetDB) must reserve their already-attributed budgets so survivor
	// children written earlier in the rebuild are not over-suppressed.
	if fallbackStore != nil {
		extraChildren, err := fallbackStore.GetChildSessions(ctx, parentID)
		if err != nil {
			return err
		}
		for _, child := range extraChildren {
			if child.Agent != string(parser.AgentPrimeAgent) ||
				child.RelationshipType != string(parser.RelSubagent) {
				continue
			}
			if _, exists := seenDBIDs[child.ID]; exists {
				continue
			}
			seenDBIDs[child.ID] = struct{}{}
			if child.FilePath != nil && *child.FilePath != "" {
				seenDBPaths[*child.FilePath] = struct{}{}
			}
			msgs, err := fallbackStore.GetAllMessages(ctx, child.ID)
			if err != nil {
				return err
			}
			priorOrds, priorUsage, priorPerOrd, priorAll, _ := parser.ParsePrimeChildAttributionDetails(child.SourceVersion)
			summary := parser.PrimeChildUsageSummary{
				ID:                            child.ID,
				AlreadyAttributed:             priorAll,
				AlreadyAttributedOrdinals:     priorOrds,
				AlreadyAttributedUsage:        priorUsage,
				AlreadyAttributedOrdinalUsage: priorPerOrd,
			}
			if child.FilePath != nil {
				summary.Path = *child.FilePath
			}
			for _, m := range msgs {
				if m.Role != "assistant" {
					continue
				}
				u := parser.ParsePrimeTokenUsageJSON(m.TokenUsage)
				if !u.NonZero() && !priorAll && !priorOrds[m.Ordinal] {
					continue
				}
				summary.Messages = append(summary.Messages, parser.PrimeChildMessageUsage{
					Ordinal:   m.Ordinal,
					Usage:     u,
					Timestamp: parser.ParseTimestamp(m.Timestamp),
				})
			}
			summaries = append(summaries, summary)
		}
	}
	// Include on-disk siblings not yet written to SQLite so survivor-first
	// write order never over-suppresses a later sibling before its attributed
	// sibling is persisted.
	for _, sib := range attr.DiskSiblings {
		if sib.ID != "" {
			if _, exists := seenDBIDs[sib.ID]; exists {
				continue
			}
		}
		if sib.Path != "" {
			if _, exists := seenDBPaths[sib.Path]; exists {
				continue
			}
		}
		summaries = append(summaries, sib)
	}
	matched := parser.MatchPrimeChildAttributions(attr, summaries)
	if len(matched) == 0 {
		return nil
	}
	var writes []db.SessionBatchWrite
	for _, rec := range records {
		ordinals := matched[rec.session.ID]
		if len(ordinals) == 0 {
			continue
		}
		updatedMsgs := slices.Clone(rec.messages)
		var allOrds []int
		for ord := range rec.priorOrds {
			allOrds = append(allOrds, ord)
		}
		allPerOrd := make(map[int]parser.PrimeTokenUsage, len(rec.priorPerOrd))
		for ord, u := range rec.priorPerOrd {
			allPerOrd[ord] = u
		}
		totalSuppressed := rec.priorUsage
		changed := 0
		for i := range updatedMsgs {
			u := parser.ParsePrimeTokenUsageJSON(updatedMsgs[i].TokenUsage)
			if !u.NonZero() {
				continue
			}
			if !ordinals[updatedMsgs[i].Ordinal] {
				continue
			}
			changed++
			allOrds = append(allOrds, updatedMsgs[i].Ordinal)
			totalSuppressed = totalSuppressed.Add(u)
			allPerOrd[updatedMsgs[i].Ordinal] = u
			updatedMsgs[i].TokenUsage = nil
			updatedMsgs[i].OutputTokens = 0
			updatedMsgs[i].HasOutputTokens = false
			updatedMsgs[i].ContextTokens = 0
			updatedMsgs[i].HasContextTokens = false
		}
		if changed == 0 {
			continue
		}
		full, err := store.GetSessionFull(ctx, rec.session.ID)
		if err != nil {
			return err
		}
		if full == nil {
			continue
		}
		if err := ingest.ApplySessionTokenTotalsFromMessagesContext(ctx, full, updatedMsgs); err != nil {
			return err
		}
		full.SourceVersion = parser.FormatPrimeChildAttributionSourceVersionWithDetails(allOrds, totalSuppressed, allPerOrd)
		keepImages := config.ToolResultImagesKeep
		writes = append(writes, db.SessionBatchWrite{
			Session:             *full,
			Messages:            updatedMsgs,
			ReplaceMessages:     true,
			ReplaceSessionTotal: true,
			DataVersion:         full.DataVersion,
			SkipSignalUpdates:   true,
			ToolResultImages:    &keepImages,
			ResultsFiltered:     true,
		})
	}
	if len(writes) == 0 {
		return nil
	}
	_, err = store.WriteSessionBatchContext(ctx, writes)
	return err
}
