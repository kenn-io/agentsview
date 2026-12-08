package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

type codexRetryStoreState struct {
	container  parser.SQLiteContainerState
	dbMtimeNS  int64
	walMtimeNS int64
	cursor     parser.CodexRetryLogCursor
}

func captureCodexRetryStoreState(store string, cursor parser.CodexRetryLogCursor) (codexRetryStoreState, bool) {
	container, ok := parser.StatSQLiteContainerState(store)
	if !ok {
		return codexRetryStoreState{}, false
	}
	main, err := os.Stat(store)
	if err != nil || main.Size() != container.DBSize {
		return codexRetryStoreState{}, false
	}
	state := codexRetryStoreState{container: container, dbMtimeNS: main.ModTime().UnixNano(), cursor: cursor}
	wal, err := os.Stat(store + "-wal")
	if err == nil && parser.SQLiteWALInfoHasFrames(wal) {
		// SQLite can reuse a checkpointed WAL's frame slots. Later writes
		// then leave its size and header unchanged within the same second.
		if wal.Size() != container.WALSize {
			return codexRetryStoreState{}, false
		}
		state.walMtimeNS = wal.ModTime().UnixNano()
	} else if container.WALSize != 0 || (err != nil && !os.IsNotExist(err)) {
		return codexRetryStoreState{}, false
	}
	return state, true
}

func (e *Engine) codexRetryStores(scope *rootSyncScope) []string {
	if !scope.matchesAgent(parser.AgentCodex) {
		return nil
	}
	sources := e.sources()
	if _, enabled := sources.providerFactories[parser.AgentCodex]; !enabled {
		return nil
	}
	metadata := e.codexMetadata()
	var stores []string
	for _, root := range sources.agentDirs[parser.AgentCodex] {
		for _, store := range metadata.RetryLogFiles([]string{root}) {
			if scope.includes(root) || scope.includes(filepath.Dir(store)) {
				stores = watchAppendUniqueString(stores, cleanRootPath(store))
			}
		}
	}
	return stores
}

// splitCodexRetryPaths removes only events in actual Codex metadata homes.
// A WAL unlink is not a vanished session (or a polling reconciliation miss).
func (e *Engine) splitCodexRetryPaths(paths []string) (transcripts, stores []string) {
	if !slices.ContainsFunc(paths, func(path string) bool {
		_, ok := parser.CodexRetryLogPath(path)
		return ok
	}) {
		return paths, nil
	}
	known := e.codexRetryStores(nil)
	for _, path := range paths {
		if store, ok := parser.CodexRetryLogPath(path); ok && slices.Contains(known, cleanRootPath(store)) {
			stores = watchAppendUniqueString(stores, cleanRootPath(store))
		} else {
			transcripts = append(transcripts, path)
		}
	}
	return transcripts, stores
}

// filterCodexRetrySidecarEvents only classifies watcher notifications. A
// stable source with an unresolved rollout can still need an explicit read on
// the same files, so this state must not participate in ordinary sync or poll.
// The caller owns paths and holds syncMu.
func (e *Engine) filterCodexRetrySidecarEvents(ctx context.Context, paths []string) []string {
	if len(e.framelessCodexRetryStores) == 0 || ctx.Err() != nil {
		return paths
	}
	mainEvents := make(map[string]bool)
	for _, path := range paths {
		if filepath.Base(path) == parser.CodexRetryLogFilename {
			mainEvents[cleanRootPath(path)] = true
		}
	}
	noise := make(map[string]bool)
	return slices.DeleteFunc(paths, func(path string) bool {
		store, ok := parser.CodexRetryLogPath(strings.TrimSuffix(path, "-shm"))
		if !ok || filepath.Base(path) == parser.CodexRetryLogFilename {
			return false
		}
		store = cleanRootPath(store)
		previous, observed := e.framelessCodexRetryStores[store]
		if !observed || mainEvents[store] {
			return false
		}
		if discard, checked := noise[store]; checked {
			return discard
		}
		// Do not discard first discovery, a failed read, a cursor reset, or
		// a transition to or from a WAL with data. The remembered state is
		// always frameless, even if the WAL was present at the time.
		_, pending := e.pendingCodexRetryStores[store]
		if pending {
			return false
		}
		cursor, err := e.db.CodexRetryCursor(ctx, e.codexRetrySourceKey(store))
		current, stable := captureCodexRetryStoreState(store, cursor)
		noise[store] = err == nil && stable && current == previous
		return noise[store]
	})
}

// currentPlannedCodexRetryStores revalidates diagnostic attribution under
// syncMu. Source configuration can change between planning and execution.
func (e *Engine) currentPlannedCodexRetryStores(plan ChangedPathPlan) []string {
	stores := plan.codexRetryStores()
	if len(stores) == 0 {
		return nil
	}
	configured := e.codexRetryStores(nil)
	return slices.DeleteFunc(stores, func(store string) bool {
		return !slices.Contains(configured, cleanRootPath(store))
	})
}

// retryStoresForChangedRollouts adds the log stores when a changed-path
// batch admitted a Codex rollout. With a cwd filter, an earlier log event may
// have been read before the rollout proved the thread's workspace.
func (e *Engine) retryStoresForChangedRollouts(stores []string, files []parser.DiscoveredFile, stats SyncStats) []string {
	if !e.cwdFilter.empty() && stats.Synced > 0 && slices.ContainsFunc(files, func(file parser.DiscoveredFile) bool {
		return file.Agent == parser.AgentCodex
	}) {
		return e.codexRetryStores(nil)
	}
	return stores
}

