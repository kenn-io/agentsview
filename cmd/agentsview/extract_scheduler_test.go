package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/recall/extract"
	"go.kenn.io/agentsview/internal/secrets"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
)

// fakePassManager records every TryPass call and returns scripted
// (started, err) results in order, repeating the last scripted result once
// the script is exhausted (default: started=true, err=nil).
type fakePassManager struct {
	mu      sync.Mutex
	calls   []extract.PassOptions
	results []fakeTryPassResult
}

type fakeTryPassResult struct {
	started bool
	result  extract.PassResult
	err     error
}

func (f *fakePassManager) TryPass(
	_ context.Context, opts extract.PassOptions,
) (bool, extract.PassResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, opts)
	idx := len(f.calls) - 1
	if idx < len(f.results) {
		r := f.results[idx]
		return r.started, r.result, r.err
	}
	if len(f.results) > 0 {
		r := f.results[len(f.results)-1]
		return r.started, r.result, r.err
	}
	return true, extract.PassResult{}, nil
}

func (f *fakePassManager) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakePassManager) callsSnapshot() []extract.PassOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]extract.PassOptions(nil), f.calls...)
}

func TestExtractSchedulerBurstOfNotifyProducesExactlyOnePass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mgr := &fakePassManager{}
		s := newExtractScheduler(mgr, 20*time.Millisecond, 0, 0, nil)
		go s.Run(t.Context())
		defer s.Stop()

		for range 5 {
			s.Notify()
		}
		synctest.Sleep(50 * time.Millisecond)
		require.Equal(t, 1, mgr.callCount(), "debounced pass never ran")
		calls := mgr.callsSnapshot()
		assert.True(t, calls[0].Full,
			"the lifetime's first pass carries the startup full top-up")

		s.Notify()
		synctest.Sleep(50 * time.Millisecond)
		calls = mgr.callsSnapshot()
		require.Equal(t, 2, mgr.callCount(), "second debounced pass never ran")
		assert.False(t, calls[1].Full,
			"event-driven passes after the startup pass are incremental")
	})
}

func TestExtractSchedulerNotifiesDownstreamAfterEveryStartedPass(t *testing.T) {
	mgr := &fakePassManager{results: []fakeTryPassResult{
		{started: false},
		{
			started: true,
			result:  extract.PassResult{Sessions: 1, Entries: 2},
			err:     errors.New("later extraction failed"),
		},
		{started: true},
	}}
	s := newExtractScheduler(mgr, time.Hour, 0, 0, nil)
	var notified int
	s.onPassFinished = func() { notified++ }

	started, ok, err := s.tryPassWithLease(t.Context(), mgr, extract.PassOptions{})
	assert.False(t, started)
	assert.True(t, ok)
	require.NoError(t, err)
	assert.Zero(t, notified)

	started, ok, err = s.tryPassWithLease(t.Context(), mgr, extract.PassOptions{})
	assert.True(t, started)
	assert.True(t, ok)
	require.EqualError(t, err, "later extraction failed")
	assert.Equal(t, 1, notified,
		"partial commits must refresh downstream indexes despite a later error")

	started, ok, err = s.tryPassWithLease(t.Context(), mgr, extract.PassOptions{})
	assert.True(t, started)
	assert.True(t, ok)
	require.NoError(t, err)
	assert.Equal(t, 2, notified)
}

func TestExtractSchedulerBackstopTickRunsFullPass(t *testing.T) {
	mgr := &fakePassManager{}
	s := newExtractScheduler(mgr, time.Hour, 20*time.Millisecond, 0, nil)
	ctx := t.Context()
	go s.Run(ctx)
	defer s.Stop()

	waitForSchedulerCondition(t, func() bool { return mgr.callCount() >= 1 },
		"backstop pass never ran")
	calls := mgr.callsSnapshot()
	assert.True(t, calls[0].Full,
		"backstop passes revisit done sessions for digest top-up")
}

