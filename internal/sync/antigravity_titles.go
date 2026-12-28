package sync

import (
	"context"
	"errors"
	"log"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/antigravity"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func isAntigravitySummariesEventPath(agent parser.AgentType, path string) bool {
	return (agent == parser.AgentAntigravity || agent == parser.AgentAntigravityCLI) &&
		strings.TrimSuffix(filepath.Base(path), "-wal") == parser.AntigravitySummariesDBName
}

// isAntigravityTitleOnlyAnnotationEventPath reports whether path is an
// annotation file whose change can affect only a title, which
// reconcileNativeTitlesLocked applies after the changed-path plan runs.
func isAntigravityTitleOnlyAnnotationEventPath(agent parser.AgentType, roots []string, path string) bool {
	for _, root := range roots {
		if store, id, ok := antigravity.AntigravityAnnotationTitleStore(agent, root, path); ok {
			return antigravity.AntigravityAnnotationIsTitleOnly(agent, store, id)
		}
	}
	return false
}

// classifyAntigravitySummariesPath maps a conversation_summaries.db (or -wal)
// change to only the stored sessions under that store whose non-title summary
// fingerprint digest (workspace or parent) no longer matches. Title-only edits
// keep every stored digest unchanged and return no files.
//
// A non-context summary store read failure is returned separately in
// summaryReadErr so callers can retry or retain the store without blocking
// unrelated agents in the same batch.
func (e *Engine) classifyAntigravitySummariesPath(
	ctx context.Context,
	agent parser.AgentType,
	provider parser.Provider,
	roots []string,
	path string,
) (files []parser.DiscoveredFile, summaryReadErr, fallbackErr, err error) {
	store := strings.TrimSuffix(filepath.Clean(path), "-wal")
	storeRoot := filepath.Dir(store)
	if _, ok := sourceset.SQLiteContainerPathForEvent(
		storeRoot, path, parser.AntigravitySummariesDBName, true,
	); !ok {
		return nil, nil, nil, nil
	}
	owned := false
	for _, root := range roots {
		if antigravity.AntigravityTitleStoreOwner(agent, root, store) {
			owned = true
			break
		}
	}
	if !owned {
		return nil, nil, nil, nil
	}
	antigravity.InvalidateAntigravitySummaries(storeRoot)
	readDigests := e.antigravitySummaryDigests
	if readDigests == nil {
		readDigests = antigravity.AntigravitySummaryDigests
	}
	digests, digestErr := readDigests(ctx, storeRoot)
	if digestErr != nil {
		if errors.Is(digestErr, context.Canceled) ||
			errors.Is(digestErr, context.DeadlineExceeded) {
			return nil, nil, nil, digestErr
		}
		log.Printf("%s summaries %s: %v", agent, store, digestErr)
		return nil, digestErr, nil, nil
	}
	if e.writer.PathRewriter != nil && e.files.StoredPathResolver == nil {
		return nil, nil, nil, nil
	}
	queryRoot := storeRoot
	if e.writer.PathRewriter != nil {
		queryRoot = e.writer.PathRewriter(storeRoot)
	}
	identities, listErr := e.writer.DB.ListSessionSummaryIdentitiesUnderPathContext(
		ctx, string(agent), queryRoot,
	)
	if listErr != nil {
		if errors.Is(listErr, context.Canceled) ||
			errors.Is(listErr, context.DeadlineExceeded) {
			return nil, nil, nil, listErr
		}
		return nil, nil, listErr, nil
	}
	if len(identities) == 0 {
		return nil, nil, nil, nil
	}
	sessionRoot := antigravity.AntigravitySessionRoot
	if agent == parser.AgentAntigravityCLI {
		sessionRoot = antigravity.AntigravityCLISessionRoot
	}
	prefix := e.writer.IDPrefix + string(agent) + ":"
	for _, stored := range identities {
		if !strings.HasPrefix(stored.ID, prefix) {
			continue
		}
		resolved, ok := e.resolveStoredNativePath(stored.FilePath)
		if !ok {
			continue
		}
		owner, ok := sessionRoot(resolved)
		if !ok || !sessionwrite.SameReconciliationSourcePath(owner, storeRoot) {
			continue
		}
		rawID := strings.TrimPrefix(stored.ID, prefix)
		summaryID := rawID
		if agent == parser.AgentAntigravityCLI {
			summaryID = antigravity.AntigravityCLISummaryID(rawID)
		}
		if antigravity.AntigravityHashCoversSummary(stored.FileHash, digests[summaryID]) {
			continue
		}
		source, found, findErr := provider.FindSource(ctx, parser.FindSourceRequest{
			RawSessionID:       rawID,
			StoredFilePath:     resolved,
			RequireFreshSource: true,
		})
		if findErr != nil {
			if errors.Is(findErr, context.Canceled) ||
				errors.Is(findErr, context.DeadlineExceeded) {
				return nil, nil, nil, findErr
			}
			fallbackErr = errors.Join(fallbackErr, findErr)
			continue
		}
		if !found {
			continue
		}
		if file, ok := e.changedPathDiscoveredFile(provider, source); ok {
			files = append(files, file)
		}
	}
	return files, nil, fallbackErr, nil
}

