package sync

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	stdsync "sync"
	"time"

	"go.kenn.io/agentsview/internal/parser"
)

// providerDiscoveryStallTimeout is how long one sync pass waits for
// provider discovery before it records a discovery failure for that
// agent and moves on. It is a variable so tests can shorten it.
var providerDiscoveryStallTimeout = 5 * time.Minute

var errDiscoveryStall = errors.New("discovery stall timeout")

// discoveryAttempt is one Discover call that outlived a sync pass, or is
// running for the current one.
type discoveryAttempt struct {
	agent parser.AgentType
	// roots are the source roots the call lists. pending only counts the call
	// while one of them is still configured.
	roots          []string
	scope          []string
	sourceMachines string
	done           chan struct{}
	discoveryResult
}

type discoveryResult struct {
	s3ListingErrors []string
	late            bool
	duration        time.Duration
	pre             map[string]parser.SQLiteContainerState
	provider        parser.Provider
	sources         []parser.SourceRef
	forceParse      map[string]struct{}
	err             error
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

type discoveryRequest struct {
	agent          parser.AgentType
	roots          []string
	sourceMachines string
	plan           discoveryPlan
}

type discoveryPreparation struct {
	prepare func(map[string]parser.SQLiteContainerState) error
	states  map[string]parser.SQLiteContainerState
	reply   chan error
}

func (g *discoveryGuard) discoverAll(ctx context.Context, reqs []discoveryRequest) ([]discoveryResult, error) {
	wait, cancel := context.WithTimeoutCause(ctx, providerDiscoveryStallTimeout, errDiscoveryStall)
	defer cancel()
	preparations := make(chan discoveryPreparation)
	type outcome struct {
		index  int
		result discoveryResult
		err    error
	}
	outcomes := make(chan outcome, len(reqs))
	for i, req := range reqs {
		go func() {
			plan := req.plan
			prepare := plan.prepare
			plan.prepare = func(states map[string]parser.SQLiteContainerState) error {
				reply := make(chan error, 1)
				select {
				case preparations <- discoveryPreparation{prepare, states, reply}:
				case <-wait.Done():
					return wait.Err()
				}
				select {
				case err := <-reply:
					return err
				case <-wait.Done():
					return wait.Err()
				}
			}
			started := time.Now()
			result, err := g.discover(wait, req.agent, req.roots, req.sourceMachines, plan)
			result.duration = time.Since(started)
			outcomes <- outcome{i, result, err}
		}()
	}
	results := make([]discoveryResult, len(reqs))
	for range reqs {
		for {
			select {
			case p := <-preparations:
				err := p.prepare(p.states)
				p.reply <- err
				if err != nil {
					return nil, err
				}
			case o := <-outcomes:
				if o.err != nil && ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if o.err != nil && ctx.Err() == nil && wait.Err() == nil {
					return nil, o.err
				}
				if wait.Err() != nil && ctx.Err() == nil && (o.err != nil || errors.Is(o.result.err, context.DeadlineExceeded)) {
					o.result = discoveryResult{duration: o.result.duration, err: stalledDiscoveryError(reqs[o.index].agent, fmt.Sprintf("no result after %s", providerDiscoveryStallTimeout))}
				}
				results[o.index] = o.result
				goto next
			}
		}
	next:
	}
	return results, nil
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
	key := string(agent) + "\x00" + strings.Join(roots, "\x00")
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
		agent:          agent,
		roots:          slices.Clone(roots),
		scope:          slices.Clone(plan.scope),
		sourceMachines: sourceMachines,
		done:           make(chan struct{}),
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
	interrupted := func() discoveryResult { return discoveryResult{err: ctx.Err()} }
	if plan.capture != nil {
		captured := make(chan map[string]parser.SQLiteContainerState)
		go func() {
			states := plan.capture()
			select {
			case captured <- states:
			case <-ctx.Done():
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
		case <-ctx.Done():
			return interrupted(), nil
		}
	}
	if prior != nil && prior.sourceMachines == sourceMachines && prior.err == nil && prior.provider != nil && slices.Equal(prior.scope, a.scope) && maps.Equal(prior.pre, a.pre) && (plan.capture == nil || prior.pre != nil) {
		close(a.done)
		finish()
		result := prior.discoveryResult
		result.late = plan.capture == nil
		return result, nil
	}
	listCtx, cancelList := context.WithCancel(g.ctx)
	go func() {
		defer cancelList()
		plan.list(listCtx, &a.discoveryResult)
		close(a.done)
	}()
	select {
	case <-a.done:
		finish()
		return a.discoveryResult, nil
	case <-ctx.Done():
		if !errors.Is(context.Cause(ctx), errDiscoveryStall) {
			cancelList()
		}
		return interrupted(), nil
	}
}

func stalledDiscoveryError(agent parser.AgentType, why string) error {
	return fmt.Errorf(
		"%s discovery is blocked (%s); a source root is probably on an "+
			"unresponsive volume or is very large. Skipping it this pass keeps its stored "+
			"sessions; the next pass will use a late result, or set disabled_agents to stop scanning it",
		agent, why,
	)
}