func TestExtractSchedulerDroppedBackstopRetriesOnDebouncedPass(t *testing.T) {
	mgr := &fakePassManager{results: []fakeTryPassResult{
		{started: true},  // startup pass clears the initial full carry
		{started: false}, // backstop tick collides with a running pass
		{started: true},
	}}
	s := newExtractScheduler(mgr, 20*time.Millisecond, 30*time.Millisecond, 0, nil)
	ctx := t.Context()
	go s.Run(ctx)
	defer s.Stop()

	waitForSchedulerCondition(t, func() bool { return mgr.callCount() >= 2 },
		"backstop tick never fired")
	s.Notify()
	waitForSchedulerCondition(t, func() bool { return mgr.callCount() >= 3 },
		"debounced pass never ran")
	calls := mgr.callsSnapshot()
	require.GreaterOrEqual(t, len(calls), 3)
	assert.True(t, calls[2].Full,
		"a dropped backstop must carry into the next debounced pass")
}

func TestExtractSchedulerStopTerminatesRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mgr := &fakePassManager{}
		s := newExtractScheduler(mgr, time.Hour, 0, 0, nil)
		go s.Run(t.Context())
		done := make(chan struct{})
		go func() {
			s.Stop()
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
		default:
			require.FailNow(t, "Stop did not terminate Run")
		}
	})
}

func TestExtractSchedulerNotifyNeverBlocksWithoutAReader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newExtractScheduler(&fakePassManager{}, time.Hour, 0, 0, nil)
		done := make(chan struct{})
		go func() {
			for range 100 {
				s.Notify()
			}
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
		default:
			require.FailNow(t, "Notify blocked without a running scheduler")
		}
	})
}

func TestExtractTeeEmitterNotifiesScheduler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mgr := &fakePassManager{}
		s := newExtractScheduler(mgr, 10*time.Millisecond, 0, 0, nil)
		primary := &recordingEmitter{}
		tee := extractTeeEmitter{primary: primary, scheduler: s}

		go s.Run(t.Context())
		defer s.Stop()

		tee.Emit("sessions")
		assert.Equal(t, 1, primary.count(),
			"primary emitter must still receive the event")
		synctest.Sleep(10 * time.Millisecond)
		require.Equal(t, 1, mgr.callCount(), "emit must schedule a pass")
	})
}

func TestExtractSchedulerCatchupTicksWhenBackstopDisabled(t *testing.T) {
	// With the backstop disabled, sync-driven passes alone would strand a
	// session that ends and then sees no further sync activity: it only
	// becomes eligible after the quiet period, long after the last debounce
	// fired. The catchup ticker keeps scanning incrementally.
	mgr := &fakePassManager{}
	s := newExtractScheduler(mgr, time.Hour, 0, 20*time.Millisecond, nil)
	ctx := t.Context()
	go s.Run(ctx)
	defer s.Stop()

	waitForSchedulerCondition(t, func() bool { return mgr.callCount() >= 2 },
		"catchup passes never ran")
	calls := mgr.callsSnapshot()
	assert.True(t, calls[0].Full,
		"the first catchup tick consumes the startup full carry")
	for _, call := range calls[1:] {
		assert.False(t, call.Full,
			"catchup passes after the startup carry are incremental")
	}
}

func TestExtractSchedulerBackstopSupersedesCatchup(t *testing.T) {
	mgr := &fakePassManager{}
	s := newExtractScheduler(mgr, time.Hour, 20*time.Millisecond, time.Millisecond, nil)
	ctx := t.Context()
	go s.Run(ctx)
	defer s.Stop()

	waitForSchedulerCondition(t, func() bool { return mgr.callCount() >= 2 },
		"backstop passes never ran")
	for _, call := range mgr.callsSnapshot() {
		assert.True(t, call.Full,
			"an enabled backstop replaces catchup ticks with full passes")
	}
}

// blockingPassManager completes the startup pass, then signals and blocks
// later passes until releaseOnce is called.
type blockingPassManager struct {
	passes      int
	startedOnce sync.Once
	releasedFn  sync.Once
	started     chan struct{}
	release     chan struct{}
}

func (b *blockingPassManager) TryPass(
	_ context.Context, _ extract.PassOptions,
) (bool, extract.PassResult, error) {
	b.passes++
	if b.passes == 1 {
		return true, extract.PassResult{}, nil
	}
	b.startedOnce.Do(func() { close(b.started) })
	<-b.release
	return true, extract.PassResult{}, nil
}

func (b *blockingPassManager) releaseOnce() {
	b.releasedFn.Do(func() { close(b.release) })
}