// syncPendingCodexRetryStores retries failed reads/writes independently of the
// transcript metadata snapshot. Local poll scopes already passed availability
// checks. A lock release may leave both the DB and WAL signatures unchanged.
func (e *Engine) syncPendingCodexRetryStores(ctx context.Context, groups []ProviderRootsGroup) {
	if e.sourceSyncErr != nil || !slices.ContainsFunc(groups, func(group ProviderRootsGroup) bool {
		return group.Agent == parser.AgentCodex
	}) {
		return
	}
	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	if len(e.pendingCodexRetryStores) == 0 {
		return
	}
	var pending []string
	for _, group := range groups {
		if group.Agent != parser.AgentCodex {
			continue
		}
		scope := &rootSyncScope{agent: group.Agent}
		for _, root := range group.Roots {
			if root != "" {
				scope.roots = append(scope.roots, cleanRootPath(root))
			}
		}
		for _, store := range e.codexRetryStores(scope) {
			if _, ok := e.pendingCodexRetryStores[store]; ok {
				pending = watchAppendUniqueString(pending, store)
			}
		}
	}
	e.syncCodexRetryStores(ctx, pending)
}

// syncCodexRetryStores is best-effort and runs under the engine sync lock.
// A failed store stays pending without interfering with rollout sync.
func (e *Engine) syncCodexRetryStores(ctx context.Context, stores []string) {
	if len(stores) == 0 {
		return
	}
	if e.db.ArchiveContent().OmitsToolContent() {
		clear(e.pendingCodexRetryStores)
		clear(e.appliedCodexRetryStores)
		clear(e.framelessCodexRetryStores)
		return
	}
	for _, store := range stores {
		if ctx.Err() == nil && e.syncCodexRetryStore(ctx, store) == nil {
			delete(e.pendingCodexRetryStores, store)
			continue
		}
		delete(e.appliedCodexRetryStores, store)
		delete(e.framelessCodexRetryStores, store)
		if e.pendingCodexRetryStores == nil {
			e.pendingCodexRetryStores = make(map[string]struct{})
		}
		e.pendingCodexRetryStores[store] = struct{}{}
	}
}

func (e *Engine) codexRetrySourceKey(store string) string {
	digest := sha256.Sum256([]byte(e.idPrefix + "\x00" + store))
	return hex.EncodeToString(digest[:])
}

func (e *Engine) syncCodexRetryStore(ctx context.Context, store string) error {
	key := e.codexRetrySourceKey(store)
	cursor, err := e.db.CodexRetryCursor(ctx, key)
	if err != nil {
		log.Printf("sync: read Codex retry cursor: %v", err)
		return err
	}
	// Check before opening SQLite: a read can create its own frameless WAL,
	// generating another watcher event even when the log content is unchanged.
	// Include the durable cursor so a reset replays an unchanged source.
	before, cacheable := captureCodexRetryStoreState(store, cursor)
	if applied, ok := e.appliedCodexRetryStores[store]; ok && cacheable && applied == before {
		return nil
	}
	delete(e.appliedCodexRetryStores, store)
	delete(e.framelessCodexRetryStores, store)
	var allowsCwd func(string) bool
	if !e.cwdFilter.empty() {
		allowsCwd = e.cwdFilter.allows
	}
	awaitsRollout := false
	err = parser.ReadCodexRetryLog(ctx, store, cursor, func(ctx context.Context, events []parser.CodexRetryLogEvent, next parser.CodexRetryLogCursor) error {
		release, err := HoldWriteTurn(ctx)
		if err != nil {
			return err
		}
		defer release()
		// Leave unresolved text in the rolling source. Keep reading the
		// remaining pages for admitted threads; saved event keys deduplicate
		// them when a later pass resumes from the pinned anchor.
		var advance *parser.CodexRetryLogCursor
		if !awaitsRollout {
			advance = &next
		}
		unresolved, err := e.db.SaveCodexRetryPage(ctx, key, e.idPrefix, events, advance, allowsCwd)
		awaitsRollout = awaitsRollout || unresolved
		if err != nil {
			log.Printf("sync: save Codex retry diagnostics: %v", err)
		} else if advance != nil && !unresolved {
			cursor = next
		}
		return err
	})
	if err != nil || !cacheable {
		return err
	}
	// A concurrent append or checkpoint may have changed the file since
	// the read snapshot. Only remember the state when it stayed stable.
	before.cursor = cursor
	if after, ok := captureCodexRetryStoreState(store, cursor); !ok || before != after {
		return nil
	}
	if awaitsRollout {
		// A successful read with a pinned cursor can still create its own
		// WAL notification. Only the watcher may use this observation.
		if before.container.WALSize == 0 {
			if e.framelessCodexRetryStores == nil {
				e.framelessCodexRetryStores = make(map[string]codexRetryStoreState)
			}
			e.framelessCodexRetryStores[store] = before
		}
		return nil
	}
	if e.appliedCodexRetryStores == nil {
		e.appliedCodexRetryStores = make(map[string]codexRetryStoreState)
	}
	e.appliedCodexRetryStores[store] = before
	return nil
}
