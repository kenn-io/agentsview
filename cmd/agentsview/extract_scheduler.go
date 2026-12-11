// ABOUTME: after-sync recall-extraction scheduler — debounces sync signals
// ABOUTME: into incremental passes and runs periodic full top-up passes.
package main

import (
	"context"
	"log"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/recall/extract"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/sync"
)

// extractDebounceInterval is the quiet period the scheduler waits, after the
// last sync-completion signal, before running an extraction pass. Sessions
// only become eligible once the configured quiet period has elapsed since
// they ended, so this debounce merely batches scan work — it does not gate
// eligibility.
const extractDebounceInterval = 30 * time.Second

const batteryRecheckInterval = time.Minute

// extractScanPage is how many sessions the secret scan before each pass
// visits, so extraction starts on a large archive without waiting for the
// whole archive to be scanned.
const extractScanPage = 200

// extractPassManager is the subset of *extract.Manager the scheduler needs,
// letting tests substitute a fake that records TryPass calls.
type extractPassManager interface {
	TryPass(ctx context.Context, opts extract.PassOptions) (bool, extract.PassResult, error)
}

// extractScheduler mirrors the embed scheduler's shape for extraction:
// bursts of Notify calls collapse into one incremental pass after the
// debounce elapses, and a backstop ticker periodically runs a full pass
// that revisits done sessions so grown transcripts are topped up.
type extractScheduler struct {
	mgr      extractPassManager
	debounce time.Duration
	backstop time.Duration
	catchup  time.Duration
	// idle is the daemon's idle tracker; every pass runs under a work
	// lease so a detached daemon cannot idle out — cancelling the shared
	// context — under a long model-backed pass. Nil in foreground mode.
	idle *server.IdleTracker
	// onPassFinished is called after every pass that started, even when it
	// returns an error. Extraction commits per session, so a later failure can
	// still leave downstream recall embeddings stale. Dropped passes do not
	// call it because they cannot have changed the corpus.
	onPassFinished func()
	onBattery      func() bool
	onBatteryMgr   extractPassManager
	// beforePass prepares sessions for extraction ahead of each pass of mgr,
	// reporting more when sessions are left for a later pass. Battery passes
	// skip it.
	beforePass func(context.Context) (more bool, err error)

	dirty chan struct{}
	stop  chan struct{}
	done  chan struct{}
}

