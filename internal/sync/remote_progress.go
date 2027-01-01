package sync

import (
	"context"
	"slices"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// RemoteImportProgress records committed sources of one pending mirror
// import. The mirror owner invalidates changed inputs before each replay.
// Only the collector modifies it, after all members of a source commit.
type RemoteImportProgress map[parser.AgentType]map[string][]db.SessionSourceCursor

func (p RemoteImportProgress) record(agent parser.AgentType, path string, members []db.SessionSourceCursor) {
	if p[agent] == nil {
		p[agent] = make(map[string][]db.SessionSourceCursor)
	}
	p[agent][path] = members
}

// Invalidate by discovery key, but validate each committed session by its
// stored identity. A provider can change the agent or emit virtual paths.
func (e *Engine) recordRemoteWrites(agent parser.AgentType, path string, writes []sessionwrite.PendingWrite) {
	members := make([]db.SessionSourceCursor, len(writes))
	for i, write := range writes {
		members[i] = db.SessionSourceCursor{
			ID:       sessionwrite.ApplyIDPrefixToID(e.writer.IDPrefix, write.Sess.ID),
			Agent:    string(write.Sess.Agent),
			FilePath: e.writer.EffectiveSourcePath(write.Sess.File.Path),
		}
	}
	e.remoteProgress.record(agent, path, members)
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
	members := e.remoteProgress[agent][path]
	if len(members) == 0 {
		return false
	}
	current := true
	for _, member := range members {
		if !e.writer.DB.SessionSourceCurrent(ctx, member) {
			current = false
			break
		}
	}
	if current && agent == parser.AgentCodex {
		// Replacing an index can reveal the title from a different home.
		changed, verified := e.files.CodexIndexSessionNameState(ctx, path)
		current = verified && !changed
	}
	if !current && ctx.Err() == nil {
		delete(e.remoteProgress[agent], path)
	}
	return current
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
