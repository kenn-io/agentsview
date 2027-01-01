package sync

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
)

// TestDeferredSignalRecomputeSerializesWithSync verifies the engine
// wires deferred recomputes through syncMu: a flush racing an
// in-flight sync must wait for it, so a delayed recompute can never
// read an older message snapshot and then overwrite signals written
// by that sync.
func TestDeferredSignalRecomputeSerializesWithSync(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	e := fx.engine

	// First mark runs inline; the second defers so the flush below
	// has pending work.
	e.writer.SignalSched.MarkDirty(t.Context(), "sess-lock")
	e.writer.SignalSched.MarkDirty(t.Context(), "sess-lock")

	e.syncMu.Lock()
	done := make(chan struct{})
	go func() {
		e.writer.SignalSched.FlushAll()
		close(done)
	}()
	flushed := func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	assert.Never(t, flushed, 100*time.Millisecond, 10*time.Millisecond,
		"deferred recompute must wait for the in-flight sync operation")
	e.syncMu.Unlock()
	require.Eventually(t, flushed, 2*time.Second, 5*time.Millisecond,
		"deferred recompute must run once the sync lock is released")
}

// TestLockedFlushSeesSessionClaimedByBlockedTimer reproduces the
// claim-then-block race: the flush timer fires while a sync holds
// syncMu. The timer must not claim sessions out of the dirty map
// before it can recompute under the lock — otherwise the sync's own
// pre-push flush (FlushAllInline in SyncThenRun) sees no pending
// work and pushes stale signal fields.
func TestLockedFlushSeesSessionClaimedByBlockedTimer(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	e := fx.engine

	// Capture the flush timer instead of arming a real one.
	var timerCB func()
	e.writer.SignalSched.AfterFunc = func(_ time.Duration, f func()) func() bool {
		timerCB = f
		return func() bool { return false }
	}

	path := fx.writeClaudeSession(t, "proj", "sig-race.jsonl", "hello")
	e.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)

	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	e.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid))
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	e.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"second write within interval should defer the recompute")
	require.NotNil(t, timerCB, "deferral should arm the flush timer")

	// The interval has elapsed by the time the timer fires, so its
	// takeDue pass considers the session due.
	e.writer.SignalSched.Now = func() time.Time {
		return time.Now().Add(sessionwrite.SignalRecomputeInterval)
	}

	// Observe the timer requesting the existing exclusive section.
	exclusiveEntered := make(chan struct{}, 1)
	exclusive := e.writer.SignalSched.Exclusive
	e.writer.SignalSched.Exclusive = func(flush func()) {
		select {
		case exclusiveEntered <- struct{}{}:
		default:
		}
		exclusive(flush)
	}
	// A sync is in progress when the timer fires.
	e.syncMu.Lock()
	timerDone := make(chan struct{})
	go func() {
		timerCB()
		close(timerDone)
	}()
	<-exclusiveEntered

	// The sync now flushes before its push work, as SyncThenRun does.
	e.writer.SignalSched.FlushAllInline(t.Context())
	seen := secretLeakCount(t, fx, sid)
	e.syncMu.Unlock()

	assert.Equal(t, 2, seen,
		"locked flush must recompute sessions the blocked timer would handle")
	require.Eventually(t, func() bool {
		select {
		case <-timerDone:
			return true
		default:
			return false
		}
	}, 2*time.Second, 5*time.Millisecond, "timer callback must finish")
}

// secretLeakCount reads the session's persisted secret_leak_count
// signal, the observable for whether a recompute has run.
func secretLeakCount(t *testing.T, fx *engineFixture, sessionID string) int {
	t.Helper()
	sess, err := fx.db.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, sess, "session %s not found", sessionID)
	return sess.SecretLeakCount
}

func TestWriteIncrementalDebouncesSignalRecompute(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "sig-debounce.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)
	require.Zero(t, secretLeakCount(t, fx, sid))

	// First incremental append is the session's first mark, so the
	// leading edge recomputes inline and the new secret is counted
	// immediately.
	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"first incremental write should recompute signals inline")

	// A second append inside the debounce interval must defer the
	// recompute: the stored signal stays stale until a flush.
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	fx.engine.SyncPaths([]string{path})
	assert.Equal(t, 1, secretLeakCount(t, fx, sid),
		"second write within interval should defer the recompute")

	fx.engine.FlushSignals()
	assert.Equal(t, 2, secretLeakCount(t, fx, sid),
		"flush should persist the deferred recompute")

	// FlushSignals must leave the scheduler running: another write
	// inside the interval defers again instead of running inline.
	fx.appendClaudeMessage(t, path, "key AKIA2PLVWX6QR8ZKN4TJ leaked")
	fx.engine.SyncPaths([]string{path})
	assert.Equal(t, 2, secretLeakCount(t, fx, sid),
		"scheduler must keep debouncing after FlushSignals")
	fx.engine.FlushSignals()
	assert.Equal(t, 3, secretLeakCount(t, fx, sid),
		"third secret must flush, proving the deferral was real")
}

