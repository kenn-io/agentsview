package sync

import "go.kenn.io/agentsview/internal/sync/sessionwrite"

// bareEngine completes a hand-built engine with the parts that every engine
// has.
func bareEngine(e *Engine) *Engine {
	if e.writer == nil {
		e.writer = &sessionwrite.Writer{}
	}
	e.files.Writer = e.writer
	return e
}
