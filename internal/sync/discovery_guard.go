package sync

import (
	"context"
	"fmt"
	stdsync "sync"
	"time"

	"go.kenn.io/agentsview/internal/parser"
)

// providerDiscoveryStallTimeout is how long one sync pass waits for a single
// provider's Discover call before it records a discovery failure for that
// agent and moves on. It is a variable so tests can shorten it.
var providerDiscoveryStallTimeout = 5 * time.Minute

// discoveryAttempt is one Discover call that outlived a sync pass, or is
// running for the current one.
type discoveryAttempt struct {
	done    chan struct{}
	sources []parser.SourceRef
	err     error
}

// discoveryGuard keeps provider discovery from holding the sync lock hostage.
//
// Discover lists directories with blocking syscalls that ignore context
// cancellation, so a root on a wedged volume (an unplugged external drive, a
// dead network mount) would otherwise hold the sync lock, and every later pass
// with it, until the volume answers. The guard runs each Discover on its own
// goroutine and waits a bounded time per pass. A call that outlives the wait
// is not abandoned and not repeated:
//
//   - it keeps running, so a slow but progressing discovery finishes and the
//     next pass consumes its result instead of throwing it away;
//   - at most one call per agent is ever in flight, so a volume that never
//     answers costs one goroutine, not one per pass;
//   - while it runs, the agent's other source reads (retry logs, native
//     titles) are skipped, so they cannot block on the same root.
//
// The zero value is ready to use.
type discoveryGuard struct {
	mu       stdsync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	inflight map[parser.AgentType]*discoveryAttempt
}

// init must be called with mu held.
func (g *discoveryGuard) init() {
	if g.inflight == nil {
		g.ctx, g.cancel = context.WithCancel(context.Background())
		g.inflight = make(map[parser.AgentType]*discoveryAttempt)
	}
}

// close cancels in-flight calls that honor their context. Calls stuck in the
// kernel exit when the volume answers.
func (g *discoveryGuard) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.init()
	g.cancel()
}

// pending reports whether an earlier Discover for agent is still running.
func (g *discoveryGuard) pending(agent parser.AgentType) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	a := g.inflight[agent]
	if a == nil {
		return false
	}
	select {
	case <-a.done:
		return false
	default:
		return true
	}
}

// discover returns provider.Discover's result, waiting at most
// providerDiscoveryStallTimeout. When an earlier call for the agent finished
// since the last pass, its result is returned instead of starting a new one.
func (g *discoveryGuard) discover(
	ctx context.Context,
	provider parser.Provider,
	agent parser.AgentType,
) ([]parser.SourceRef, error) {
	g.mu.Lock()
	g.init()
	a := g.inflight[agent]
	if a != nil {
		select {
		case <-a.done:
			delete(g.inflight, agent)
			g.mu.Unlock()
			return a.sources, a.err
		default:
			g.mu.Unlock()
			return nil, stalledDiscoveryError(agent, "an earlier pass is still waiting on it")
		}
	}
	a = &discoveryAttempt{done: make(chan struct{})}
	g.inflight[agent] = a
	g.mu.Unlock()

	go func() {
		a.sources, a.err = provider.Discover(g.ctx)
		close(a.done)
	}()

	timer := time.NewTimer(providerDiscoveryStallTimeout)
	defer timer.Stop()
	select {
	case <-a.done:
		g.mu.Lock()
		if g.inflight[agent] == a {
			delete(g.inflight, agent)
		}
		g.mu.Unlock()
		return a.sources, a.err
	case <-timer.C:
		return nil, stalledDiscoveryError(
			agent, fmt.Sprintf("no result after %s", providerDiscoveryStallTimeout),
		)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func stalledDiscoveryError(agent parser.AgentType, why string) error {
	return fmt.Errorf(
		"%s discovery is blocked (%s); a source root is probably on an "+
			"unresponsive volume. Skipping it this pass keeps its stored "+
			"sessions; set disabled_agents to stop scanning it",
		agent, why,
	)
}
