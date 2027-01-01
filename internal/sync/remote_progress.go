package sync

import (
	"context"
	"slices"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// RemoteImportProgress records committed sources of one pending mirror
// import. The mirror owner invalidates changed inputs before each replay.
// Only the collector modifies it, after all members of a source commit.
type RemoteImportProgress map[parser.AgentType]map[string]bool

func (p RemoteImportProgress) record(agent parser.AgentType, path string) {
	if p[agent] == nil {
		p[agent] = make(map[string]bool)
	}
	p[agent][path] = true
}

// Invalidate forgets every source a newly observed change can affect,
// including all members when the provider cannot narrow that change.
func (p RemoteImportProgress) Invalidate(scope ChangedPathPruneScope) {
	for _, agent := range scope.FallbackProviders {
		delete(p, agent)
	}
	for _, file := range scope.Files {
		delete(p[file.Agent], file.Path)
	}
}

// A later repair may have marked a row stale or removed it. Never let a
// checkpoint override that decision, even when the mirror is unchanged.
func (e *Engine) remoteSourceCommitted(ctx context.Context, agent parser.AgentType, path string) bool {
	if !e.remoteProgress[agent][path] {
		return false
	}
	stored := e.writer.EffectiveSourcePath(path)
	// Virtual database members can have no file size.
	_, mtime, found := e.writer.DB.GetFileInfoByAgentPath(ctx, stored, string(agent))
	if found && mtime != 0 && e.writer.DB.GetDataVersionByAgentPath(ctx, stored, string(agent)) >= db.CurrentDataVersion() {
		if agent != parser.AgentCodex {
			return true
		}
		// Replacing an index can reveal the title from a different home.
		// Compare the effective name, including for old index entries.
		changed, verified := e.files.CodexIndexSessionNameState(ctx, path)
		if verified && !changed {
			return true
		}
	}
	if ctx.Err() == nil {
		delete(e.remoteProgress[agent], path)
	}
	return false
}

func (e *Engine) remainingRemoteSources(ctx context.Context, files []parser.DiscoveredFile) []parser.DiscoveredFile {
	if len(e.remoteProgress) == 0 {
		return files
	}
	return slices.DeleteFunc(slices.Clone(files), func(file parser.DiscoveredFile) bool {
		return e.remoteSourceCommitted(ctx, file.Agent, file.Path)
	})
}

// A file can produce several writes. Keep its original discovery key:
// member paths and even agent names can differ from the source.
type remoteSourceWrites struct {
	agent      parser.AgentType
	path       string
	first, end int
}