// TestExtractSchedulerPassHoldsIdleWorkLease pins that a scheduled pass
// counts as daemon work: a detached daemon's idle reaper firing mid-pass
// cancels the shared context under a long model-backed extraction, so large
// backlogs could never complete.
func TestExtractSchedulerPassHoldsIdleWorkLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mgr := &blockingPassManager{
			started: make(chan struct{}),
			release: make(chan struct{}),
		}
		idled := make(chan struct{})
		tracker := server.NewIdleTracker(50*time.Millisecond, func() { close(idled) })
		s := newExtractScheduler(mgr, 5*time.Millisecond, 0, 0, tracker)
		finished := make(chan struct{}, 2)
		s.onPassFinished = func() { finished <- struct{}{} }
		ctx := t.Context()
		go tracker.Run(ctx)
		go s.Run(ctx)
		defer s.Stop()
		// Registered after s.Stop so it runs first: Stop waits for Run, and Run
		// waits inside the blocked TryPass, so a failure exiting before the
		// explicit release would deadlock the test.
		defer mgr.releaseOnce()

		<-finished
		synctest.Wait() // Let Run release its startup lease before the next notification.
		s.Notify()
		<-mgr.started
		select {
		case <-idled:
			require.FailNow(t, "daemon idled out while an extraction pass was in flight")
		case <-time.After(200 * time.Millisecond):
		}
		mgr.releaseOnce()
		select {
		case <-idled:
		case <-time.After(2 * time.Second):
			require.FailNow(t, "daemon never idled once the pass completed")
		}
	})
}

// TestExtractSchedulerStartsNoPassAfterDraining pins the other half of the
// lease contract: once the idle reaper has begun draining, a queued Notify
// must not start a fresh pass under a daemon that is shutting down.
func TestExtractSchedulerStartsNoPassAfterDraining(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mgr := &fakePassManager{}
		idled := make(chan struct{})
		tracker := server.NewIdleTracker(time.Millisecond, func() { close(idled) })
		s := newExtractScheduler(mgr, 10*time.Millisecond, 0, 0, tracker)
		go tracker.Run(t.Context())
		synctest.Sleep(time.Millisecond)
		select {
		case <-idled:
		default:
			require.FailNow(t, "tracker never went idle")
		}
		go s.Run(t.Context())
		defer s.Stop()

		s.Notify()
		synctest.Sleep(100 * time.Millisecond)
		assert.Equal(t, 0, mgr.callCount(),
			"a draining daemon must not start new extraction passes")
	})
}

// TestExtractSchedulerStartupPassSurvivesShortIdleTimeout pins that the
// startup debounce holds a work lease: a daemon whose idle timeout is
// shorter than the debounce would otherwise reap itself before the
// lifetime's first pass, every lifetime, and extraction would never run.
func TestExtractSchedulerStartupPassSurvivesShortIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mgr := &fakePassManager{}
		idled := make(chan struct{})
		tracker := server.NewIdleTracker(20*time.Millisecond, func() { close(idled) })
		s := newExtractScheduler(mgr, 100*time.Millisecond, 0, 0, tracker)
		ctx := t.Context()
		go tracker.Run(ctx)
		go s.Run(ctx)
		defer s.Stop()

		waitForSchedulerCondition(t, func() bool { return mgr.callCount() >= 1 },
			"startup pass never ran: the daemon idled out before the "+
				"startup debounce elapsed")
		select {
		case <-idled:
		case <-time.After(2 * time.Second):
			require.FailNow(t, "daemon never idled once the startup pass completed")
		}
	})
}

// TestExtractSchedulerCatchupCarriesFailedStartupFullPass pins that a failed
// startup full pass stays carried when the backstop is disabled: catchup
// ticks otherwise run incremental passes forever, and without another sync
// notification the debounce never re-fires, so completed sessions whose
// transcripts changed between daemon lifetimes would never be revisited.
func TestExtractSchedulerCatchupCarriesFailedStartupFullPass(t *testing.T) {
	mgr := &fakePassManager{results: []fakeTryPassResult{
		{started: true, err: errors.New("model endpoint down")},
		{started: true},
	}}
	s := newExtractScheduler(mgr, 5*time.Millisecond, 0, 40*time.Millisecond, nil)
	go s.Run(t.Context())
	defer s.Stop()

	waitForSchedulerCondition(t, func() bool { return mgr.callCount() >= 3 },
		"catchup ticks never ran")
	calls := mgr.callsSnapshot()
	require.True(t, calls[0].Full, "the startup pass carries the full top-up")
	assert.True(t, calls[1].Full,
		"a failed startup full pass must carry into the next catchup tick")
	assert.False(t, calls[2].Full,
		"the carry clears once a full pass starts and succeeds")
}

