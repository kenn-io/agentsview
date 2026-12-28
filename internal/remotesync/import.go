package remotesync

import (
	"context"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

func (im Importer) ImportExtracted(
	ctx context.Context,
	targets TargetSet,
	root string,
) (SyncStats, error) {
	var stats SyncStats
	if err := validateTargetSetPaths(targets); err != nil {
		return stats, err
	}
	if len(targets.Dirs) == 0 {
		return stats, nil
	}
	layout, config, err := newImportInputs(
		im.Host, im.BlockedResultCategories, targets, root,
	)
	if err != nil {
		return stats, err
	}
	config.ArchiveContent = im.DB.ArchiveContent()
	config.CompleteSourceMirror = im.completeSourceMirror
	config.OriginMetadata = im.OriginMetadata

	engine := syncpkg.NewEngine(ctx, im.DB, config)
	defer engine.Close()

	if !im.Full {
		if err := serialize(ctx, func() error { return loadImportSkipCache(ctx, im.DB, im.Host, engine, layout) }); err != nil {
			return stats, err
		}
	}

	var engineStats syncpkg.SyncStats
	if im.Full {
		engineStats = engine.SyncAllForceParse(ctx, hostProgress(im.Host, im.Progress))
	} else if im.ForceFullParseAfterCache {
		engineStats = engine.SyncAllForceParseAfterCache(
			ctx, hostProgress(im.Host, im.Progress),
		)
	} else {
		engineStats = engine.SyncAll(ctx, hostProgress(im.Host, im.Progress))
	}
	stats.SessionsSynced = engineStats.Synced + engineStats.TitlesUpdated
	stats.ArchiveChanged = engineStats.ChangedArchive()
	stats.SessionsTotal = engineStats.TotalSessions
	stats.Skipped = engineStats.Skipped
	stats.Failed = engineStats.Failed
	stats.Deferred = engineStats.Deferred
	stats.incomplete = !engineStats.ProcessingComplete()
	if err := serialize(ctx, func() error { return saveEngineSkipCache(ctx, im.DB, engine, layout.paths) }); err != nil {
		return stats, err
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if im.RequireComplete && !tolerableFileFailures(engineStats) {
		if err := requireCompleteProcessing(engineStats); err != nil {
			return stats, err
		}
	}
	return stats, nil
}

func tolerableFileFailures(stats syncpkg.SyncStats) bool {
	return stats.Deferred == 0 && stats.OnlyFileFailures() &&
		stats.AuthoritativeDiscoveryComplete() && stats.Synced > 0
}

func requireCompleteProcessing(stats syncpkg.SyncStats) error {
	if stats.ProcessingComplete() {
		return nil
	}
	return incompleteImportError{stats}
}

type incompleteImportError struct{ stats syncpkg.SyncStats }

func (e incompleteImportError) Error() string {
	return fmt.Sprintf(
		"remote import processing incomplete: aborted=%t failed=%d deferred=%d",
		e.stats.Aborted, e.stats.Failed, e.stats.Deferred,
	)
}

func (incompleteImportError) FailureSummary() string {
	return "remote import processing incomplete; some sessions were not imported"
}

// importLayout maps stable remote paths to one prepared source root. Keeping
// this mapping independent from Importer lets prepared remote imports and future
// rebuild contributors share the exact engine inputs and cache translation.
type importLayout struct {
	engineDirs   map[parser.AgentType][]string
	metadataDirs map[parser.AgentType]map[string][]string
	paths        remotePathMap
}

type remotePathMap struct {
	host           string
	root           string
	remoteDirs     []string
	localDirs      []string
	forbiddenRoots []string
}

func newImportLayout(targets TargetSet, root string) (importLayout, error) {
	layout := importLayout{
		engineDirs: make(map[parser.AgentType][]string),
	}
	layout.paths.root = root
	layout.paths.forbiddenRoots = targets.ForbiddenRoots
	for agentType, agentDirList := range targets.Dirs {
		for _, remoteDir := range agentDirList {
			local, err := safeRemappedRemotePath(root, remoteDir)
			if err != nil {
				return importLayout{}, err
			}
			layout.engineDirs[agentType] = append(layout.engineDirs[agentType], local)
			layout.paths.remoteDirs = append(layout.paths.remoteDirs, remoteDir)
			layout.paths.localDirs = append(layout.paths.localDirs, local)
		}
	}
	// Extra files (e.g. a Hermes profile's state.db and its SQLite
	// companions) are transferred alongside the transcript dirs but are
	// not enumerated in Dirs. Without an exact mapping here, the archive's
	// authoritative fingerprint path (state.db) has no remote translation:
	// the skip-cache entry is discarded after every import, forcing a full
	// re-fingerprint, and the fallback path rewriter stores synthetic
	// paths like /__drive_C/... instead of the original remote path on
	// Windows/UNC remotes. Registering each extra file as its own
	// remote->local pair fixes both the skip cache and the rewriter.
	for _, remoteFile := range targets.AllExtraFiles() {
		local, err := safeRemappedRemotePath(root, remoteFile)
		if err != nil {
			return importLayout{}, err
		}
		layout.paths.remoteDirs = append(layout.paths.remoteDirs, remoteFile)
		layout.paths.localDirs = append(layout.paths.localDirs, local)
	}
	codexMetadata := make(map[string][]string)
	for remoteRoot, indexes := range selectedCodexIndexFiles(targets, targets.CodexIndexFiles) {
		localRoot, err := safeRemappedRemotePath(root, remoteRoot)
		if err != nil {
			return importLayout{}, err
		}
		codexMetadata[localRoot] = nil
		for _, index := range indexes {
			localIndex, err := safeRemappedRemotePath(root, index)
			if err != nil {
				return importLayout{}, err
			}
			codexMetadata[localRoot] = append(codexMetadata[localRoot], filepath.Dir(localIndex))
		}
	}
	if len(codexMetadata) > 0 {
		layout.metadataDirs = map[parser.AgentType]map[string][]string{parser.AgentCodex: codexMetadata}
	}
	return layout, nil
}

func newImportInputs(
	host string,
	blockedResultCategories []string,
	targets TargetSet,
	root string,
) (importLayout, syncpkg.EngineConfig, error) {
	layout, err := newImportLayout(targets, root)
	if err != nil {
		return importLayout{}, syncpkg.EngineConfig{}, err
	}
	layout.paths.host = host
	return layout, importEngineConfig(host, blockedResultCategories, layout), nil
}

func (p remotePathMap) pathRewriter() func(string) string {
	return func(localPath string) string {
		remotePath, ok := tempPathToRemotePath(
			localPath, p.remoteDirs, p.localDirs,
		)
		if !ok {
			remotePath = RemapToRemotePath(p.root, "", localPath)
		}
		return p.host + ":" + remotePath
	}
}

func (p remotePathMap) storedPathResolver() func(string) (string, bool) {
	return func(stored string) (string, bool) {
		prefix := p.host + ":"
		remotePath, ok := strings.CutPrefix(stored, prefix)
		if !ok || remotePath == "" || hasDotDotPathComponent(
			strings.ReplaceAll(remotePath, `\`, "/"),
		) {
			return "", false
		}
		remotePath, memberSuffix := splitHermesMemberPath(remotePath)
		for _, forbiddenRoot := range p.forbiddenRoots {
			if _, forbidden := remoteArchiveRel(forbiddenRoot, remotePath); forbidden {
				return "", false
			}
		}
		for i, remoteDir := range p.remoteDirs {
			rel, withinRoot := remoteArchiveRel(remoteDir, remotePath)
			if !withinRoot {
				continue
			}
			local, err := safeLocalArchivePath(p.localDirs[i], rel)
			if err != nil {
				return "", false
			}
			return local + memberSuffix, true
		}
		return "", false
	}
}

func importEngineConfig(
	host string,
	blockedResultCategories []string,
	layout importLayout,
) syncpkg.EngineConfig {
	return syncpkg.EngineConfig{
		AgentDirs:               layout.engineDirs,
		ProviderMetadata:        layout.metadataDirs,
		Machine:                 host,
		IDPrefix:                HostIDPrefix(host),
		PathRewriter:            layout.paths.pathRewriter(),
		StoredPathResolver:      layout.paths.storedPathResolver(),
		Ephemeral:               true,
		BlockedResultCategories: blockedResultCategories,
		// Recorded working directories belong to the source machine, including
		// during project metadata preservation after parsing.
		DisableFilesystemProjectDiscovery: true,
	}
}

// HostIDPrefix returns the session ID prefix used to namespace sessions
// imported from host.
func HostIDPrefix(host string) string { return host + "~" }

func loadImportSkipCache(ctx context.Context,
	database *archivedb.DB,
	host string,
	engine *syncpkg.Engine,
	layout importLayout,
) error {
	translated, err := translatedImportSkipCache(ctx, database, host, layout)
	if err != nil {
		return err
	}
	engine.InjectSkipCache(translated)
	return nil
}

func translatedImportSkipCache(ctx context.Context,
	database *archivedb.DB,
	host string,
	layout importLayout,
) (map[string]int64, error) {
	remoteCache, err := database.LoadRemoteSkippedFiles(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("load skip cache: %w", err)
	}
	remoteCache = migrateVisualStudioCopilotRemoteSkips(ctx, database, host, remoteCache)
	return translateRemoteCacheToTemp(
		remoteCache, layout.paths.remoteDirs, layout.paths.localDirs,
	), nil
}

func hostProgress(host string, progress syncpkg.ProgressFunc) syncpkg.ProgressFunc {
	if progress == nil {
		return nil
	}
	return func(p syncpkg.Progress) {
		progress(transformHostProgress(host, p))
	}
}

func transformHostProgress(host string, p syncpkg.Progress) syncpkg.Progress {
	switch {
	case p.Phase == syncpkg.PhaseDiscovering:
		p.Detail = "Discovering sessions from " + host
	case p.Phase == syncpkg.PhaseSyncing && p.SessionsTotal > 0:
		p.Detail = "Processing sessions from " + host
	case p.Phase == syncpkg.PhaseDone && p.SessionsTotal > 0:
		p.Detail = "Processing sessions from " + host
	}
	return p
}

func translateRemoteCacheToTemp(
	remoteCache map[string]int64,
	remoteDirs []string,
	tempDirs []string,
) map[string]int64 {
	translated := make(map[string]int64, len(remoteCache))
	for remoteKey, mtime := range remoteCache {
		remotePath, suffix := sourcefile.SplitProviderSkipCachePath(remoteKey)
		remotePath, memberSuffix := splitHermesMemberPath(remotePath)
		for i, rd := range remoteDirs {
			if rel, ok := remoteArchiveRel(rd, remotePath); ok {
				local, err := safeLocalArchivePath(tempDirs[i], rel)
				if err != nil {
					break
				}
				translated[local+memberSuffix+suffix] = mtime
				break
			}
		}
	}
	return translated
}

func saveEngineSkipCache(ctx context.Context,
	database *archivedb.DB,
	engine *syncpkg.Engine,
	paths remotePathMap,
) error {
	remoteCache := remoteEngineSkipCache(engine, paths)
	if err := database.ReplaceRemoteSkippedFiles(ctx, paths.host, remoteCache); err != nil {
		return fmt.Errorf("save skip cache: %w", err)
	}
	return nil
}

func remoteEngineSkipCache(
	engine *syncpkg.Engine,
	paths remotePathMap,
) map[string]int64 {
	return remoteTempSkipCache(engine.SnapshotSkipCache(), paths)
}

func remoteRetrySafeEngineSkipCache(
	engine *syncpkg.Engine,
	paths remotePathMap,
) map[string]int64 {
	return remoteTempSkipCache(engine.SnapshotRetrySafeSkipCache(), paths)
}

func remoteTempSkipCache(
	snapshot map[string]int64,
	paths remotePathMap,
) map[string]int64 {
	remoteCache := make(map[string]int64, len(snapshot))
	for localKey, mtime := range snapshot {
		localPath, suffix := sourcefile.SplitProviderSkipCachePath(localKey)
		remotePath, ok := tempPathToRemotePath(
			localPath, paths.remoteDirs, paths.localDirs,
		)
		if ok {
			remoteCache[remotePath+suffix] = mtime
		}
	}
	return remoteCache
}

func ensureVisualStudioCopilotRemoteSkipMigration(ctx context.Context, database *archivedb.DB, host string) {
	done, err := database.GetSyncState(ctx, visualStudioCopilotRemoteSkipMigrationKey(host))
	if err != nil || done != "" {
		return
	}
	remoteCache, err := database.LoadRemoteSkippedFiles(ctx, host)
	if err != nil {
		log.Printf("visual studio copilot remote skip migration (%s): %v", host, err)
		return
	}
	migrateVisualStudioCopilotRemoteSkips(ctx, database, host, remoteCache)
}

// visualStudioCopilotRemoteSkipMigrationKey returns the per-host
// pg_sync_state flag that records whether stale Visual Studio
// Copilot entries have been scrubbed from this host's remote
// skip cache. The flag is per host because each host's
// remote_skipped_files are independent.
func visualStudioCopilotRemoteSkipMigrationKey(host string) string {
	return "visualstudio_copilot_remote_skip_migration_v1:" + host
}

// migrateVisualStudioCopilotRemoteSkips removes stale Visual
// Studio Copilot skip entries from this host's remote skip cache
// and returns the cleaned cache. Older builds cached trace
// read/scan errors keyed by mtime, so an unchanged unreadable
// trace would be skipped forever instead of retried under the
// non-cacheable read-error behavior. The scrub clears both
// physical trace paths and <traceFile>#<conversationID> virtual
// paths once per host: a pg_sync_state flag is set after the
// first pass so conversation skips legitimately re-cached later
// are preserved instead of being filtered on every sync.
//
// It mirrors sync.migrateVisualStudioCopilotSkips and reuses the
// same path classifier: the cleaned cache is persisted before
// the flag is set, so a partial failure is retried on the next
// sync rather than being falsely marked complete. On any error
// it logs and returns the input unchanged so the sync proceeds.
func migrateVisualStudioCopilotRemoteSkips(ctx context.Context,
	database *archivedb.DB,
	host string,
	remoteCache map[string]int64,
) map[string]int64 {
	key := visualStudioCopilotRemoteSkipMigrationKey(host)
	done, err := database.GetSyncState(ctx, key)
	if err != nil {
		log.Printf(
			"visual studio copilot remote skip migration (%s): %v",
			host, err,
		)
		return remoteCache
	}
	if done != "" {
		return remoteCache
	}

	cleaned := make(map[string]int64, len(remoteCache))
	stale := 0
	for path, mtime := range remoteCache {
		if syncpkg.IsVisualStudioCopilotSkipPath(path) {
			stale++
			continue
		}
		cleaned[path] = mtime
	}

	if stale > 0 {
		if err := database.ReplaceRemoteSkippedFiles(ctx,
			host, cleaned,
		); err != nil {
			log.Printf(
				"visual studio copilot remote skip migration (%s): "+
					"persist cleaned skip cache: %v",
				host, err,
			)
			return remoteCache
		}
		log.Printf(
			"visual studio copilot remote skip migration (%s): "+
				"cleared %d skip entries",
			host, stale,
		)
	}

	if err := database.SetSyncState(ctx, key, "done"); err != nil {
		log.Printf(
			"visual studio copilot remote skip migration (%s): "+
				"set flag: %v",
			host, err,
		)
	}
	return cleaned
}
