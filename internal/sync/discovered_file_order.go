package sync

import (
	"context"
	"sort"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
)

func SortDiscoveredFilesByMtime(ctx context.Context, files []parser.DiscoveredFile) {
	mtimes := make(map[firstImportSource]int64, len(files))
	for _, f := range files {
		mtimes[firstImportSource{f.Agent, f.Path}] = discoveredFileOrderingMtime(ctx, f)
	}
	sort.SliceStable(files, func(i, j int) bool {
		mi := mtimes[firstImportSource{files[i].Agent, files[i].Path}]
		mj := mtimes[firstImportSource{files[j].Agent, files[j].Path}]
		if mi != mj {
			return mi > mj
		}
		return files[i].Path < files[j].Path
	})
}

func discoveredFileOrderingMtime(ctx context.Context, file parser.DiscoveredFile) int64 {
	mtime, ok := parseDiffDiscoveryMtime(file)
	if !ok && file.ProviderSource != nil {
		mtime, ok = opencode.SourceWatermarkOnlyMTimeNS(*file.ProviderSource)
	}
	if !ok {
		var err error
		mtime, err = DiscoveredFileMtime(ctx, file)
		if err != nil {
			return 0
		}
	}
	if file.Agent == parser.AgentClaude {
		if companionMtime, err := claudeSubagentMetaEffectiveMtime(ctx, file.Path, mtime); err == nil {
			mtime = companionMtime
		}
	}
	return mtime
}

// parseDiffDiscoveryMtime returns a per-source mtime captured at provider
// discovery when the source carries one. The DB-backed providers (Forge,
// Piebald, Warp) fan a shared SQLite store out to one virtual
// "<db>#<SessionID>" source per session; those paths have no on-disk existence,
// so DiscoveredFileMtime's os.Stat fallback fails and yields 0. With every
// virtual source pinned to 0, the --limit sampler would order them
// lexicographically by path and could cut the newest sessions. The provider
// stamps SourceRef.DiscoveryMTimeNS with each session's real mtime during
// Discover, so use it directly for ordering here. Ordering only: raced-guard
// reliability (parseDiffSourceReliableForRaced) and skip-cache/data-version
// freshness are unaffected.
func parseDiffDiscoveryMtime(f parser.DiscoveredFile) (int64, bool) {
	// Codebuff/Freebuff session mtime is a composite of the primary
	// chat-messages.json mtime plus any companion file (run-state.json,
	// chat-meta.json) and directory mtime. The provider's DiscoveryMTimeNS
	// stamps only the primary file's mtime, so a companion-only change
	// would leave the ordering value stale and could drop a recently
	// rewritten session from a --limit sample. Fall through to
	// DiscoveredFileMtime for these agents so the composite freshness
	// is used for ordering.
	if f.Agent == parser.AgentCodebuff || f.Agent == parser.AgentFreebuff {
		return 0, false
	}
	if f.ProviderSource == nil || f.ProviderSource.DiscoveryMTimeNS == 0 {
		return 0, false
	}
	return f.ProviderSource.DiscoveryMTimeNS, true
}
