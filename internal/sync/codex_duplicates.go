package sync

import (
	"context"
	"path/filepath"
	"slices"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// classifyCodexIndexPath maps a Codex session_index.jsonl change to the
// session files whose stored title no longer matches the index. The live
// watcher sees this file only because its parent directory is watched
// shallowly (see ResolveCodexShallowWatchRoots); without this translation a
// title-only rename would not refresh until the next periodic sync, since the
// session transcript itself is untouched.
func (e *Engine) classifyCodexIndexPath(ctx context.Context,
	path string,
) []parser.DiscoveredFile {
	if filepath.Base(path) != parser.CodexSessionIndexFilename {
		return nil
	}
	var sessionRoots []string
	for _, agDir := range e.writer.Sources().AgentDirs[parser.AgentCodex] {
		if agDir == "" {
			continue
		}
		if slices.Contains(e.writer.CodexMetadata().IndexFiles(agDir), path) {
			sessionRoots = append(sessionRoots, agDir)
		} else if sessions := codex.CodexLabeledIndexSessions(agDir, path); sessions != "" {
			sessionRoots = append(sessionRoots, sessions)
		}
	}
	if len(sessionRoots) == 0 {
		return nil
	}
	codex.EvictCodexSessionIndex(path)
	titles := codex.CodexSessionIndexTitles(path)
	if len(titles) == 0 {
		return nil
	}

	var out []parser.DiscoveredFile
	for uuid, title := range titles {
		for _, rawID := range e.files.CodexIndexRenamedRawIDs(ctx, uuid, title) {
			if chosen, ok := e.codexIndexSourceForRawID(
				ctx, sessionRoots, rawID,
			); ok {
				out = append(out, chosen)
			}
		}
	}
	return out
}

// codexIndexSourceForRawID resolves a Codex session key to its source file
// under the index's roots and pins the provider source to the chosen copy.
func (e *Engine) codexIndexSourceForRawID(ctx context.Context,
	sessionRoots []string, rawID string,
) (parser.DiscoveredFile, bool) {
	var candidates []parser.DiscoveredFile
	for _, root := range sessionRoots {
		if src := e.files.CodexSourceFileForUUID(ctx, root, rawID); src != "" {
			candidates = append(candidates, parser.DiscoveredFile{
				Path:    src,
				Agent:   parser.AgentCodex,
				Machine: e.files.MachineForPath(parser.AgentCodex, src),
			})
		}
	}
	if len(candidates) == 0 {
		return parser.DiscoveredFile{}, false
	}
	// A UUID can exist in both sessions/ and archived_sessions/.
	// Prefer the path the DB already tracks so a title rename does
	// not reparse a stale duplicate over the stored copy.
	chosen := e.pickPreferredCodexIndexDiscoveredFile(ctx, candidates)
	// Pin the provider source to the chosen path and route it through the
	// provider so ProcessProviderFile parses exactly this copy instead of
	// re-canonicalizing the UUID to the preferred dated layout, which would
	// undo the DB-aware selection above.
	chosen.ProviderProcess = true
	chosen.ProviderSource = e.files.CodexPinnedProviderSource(
		parser.AgentCodex, chosen.Path,
	)
	return chosen, true
}

func (e *Engine) pickPreferredCodexIndexDiscoveredFile(ctx context.Context,
	candidates []parser.DiscoveredFile,
) parser.DiscoveredFile {
	if len(candidates) > 0 {
		uuid := ""
		for _, candidate := range candidates {
			uuid = parser.CodexSessionUUIDFromFilename(filepath.Base(candidate.Path))
			if uuid != "" {
				break
			}
		}
		storedPath := e.writer.DB.GetSessionFilePath(ctx, e.writer.IDPrefix+"codex:"+uuid)
		if uuid != "" && storedPath != "" {
			storedPath = filepath.Clean(storedPath)
			for _, candidate := range candidates {
				if filepath.Clean(e.writer.EffectiveSourcePath(candidate.Path)) == storedPath {
					return candidate
				}
			}
		}
	}
	return pickPreferredCodexDiscoveredFile(ctx, e.writer.DB, candidates)
}

func pickPreferredCodexDiscoveredFile(ctx context.Context,
	database *archivedb.DB, candidates []parser.DiscoveredFile,
) parser.DiscoveredFile {
	if len(candidates) == 0 {
		return parser.DiscoveredFile{}
	}
	if id := parser.CodexSessionUUIDFromFilename(
		filepath.Base(candidates[0].Path),
	); id != "" {
		sessionID := "codex:" + id
		for _, candidate := range candidates {
			storedPath := database.GetSessionFilePath(ctx, sessionwrite.ApplyIDPrefixToID(
				discoveredFileIDPrefix(candidate), sessionID,
			))
			if storedPath == "" {
				continue
			}
			storedPath = filepath.Clean(storedPath)
			for _, candidate := range candidates {
				if filepath.Clean(candidate.Path) == storedPath {
					return candidate
				}
			}
		}
	}
	chosen := candidates[0]
	for _, candidate := range candidates[1:] {
		if preferDiscoveredFile(candidate, chosen) {
			chosen = candidate
		}
	}
	return chosen
}

func dedupeDiscoveredFilesPreferNewestCodex(
	files []parser.DiscoveredFile,
) []parser.DiscoveredFile {
	return dedupeDiscoveredFilesByPreference(files, preferNewestCodexDiscoveredFile)
}

func preferNewestCodexDiscoveredFile(
	candidate, current parser.DiscoveredFile,
) bool {
	if candidate.Agent == current.Agent && sessionwrite.IsCodexFormatAgent(candidate.Agent) {
		if candidate.Agent == parser.AgentCodex && candidate.ProviderSource != nil && current.ProviderSource != nil {
			if preferred, compared := codex.PreferLabeledCodexSource(*candidate.ProviderSource, *current.ProviderSource); compared {
				return preferred
			}
		}
		// A backup can be touched after the live copy has grown.
		if candidate.Agent == parser.AgentCodex {
			if later, compared := codex.LaterRolloutCopy(candidate.Path, current.Path); compared {
				return later
			}
		}
		candMTime, candOK := discoveredFileMTime(candidate.Path)
		currMTime, currOK := discoveredFileMTime(current.Path)
		if candOK && currOK && candMTime != currMTime {
			return candMTime > currMTime
		}
	}
	return preferDiscoveredFile(candidate, current)
}

// expandCodexProviderDuplicates re-adds the on-disk duplicate paths of each
// discovered Codex-format source. The provider deduplicates a UUID's live and
// archived copies to the preferred layout at discovery time; this restores the
// dropped duplicates (scoped to the configured roots) so an mtime cutoff filter
// can judge each copy on its own mtime, matching the legacy discover-then-filter
// order. Files of other agents, and Codex-format files without a UUID-shaped
// name, pass through unchanged. Duplicates are keyed by path so nothing is added
// twice. Each agent is expanded against its own roots and re-added under its own
// identity: a fork's UUID must not be resolved through the Codex provider.
func (e *Engine) expandCodexProviderDuplicates(
	files []parser.DiscoveredFile, scope *rootSyncScope,
) []parser.DiscoveredFile {
	pathers := make(map[parser.AgentType]func(string) []string)
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		seen[string(f.Agent)+"\x00"+filepath.Clean(f.Path)] = struct{}{}
	}
	out := files
	for _, f := range files {
		if !sessionwrite.IsCodexFormatAgent(f.Agent) {
			continue
		}
		pather, resolved := pathers[f.Agent]
		if !resolved {
			pather = e.codexUUIDPathLister(f.Agent, scope)
			pathers[f.Agent] = pather
		}
		if pather == nil {
			continue
		}
		uuid := parser.CodexSessionUUIDFromFilename(filepath.Base(f.Path))
		if uuid == "" {
			continue
		}
		for _, dup := range pather(uuid) {
			key := string(f.Agent) + "\x00" + filepath.Clean(dup)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, parser.DiscoveredFile{
				Path:            dup,
				Agent:           f.Agent,
				Machine:         e.files.MachineForPath(f.Agent, dup),
				ProviderProcess: true,
				ProviderSource:  e.files.CodexPinnedProviderSource(f.Agent, dup),
			})
		}
	}
	return out
}

// codexUUIDPathLister returns a function that lists every on-disk transcript
// path of the given Codex-format agent for a UUID under the in-scope roots, or
// nil when that provider is unavailable. It scopes a single provider to the
// in-scope roots so the returned paths cover both the live dated and flat
// archived copies of a duplicated UUID, including duplicates that share one
// root.
func (e *Engine) codexUUIDPathLister(
	agent parser.AgentType, scope *rootSyncScope,
) func(string) []string {
	factory, ok := e.writer.Sources().ProviderFactories[agent]
	if !ok || factory == nil {
		return nil
	}
	roots := make([]string, 0, len(e.writer.Sources().AgentDirs[agent]))
	for _, root := range e.writer.Sources().AgentDirs[agent] {
		if root == "" || !scope.includes(root) {
			continue
		}
		roots = append(roots, root)
	}
	if len(roots) == 0 {
		return nil
	}
	provider := factory.NewProvider(parser.ProviderConfig{
		Roots:          roots,
		Machine:        e.writer.Machine,
		SourceMachines: e.writer.Sources().SourceMachines[agent],
	})
	lister, ok := provider.(interface {
		AllSourcePathsForUUID(string) []string
	})
	if !ok {
		return nil
	}
	return lister.AllSourcePathsForUUID
}
