package sync

import (
	"context"
	"log"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

type sourceFreshnessSnapshotKey struct{}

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
	return context.WithValue(ctx, sourceFreshnessSnapshotKey{}, snap)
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
			path = providerDiscoveredPath(*file.ProviderSource)
		}
		paths = append(paths, e.effectiveSourcePath(path))
		if !seen[file.Agent] {
			seen[file.Agent] = true
			agents = append(agents, file.Agent)
		}
	}
	if len(agents) == 0 {
		return nil, nil
	}
	return e.db.LoadSourceFreshnessSnapshot(ctx, agents, paths)
}

func sourceFreshnessSnapshotFor(ctx context.Context) *db.SourceFreshnessSnapshot {
	snapshot, _ := ctx.Value(sourceFreshnessSnapshotKey{}).(*db.SourceFreshnessSnapshot)
	return snapshot
}
