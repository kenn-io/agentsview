package sync

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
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
	agent parser.AgentType
	// roots are the source roots the call lists. pending only counts the call
	// while one of them is still configured.
	roots []string
	// pre is the container-state snapshot the call was configured with. A
	// finished result is only reusable by a pass that captured the same one.
	pre     map[string]parser.SQLiteContainerState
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
//   - at most one call per agent and root set is ever in flight, so a volume
//     that never answers costs one goroutine, not one per pass. A pass over
//     different roots (a scoped sync, a reconfigured source) never inherits
//     another root set's result or its stall;
//   - while it runs, the agent's other source reads (retry logs, native
//     titles) are skipped, so they cannot block on the same root.
//
// The zero value is ready to use.
type discoveryGuard struct {
	mu       stdsync.Mutex
	ctx      context.Context
	cancel   context.CancelFunc
	inflight map[string]*discoveryAttempt
}

// init must be called with mu held.
func (g *discoveryGuard) init() {
	if g.inflight == nil {
		g.ctx, g.cancel = context.WithCancel(context.Background())
		g.inflight = make(map[string]*discoveryAttempt)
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

// pending reports whether an earlier Discover for agent is still running
// against one of the configured roots. A call stuck on a root that has since
// been removed from the configuration does not count: its volume is no longer
// read, so the replacement roots' other reads must not be suppressed.
func (g *discoveryGuard) pending(agent parser.AgentType, configured []string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, a := range g.inflight {
		if a.agent != agent || !slices.ContainsFunc(a.roots, func(r string) bool {
			return slices.Contains(configured, r)
		}) {
			continue
		}
		select {
		case <-a.done:
		default:
			return true
		}
	}
	return false
}

// discover returns provider.Discover's result, waiting at most
// providerDiscoveryStallTimeout. roots and sourceMachines name what the
// provider was built from; pre is the container-state snapshot of those roots
// the pass captured. When an earlier call with the same identity finished since the
// last pass and saw the same snapshot, its result is returned instead of
// starting a new one. A finished result from a different snapshot is dropped:
// it could mark a database verified that changed after it was listed.
func (g *discoveryGuard) discover(
	ctx context.Context,
	provider parser.Provider,
	agent parser.AgentType,
	roots []string,
	sourceMachines string,
	pre map[string]parser.SQLiteContainerState,
) ([]parser.SourceRef, error) {
	key := string(agent) + "\x00" + strings.Join(roots, "\x00") +
		"\x01" + sourceMachines
	g.mu.Lock()
	g.init()
	a := g.inflight[key]
	if a != nil {
		select {
		case <-a.done:
			delete(g.inflight, key)
			if maps.Equal(a.pre, pre) {
				g.mu.Unlock()
				return a.sources, a.err
			}
		default:
			g.mu.Unlock()
			return nil, stalledDiscoveryError(agent, "an earlier pass is still waiting on it")
		}
	}
	a = &discoveryAttempt{
		agent: agent,
		roots: slices.Clone(roots),
		pre:   maps.Clone(pre),
		done:  make(chan struct{}),
	}
	g.inflight[key] = a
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
		if g.inflight[key] == a {
			delete(g.inflight, key)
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
