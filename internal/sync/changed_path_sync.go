package sync

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// ChangedPathSyncResult describes bounded, non-destructive processing of a
// remote changed-path plan. Cache attribution remains process-local.
type ChangedPathSyncResult struct {
	Stats                   SyncStats
	IncompleteOnly          bool // The returned error reports only incomplete processing.
	FilesDiscovered         int
	FilesProcessed          int
	FallbackSources         int
	CachedSourceKeys        map[string]struct{}      `json:"-"`
	CachedFallbackProviders map[parser.AgentType]int `json:"-"`
}

// ChangedPathSyncOptions controls execution-only behavior for a planned
// changed-path import. ForceFullParse is the armed journal projection: its
// sources bypass freshness. Only a direct mirror transcript can attempt
// a verified append. A durable skip entry may still suppress a source after the
// journal's cache invalidation was consumed.
type ChangedPathSyncOptions struct {
	ForceFullParse ChangedPathPruneScope
}

// SyncChangedPathPlanContext processes exact sources and explicitly selected
// provider fallbacks without granting deletion authority over missing sources.
func (e *Engine) SyncChangedPathPlanContext(
	ctx context.Context,
	plan ChangedPathPlan,
	onProgress ProgressFunc,
) (ChangedPathSyncResult, error) {
	return e.SyncChangedPathPlanWithOptionsContext(
		ctx, plan, ChangedPathSyncOptions{}, onProgress,
	)
}