func TestWriteIncrementalRecomputesSignalsWhenCanceledAfterCommit(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "sig-cancel.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)
	require.Zero(t, secretLeakCount(t, fx, sid))

	// The caller cancels once the append has committed. The file now
	// matches the archive, so no later sync would recompute its signals.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	committed := 0
	fx.engine.writer.IncrementalCommittedHook = func(string) {
		committed++
		cancel()
	}
	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	_ = fx.engine.SyncPathsContext(ctx, []string{path})
	require.Equal(t, 1, committed, "the append must reach the incremental write")

	assert.Equal(t, 1, secretLeakCount(t, fx, sid),
		"a committed append must still recompute signals")
}

func TestClaudeAssistantAppendDebouncesSignalRecompute(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "assistant-debounce.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)

	// Open the debounce window with a user append, then stream an assistant
	// reply. Its findings must be included when the deferred work is flushed.
	fx.appendClaudeMessage(t, path, "continue")
	fx.engine.SyncPaths([]string{path})
	line := testjsonl.NewSessionBuilder().AddClaudeAssistant(
		"2026-06-20T11:00:00Z", "key AKIA7QHWN2DKR4FYPLJM leaked",
	).String()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(line)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	fx.engine.SyncPaths([]string{path})
	assert.Zero(t, secretLeakCount(t, fx, sid), "assistant appends must debounce")
	fx.engine.FlushSignals()
	assert.Equal(t, 1, secretLeakCount(t, fx, sid))
}

// TestSyncThenRunFlushesSignalsBeforeWork mirrors the replica push
// endpoints: work scans SQLite rows while syncMu is held, so any
// deferred signal recompute must be flushed before work runs or the
// push carries stale fields such as secret_leak_count.
func TestSyncThenRunFlushesSignalsBeforeWork(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "sig-flush.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)

	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid))
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"second write within interval should defer the recompute")

	var seen int
	_, err := fx.engine.SyncThenRun(t.Context(), false, nil,
		func(bool) error {
			seen = secretLeakCount(t, fx, sid)
			return nil
		})
	require.NoError(t, err)
	assert.Equal(t, 2, seen,
		"work must observe flushed signal fields before pushing")
}

// The daemon applies each live watcher batch without follow-up work, every
// few seconds. Such a batch must leave a deferred recompute to the timer, or
// each batch reloads the session's whole history, and the timer pass must
// report the new signals because the batch already reported its change.
func TestWatchBatchLeavesDeferredSignalsToTimer(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	em := &syncfixture.Emitter{}
	fx.engineWithEmitter(t.Context(), em)
	var timerCB func()
	fx.engine.writer.SignalSched.AfterFunc = func(_ time.Duration, f func()) func() bool {
		timerCB = f
		return func() bool { return false }
	}
	path := fx.writeClaudeSession(t, "proj", "sig-watch.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)
	apply := func(work func() error) {
		t.Helper()
		_, err := fx.engine.SyncWatchBatchThenRun(t.Context(),
			filewatch.WatchBatch{Paths: []string{path}}, nil, work)
		require.NoError(t, err)
	}

	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	apply(nil)
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"the first write recomputes inline")
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	apply(nil)
	assert.Equal(t, 1, secretLeakCount(t, fx, sid),
		"a batch without work must leave the recompute deferred")

	require.NotNil(t, timerCB, "the deferral should arm the flush timer")
	fx.engine.writer.SignalSched.Now = func() time.Time {
		return time.Now().Add(sessionwrite.SignalRecomputeInterval)
	}
	reported := len(em.Scopes())
	timerCB()
	assert.Equal(t, 2, secretLeakCount(t, fx, sid))
	assert.Equal(t, []string{"sessions"}, em.Scopes()[reported:],
		"the timer pass must report the recomputed session")

	fx.engine.writer.SignalSched.Now = time.Now
	fx.appendClaudeMessage(t, path, "continue")
	apply(nil)
	fx.appendClaudeMessage(t, path, "key AKIA2PLVWX6QR8ZKN4TJ leaked")
	apply(nil)
	require.Equal(t, 2, secretLeakCount(t, fx, sid))
	seen := 0
	apply(func() error {
		seen = secretLeakCount(t, fx, sid)
		return nil
	})
	assert.Equal(t, 3, seen, "work must observe settled signal fields")
}

