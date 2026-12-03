package sync

import (
	"context"
	"sync"

	"go.kenn.io/agentsview/internal/parser"
)

type passGateKey struct{}

type passGate struct {
	pause   chan chan struct{}
	done    chan struct{}
	mu      sync.Mutex
	paused  bool
	started int
	resume  chan struct{}
}

func (e *Engine) withPassGate(ctx context.Context, files []parser.DiscoveredFile, mode syncWriteMode) context.Context {
	if e.handoffActive || e.forceParse || e.forceFullParse || mode != syncWriteDefault || firstImportFromContext(ctx) != nil {
		return ctx
	}
	for _, file := range files {
		if file.ForceParse || file.ForceFullParse {
			return ctx
		}
	}
	return context.WithValue(ctx, passGateKey{}, &passGate{pause: make(chan chan struct{}), resume: make(chan struct{}), done: make(chan struct{})})
}
func passGateFrom(ctx context.Context) *passGate {
	gate, _ := ctx.Value(passGateKey{}).(*passGate)
	return gate
}

// admit serializes starting a read with live callers entering the lock queue.
func (g *passGate) admit(ctx context.Context, lock *engineSyncLock) bool {
	for {
		lock.state.Lock()
		live := len(lock.queue) > 0
		for _, waiter := range lock.queue {
			if !waiter.live {
				live = false
				break
			}
		}
		g.mu.Lock()
		if !g.paused && !live {
			g.started++
			g.mu.Unlock()
			lock.state.Unlock()
			return true
		}
		resume := g.resume
		g.mu.Unlock()
		lock.state.Unlock()
		select {
		case <-resume:
		case <-ctx.Done():
			return false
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
func (g *passGate) resumeSignal() <-chan struct{} { g.mu.Lock(); defer g.mu.Unlock(); return g.resume }