// newExtractScheduler builds a scheduler over mgr. backstop <= 0 disables
// the periodic full pass; catchup then supplies the interval for periodic
// *incremental* passes instead. Without one, a session that ends and sees no
// further sync activity would never be scanned again once its quiet period
// elapses — sync-driven debounce passes fire long before it becomes
// eligible. catchup is ignored while the backstop is enabled, whose full
// passes are a superset.
func newExtractScheduler(
	mgr extractPassManager, debounce, backstop, catchup time.Duration,
	idle *server.IdleTracker,
) *extractScheduler {
	return &extractScheduler{
		mgr:      mgr,
		debounce: debounce,
		backstop: backstop,
		catchup:  catchup,
		idle:     idle,
		dirty:    make(chan struct{}, 1),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// Notify signals that sessions may have changed. It never blocks: dirty has
// capacity 1, so a burst of calls while Run is busy (or not yet started)
// coalesces into a single pending signal.
func (s *extractScheduler) Notify() {
	select {
	case s.dirty <- struct{}{}:
	default:
	}
}

// Stop signals Run to exit and blocks until it has, so a caller that closes
// the database right after Stop can never race a pass still in flight.
func (s *extractScheduler) Stop() {
	close(s.stop)
	<-s.done
}

// Run debounces Notify signals into incremental TryPass calls and,
// independently, runs a full pass on every backstop tick. It returns when
// ctx is done or Stop is called.
func (s *extractScheduler) Run(ctx context.Context) {
	defer close(s.done)

	// The timer starts armed: every daemon lifetime begins with one pass,
	// Notify or not. Work deferred past the previous daemon's exit — a
	// session whose quiet period elapsed with no daemon running, retraction
	// for a session trashed in between — is otherwise only picked up if
	// sync activity or a backstop tick happens to arrive before the idle
	// timeout ends this lifetime too.
	debounceTimer := time.NewTimer(s.debounce)
	defer debounceTimer.Stop()

	// The pending startup pass holds a work lease of its own: a daemon
	// whose idle timeout is shorter than the debounce would otherwise
	// reap itself before the lifetime's first pass, every lifetime, and
	// extraction would never run. Released once any pass has started (the
	// startup carry is delivered) or Run exits.
	startupDone := func() {}
	if release, ok := s.idle.BeginWork(); ok {
		released := false
		// Run is the only caller, so a plain bool guard suffices.
		startupDone = func() {
			if !released {
				released = true
				release()
			}
		}
	}
	defer startupDone()

	var tickC <-chan time.Time
	tickFull := s.backstop > 0
	tickInterval := s.backstop
	if !tickFull {
		tickInterval = s.catchup
	}
	if tickInterval > 0 {
		ticker := time.NewTicker(tickInterval)
		defer ticker.Stop()
		tickC = ticker.C
	}

	// pendingFull remembers a backstop tick whose pass was dropped because
	// another pass was already running (typically a manual `recall extract
	// run`): without it, the digest top-up that tick carried would be
	// silently deferred until the next backstop tick instead of running on
	// the next debounced pass. It starts set so the startup pass doubles as
	// the lifetime's full pass: a detached daemon idles out before the
	// backstop interval, so completed sessions whose transcripts grew
	// between daemon lifetimes would otherwise wait for a lifetime that
	// happens to survive a full backstop tick. The revisit is bounded — it
	// only reloads done sessions written to since their coverage stamp.
	// Single-goroutine state, no locking needed.
	pendingFull, recheck := true, false

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case <-s.dirty:
			recheck = false
			resetTimer(debounceTimer, s.debounce)
		case <-debounceTimer.C:
			onBattery, mgr := s.passManager()
			if recheck && onBattery {
				break // Only waiting for AC; nothing new is owed.
			}
			started, ok, err := s.tryPassWithLease(ctx, mgr,
				extract.PassOptions{Full: pendingFull})
			if !ok {
				// Draining: the daemon is shutting down, so no new pass
				// may start. Leave the loop parked on ctx/stop.
				continue
			}
			if err != nil {
				log.Printf("extract scheduler: pass failed: %v", err)
			}
			if !started {
				// A pass was already running elsewhere; re-arm rather
				// than drop this one. pendingFull, if set, stays set so
				// the retry still carries it.
				resetTimer(debounceTimer, s.debounce)
				continue
			}
			startupDone()
			// Only clear a carried full pass once it both started and
			// succeeded. A battery pass arms an AC recheck, the timer's
			// only job until Notify or a started AC pass clears it.
			if recheck = onBattery; !onBattery && err == nil {
				pendingFull = false
			}
		case <-tickC:
			// A catchup tick also picks up a carried full pass: with the
			// backstop disabled, a failed startup full pass would otherwise
			// stay carried forever — the debounce only re-arms on sync
			// activity, and catchup ticks alone never revisit done sessions.
			full := tickFull || pendingFull
			onBattery, mgr := s.passManager()
			started, ok, err := s.tryPassWithLease(ctx, mgr,
				extract.PassOptions{Full: full})
			if !ok {
				continue
			}
			if err != nil {
				log.Printf("extract scheduler: periodic pass failed: %v", err)
			}
			if started {
				startupDone()
				recheck = onBattery || recheck && !debounceTimer.Stop()
			}
			if full {
				// A dropped incremental catchup tick needs no carry: the
				// next tick or debounced pass covers the same ground. A full
				// pass stays carried until one both starts and succeeds.
				pendingFull = onBattery || !started || err != nil
			}
		}
		if recheck {
			resetTimer(debounceTimer, batteryRecheckInterval)
		}
	}
}

// passManager returns the battery reconciler while on battery power, and the
// real manager otherwise.
func (s *extractScheduler) passManager() (bool, extractPassManager) {
	if s.onBattery != nil && s.onBattery() {
		return true, s.onBatteryMgr
	}
	return false, s.mgr
}