// TestExtractSchedulerRunsStartupPass pins that every daemon lifetime
// begins with one pass, Notify or not: deferred work — a session whose
// quiet period elapsed after the previous daemon exited, retraction for a
// session trashed while no daemon ran — is otherwise only picked up if
// sync activity or a backstop tick happens to arrive before the idle
// timeout ends this lifetime too.
func TestExtractSchedulerRunsStartupPass(t *testing.T) {
	mgr := &fakePassManager{}
	s := newExtractScheduler(mgr, 20*time.Millisecond, 0, 0, nil)
	go s.Run(t.Context())
	defer s.Stop()

	waitForSchedulerCondition(t, func() bool { return mgr.callCount() >= 1 },
		"startup pass never ran without a Notify")
	calls := mgr.callsSnapshot()
	assert.True(t, calls[0].Full,
		"the startup pass must be full: a detached daemon idles out "+
			"before the backstop interval, so a completed session whose "+
			"transcript grew between daemon lifetimes is only revisited "+
			"here")
}

func TestExtractSchedulerReconcilesOnBatteryAndCarriesFullPass(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		battery, resume, notify    bool
		backstop, catchup, after   time.Duration
		wantPasses, wantReconciles []extract.PassOptions
		wantNotifications          int32
	}{
		{name: "resume without sync", battery: true, resume: true, backstop: time.Hour, after: 81 * time.Second, wantPasses: []extract.PassOptions{{Full: true}}, wantReconciles: []extract.PassOptions{{Full: true}}, wantNotifications: 2},
		{name: "periodic pass consumes recheck", battery: true, resume: true, backstop: 2 * time.Minute, after: 81 * time.Second, wantPasses: []extract.PassOptions{{Full: true}}, wantReconciles: []extract.PassOptions{{Full: true}}, wantNotifications: 2},
		{name: "notify and tick on battery", battery: true, notify: true, catchup: 5 * time.Minute, after: 201 * time.Second, wantReconciles: []extract.PassOptions{{Full: true}, {Full: true}, {Full: true}}, wantNotifications: 3},
		{name: "periodic pass preserves sync debounce", notify: true, backstop: 2 * time.Minute, after: 31 * time.Second, wantPasses: []extract.PassOptions{{Full: true}, {Full: true}, {}}, wantNotifications: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mgr, reconciler := &fakePassManager{}, &fakePassManager{}
				var battery atomic.Bool
				battery.Store(tc.battery)
				s := newExtractScheduler(mgr, 30*time.Second, tc.backstop, tc.catchup, nil)
				s.onBattery, s.onBatteryMgr = battery.Load, reconciler
				var notified atomic.Int32
				s.onPassFinished = func() { notified.Add(1) }
				go s.Run(t.Context())
				defer s.Stop()
				synctest.Sleep(100 * time.Second)
				synctest.Wait()
				if tc.battery {
					require.Zero(t, mgr.callCount())
					require.Equal(t, []extract.PassOptions{{Full: true}}, reconciler.callsSnapshot())
				} else {
					require.Equal(t, []extract.PassOptions{{Full: true}}, mgr.callsSnapshot())
					require.Zero(t, reconciler.callCount())
				}
				require.EqualValues(t, 1, notified.Load())
				if tc.resume {
					battery.Store(false)
				}
				if tc.notify {
					for range 5 {
						s.Notify()
					}
					synctest.Wait()
				}
				synctest.Sleep(tc.after)
				synctest.Wait()
				assert.Equal(t, tc.wantPasses, mgr.callsSnapshot())
				assert.Equal(t, tc.wantReconciles, reconciler.callsSnapshot())
				assert.Equal(t, tc.wantNotifications, notified.Load())
			})
		})
	}
}