// TestRunExclusiveFlushedFlushesSignalsBeforeWork mirrors the worker-backed
// daemon push path: the sync ran in a worker process, so the push half runs
// through RunExclusiveFlushed and must still observe flushed signal fields.
func TestRunExclusiveFlushedFlushesSignalsBeforeWork(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "sig-flush-excl.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)

	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid))
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"second write within interval should defer the recompute")

	var seen int
	err := fx.engine.RunExclusiveFlushed(t.Context(), "artifact_folder_sync", func() error {
		seen = secretLeakCount(t, fx, sid)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, seen,
		"work must observe flushed signal fields before pushing")
}

// A push that settles deferred signals reports nothing itself, so the
// recomputed session must still reach live readers.
func TestExplicitSignalFlushReportsToLiveReaders(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	em := &syncfixture.Emitter{}
	fx.engineWithEmitter(t.Context(), em)
	timers := make(chan func(), 4)
	fx.engine.writer.SignalSched.AfterFunc = func(_ time.Duration, f func()) func() bool {
		timers <- f
		return func() bool { return true } // no timer here fires on its own
	}
	path := fx.writeClaudeSession(t, "proj", "sig-flush-report.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)
	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	fx.engine.SyncPaths([]string{path})
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid))
	<-timers // the deferral's timer, which the flush replaces

	reported := len(em.Scopes())
	require.NoError(t, fx.engine.RunExclusiveFlushed(t.Context(), "artifact_folder_sync", func() error { return nil }))
	require.Equal(t, 2, secretLeakCount(t, fx, sid))
	assert.Len(t, em.Scopes(), reported, "nothing reports while the push holds the lock")

	var report func()
	select {
	case report = <-timers:
	default:
		require.Fail(t, "the flush should arm a timer to report its recompute")
	}
	report()
	assert.Equal(t, []string{"sessions"}, em.Scopes()[reported:])
}

func TestSettleForPushFlushesSignals(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	path := fx.writeClaudeSession(t, "proj", "sig-flush-settle.jsonl", "hello")
	fx.engine.SyncAll(t.Context(), nil)
	sid := fx.sessionIDFor(t, path)

	fx.appendClaudeMessage(t, path, "key AKIA7QHWN2DKR4FYPLJM leaked")
	fx.engine.SyncPaths([]string{path})
	fx.appendClaudeMessage(t, path, "key AKIA9XKQV3ZTN8WMB2RC leaked")
	fx.engine.SyncPaths([]string{path})
	require.Equal(t, 1, secretLeakCount(t, fx, sid),
		"second write within interval should defer the recompute")

	require.NoError(t, fx.engine.SettleForPush(t.Context()))
	assert.Equal(t, 2, secretLeakCount(t, fx, sid),
		"a push after settling must see flushed signal fields")
}

// A shutdown flush must not wait out a sync that holds the engine lock.
func TestSettleForPushStopsWaitingWhenContextEnds(t *testing.T) {
	fx := newEngineFixture(t)
	held := make(chan struct{})
	release := make(chan struct{})
	releaseLock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseLock)
	exclusive := make(chan error, 1)
	go func() {
		exclusive <- fx.engine.RunExclusive(func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	settled := make(chan error, 1)
	go func() { settled <- fx.engine.SettleForPush(ctx) }()
	// Cancel only once SettleForPush waits for the lock, so the test covers
	// abandoning a wait and not the context check before it.
	require.Eventually(t, func() bool {
		return testutil.GoroutineBlockedOnMutexIn("(*Engine).SettleForPush")
	}, 10*time.Second, 5*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-settled, context.Canceled)

	releaseLock()
	require.NoError(t, <-exclusive)
	require.NoError(t, fx.engine.SettleForPush(t.Context()),
		"the abandoned wait must release the lock")
}

// Friction review before a push takes the engine lock. A canceled push must
// not wait out a sync that holds it, and must not run its work afterwards.
func TestRunExclusiveCtxStopsWaitingWhenContextEnds(t *testing.T) {
	fx := newEngineFixture(t)
	held := make(chan struct{})
	release := make(chan struct{})
	releaseLock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseLock)
	exclusive := make(chan error, 1)
	go func() {
		exclusive <- fx.engine.RunExclusive(func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var ran atomic.Bool
	waited := make(chan error, 1)
	go func() {
		waited <- fx.engine.RunExclusiveCtx(ctx, "artifact_folder_sync", func() error {
			ran.Store(true)
			return nil
		})
	}()
	require.Eventually(t, func() bool {
		return testutil.GoroutineBlockedOnMutexIn("lockctx.Lock")
	}, 10*time.Second, 5*time.Millisecond)
	cancel()
	select {
	case err := <-waited:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the canceled caller kept waiting for the lock")
	}

	releaseLock()
	require.NoError(t, <-exclusive)
	require.NoError(t, fx.engine.RunExclusiveCtx(t.Context(), "artifact_folder_sync", func() error { return nil }),
		"the abandoned wait must release the lock")
	assert.False(t, ran.Load(), "the canceled work ran")
}
