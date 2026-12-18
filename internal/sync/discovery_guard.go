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
	scope []string
	done  chan struct{}
	discoveryResult
}

type discoveryResult struct {
	pre        map[string]parser.SQLiteContainerState
	provider   parser.Provider
	sources    []parser.SourceRef
	forceParse map[string]struct{}
	err        error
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

type discoveryPlan struct {
	scope   []string
	capture func() map[string]parser.SQLiteContainerState
	prepare func(map[string]parser.SQLiteContainerState) error
	list    func(context.Context, *discoveryResult)
}

// discover gives all source I/O one deadline. Only the sync owner may
// prepare archive verification, between capture and listing. A late capture
// alone is never a listing; a late listing needs a matching fresh snapshot.
func (g *discoveryGuard) discover(
	ctx context.Context,
	agent parser.AgentType,
	roots []string,
	sourceMachines string,
	plan discoveryPlan,
) (discoveryResult, error) {
	key := string(agent) + "\x00" + strings.Join(roots, "\x00") +
		"\x01" + sourceMachines
	g.mu.Lock()
	g.init()
	prior := g.inflight[key]
	if prior != nil {
		select {
		case <-prior.done:
		default:
			g.mu.Unlock()
			return discoveryResult{err: stalledDiscoveryError(agent, "an earlier pass is still waiting on it")}, nil
		}
	}
	a := &discoveryAttempt{
		agent: agent,
		roots: slices.Clone(roots),
		scope: slices.Clone(plan.scope),
		done:  make(chan struct{}),
	}
	g.inflight[key] = a
	g.mu.Unlock()

	finish := func() {
		g.mu.Lock()
		if g.inflight[key] == a {
			delete(g.inflight, key)
		}
		g.mu.Unlock()
	}
	wait, cancel := context.WithTimeout(ctx, providerDiscoveryStallTimeout)
	defer cancel()
	interrupted := func() discoveryResult {
		if ctx.Err() != nil {
			return discoveryResult{err: ctx.Err()}
		}
		return discoveryResult{err: stalledDiscoveryError(agent, fmt.Sprintf("no result after %s", providerDiscoveryStallTimeout))}
	}
	if plan.capture != nil {
		captured := make(chan map[string]parser.SQLiteContainerState)
		go func() {
			states := plan.capture()
			select {
			case captured <- states:
			case <-wait.Done():
				close(a.done)
			}
		}()
		select {
		case a.pre = <-captured:
			if err := plan.prepare(a.pre); err != nil {
				close(a.done)
				finish()
				return discoveryResult{}, err
			}
		case <-wait.Done():
			return interrupted(), nil
		}
	}
	if prior != nil && prior.provider != nil && slices.Equal(prior.scope, a.scope) && maps.Equal(prior.pre, a.pre) {
		close(a.done)
		finish()
		return prior.discoveryResult, nil
	}
	go func() {
		plan.list(g.ctx, &a.discoveryResult)
		close(a.done)
	}()
	select {
	case <-a.done:
		finish()
		return a.discoveryResult, nil
	case <-wait.Done():
		return interrupted(), nil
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