func TestExtractSchedulerBatteryShortBackstopReleasesStartupLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		idled := make(chan struct{})
		tracker := server.NewIdleTracker(time.Minute, func() { close(idled) })
		go tracker.Run(ctx)
		mgr, reconciler := &fakePassManager{}, &fakePassManager{}
		s := newExtractScheduler(mgr, 30*time.Second, 10*time.Second, 0, tracker)
		s.onBattery, s.onBatteryMgr = func() bool { return true }, reconciler
		go s.Run(ctx)
		defer s.Stop()
		synctest.Sleep(2 * time.Minute)
		synctest.Wait()
		require.Positive(t, reconciler.callCount())
		select {
		case <-idled:
		default:
			assert.Fail(t, "battery reconciliation kept the startup lease")
		}
	})
}

func TestExtractSchedulerPreparesOnlyModelPasses(t *testing.T) {
	mgr, reconciler := &fakePassManager{}, &fakePassManager{}
	s := newExtractScheduler(mgr, time.Hour, 0, 0, nil)
	var callsAtPrepare []int
	s.beforePass = func(context.Context) (bool, error) {
		callsAtPrepare = append(callsAtPrepare, mgr.callCount())
		return false, errors.New("scan failed")
	}

	_, _, err := s.tryPassWithLease(t.Context(), reconciler, extract.PassOptions{})
	require.NoError(t, err)
	assert.Empty(t, callsAtPrepare, "battery passes must not scan")

	started, _, err := s.tryPassWithLease(t.Context(), mgr, extract.PassOptions{})
	require.NoError(t, err)
	assert.True(t, started, "a failed scan must not block the pass")
	assert.Equal(t, []int{0}, callsAtPrepare, "scan runs before the pass")
}

func TestExtractSchedulerRearmsOnlyAfterAFullScanPage(t *testing.T) {
	for _, more := range []bool{true, false} {
		mgr := &fakePassManager{}
		s := newExtractScheduler(mgr, time.Hour, 0, 0, nil)
		s.beforePass = func(context.Context) (bool, error) { return more, nil }
		_, _, err := s.tryPassWithLease(t.Context(), mgr, extract.PassOptions{})
		require.NoError(t, err)
		assert.Equal(t, more, len(s.dirty) == 1, "more=%v", more)
	}
}

func TestFullSecretScanClearsSessionsAPageAtATime(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(ctx, database, agentsync.EngineConfig{Ephemeral: true})
	t.Cleanup(engine.Close)
	ended := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	for i := range extractScanPage + 50 {
		id := fmt.Sprintf("s%03d", i)
		require.NoError(t, database.UpsertSession(ctx, db.Session{
			ID: id, Project: "proj", Machine: "m", Agent: "claude",
			EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
		}))
		require.NoError(t, database.ReplaceSessionMessages(ctx, id, []db.Message{
			{SessionID: id, Ordinal: 0, Role: "user", Content: "refactor the parser"},
		}))
	}
	scan := fullSecretScan(engine, config.RecallExtractConfig{}, time.Hour)
	eligible := func() int {
		ids, err := database.ExtractCandidates(ctx, db.ExtractCandidateQuery{
			Fingerprint:  "test",
			QuietCutoff:  time.Now().Add(-time.Hour),
			ScanVersions: []string{secrets.RulesVersion()},
		})
		require.NoError(t, err)
		return len(ids)
	}

	more, err := scan(ctx)
	require.NoError(t, err)
	assert.True(t, more)
	assert.Equal(t, extractScanPage, eligible(), "extraction starts after one page")

	more, err = scan(ctx)
	require.NoError(t, err)
	assert.False(t, more)
	assert.Equal(t, extractScanPage+50, eligible())

	more, err = scan(ctx)
	require.NoError(t, err)
	assert.False(t, more, "an empty page asks for no further pass")
}