// recordFailedAntigravitySummaryStoresLocked ensures a metadata-read failure
// during changed-path classification is never masked by a subsequent title-read
// success: the store's applied title state is cleared, watcher retries keep the
// store path, and stats records a failure so remote imports retain pending work.
func (e *Engine) recordFailedAntigravitySummaryStoresLocked(
	ctx context.Context,
	failedStores []string,
	failedTitleStores map[string]bool,
	stats *SyncStats,
) {
	if len(failedStores) == 0 {
		return
	}
	e.queueFailedAntigravitySummaryStoreRetriesLocked(ctx, failedStores)
	for _, store := range failedStores {
		if !failedTitleStores[store] {
			stats.RecordFailed()
		}
	}
}

func (e *Engine) queueFailedAntigravitySummaryStoreRetriesLocked(
	ctx context.Context,
	failedStores []string,
) {
	retry, hasRetry := ctx.Value(nativeTitleRetryContextKey{}).(*filewatch.WatchBatch)
	for _, store := range failedStores {
		delete(e.appliedNativeTitles, store)
		sourceset.InvalidateSQLiteTitles(store)
		antigravity.InvalidateAntigravitySummaries(filepath.Dir(store))
		if hasRetry {
			retry.Paths = watchAppendUniqueString(retry.Paths, store)
		}
	}
}

func antigravityTitleRoots(agent parser.AgentType, configured []string) []string {
	roots, err := antigravity.ExpandAntigravityRoots(agent, configured)
	if err != nil {
		log.Printf("%s title roots: %v", agent, err)
	}
	return roots
}

// SnapshotAntigravityTitleStates returns the title-input state each root's
// titles were last applied from, keyed by conversation_summaries.db path.
func (e *Engine) SnapshotAntigravityTitleStates() map[string]antigravity.AntigravityTitleState {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	states := make(map[string]antigravity.AntigravityTitleState)
	for _, agent := range []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI} {
		for _, root := range antigravityTitleRoots(agent, e.writer.Sources().AgentDirs[agent]) {
			path := filepath.Join(root, parser.AntigravitySummariesDBName)
			if applied, ok := e.appliedNativeTitles[path]; ok {
				states[path] = antigravity.AntigravityTitleState{
					Summary:     applied.state,
					Annotations: applied.annState,
				}
			}
		}
	}
	return states
}

// Mirror snapshots change only on extraction, so persisted states can seed a delta engine.
func (e *Engine) InjectAntigravityTitleStates(states map[string]antigravity.AntigravityTitleState) {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	if e.appliedNativeTitles == nil {
		e.appliedNativeTitles = make(map[string]appliedNativeTitleStore)
	}
	now := time.Now()
	for _, agent := range []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI} {
		for _, root := range antigravityTitleRoots(agent, e.writer.Sources().AgentDirs[agent]) {
			path := filepath.Join(root, parser.AntigravitySummariesDBName)
			delete(e.appliedNativeTitles, path)
			if state, ok := states[path]; ok {
				e.appliedNativeTitles[path] = appliedNativeTitleStore{
					state:         state.Summary,
					primaryExists: state.Summary != (parser.SQLiteContainerState{}),
					annState:      state.Annotations,
					readAt:        now,
				}
			}
		}
	}
}
