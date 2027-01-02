package sessionwrite

import (
	"context"
	"errors"
	"log"
	gosync "sync"
	"sync/atomic"
	"time"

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
	return w.writeBatchWithResolver(ctx, batch, forceReplace, w.LoadWorktreeProjectResolverContext(ctx), true)
}

func (w *Writer) writeBatchBulkKeepPending(
	ctx context.Context, batch []PendingWrite, forceReplace bool,
) BatchOutcome {
	ctx = w.DB.WithToolPayloadCutoff(ctx, time.Now())
	return w.writeBatchWithResolver(ctx, batch, forceReplace, w.LoadWorktreeProjectResolverContext(ctx), false)
}

func canceledWrite(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (w *Writer) writeBatchWithResolver(
	ctx context.Context, batch []PendingWrite, forceReplace bool, resolveWorktreeProject WorktreeProjectResolver, dropUnresolvedCopilotPostWork bool,
) BatchOutcome {
	outcome := BatchOutcome{
		Written:           make([]bool, len(batch)),
		Resolved:          make([]bool, len(batch)),
		Preserved:         make([]bool, len(batch)),
		PreservedResolved: make([]bool, len(batch)),
	}
	if err := w.ResolveTruncatedCopilotBatch(ctx, batch); err != nil {
		outcome.Err = errors.Join(outcome.Err, err)
		if !canceledWrite(err) {
			outcome.FailedSessions = len(batch)
		}
		return outcome
	}
	writes := make([]db.SessionBatchWrite, 0, len(batch))
	pendingIndexes := make([]int, 0, len(batch))
	sources := make([]batchSourceFile, 0, len(batch))
	postLinks := make([][]pendingToolCallSubagentLink, 0, len(batch))
	postCovers := make([][]pendingCopilotShutdownCover, 0, len(batch))
	postChildCosts := make([][]pendingCopilotChildReportedCost, 0, len(batch))
	postLaunchRepairs := make([][]pendingCopilotLaunchRepair, 0, len(batch))
	pendingByID := make(map[string]PendingWrite, len(batch))
	var touchObserver batchTouchObserver
	batchBytesLimit := w.RetentionBudget().writeBatchBytesLimit()
	var assembledBytes int64

	applyCopilotPostWrite := func(
		links []pendingToolCallSubagentLink,
		covers []pendingCopilotShutdownCover,
		childCosts []pendingCopilotChildReportedCost,
		launchRepairs []pendingCopilotLaunchRepair,
	) error {
		for _, link := range links {
			if err := w.recordToolCallSubagentLink(ctx, link.sessionID, link.toolUseID, link.subagentSessionID); err != nil {
				return err
			}
		}
		for _, repair := range launchRepairs {
			if err := w.repairCopilotLaunchLink(ctx, repair); err != nil {
				return err
			}
		}
		for _, cover := range covers {
			if err := w.coverArchivedCopilotChildrenAtShutdown(ctx, cover); err != nil {
				return err
			}
		}
		for _, cc := range childCosts {
			if err := w.assignCopilotChildReportedCost(ctx, cc); err != nil {
				return err
			}
		}
		return nil
	}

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
			clear(postLinks)
			postLinks = postLinks[:0]
			clear(postCovers)
			postCovers = postCovers[:0]
			clear(postChildCosts)
			postChildCosts = postChildCosts[:0]
			clear(postLaunchRepairs)
			postLaunchRepairs = postLaunchRepairs[:0]
			clear(pendingByID)
			assembledBytes = 0
			return false
		}
		for _, writtenIndex := range result.WrittenIndexes {
			if writtenIndex >= 0 && writtenIndex < len(pendingIndexes) {
				pendingIndex := pendingIndexes[writtenIndex]
				if err := applyCopilotPostWrite(postLinks[writtenIndex], postCovers[writtenIndex], postChildCosts[writtenIndex], postLaunchRepairs[writtenIndex]); err != nil {
					outcome.Err = errors.Join(outcome.Err, err)
					if canceledWrite(err) {
						return false
					}
					outcome.FailedSessions++
					continue
				}
				outcome.Written[pendingIndex] = true
				outcome.Resolved[pendingIndex] = true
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
		clear(postLinks)
		postLinks = postLinks[:0]
		clear(postCovers)
		postCovers = postCovers[:0]
		clear(postChildCosts)
		postChildCosts = postChildCosts[:0]
		clear(postLaunchRepairs)
		postLaunchRepairs = postLaunchRepairs[:0]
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
				prepared:  prepared,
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
			agent == parser.AgentCopilot && (pw.Sess.IsTruncated || pw.Sess.HasRotatedJournal) {
			return true
		}
		if len(pw.Msgs) == 0 && (agent == parser.AgentRooCode || agent == parser.AgentKiloLegacy || agent == parser.AgentCline) {
			return true
		}
		if agent == parser.AgentForge || agent == parser.AgentDeepSeekTUI || agent == parser.AgentKiro {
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
				case sessionWritePreservedResolved:
					if err := applyCopilotPostWrite(item.prepared.copilotSubagentLinks, item.prepared.copilotShutdownCovers, item.prepared.copilotChildReportedCosts, item.prepared.copilotLaunchRepairs); err != nil {
						outcome.Err = errors.Join(outcome.Err, err)
						if canceledWrite(err) {
							return outcome
						}
						outcome.FailedSessions++
						if !flushWrites() {
							return outcome
						}
						continue
					}
					if item.prepared.copilotRebuildPromotionID != "" {
						w.recordCopilotRebuildPromotion(item.prepared.copilotRebuildPromotionID)
					}
					if w.ArchiveStore == nil && !pw.PromoteSourceOnComplete {
						id := ApplyIDPrefixToID(w.IDPrefix, pw.Sess.ID)
						if w.DB.GetSessionDataVersion(ctx, id) < db.CurrentDataVersion() {
							if err := w.DB.SetSessionDataVersion(ctx, id, db.CurrentDataVersion()); err != nil {
								outcome.Err = errors.Join(outcome.Err, err)
								if canceledWrite(err) {
									return outcome
								}
								outcome.FailedSessions++
								if !flushWrites() {
									return outcome
								}
								continue
							}
						}
					}
					outcome.Preserved[pendingIndex] = true
					outcome.PreservedResolved[pendingIndex] = true
					outcome.Resolved[pendingIndex] = true
				case sessionWriteEmptyResolved:
					outcome.Resolved[pendingIndex] = true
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
				if err := applyCopilotPostWrite(item.prepared.copilotSubagentLinks, item.prepared.copilotShutdownCovers, item.prepared.copilotChildReportedCosts, item.prepared.copilotLaunchRepairs); err != nil {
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
			postLinks = append(postLinks, item.prepared.copilotSubagentLinks)
			postCovers = append(postCovers, item.prepared.copilotShutdownCovers)
			postChildCosts = append(postChildCosts, item.prepared.copilotChildReportedCosts)
			postLaunchRepairs = append(postLaunchRepairs, item.prepared.copilotLaunchRepairs)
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
	if err := w.flushPendingCopilotBatchPostWork(ctx, dropUnresolvedCopilotPostWork); err != nil {
		outcome.Err = errors.Join(outcome.Err, err)
	}
	return outcome
}