func TestFullSecretScanPagesPastSessionsThatFailToScan(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "test.db")
	database := dbtest.OpenTestDBAt(t, path)
	engine := agentsync.NewEngine(ctx, database, agentsync.EngineConfig{Ephemeral: true})
	t.Cleanup(engine.Close)
	ended := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	seed := func(id string) {
		require.NoError(t, database.UpsertSession(ctx, db.Session{
			ID: id, Project: "proj", Machine: "m", Agent: "claude",
			EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
		}))
		require.NoError(t, database.ReplaceSessionMessages(ctx, id, []db.Message{
			{SessionID: id, Ordinal: 0, Role: "user", Content: "refactor the parser"},
		}))
	}
	// The failing sessions sort first and fill a whole page.
	for i := range extractScanPage {
		seed(fmt.Sprintf("a-bad%03d", i))
	}
	for i := range 10 {
		seed(fmt.Sprintf("b-ok%03d", i))
	}
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { raw.Close() })
	_, err = raw.ExecContext(ctx, `CREATE TRIGGER fail_scan
		BEFORE UPDATE OF secrets_rules_version ON sessions
		WHEN NEW.id LIKE 'a-bad%'
		BEGIN SELECT RAISE(ABORT, 'scan write failed'); END`)
	require.NoError(t, err)

	scan := fullSecretScan(engine, config.RecallExtractConfig{}, time.Hour)
	scanned := func() int {
		var n int
		require.NoError(t, raw.QueryRowContext(ctx,
			"SELECT count(*) FROM sessions WHERE secrets_rules_version = ?",
			secrets.RulesVersion()).Scan(&n))
		return n
	}

	more, err := scan(ctx)
	require.NoError(t, err)
	assert.True(t, more, "a page of failures still leaves sessions behind it")
	assert.Zero(t, scanned())

	more, err = scan(ctx)
	require.NoError(t, err)
	assert.False(t, more)
	assert.Equal(t, 10, scanned(), "sessions behind the failing page get scanned")

	_, err = raw.ExecContext(ctx, "DROP TRIGGER fail_scan")
	require.NoError(t, err)
	more, err = scan(ctx)
	require.NoError(t, err)
	assert.True(t, more, "the scan restarts at the oldest session and retries failures")
	assert.Equal(t, 10+extractScanPage, scanned())
}

func TestFullSecretScanKeepsFindingsFromUnknownRulesVersion(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(ctx, database, agentsync.EngineConfig{Ephemeral: true})
	t.Cleanup(engine.Close)
	ended := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	for _, id := range []string{"newer", "fresh", "older"} {
		require.NoError(t, database.UpsertSession(ctx, db.Session{
			ID: id, Project: "proj", Machine: "m", Agent: "claude",
			EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
		}))
		require.NoError(t, database.ReplaceSessionMessages(ctx, id, []db.Message{
			{SessionID: id, Ordinal: 0, Role: "user", Content: "refactor the parser"},
		}))
	}
	// A newer binary scanned "newer" and found a secret these rules miss.
	require.NoError(t, database.ReplaceSessionSecretFindings(ctx, "newer",
		[]db.SecretFinding{{
			SessionID: "newer", RuleName: "future-rule", Confidence: "definite",
			LocationKind: "message", MatchEnd: 4, RedactedMatch: "xxxx",
			RulesVersion: "newer-rules",
		}}, 1, "newer-rules"))

	// An earlier binary scanned "older" and found nothing; no ordering is
	// needed to rescan it, since there is nothing to lose.
	require.NoError(t, database.ReplaceSessionSecretFindings(ctx, "older", nil, 0, "older-rules"))

	more, err := fullSecretScan(engine, config.RecallExtractConfig{}, time.Hour)(ctx)
	require.NoError(t, err)
	assert.False(t, more)

	kept, err := database.GetSession(ctx, "newer")
	require.NoError(t, err)
	require.NotNil(t, kept)
	assert.Equal(t, "newer-rules", kept.SecretsRulesVersion)
	assert.Equal(t, 1, kept.SecretLeakCount, "the newer finding survives")
	ids, err := database.ExtractCandidates(ctx, db.ExtractCandidateQuery{
		Fingerprint:  "test",
		QuietCutoff:  time.Now().Add(-time.Hour),
		ScanVersions: []string{secrets.RulesVersion()},
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"fresh", "older"}, ids,
		"a clean older stamp rescans; a session holding unknown findings never reaches the model")
}

// seedScanVersionSession adds a settled session and stamps it with a scan
// version, with one finding when withFinding is set.
func seedScanVersionSession(
	t *testing.T, database *db.DB, id, version string, withFinding bool,
) {
	t.Helper()
	ctx := t.Context()
	ended := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: id, Project: "proj", Machine: "m", Agent: "claude",
		EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
	}))
	require.NoError(t, database.ReplaceSessionMessages(ctx, id, []db.Message{
		{SessionID: id, Ordinal: 0, Role: "user", Content: "refactor the parser"},
	}))
	var findings []db.SecretFinding
	if withFinding {
		findings = []db.SecretFinding{{
			SessionID: id, RuleName: "old-rule", Confidence: "definite",
			LocationKind: "message", MatchEnd: 4, RedactedMatch: "xxxx",
			RulesVersion: version,
		}}
	}
	require.NoError(t, database.ReplaceSessionSecretFindings(
		ctx, id, findings, len(findings), version))
}

