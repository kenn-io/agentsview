package sync

import "go.kenn.io/agentsview/internal/sync/sessionwrite"

// withTestSources installs a source snapshot on a hand-built test engine.
func withTestSources(e *Engine, sources *sessionwrite.SourceSet) *Engine {
	e.writer.SourceSet.Store(sources)
	return e
}