// tryPassWithLease runs one TryPass under an idle-tracker work lease, so a
// detached daemon never reaps itself — cancelling the shared context — while
// a model-backed pass is in flight. ok is false when the daemon is already
// draining, in which case no pass was attempted: work started after the
// idle decision would race the shutdown it triggered.
func (s *extractScheduler) tryPassWithLease(
	ctx context.Context, mgr extractPassManager, opts extract.PassOptions,
) (started, ok bool, err error) {
	release, ok := s.idle.BeginWork()
	if !ok {
		return false, false, nil
	}
	defer release()
	more := false
	if s.beforePass != nil && mgr == s.mgr {
		// A failed scan leaves its sessions ineligible, so the pass can
		// still extract the ones already cleared.
		var scanErr error
		if more, scanErr = s.beforePass(ctx); scanErr != nil {
			log.Printf("extract scheduler: preparing pass: %v", scanErr)
		}
	}
	started, _, err = mgr.TryPass(ctx, opts)
	if more {
		// The next debounced pass scans the next page.
		s.Notify()
	}
	if started && s.onPassFinished != nil {
		s.onPassFinished()
	}
	return started, true, err
}

// enableExtractScan has sched scan Recall's sessions for secrets before each
// pass, only while Recall is on: the cleanup passes that run with Recall off
// scan nothing. Without a sync engine it scans through an ephemeral one,
// which the returned function closes.
func enableExtractScan(
	ctx context.Context, sched *extractScheduler, cfg config.Config,
	database *db.DB, engine *sync.Engine,
) (closeEngine func()) {
	if sched == nil || !cfg.Recall.Extract.Enabled {
		return nil
	}
	quiet, err := time.ParseDuration(cfg.Recall.Extract.QuietPeriod)
	if err != nil {
		fatal("setting up recall extraction: parsing quiet_period: %v", err)
	}
	if engine == nil {
		engine = sync.NewEngine(ctx, database, sync.EngineConfig{
			Ephemeral: true, ArchiveContent: cfg.ArchiveContent,
		})
		closeEngine = engine.Close
	}
	sched.beforePass = fullSecretScan(engine, cfg.Recall.Extract, quiet)
	return closeEngine
}

// fullSecretScan runs the full secret scan on up to extractScanPage sessions
// in Recall's projects that ended before the quiet period and lack a current
// scan, and reports more when the page filled. Extraction accepts no others,
// and sync runs only the definite rules. Skipping sessions still inside the
// quiet period keeps a growing session from being rescanned on every pass.
// Automated sessions are skipped because extraction rejects them.
//
// A session never scanned, stamped by the inline definite scan, or holding no
// findings is scanned whatever its stamp, so an upgrade rescans older sessions
// without a terminal backfill. Stamps are unordered hashes, so a session with
// findings under any other stamp may carry ones from rules newer than this
// binary; it keeps them and stays out of extraction.
//
// Each call resumes after the last session the previous one attempted, so a
// page of sessions that fail to scan cannot hold back the ones behind it. A
// failed session stays unscanned; the scan returns to the start once it
// reaches the end, and tries it again then. A failed or canceled scan leaves
// the position where it was.
func fullSecretScan(
	engine *sync.Engine, cfg config.RecallExtractConfig, quiet time.Duration,
) func(context.Context) (bool, error) {
	var after, afterKey string
	return func(ctx context.Context) (bool, error) {
		sum, err := engine.ScanSecrets(ctx, sync.SecretScanInput{
			Backfill:         true,
			EndedBefore:      time.Now().Add(-quiet),
			Projects:         cfg.Projects,
			ExcludeProjects:  cfg.ExcludeProjects,
			ExcludeAutomated: true,
			Limit:            extractScanPage,
			AfterID:          after,
			AfterSortKey:     afterKey,
			// Findings stamped by rules this binary can't order against its
			// own may be newer; leave those sessions as they are.
			ReplaceableVersions: []string{secrets.DefiniteRulesVersion()},
		}, nil)
		if err != nil {
			return false, err
		}
		if sum.Visited < extractScanPage {
			after, afterKey = "", ""
			return false, nil
		}
		after, afterKey = sum.LastID, sum.LastSortKey
		return true, nil
	}
}

// extractTeeEmitter fans a sync completion out to the wrapped emitter and
// the extraction scheduler. Notify never blocks, so this cannot slow the
// sync pipeline.
type extractTeeEmitter struct {
	primary   sync.Emitter
	scheduler *extractScheduler
}

func (t extractTeeEmitter) Emit(scope string) {
	t.primary.Emit(scope)
	t.scheduler.Notify()
}
