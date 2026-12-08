package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"path/filepath"
	"slices"

	"go.kenn.io/agentsview/internal/parser"
)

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
		return
	}
	for _, store := range stores {
		if ctx.Err() == nil && e.syncCodexRetryStore(ctx, store) == nil {
			delete(e.pendingCodexRetryStores, store)
			continue
		}
		if e.pendingCodexRetryStores == nil {
			e.pendingCodexRetryStores = make(map[string]struct{})
		}
		e.pendingCodexRetryStores[store] = struct{}{}
	}
}

func (e *Engine) syncCodexRetryStore(ctx context.Context, store string) error {
	digest := sha256.Sum256([]byte(e.idPrefix + "\x00" + store))
	key := hex.EncodeToString(digest[:])
	cursor, err := e.db.CodexRetryCursor(ctx, key)
	if err != nil {
		log.Printf("sync: read Codex retry cursor: %v", err)
		return err
	}
	var allowsCwd func(string) bool
	if !e.cwdFilter.empty() {
		allowsCwd = e.cwdFilter.allows
	}
	awaitsRollout := false
	return parser.ReadCodexRetryLog(ctx, store, cursor, func(ctx context.Context, events []parser.CodexRetryLogEvent, next parser.CodexRetryLogCursor) error {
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
		}
		return err
	})
}