// A session stamped by a shipped earlier full scan and holding findings from
// it is rescanned, so a rule that since stopped matching clears it for Recall.
func TestFullSecretScanRescansKnownOlderFullScanWithFindings(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(ctx, database, agentsync.EngineConfig{Ephemeral: true})
	t.Cleanup(engine.Close)
	// RulesVersion() as the v6 binary stamped it.
	const v6Full = "5ed31683d8eea0bb1c18862fad98d9bc31b431ae6d63d1459da8e5cdd7df35f2"
	seedScanVersionSession(t, database, "old-full", v6Full, true)

	more, err := fullSecretScan(engine, config.RecallExtractConfig{}, time.Hour)(ctx)
	require.NoError(t, err)
	assert.False(t, more)

	got, err := database.GetSession(ctx, "old-full")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, secrets.RulesVersion(), got.SecretsRulesVersion,
		"a known older stamp is replaced by the current scan")
	assert.Zero(t, got.SecretLeakCount, "the stale finding is gone")
	ids, err := database.ExtractCandidates(ctx, db.ExtractCandidateQuery{
		Fingerprint:  "test",
		QuietCutoff:  time.Now().Add(-time.Hour),
		ScanVersions: []string{secrets.RulesVersion()},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"old-full"}, ids)
}

// A session with no findings stamped by an unknown version may come from a
// newer binary whose rules clear text these rules flag; an older scan leaves
// it as it is, with or without findings.
func TestFullSecretScanKeepsUnknownNewerVersionWithoutFindings(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(ctx, database, agentsync.EngineConfig{Ephemeral: true})
	t.Cleanup(engine.Close)
	// The text carries a secret these rules flag, which a newer clean scan
	// would have cleared.
	ended := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	for _, id := range []string{"newer-clean", "newer-found"} {
		require.NoError(t, database.UpsertSession(ctx, db.Session{
			ID: id, Project: "proj", Machine: "m", Agent: "claude",
			EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
		}))
		require.NoError(t, database.ReplaceSessionMessages(ctx, id, []db.Message{
			{SessionID: id, Ordinal: 0, Role: "user",
				Content: "my key AKIA7QHWN2DKR4FYPLJM here"},
		}))
	}
	require.NoError(t, database.ReplaceSessionSecretFindings(
		ctx, "newer-clean", nil, 0, "newer-rules"))
	require.NoError(t, database.ReplaceSessionSecretFindings(ctx, "newer-found",
		[]db.SecretFinding{{
			SessionID: "newer-found", RuleName: "future-rule", Confidence: "definite",
			LocationKind: "message", MatchEnd: 4, RedactedMatch: "xxxx",
			RulesVersion: "newer-rules",
		}}, 1, "newer-rules"))

	_, err := fullSecretScan(engine, config.RecallExtractConfig{}, time.Hour)(ctx)
	require.NoError(t, err)

	for _, id := range []string{"newer-clean", "newer-found"} {
		got, err := database.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "newer-rules", got.SecretsRulesVersion,
			"%s keeps its unknown newer stamp", id)
	}
	clean, err := database.GetSession(ctx, "newer-clean")
	require.NoError(t, err)
	assert.Zero(t, clean.SecretLeakCount, "the newer clean result is not overwritten")
}

