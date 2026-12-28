package sync

import (
	"context"
	"errors"
	"log"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/antigravity"
	"go.kenn.io/agentsview/internal/parser/qoder"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

type appliedNativeTitleStore struct {
	state         parser.SQLiteContainerState
	primaryExists bool
	annState      antigravity.AntigravityAnnotationsState
	readAt        time.Time
	// pendingAnnotationIDs names annotation files changed since the titles
	// were applied. While the primary store is unchanged, only these are read.
	pendingAnnotationIDs []string
}

type nativeTitleRetryContextKey struct{}

type nativeTitleSource struct {
	agent       parser.AgentType
	expandRoots func(string) ([]string, error)
	storePath   func(string) (string, bool)
	ownsStore   func(agent parser.AgentType, configuredRoot, store string) bool
	read        func(context.Context, string) (map[string]string, parser.SQLiteContainerState, error, error)
	// readIDs resolves titles for the given IDs only. Set when hasAnnotations is.
	readIDs             func(ctx context.Context, store string, ids []string) (map[string]string, error, error)
	sessionRoot         func(string) (string, bool)
	hasAnnotations      bool
	blankClears         bool
	ignoreFramelessWAL  bool
	outsideWatchedRoots bool
}

var nativeTitleSources = []nativeTitleSource{
	{
		agent:       parser.AgentAntigravity,
		expandRoots: antigravity.ExpandAntigravityRoot,
		ownsStore:   antigravity.AntigravityTitleStoreOwner,
		storePath: func(root string) (string, bool) {
			return filepath.Join(root, parser.AntigravitySummariesDBName), true
		},
		read:                antigravity.AntigravityResolvedTitles,
		readIDs:             antigravity.AntigravityResolvedTitlesFor,
		sessionRoot:         antigravity.AntigravitySessionRoot,
		hasAnnotations:      true,
		blankClears:         true,
		ignoreFramelessWAL:  true,
		outsideWatchedRoots: false,
	},
	{
		agent:       parser.AgentAntigravityCLI,
		expandRoots: antigravity.ExpandAntigravityCLIRoot,
		storePath: func(root string) (string, bool) {
			return filepath.Join(root, parser.AntigravitySummariesDBName), true
		},
		ownsStore:           antigravity.AntigravityTitleStoreOwner,
		read:                antigravity.AntigravityResolvedTitles,
		readIDs:             antigravity.AntigravityResolvedTitlesFor,
		sessionRoot:         antigravity.AntigravityCLISessionRoot,
		hasAnnotations:      true,
		blankClears:         true,
		ignoreFramelessWAL:  true,
		outsideWatchedRoots: false,
	},
	{
		agent:     parser.AgentQoder,
		storePath: qoder.QoderTitleDatabase,
		read: func(ctx context.Context, path string) (map[string]string, parser.SQLiteContainerState, error, error) {
			titles, state, err := qoder.QoderStoreTitles(ctx, path)
			return titles, state, nil, err
		},
		sessionRoot:         qoder.QoderSessionRoot,
		blankClears:         false,
		outsideWatchedRoots: true,
	},
}

// Reconcile after parsing so an older parsed title cannot win.
func (e *Engine) reconcileNativeTitlesLocked(ctx context.Context, stats *SyncStats) map[string]bool {
	if e.writer.DB.ArchiveContent().UsageOnly() {
		return nil
	}
	sources := e.writer.Sources()
	if e.appliedNativeTitles == nil {
		e.appliedNativeTitles = make(map[string]appliedNativeTitleStore)
	}
	var failedStores map[string]bool
	for _, source := range nativeTitleSources {
		if _, enabled := sources.ProviderFactories[source.agent]; !enabled {
			continue
		}
		if e.discovery.pending(source.agent, sources.AgentDirs[source.agent]) {
			// Its roots are not answering; reading titles would block the
			// sync lock on the same volume. Stored titles stay as they are.
			continue
		}
		_, staleStores := e.nativeTitleStoresStale[source.agent]
		delete(e.nativeTitleStoresStale, source.agent)
		seen := make(map[string]bool)
		for _, configuredRoot := range sources.AgentDirs[source.agent] {
			roots := []string{configuredRoot}
			if source.expandRoots != nil {
				var expandErr error
				roots, expandErr = source.expandRoots(configuredRoot)
				if expandErr != nil {
					stats.RecordFailed()
					log.Printf("%s titles %s: %v", source.agent, configuredRoot, expandErr)
				}
			}
			for _, root := range roots {
				if ctx.Err() != nil {
					return failedStores
				}
				store, ok := source.storePath(root)
				if !ok || seen[store] {
					continue
				}
				seen[store] = true
				if staleStores {
					sourceset.InvalidateSQLiteTitles(store)
				}
				state, exists := parser.StatSQLiteContainerState(store)
				var annState antigravity.AntigravityAnnotationsState
				if source.hasAnnotations {
					annState = antigravity.StatAntigravityAnnotationsState(root)
				}
				now := time.Now()
				prior, cached := e.appliedNativeTitles[store]
				targeted := false
				if cached {
					fresh := now.Sub(prior.readAt) < parser.SQLiteContainerDigestVerifyInterval
					primaryOK := fresh &&
						(exists && prior.primaryExists && prior.state == state ||
							!exists && !prior.primaryExists && annState.Exists)
					annOK := !source.hasAnnotations || prior.annState == annState
					if primaryOK && annOK && len(prior.pendingAnnotationIDs) == 0 {
						continue
					}
					// Watch events named every changed annotation, so read only those.
					targeted = primaryOK && len(prior.pendingAnnotationIDs) > 0
				}
				var (
					titles      map[string]string
					fallbackErr error
					err         error
				)
				if targeted {
					titles, fallbackErr, err = source.readIDs(ctx, store, prior.pendingAnnotationIDs)
				} else {
					delete(e.appliedNativeTitles, store)
					sourceset.InvalidateSQLiteTitles(store)
					titles, state, fallbackErr, err = source.read(ctx, store)
				}
				if err == nil {
					var n int
					var readErr error
					n, readErr, err = e.applyNativeStoreTitles(ctx, source, root, titles)
					fallbackErr = errors.Join(fallbackErr, readErr)
					stats.TitlesUpdated += n
				}
				if err != nil {
					delete(e.appliedNativeTitles, store)
					if failedStores == nil {
						failedStores = make(map[string]bool)
					}
					failedStores[store] = true
					stats.RecordFailed()
					// Stores outside watched roots are retried by the next sync.
					if retry, ok := ctx.Value(nativeTitleRetryContextKey{}).(*filewatch.WatchBatch); ok && !source.outsideWatchedRoots {
						retry.Paths = watchAppendUniqueString(retry.Paths, store)
					}
					sourceset.InvalidateSQLiteTitles(store)
					log.Printf("%s titles %s: %v", source.agent, store, err)
					continue
				}
				if fallbackErr != nil {
					// Titles that were read applied. Leaving the store uncached makes
					// the next pass reread it; a watcher retry would fail every batch
					// and block pushes while the file stays unreadable.
					delete(e.appliedNativeTitles, store)
					log.Printf("%s annotation titles %s: %v; stored names kept", source.agent, store, fallbackErr)
					continue
				}
				if targeted {
					prior.annState = annState
					prior.pendingAnnotationIDs = nil
					e.appliedNativeTitles[store] = prior
					continue
				}
				primaryExists := state != (parser.SQLiteContainerState{})
				if primaryExists || annState.Exists {
					e.appliedNativeTitles[store] = appliedNativeTitleStore{
						state:         state,
						primaryExists: primaryExists,
						annState:      annState,
						readAt:        now,
					}
				}
			}
		}
	}
	return failedStores
}

func (e *Engine) invalidateNativeTitleCache(paths []string) {
	if paths == nil {
		clear(e.appliedNativeTitles)
	}
	for _, source := range nativeTitleSources {
		configuredRoots := e.writer.Sources().AgentDirs[source.agent]
		if paths == nil {
			// Listing the roots here would run before this pass's bounded
			// discovery and could hang the sync lock on a volume that is not
			// answering. Reconcile drops each store's parsed titles just
			// before it reads it, and skips agents whose discovery is pending.
			if e.nativeTitleStoresStale == nil {
				e.nativeTitleStoresStale = make(map[parser.AgentType]struct{})
			}
			e.nativeTitleStoresStale[source.agent] = struct{}{}
			continue
		}
		var reachable map[string]bool
		if source.ownsStore == nil {
			reachable = make(map[string]bool, len(configuredRoots))
			for _, root := range configuredRoots {
				if store, ok := source.storePath(root); ok {
					reachable[store] = true
				}
			}
		}
		for _, path := range paths {
			if source.hasAnnotations {
				for _, root := range configuredRoots {
					store, id, ok := antigravity.AntigravityAnnotationTitleStore(source.agent, root, path)
					if !ok {
						continue
					}
					// An uncached store is read in full anyway. An in-place
					// rewrite leaves the directory mtime alone, so the event
					// is the only signal that this file changed.
					if applied, cached := e.appliedNativeTitles[store]; cached &&
						!slices.Contains(applied.pendingAnnotationIDs, id) {
						applied.pendingAnnotationIDs = append(slices.Clip(applied.pendingAnnotationIDs), id)
						e.appliedNativeTitles[store] = applied
					}
					break
				}
			}
			store := strings.TrimSuffix(filepath.Clean(path), "-wal")
			owned := false
			if source.ownsStore != nil {
				for _, root := range configuredRoots {
					if source.ownsStore(source.agent, root, store) {
						owned = true
						break
					}
				}
			} else {
				owned = reachable[store]
			}
			if !owned {
				continue
			}
			if source.ignoreFramelessWAL {
				if _, ok := sourceset.SQLiteContainerPathForEvent(filepath.Dir(store), path, parser.AntigravitySummariesDBName, true); !ok {
					continue
				}
			}
			delete(e.appliedNativeTitles, store)
			sourceset.InvalidateSQLiteTitles(store)
		}
	}
}

// recordNativeTitleUpdates folds a title-only pass into the reported sync
// state. Titles change without any session being written, so a pass that only
// renamed sessions still counts as activity.
func (e *Engine) recordNativeTitleUpdates(stats SyncStats) {
	if stats.TitlesUpdated > 0 || stats.Failed > 0 {
		e.mu.Lock()
		if stats.TitlesUpdated > 0 && stats.ProcessingComplete() {
			e.lastSync = time.Now()
		}
		e.lastSyncStats.TitlesUpdated += stats.TitlesUpdated
		e.lastSyncStats.Failed += stats.Failed
		e.mu.Unlock()
	}
}

func (e *Engine) applyNativeStoreTitles(ctx context.Context, source nativeTitleSource, root string, titles map[string]string) (updated int, annotationErr, err error) {
	if len(titles) == 0 {
		return 0, nil, nil
	}
	prefix := e.writer.IDPrefix + string(source.agent) + ":"
	ids := make([]string, 0, len(titles))
	for id := range maps.Keys(titles) {
		ids = append(ids, prefix+id)
	}
	slices.Sort(ids)
	stored, err := e.writer.DB.ListSessionWriteIdentitiesByID(ctx, ids)
	if err != nil {
		return 0, nil, err
	}
	var archived map[string]db.SessionWriteIdentity
	if reader, ok := e.writer.ArchiveStore.(sessionwrite.SessionWriteIdentityReader); ok && e.deferredNativeTitles != nil {
		// A rebuild copies archived sessions without sources only after this pass.
		if archived, err = reader.ListSessionWriteIdentitiesByID(ctx, ids); err != nil {
			return 0, nil, err
		}
	}
	for _, id := range ids {
		session, ok := stored[id]
		deferred := false
		if !ok {
			session, deferred = archived[id]
		}
		if !ok && !deferred {
			continue
		}
		conversationID := strings.TrimPrefix(id, prefix)
		title := titles[conversationID]
		if session.AntigravityT3 {
			var readErr error
			title, readErr = antigravity.AntigravityT3Title(root, conversationID, title)
			if readErr != nil {
				annotationErr = errors.Join(annotationErr, readErr)
				continue
			}
		}
		if title == "" && !source.blankClears {
			continue
		}
		if session.SessionName != nil && *session.SessionName == title ||
			session.SessionName == nil && title == "" {
			continue
		}
		if !e.nativeRootOwns(source, root, session.FilePath) || !e.writer.CwdFilter.Allows(session.Cwd) {
			continue
		}
		var name *string
		if title != "" {
			name = &title
		}
		if deferred {
			e.deferredNativeTitles[id] = name
			continue
		}
		// Trashed sessions take the title too, so restoring one needs no store change.
		release, err := HoldWriteTurn(ctx)
		if err != nil {
			return updated, annotationErr, err
		}
		err = e.writer.DB.RefreshNativeSessionName(ctx, id, name)
		release()
		if err != nil {
			return updated, annotationErr, err
		}
		updated++
	}
	return updated, annotationErr, nil
}

// nativeRootOwns keeps a store from renaming a same-ID session that
// belongs to another configured root.
func (e *Engine) nativeRootOwns(source nativeTitleSource, root, storedPath string) bool {
	resolved, ok := e.resolveStoredNativePath(storedPath)
	if !ok {
		return false
	}
	owner, ok := source.sessionRoot(resolved)
	return ok && sessionwrite.SameReconciliationSourcePath(owner, root)
}

func (e *Engine) resolveStoredNativePath(storedPath string) (string, bool) {
	if e.writer.PathRewriter != nil {
		if e.files.StoredPathResolver == nil {
			return "", false
		}
		return e.files.StoredPathResolver(storedPath)
	}
	return storedPath, true
}
