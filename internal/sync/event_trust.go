package sync

import (
	"context"
	"log"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// InvalidateEventDependentTrust revokes freshness trust that only a watcher
// event can revoke. A native watcher calls it after a stream lost events and
// before it reconciles the affected root: a dropped notification can hide a
// same-size, same-mtime child rewrite that the storage gate's stat signature
// cannot see. It starts a new trust epoch, so a promotion captured before the
// call cannot restore trust either. The reset is in memory only and touches
// no other cache; each storage session re-earns trust on its next verified
// parse.
func (e *Engine) InvalidateEventDependentTrust() {
	e.files.ClearTrustedOpenCodeStorageSessions()
}

// withSourceFreshnessSnapshot loads the pass's per-source freshness state once
// and carries it in ctx to the workers. A load failure leaves ctx unchanged so
// every lookup falls back to its live query.
func (e *Engine) withSourceFreshnessSnapshot(
	ctx context.Context, files []parser.DiscoveredFile,
) context.Context {
	snap, err := e.loadSourceFreshnessSnapshot(ctx, files, true)
	if err != nil {
		log.Printf("source freshness snapshot: %v", err)
		return ctx
	}
	if snap == nil {
		return ctx
	}
	return context.WithValue(ctx, sourcefile.SourceFreshnessSnapshotKey{}, snap)
}

// withStorageGateSnapshot loads repair state for trusted OpenCode storage sessions.
func (e *Engine) withStorageGateSnapshot(ctx context.Context, files []parser.DiscoveredFile) context.Context {
	var trusted []parser.DiscoveredFile
	e.files.StorageTrustMu.Lock()
	for _, file := range files {
		path := e.files.OpenCodeStorageSessionPath(file)
		if path != "" {
			if _, ok := e.files.TrustedStorageSessions[path]; ok {
				trusted = append(trusted, file)
			}
		}
	}
	e.files.StorageTrustMu.Unlock()
	if len(trusted) == 0 {
		return ctx
	}
	snap, err := e.loadSourceFreshnessSnapshot(ctx, trusted, false)
	if err != nil {
		log.Printf("storage gate snapshot: %v", err)
		return ctx
	}
	return context.WithValue(ctx, sourcefile.StorageGateSnapshotKey{}, snap)
}

// loadSourceFreshnessSnapshot reads the stored state of files in one query,
// optionally only for providers with a stat hasher. It returns nil without
// files to read.
func (e *Engine) loadSourceFreshnessSnapshot(
	ctx context.Context, files []parser.DiscoveredFile, statHashedOnly bool,
) (*db.SourceFreshnessSnapshot, error) {
	agents := []parser.AgentType{}
	paths := []string{}
	seen := map[parser.AgentType]bool{}
	for _, file := range files {
		if statHashedOnly && e.ProviderStatHasher(file.Agent) == nil {
			continue
		}
		path := file.Path
		if file.ProviderSource != nil {
			path = sourcefile.ProviderDiscoveredPath(*file.ProviderSource)
		}
		paths = append(paths, e.writer.EffectiveSourcePath(path))
		if !seen[file.Agent] {
			seen[file.Agent] = true
			agents = append(agents, file.Agent)
		}
	}
	if len(agents) == 0 {
		return nil, nil
	}
	return e.writer.DB.LoadSourceFreshnessSnapshot(ctx, agents, paths)
}