// SyncChangedPathPlanWithOptionsContext processes a plan with explicit
// execution scope. Keeping the armed scope separate from the import plan lets
// disarmed journal entries remain importable without re-forcing poison paths.
func (e *Engine) SyncChangedPathPlanWithOptionsContext(
	ctx context.Context,
	plan ChangedPathPlan,
	options ChangedPathSyncOptions,
	onProgress ProgressFunc,
) (result ChangedPathSyncResult, retErr error) {
	if e.files.SourceSyncErr != nil {
		return ChangedPathSyncResult{}, e.files.SourceSyncErr
	}
	ctx = e.parsePolicyContext(ctx)
	result = ChangedPathSyncResult{
		CachedSourceKeys:        make(map[string]struct{}),
		CachedFallbackProviders: make(map[parser.AgentType]int),
	}
	if e.refuseWriteInForceParse("SyncChangedPathPlan") {
		return result, nil
	}

	fallback, err := e.discoverChangedPathFallbackProviders(
		ctx, plan.FallbackProviders,
	)
	if err != nil {
		return result, err
	}
	fallbackFiles := fallback.files
	forceSourceKeys := make(map[string]struct{}, len(options.ForceFullParse.Files))
	for _, file := range options.ForceFullParse.Files {
		forceSourceKeys[changedPathSourceKey(file)] = struct{}{}
	}
	forceProviders := make(map[parser.AgentType]struct{},
		len(options.ForceFullParse.FallbackProviders))
	for _, agent := range options.ForceFullParse.FallbackProviders {
		forceProviders[agent] = struct{}{}
	}
	planFiles := append([]parser.DiscoveredFile(nil), plan.Files...)
	for i := range planFiles {
		if _, force := forceSourceKeys[changedPathSourceKey(planFiles[i])]; force {
			// The journal scope supersedes plan-time ForceParse. Its cache was
			// already invalidated durably, so a surviving entry is proof of a
			// later attempt and must be allowed to suppress replay.
			planFiles[i].ForceParse = false
			planFiles[i].ForceFullParse = true
		}
	}
	for i := range fallbackFiles {
		if _, force := forceProviders[fallbackFiles[i].Agent]; force {
			fallbackFiles[i].ForceFullParse = true
		}
	}
	for _, count := range fallback.counts {
		result.FallbackSources += count
	}
	exactKeys := make(map[string]struct{}, len(plan.Files))
	for _, file := range plan.Files {
		exactKeys[changedPathSourceKey(file)] = struct{}{}
	}
	fallbackKeys := make(map[string]parser.AgentType, len(fallbackFiles))
	for _, file := range fallbackFiles {
		key := changedPathSourceKey(file)
		if _, exact := exactKeys[key]; !exact {
			fallbackKeys[key] = file.Agent
		}
	}
	files := sortAndDedupeChangedPathFiles(append(
		planFiles, fallbackFiles...,
	))
	result.FilesDiscovered = len(files)
	files = e.remainingRemoteSources(ctx, files)
	if e.files.CompleteSourceMirror {
		plan.markTranscriptAppends(files)
	}
	changedPaths := make([]string, 0, len(plan.attribution))
	for path := range plan.attribution {
		changedPaths = append(changedPaths, path)
	}
	if len(files) == 0 {
		// A title store change alone plans no session files.
		e.syncMu.Lock()
		e.invalidateNativeTitleCache(changedPaths)
		failedTitleStores := e.reconcileNativeTitlesLocked(ctx, &result.Stats)
		e.recordFailedAntigravitySummaryStoresLocked(
			ctx, plan.failedSummaryStores(), failedTitleStores, &result.Stats,
		)
		e.recordNativeTitleUpdates(result.Stats)
		e.syncMu.Unlock()
		fallback.applyFailures(&result.Stats)
		if result.Stats.TitlesUpdated > 0 {
			e.emit("sessions")
		}
		return result, errors.Join(ctx.Err(), errors.Join(fallback.incomplete...))
	}

	e.syncMu.Lock()
	e.invalidateNativeTitleCache(changedPaths)
	var stats SyncStats
	defer func() {
		if stats.hasSessionChanges() {
			e.emit("sessions")
		}
	}()
	defer e.syncMu.Unlock()
	defer e.clearCurrentProgress()
	e.files.ResetS3CodexIndexCache()
	e.writer.Anomalies.Reset()
	processErr := errors.Join(fallback.incomplete...)

	physicalPaths := make([]string, 0, len(files))
	for _, file := range files {
		physicalPaths = append(physicalPaths, parser.ResolveSourceFilePath(file.Path))
	}
	ctx, closeProviderCache, err := e.withProviderFingerprintCache(ctx, physicalPaths)
	if err != nil {
		result.Stats = SyncStats{Aborted: true}
		return result, err
	}
	defer func() {
		if err := closeProviderCache(); err != nil {
			result.IncompleteOnly = false
			retErr = errors.Join(retErr, err)
		}
	}()
	preContainerStates := e.captureSQLiteContainerStates(physicalPaths)
	if err := e.files.PrepareSQLiteContainerVerification(ctx, preContainerStates); err != nil {
		result.Stats = SyncStats{Aborted: true}
		return result, err
	}
	e.files.BeginSQLiteContainerPass(files, preContainerStates)
	processingCtx := context.WithValue(ctx, deferGlobalLinkContextKey{}, true)
	processingCtx = claude.WithClaudeSubagentIndex(processingCtx, claude.NewLazyClaudeSubagentIndex())
	processingCtx = parser.WithProjectRootMemo(processingCtx)
	processingCtx = codex.WithCodexParentInventoryBatch(processingCtx)
	processingCtx = e.withPassGate(processingCtx, sessionwrite.ModeDefault)
	results := e.startWorkers(processingCtx, files)
	affectedSessionIDs := make(changedSessionLinks)
	stats = e.collectAndBatchWithOptions(
		processingCtx, results, len(files), len(files), func(progress Progress) {
			progress.FallbackProviders = len(plan.FallbackProviders)
			progress.FallbackSources = result.FallbackSources
			if onProgress != nil {
				onProgress(progress)
			}
		}, sessionwrite.ModeDefault, collectAndBatchOptions{
			skipVanishedSources: true,
			observeResult: func(job FileResult) {
				result.FilesProcessed++
				affectedSessionIDs.observe(job, e.writer.IDPrefix)
				if !job.CachedSkip {
					return
				}
				key := changedPathSourceKey(parser.DiscoveredFile{
					Agent: job.agent, Path: job.Path,
				})
				if _, exact := exactKeys[key]; exact {
					result.CachedSourceKeys[key] = struct{}{}
					return
				}
				if agent, fallback := fallbackKeys[key]; fallback {
					result.CachedFallbackProviders[agent]++
				}
			},
		},
	)
	release, err := HoldWriteTurn(context.WithoutCancel(ctx))
	if err != nil {
		result.Stats = stats
		result.Stats.Aborted = true
		return result, err
	}
	defer release()
	fallback.applyFailures(&stats)
	processErr = errors.Join(processErr, e.finishCodexParentInventoryBatch(processingCtx, &stats))
	stats.logRetrySummary("sync")
	if writeTurnFrom(ctx) == nil {
		if linkErr := affectedSessionIDs.link(ctx, e, &stats); linkErr != nil {
			stats.RecordFailed()
			processErr = errors.Join(processErr, linkErr)
		}
	} else if stats.Aborted {
		result.Stats = stats
		return result, processErr
	}
	e.writer.Anomalies.MergeInto(&stats.Anomalies)
	// Pass-level failures cannot be attributed to one container, so they
	// poison the whole capture; a clean plan subset keeps its verification
	// age and, being partial, never promotes.
	if ctx.Err() != nil || processErr != nil || !stats.ProcessingComplete() {
		e.files.PoisonSQLiteContainerPass()
	}
	e.files.FinishSQLiteContainerPass(ctx, true, false)
	if !e.files.Ephemeral {
		e.files.PersistSkipCache(ctx)
	}
	processingComplete := stats.ProcessingComplete()
	release()
	failedTitleStores := e.reconcileNativeTitlesLocked(ctx, &stats)
	if _, err := HoldWriteTurn(ctx); err != nil {
		stats.Aborted = true
		result.Stats = stats
		return result, err
	}
	e.recordFailedAntigravitySummaryStoresLocked(
		ctx, plan.failedSummaryStores(), failedTitleStores, &stats,
	)
	e.mu.Lock()
	e.lastSync = time.Now()
	e.lastSyncStats = stats
	e.mu.Unlock()
	result.Stats = stats

	if stats.Synced > 0 || stats.CwdUpdated > 0 {
		log.Printf("sync: %d file(s) updated", stats.Synced)
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if !processingComplete {
		result.IncompleteOnly = processErr == nil
		return result, errors.Join(processErr, stats.sourceFailureError("changed-path plan sync incomplete"))
	}
	return result, processErr
}

// A transcript hash cannot verify an earlier tool result, title or other
// companion. Every pending input for the source must be the transcript
// itself, and provider-wide work must retain its full-parse semantics.
func (plan *ChangedPathPlan) markTranscriptAppends(files []parser.DiscoveredFile) {
	direct := make(map[string]bool, len(plan.Files))
	for path, attribution := range plan.attribution {
		for _, file := range attribution.files {
			key := changedPathSourceKey(file)
			onlyTranscript, seen := direct[key]
			direct[key] = file.Path == path && (!seen || onlyTranscript)
		}
	}
	for i, file := range files {
		if file.ForceFullParse && !file.ForceParse && direct[changedPathSourceKey(file)] &&
			!slices.Contains(plan.FallbackProviders, file.Agent) {
			files[i].VerifyAppend = true
		}
	}
}
