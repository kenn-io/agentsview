package sync

import (
	"context"

	"go.kenn.io/agentsview/internal/archivedb"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
)

// NewDiffEngine creates an engine for report-only parse-diff runs. It
// forces Ephemeral so nothing is persisted (no skip cache, no sync
// state) and arms the engine's force-parse mode so every discovered
// file is fully re-parsed regardless of stored size/mtime/data_version
// state.
func NewDiffEngine(ctx context.Context, database *archivedb.DB, cfg EngineConfig) *Engine {
	cfg.Ephemeral = true
	e := NewEngine(ctx, database, cfg)
	e.writer.ForceParse = true
	return e
}

// ParseRun gives a report access to the parts of an engine that parse files.
type ParseRun struct {
	Writer *sessionwrite.Writer
	Files  *sourcefile.Processor
	engine *Engine
}

// ParseOnly holds the engine's sync lock while report parses files. The report
// must not write; use it with an engine from NewDiffEngine.
func (e *Engine) ParseOnly(
	ctx context.Context, report func(context.Context, ParseRun) error,
) error {
	ctx = e.parsePolicyContext(ctx)
	e.syncMu.Lock()
	defer e.syncMu.Unlock()
	defer e.writer.RetentionBudget().ScavengeIfNeeded()
	return report(ctx, ParseRun{Writer: e.writer, Files: &e.files, engine: e})
}

// Start parses files on the engine's workers. The caller must release every
// result, and must receive one per file unless it drains the rest.
func (r ParseRun) Start(ctx context.Context, files []parser.DiscoveredFile) <-chan FileResult {
	return r.engine.startWorkers(ctx, files)
}
