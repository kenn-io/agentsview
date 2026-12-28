package sync

import (
	"context"
	"sync"

	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

type passGateKey struct{}

type passGate struct {
	// pass outlives the gate, which covers one page, and says whether the pass
	// is still owed running time after a live handoff.
	pass    *handoffPassState
	mu      sync.Mutex
	paused  bool
	started int
	resume  chan struct{}
}

func (e *Engine) withPassGate(ctx context.Context, mode sessionwrite.Mode) context.Context {
	if e.writer.ForceParse || e.files.ForceFullParse || mode != sessionwrite.ModeDefault || firstImportFromContext(ctx) != nil || ctx.Value(noHandoffKey{}) != nil {
		return ctx
	}
	if ctx.Value(handoffPassKey{}) == nil {
		ctx = withHandoffPass(ctx)
	}
	return context.WithValue(ctx, passGateKey{}, &passGate{pass: handoffPassFrom(ctx), resume: make(chan struct{})})
}

func passGateFrom(ctx context.Context) *passGate {
	gate, _ := ctx.Value(passGateKey{}).(*passGate)
	return gate
}

// admit serializes starting a read with live callers entering the lock queue.
// While the pass is owed running time, queued live callers do not hold reads.
func (g *passGate) admit(ctx context.Context, lock *engineSyncLock) {
	for {
		lock.state.Lock()
		live := len(lock.queue) > 0 && lock.queue[0].live && g.pass.turnLeft() <= 0
		g.mu.Lock()
		if !g.paused && !live {
			g.started++
			g.mu.Unlock()
			lock.state.Unlock()
			return
		}
		resume := g.resume
		g.mu.Unlock()
		lock.state.Unlock()
		select {
		case <-resume:
		case <-ctx.Done():
			return
		}
	}
}

func (g *passGate) stop() int { g.mu.Lock(); defer g.mu.Unlock(); g.paused = true; return g.started }

func (g *passGate) resumeAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.paused = false
	close(g.resume)
	g.resume = make(chan struct{})
}