func TestFullSecretScanContinuesWhenItsAnchorSessionIsDeleted(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(ctx, database, agentsync.EngineConfig{Ephemeral: true})
	t.Cleanup(engine.Close)
	ended := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	for i := range extractScanPage + 10 {
		id := fmt.Sprintf("s%03d", i)
		require.NoError(t, database.UpsertSession(ctx, db.Session{
			ID: id, Project: "proj", Machine: "m", Agent: "claude",
			EndedAt: &ended, MessageCount: 1, UserMessageCount: 1,
		}))
		require.NoError(t, database.ReplaceSessionMessages(ctx, id, []db.Message{
			{SessionID: id, Ordinal: 0, Role: "user", Content: "refactor the parser"},
		}))
	}
	scan := fullSecretScan(engine, config.RecallExtractConfig{}, time.Hour)
	more, err := scan(ctx)
	require.NoError(t, err)
	require.True(t, more)
	// The page's last session disappears before the next page.
	require.NoError(t, database.DeleteSession(ctx, fmt.Sprintf("s%03d", extractScanPage-1)))

	more, err = scan(ctx)
	require.NoError(t, err)
	assert.False(t, more)
	ids, err := database.ExtractCandidates(ctx, db.ExtractCandidateQuery{
		Fingerprint:  "test",
		QuietCutoff:  time.Now().Add(-time.Hour),
		ScanVersions: []string{secrets.RulesVersion()},
	})
	require.NoError(t, err)
	assert.Len(t, ids, extractScanPage+9, "the sessions behind the deleted anchor got scanned")
}

func TestFullSecretScanMakesOnlyCleanSettledSessionsEligible(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(ctx, database, agentsync.EngineConfig{Ephemeral: true})
	t.Cleanup(engine.Close)

	old := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	recent := time.Now().UTC().Format(time.RFC3339)
	for _, tc := range []struct{ id, project, endedAt, content string }{
		{"clean", "proj", old, "refactor the parser"},
		{"secret", "proj", old, "my key AKIA7QHWN2DKR4FYPLJM here"},
		{"recent", "proj", recent, "still working"},
		{"elsewhere", "other", old, "refactor the parser"},
		{"robot", "proj", old, "refactor the parser"},
	} {
		require.NoError(t, database.UpsertSession(ctx, db.Session{
			ID: tc.id, Project: tc.project, Machine: "m", Agent: "claude",
			EndedAt: &tc.endedAt, MessageCount: 1, UserMessageCount: 1,
		}))
		require.NoError(t, database.ReplaceSessionMessages(ctx, tc.id, []db.Message{
			{SessionID: tc.id, Ordinal: 0, Role: "user", Content: tc.content},
		}))
	}
	robotEnded := old
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "robot", Project: "proj", Machine: "m", Agent: "claude",
		EndedAt: &robotEnded, MessageCount: 1, UserMessageCount: 1,
		IsAutomated: true,
	}))

	more, err := fullSecretScan(engine, config.RecallExtractConfig{Projects: []string{"proj"}}, time.Hour)(ctx)
	require.NoError(t, err)
	assert.False(t, more)

	ids, err := database.ExtractCandidates(ctx, db.ExtractCandidateQuery{
		Fingerprint:  "test",
		QuietCutoff:  time.Now().Add(-time.Hour),
		ScanVersions: []string{secrets.RulesVersion()},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"clean"}, ids)
	unsettled, err := database.GetSession(ctx, "recent")
	require.NoError(t, err)
	require.NotNil(t, unsettled)
	assert.NotEqual(t, secrets.RulesVersion(), unsettled.SecretsRulesVersion)
	outside, err := database.GetSession(ctx, "elsewhere")
	require.NoError(t, err)
	require.NotNil(t, outside)
	assert.NotEqual(t, secrets.RulesVersion(), outside.SecretsRulesVersion,
		"a session outside projects stays unscanned")
	bot, err := database.GetSession(ctx, "robot")
	require.NoError(t, err)
	require.NotNil(t, bot)
	assert.NotEqual(t, secrets.RulesVersion(), bot.SecretsRulesVersion,
		"an automated session stays unscanned")
}

func TestEnableExtractScanOnlyWhileRecallIsOn(t *testing.T) {
	ctx := t.Context()
	database := dbtest.OpenTestDB(t)
	mgr := &fakePassManager{}

	off := newExtractScheduler(mgr, time.Hour, 0, 0, nil)
	cfg := config.Config{}
	cfg.Recall.Extract.QuietPeriod = "30m"
	assert.Nil(t, enableExtractScan(ctx, off, cfg, database, nil))
	assert.Nil(t, off.beforePass, "Recall off scans nothing")

	on := newExtractScheduler(mgr, time.Hour, 0, 0, nil)
	cfg.Recall.Extract.Enabled = true
	closeScan := enableExtractScan(ctx, on, cfg, database, nil)
	require.NotNil(t, closeScan, "no sync engine means an ephemeral one")
	t.Cleanup(closeScan)
	assert.NotNil(t, on.beforePass)
}
