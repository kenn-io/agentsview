package vector

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitvec "go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"
)

// soloEncoders wraps enc as a single-server EncoderSet, the shape most
// Manager tests need.
func soloEncoders(enc kitvec.EncodeFunc) EncoderSet {
	return EncoderSet{Default: "test", ByName: map[string]ManagedEncoder{
		"test": {Encode: enc, Settings: EncodeSettings{BatchSize: 10}},
	}}
}

// blockingEncoder returns an encoder that blocks until release is closed,
// letting tests observe a Manager while its build is still in flight.
func blockingEncoder(release <-chan struct{}) kitvec.EncodeFunc {
	return func(_ context.Context, texts []string) ([][]float32, error) {
		<-release
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = []float32{1, 0, 0}
		}
		return out, nil
	}
}

func TestManagerBuildState(t *testing.T) {
	ix := openTestIndex(t)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	m := NewManager(ix, twoDocSource(), soloEncoders(blockingEncoder(release)), fakeGeneration("fake-model"))
	done, paused := m.BuildState()
	assert.Nil(t, done)
	assert.False(t, paused)
	require.NoError(t, m.StartBuild(BuildRequest{}))
	done, paused = m.BuildState()
	require.NotNil(t, done)
	assert.False(t, paused)
	select {
	case <-done:
		require.FailNow(t, "build completed before release")
	default:
	}
	pausing := make(chan struct{})
	resumed := make(chan func(), 1)
	go func() {
		resume, err := m.Pause(t.Context(), func() { close(pausing) })
		assert.NoError(t, err)
		resumed <- resume
	}()
	<-pausing
	current, paused := m.BuildState()
	assert.Equal(t, done, current)
	assert.True(t, paused)
	releaseOnce.Do(func() { close(release) })
	<-done
	resume := <-resumed
	current, paused = m.BuildState()
	assert.Nil(t, current)
	assert.True(t, paused)
	resume()
	current, paused = m.BuildState()
	assert.Nil(t, current)
	assert.False(t, paused)
}

// waitFor polls cond until it returns true or the deadline passes, failing
// the test otherwise. Used instead of a fixed sleep to avoid flakiness.
func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	require.Eventually(t, cond, 2*time.Second, time.Millisecond, msg)
}

// generationIDByFingerprint looks up a generation's CLI-facing ordinal ID
// from its fingerprint, for tests that need to Activate/Retire a specific
// generation by ID.
func generationIDByFingerprint(t *testing.T, ix *Index, fp string) int64 {
	t.Helper()
	gens, err := ix.Generations(t.Context())
	require.NoError(t, err)
	for _, g := range gens {
		if g.Fingerprint == fp {
			return g.ID
		}
	}
	require.Fail(t, "generation not found for fingerprint", fp)
	return 0
}

// countingEncoder returns a working encoder that counts its calls, so
// tests can tell which EncoderSet entry a build actually used.
func countingEncoder(calls *atomic.Int64) kitvec.EncodeFunc {
	return func(_ context.Context, texts []string) ([][]float32, error) {
		calls.Add(1)
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = []float32{1, 0, 0}
		}
		return out, nil
	}
}

func TestManagerBuildUsingSelectsNamedEncoder(t *testing.T) {
	ix := openTestIndex(t)
	src := twoDocSource()
	gen := fakeGeneration("fake-model")

	var localCalls, remoteCalls atomic.Int64
	encoders := EncoderSet{Default: "local", ByName: map[string]ManagedEncoder{
		"local":  {Encode: countingEncoder(&localCalls), Settings: EncodeSettings{BatchSize: 10}},
		"remote": {Encode: countingEncoder(&remoteCalls), Settings: EncodeSettings{BatchSize: 10}},
	}}
	m := NewManager(ix, src, encoders, gen)

	started, err := m.TryBuild(t.Context(), BuildRequest{Using: "remote"})
	require.NoError(t, err)
	require.True(t, started)
	assert.Positive(t, remoteCalls.Load(), "build with Using must encode on the named server")
	assert.Zero(t, localCalls.Load(), "the default server must stay idle")

	started, err = m.TryBuild(t.Context(), BuildRequest{FullRebuild: true})
	require.NoError(t, err)
	require.True(t, started)
	assert.Positive(t, localCalls.Load(), "a build without Using must encode on the default server")
}

// TestManagerCapsBuildBatchesByWorstCaseTokenBudget covers the Voyage repro:
// four inputs can each be truncated to the 32,000-token model context, making
// a 128,000-token request that exceeds the provider's 120,000-token cap. The
// encoder is the provider boundary, so its recorded arguments prove the
// oversized request is split before submission.
func TestManagerCapsBuildBatchesByWorstCaseTokenBudget(t *testing.T) {
	const (
		configuredBatchSize = 4
		modelContextTokens  = 32000
		maxBatchTokens      = 120000
	)

	ix := openTestIndex(t)
	rows := make([]fakeUnit, configuredBatchSize)
	for i := range rows {
		rows[i] = fakeUnit{
			unit:    userDoc("s1", fmt.Sprintf("u%d", i), i, fmt.Sprintf("doc-%d", i)),
			endedAt: fmt.Sprintf("2024-01-01T00:00:0%dZ", i),
		}
	}
	src := &fakeUnitSource{rows: rows}

	var submittedBatchSizes []int
	enc := func(_ context.Context, texts []string) ([][]float32, error) {
		submittedBatchSizes = append(submittedBatchSizes, len(texts))
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = []float32{1, 0, 0}
		}
		return out, nil
	}
	encoders := EncoderSet{Default: "voyage", ByName: map[string]ManagedEncoder{
		"voyage": {
			Encode: enc,
			Settings: EncodeSettings{
				BatchSize:          configuredBatchSize,
				ModelContextTokens: modelContextTokens,
				MaxBatchTokens:     maxBatchTokens,
				Concurrency:        1,
			},
		},
	}}
	m := NewManager(ix, src, encoders, fakeGeneration("fake-model"))

	started, err := m.TryBuild(t.Context(), BuildRequest{})
	require.NoError(t, err)
	require.True(t, started)
	assert.Equal(t, []int{3, 1}, submittedBatchSizes)
	for _, size := range submittedBatchSizes {
		assert.LessOrEqual(t, size*modelContextTokens, maxBatchTokens)
	}
}

func TestManagerResolvesBuildTargetForEveryPass(t *testing.T) {
	ix := openTestIndex(t)
	oldGeneration := kitvec.Generation{
		Model: "fake-model", Dimensions: 3,
		Params: map[string]string{CorpusFingerprintParam: "extract-old"},
	}
	newGeneration := kitvec.Generation{
		Model: "fake-model", Dimensions: 3,
		Params: map[string]string{CorpusFingerprintParam: "extract-new"},
	}
	target := BuildTarget{Source: twoDocSource(), Generation: oldGeneration}
	m := NewResolvingManager(
		ix,
		soloEncoders(fakeBuildEncoder()),
		oldGeneration,
		func(context.Context) (BuildTarget, error) { return target, nil }, SearchReport{},
	)

	started, err := m.TryBuild(t.Context(), BuildRequest{})
	require.NoError(t, err)
	require.True(t, started)
	assert.Equal(t, oldGeneration.Fingerprint(), m.Status().LastResult.Fingerprint)

	target = BuildTarget{Source: twoDocSource(), Generation: newGeneration}
	started, err = m.TryBuild(t.Context(), BuildRequest{})
	require.NoError(t, err)
	require.True(t, started)
	assert.Equal(t, newGeneration.Fingerprint(), m.Status().LastResult.Fingerprint)
}

func TestManagerPrepareFailureRefreshesSourceWithoutJournal(t *testing.T) {
	ix := openTestIndex(t)
	src := twoDocSource()
	notReady := errors.New("encoder cannot start")
	encoders := soloEncoders(fakeBuildEncoder())
	me := encoders.ByName["test"]
	me.Prepare = func(context.Context) error { return notReady }
	encoders.ByName["test"] = me
	m := NewManager(ix, src, encoders, fakeGeneration("fake-model"))

	// IncludeAutomated reaches the source only through a scan, so the fake
	// recording it shows whether the failed build scanned.
	started, err := m.TryBuild(t.Context(), BuildRequest{IncludeAutomated: true})
	require.ErrorIs(t, err, notReady)
	assert.True(t, started)
	assert.True(t, src.gotIncludeAutomated, "a source without a deletion journal must still be refreshed")
	gens, err := ix.Generations(t.Context())
	require.NoError(t, err)
	assert.Empty(t, gens, "a failed prepare must not start a generation")

	me.Prepare = func(context.Context) error { return nil }
	encoders.ByName["test"] = me
	m = NewManager(ix, src, encoders, fakeGeneration("fake-model"))
	started, err = m.TryBuild(t.Context(), BuildRequest{IncludeAutomated: true})
	require.NoError(t, err)
	assert.True(t, started)
	assert.True(t, src.gotIncludeAutomated, "a ready encoder proceeds to the scan")
}

func TestManagerBuildUnknownUsingFailsBeforeStarting(t *testing.T) {
	ix := openTestIndex(t)
	src := twoDocSource()
	gen := fakeGeneration("fake-model")
	m := NewManager(ix, src, soloEncoders(fakeBuildEncoder()), gen)

	err := m.StartBuild(BuildRequest{Using: "nope"})
	require.ErrorContains(t, err, `no embeddings server named "nope"`)
	require.ErrorIs(t, err, ErrUnknownServer,
		"callers map unknown-server errors to a client error via the sentinel")
	assert.False(t, m.Status().Running, "a failed resolve must not leave the manager running")

	started, err := m.TryBuild(t.Context(), BuildRequest{Using: "nope"})
	require.ErrorContains(t, err, `no embeddings server named "nope"`)
	require.ErrorIs(t, err, ErrUnknownServer)
	assert.False(t, started)
}

func TestManagerRejectsConflictingRepairRequestBeforeStarting(t *testing.T) {
	tests := []struct {
		name string
		req  BuildRequest
	}{
		{
			name: "full rebuild",
			req:  BuildRequest{FullRebuild: true, RepairInvalid: true},
		},
		{
			name: "backstop",
			req:  BuildRequest{Backstop: true, RepairInvalid: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ix := openTestIndex(t)
			m := NewManager(ix, twoDocSource(), soloEncoders(fakeBuildEncoder()),
				fakeGeneration("fake-model"))

			err := m.StartBuild(tt.req)
			require.Error(t, err)
			require.ErrorContains(t, err, "mutually exclusive")
			assert.False(t, m.Status().Running)

			started, err := m.TryBuild(t.Context(), tt.req)
			require.Error(t, err)
			require.ErrorContains(t, err, "mutually exclusive")
			assert.False(t, started)
			assert.False(t, m.Status().Running)
		})
	}
}

func TestManagerStartBuildSetsRunningAndConcurrentStartReturnsErrBuildRunning(t *testing.T) {
	ix := openTestIndex(t)
	src := twoDocSource()
	gen := fakeGeneration("fake-model")
	release := make(chan struct{})
	m := NewManager(ix, src, soloEncoders(blockingEncoder(release)), gen)

	require.NoError(t, m.StartBuild(BuildRequest{}))
	waitFor(t, func() bool { return m.Status().Running }, "build never reported running")

	err := m.StartBuild(BuildRequest{})
	require.ErrorIs(t, err, ErrBuildRunning)

	close(release)
	waitFor(t, func() bool { return !m.Status().Running }, "build never finished")
	assert.Empty(t, m.Status().LastError)
}

func TestManagerPauseDrainsAndBlocksBuilds(t *testing.T) {
	ix := openTestIndex(t)
	unblock := make(chan struct{})
	m := NewManager(ix, twoDocSource(), soloEncoders(blockingEncoder(unblock)), fakeGeneration("fake-model"))
	require.NoError(t, m.StartBuild(BuildRequest{}))
	t.Cleanup(func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
		m.Wait()
	})
	paused := make(chan func(), 1)
	go func() {
		release, err := m.Pause(t.Context(), nil)
		if assert.NoError(t, err) {
			paused <- release
		}
	}()
	waitFor(t, func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.paused }, "pause was not acquired")
	require.ErrorIs(t, m.StartBuild(BuildRequest{}), ErrBuildRunning)
	started, err := m.TryBuild(t.Context(), BuildRequest{})
	require.NoError(t, err)
	assert.False(t, started)
	select {
	case <-paused:
		require.FailNow(t, "pause returned before the build finished")
	default:
	}
	close(unblock)
	var release func()
	select {
	case release = <-paused:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "pause did not finish")
	}
	require.ErrorIs(t, m.StartBuild(BuildRequest{}), ErrBuildRunning)
	release()
	require.NoError(t, m.StartBuild(BuildRequest{}))
	m.Wait()
}

func TestManagerPauseCanceledLeavesBuildRunning(t *testing.T) {
	ix := openTestIndex(t)
	unblock := make(chan struct{})
	m := NewManager(ix, twoDocSource(), soloEncoders(blockingEncoder(unblock)), fakeGeneration("fake-model"))
	require.NoError(t, m.StartBuild(BuildRequest{}))
	t.Cleanup(func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
		m.Wait()
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { _, err := m.Pause(ctx, nil); done <- err }()
	waitFor(t, func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.paused }, "pause was not acquired")
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "pause did not stop after cancellation")
	}
	assert.True(t, m.Status().Running)
	close(unblock)
	m.Wait()
	require.NoError(t, m.StartBuild(BuildRequest{}))
	m.Wait()
}

func TestManagerWaitBlocksUntilAsyncBuildCompletes(t *testing.T) {
	ix := openTestIndex(t)
	release := make(chan struct{})
	m := NewManager(
		ix, twoDocSource(), soloEncoders(blockingEncoder(release)),
		fakeGeneration("fake-model"),
	)
	require.NoError(t, m.StartBuild(BuildRequest{}))
	waitFor(t, func() bool { return m.Status().Running }, "build never reported running")

	waited := make(chan struct{})
	go func() {
		m.Wait()
		close(waited)
	}()
	select {
	case <-waited:
		require.Fail(t, "Wait returned while the asynchronous build was active")
	case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the blocked build keeps Wait waiting
	}
	close(release)
	select {
	case <-waited:
	case <-time.After(time.Second):
		require.Fail(t, "Wait did not return after the asynchronous build completed")
	}
}

func TestManagerShutdownCancelsDetachedStartBuild(t *testing.T) {
	// Models a document build stuck retrying HTTP 429 responses forever
	// (EncoderConfig.RetryRateLimits): the encoder returns only once its
	// context is canceled. Shutdown must cancel the detached build so daemon
	// shutdown does not hang on Wait.
	ix := openTestIndex(t)
	encoding := make(chan struct{})
	stuckEncoder := func(ctx context.Context, _ []string) ([][]float32, error) {
		close(encoding)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	m := NewManager(
		ix, twoDocSource(), soloEncoders(stuckEncoder), fakeGeneration("fake-model"),
	)
	t.Cleanup(func() {
		m.cancelDetached()
		m.Wait()
	})
	require.NoError(t, m.StartBuild(BuildRequest{}))
	// Running is set before the build goroutine starts. Wait for the encoder
	// so Shutdown exercises cancellation there, after SQLite setup finishes.
	select {
	case <-encoding:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "build never reached the encoder")
	}

	done := make(chan struct{})
	go func() {
		m.Shutdown()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.Fail(t, "Shutdown did not cancel the detached build")
	}
	status := m.Status()
	assert.False(t, status.Running)
	assert.Contains(t, status.LastError, context.Canceled.Error())
}

func TestManagerTryBuildReturnsFalseWhileRunning(t *testing.T) {
	ix := openTestIndex(t)
	src := twoDocSource()
	gen := fakeGeneration("fake-model")
	release := make(chan struct{})
	m := NewManager(ix, src, soloEncoders(blockingEncoder(release)), gen)

	require.NoError(t, m.StartBuild(BuildRequest{}))
	waitFor(t, func() bool { return m.Status().Running }, "build never reported running")

	started, err := m.TryBuild(t.Context(), BuildRequest{})
	assert.False(t, started, "TryBuild must drop rather than queue while running")
	require.NoError(t, err)

	close(release)
	waitFor(t, func() bool { return !m.Status().Running }, "build never finished")
}

func TestManagerStatusTransitionsToLastResultOnCompletion(t *testing.T) {
	ix := openTestIndex(t)
	src := twoDocSource()
	gen := fakeGeneration("fake-model")
	m := NewManager(ix, src, soloEncoders(fakeBuildEncoder()), gen)

	require.NoError(t, m.StartBuild(BuildRequest{}))
	waitFor(t, func() bool { return !m.Status().Running }, "build never finished")

	status := m.Status()
	require.NotNil(t, status.LastResult)
	assert.Equal(t, gen.Fingerprint(), status.LastResult.Fingerprint)
	assert.True(t, status.LastResult.Activated)
	assert.Empty(t, status.LastError)
}

func TestManagerStatusSetsLastErrorOnEncoderFailure(t *testing.T) {
	ix := openTestIndex(t)
	src := twoDocSource()
	gen := fakeGeneration("fake-model")
	failingEncoder := func(_ context.Context, _ []string) ([][]float32, error) {
		return nil, errors.New("encoder rejected input")
	}
	m := NewManager(ix, src, soloEncoders(failingEncoder), gen)

	require.NoError(t, m.StartBuild(BuildRequest{}))
	waitFor(t, func() bool { return !m.Status().Running }, "build never finished")

	status := m.Status()
	assert.Contains(t, status.LastError, "encoder rejected input")
	require.NotNil(t, status.LastResult)
	assert.Equal(t, gen.Fingerprint(), status.LastResult.Fingerprint)
	assert.Zero(t, status.LastResult.Fill.Documents)
}

func TestManagerFailureReplacesPriorSuccessfulResult(t *testing.T) {
	ix := openTestIndex(t)
	ctx := t.Context()
	gen := fakeGeneration("fake-model")
	fail := false
	encoder := func(ctx context.Context, texts []string) ([][]float32, error) {
		if fail {
			return nil, errors.New("encoder rejected input")
		}
		return fakeBuildEncoder()(ctx, texts)
	}
	m := NewManager(ix, twoDocSource(), soloEncoders(encoder), gen)

	started, err := m.TryBuild(ctx, BuildRequest{})
	require.True(t, started)
	require.NoError(t, err)
	require.NotNil(t, m.Status().LastResult)
	assert.Equal(t, 2, m.Status().LastResult.Fill.Documents)

	fail = true
	started, err = m.TryBuild(ctx, BuildRequest{FullRebuild: true})
	require.True(t, started)
	require.ErrorContains(t, err, "encoder rejected input")

	status := m.Status()
	require.NotNil(t, status.LastResult)
	assert.Zero(t, status.LastResult.Fill.Documents,
		"the failed attempt must replace the stale successful result")
	assert.Contains(t, status.LastError, "encoder rejected input")
}

func TestManagerStatusStampsBuildIdentityAndSpace(t *testing.T) {
	ix := openTestIndex(t)
	src := twoDocSource()
	gen := fakeGeneration("fake-model")
	m := NewManager(ix, src, soloEncoders(fakeBuildEncoder()), gen)

	base := time.Date(2026, 7, 11, 10, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return base }

	status := m.Status()
	assert.Zero(t, status.BuildID, "no build has started yet")
	assert.Empty(t, status.StartedAt)
	assert.Equal(t, "fake-model", status.Model,
		"the configured space is reported even before any build")
	assert.Equal(t, 3, status.Dimension)

	started, err := m.TryBuild(t.Context(), BuildRequest{})
	require.NoError(t, err)
	require.True(t, started)

	status = m.Status()
	assert.Equal(t, int64(1), status.BuildID)
	assert.Equal(t, "2026-07-11T10:00:00Z", status.StartedAt)

	m.now = func() time.Time { return base.Add(time.Minute) }
	started, err = m.TryBuild(t.Context(), BuildRequest{FullRebuild: true})
	require.NoError(t, err)
	require.True(t, started)

	status = m.Status()
	assert.Equal(t, int64(2), status.BuildID,
		"each build start must get a fresh identity so pollers can tell builds apart")
	assert.Equal(t, "2026-07-11T10:01:00Z", status.StartedAt)
}

func TestManagerStatusPublishesAndClearsBuildETA(t *testing.T) {
	base := time.Date(2026, 7, 13, 12, 0, 0, 0, time.UTC)
	now := base
	m := &Manager{
		gen: fakeGeneration("fake-model"),
		now: func() time.Time { return now },
	}

	require.NoError(t, m.begin())
	m.reportProgress(BuildProgress{Phase: "embedding", Done: 0, Total: 1000})
	now = base.Add(2 * time.Second)
	m.reportProgress(BuildProgress{Phase: "embedding", Done: 100, Total: 1000})
	now = base.Add(4 * time.Second)
	m.reportProgress(BuildProgress{Phase: "embedding", Done: 200, Total: 1000})

	status := m.Status()
	require.True(t, status.EstimateReady)
	assert.InDelta(t, 50, status.RatePerSecond, 0.001)
	assert.Equal(t, int64(16_000), status.ETAMilliseconds)
	assert.Equal(t, "fake-model", status.Model)
	assert.Equal(t, 3, status.Dimension)

	m.finish(BuildResult{}, nil)
	status = m.Status()
	assert.False(t, status.EstimateReady)
	assert.Zero(t, status.RatePerSecond)
	assert.Zero(t, status.ETAMilliseconds)
}

func TestManagerActivateForceRefusalMatrix(t *testing.T) {
	ix := openTestIndex(t)
	ctx := t.Context()
	src := twoDocSource()
	genA := fakeGeneration("model-a")
	m := NewManager(ix, src, soloEncoders(fakeBuildEncoder()), genA)

	_, err := m.TryBuild(ctx, BuildRequest{})
	require.NoError(t, err, "genA becomes active")

	genB := fakeGeneration("model-b")
	fpB, err := ix.EnsureGeneration(ctx, genB, sqlitevec.StateBuilding)
	require.NoError(t, err, "genB registered but never filled, so it has Missing > 0")
	idB := generationIDByFingerprint(t, ix, fpB)

	err = m.Activate(ctx, idB, false)
	require.Error(t, err, "refuses activation of an incompletely embedded generation")
	assert.Contains(t, err.Error(), fmt.Sprintf("generation %d still has", idB))
	assert.Contains(t, err.Error(), "use --force")

	require.NoError(t, m.Activate(ctx, idB, true), "force overrides the refusal")

	active, ok, err := ix.ActiveFingerprint(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, fpB, active, "genB is now active")

	idA := generationIDByFingerprint(t, ix, genA.Fingerprint())
	gens, err := ix.Generations(ctx)
	require.NoError(t, err)
	var stateA string
	for _, g := range gens {
		if g.ID == idA {
			stateA = g.State
		}
	}
	assert.Equal(t, string(sqlitevec.StateRetired), stateA, "activating genB retires the old active genA")
}

func TestManagerRetireRefusesActiveGenerationWithoutForce(t *testing.T) {
	ix := openTestIndex(t)
	ctx := t.Context()
	src := twoDocSource()
	gen := fakeGeneration("fake-model")
	m := NewManager(ix, src, soloEncoders(fakeBuildEncoder()), gen)

	_, err := m.TryBuild(ctx, BuildRequest{})
	require.NoError(t, err)
	id := generationIDByFingerprint(t, ix, gen.Fingerprint())

	err = m.Retire(ctx, id, false)
	require.Error(t, err, "refuses retiring the active generation without force")

	require.NoError(t, m.Retire(ctx, id, true), "force overrides the refusal")

	gens, err := ix.Generations(ctx)
	require.NoError(t, err)
	require.Len(t, gens, 1)
	assert.Equal(t, string(sqlitevec.StateRetired), gens[0].State)
}

// countActiveGenerations returns how many generations are currently in the
// active state, the invariant concurrent Activate calls must preserve (== 1
// once any generation has been activated).
func countActiveGenerations(t *testing.T, ix *Index) int {
	t.Helper()
	gens, err := ix.Generations(t.Context())
	require.NoError(t, err)
	active := 0
	for _, g := range gens {
		if g.State == string(sqlitevec.StateActive) {
			active++
		}
	}
	return active
}

// TestManagerConcurrentActivateNeverLeavesTwoActive guards the
// retire-then-activate invariant: Activate must use the single-transaction
// activateGeneration primitive and serialize against other Activate calls,
// or two racing Activates on different generations can interleave their
// retire and activate steps and leave both generations active.
func TestManagerConcurrentActivateNeverLeavesTwoActive(t *testing.T) {
	ix := openTestIndex(t)
	ctx := t.Context()
	src := twoDocSource()
	genA := fakeGeneration("model-a")
	genB := fakeGeneration("model-b")
	m := NewManager(ix, src, soloEncoders(fakeBuildEncoder()), genA)

	_, err := ix.Build(ctx, src, fakeBuildEncoder(), genA, BuildOptions{})
	require.NoError(t, err)
	_, err = ix.Build(ctx, src, fakeBuildEncoder(), genB, BuildOptions{})
	require.NoError(t, err, "both generations fully embedded; genB active, genA retired")

	idA := generationIDByFingerprint(t, ix, genA.Fingerprint())
	idB := generationIDByFingerprint(t, ix, genB.Fingerprint())

	for i := range 25 {
		var wg sync.WaitGroup
		var errA, errB error
		wg.Add(2)
		go func() {
			defer wg.Done()
			errA = m.Activate(ctx, idA, false)
		}()
		go func() {
			defer wg.Done()
			errB = m.Activate(ctx, idB, false)
		}()
		wg.Wait()
		require.NoError(t, errA, "iteration %d", i)
		require.NoError(t, errB, "iteration %d", i)
		require.Equal(t, 1, countActiveGenerations(t, ix),
			"iteration %d: exactly one generation must be active after racing Activates", i)
	}
}

// TestManagerStartBuildRecoversPanickedEncoder guards the daemon against a
// panic in the caller-supplied encoder (a network client): StartBuild's
// detached goroutine must recover, record the panic in LastError, and clear
// the running state instead of crashing the process.
func TestManagerStartBuildRecoversPanickedEncoder(t *testing.T) {
	ix := openTestIndex(t)
	src := twoDocSource()
	gen := fakeGeneration("fake-model")
	panickingEncoder := func(_ context.Context, _ []string) ([][]float32, error) {
		panic("encoder exploded")
	}
	m := NewManager(ix, src, soloEncoders(panickingEncoder), gen)

	require.NoError(t, m.StartBuild(BuildRequest{}))
	waitFor(t, func() bool { return !m.Status().Running }, "build never finished after panic")

	status := m.Status()
	assert.Contains(t, status.LastError, "panicked")
	assert.Contains(t, status.LastError, "encoder exploded")
	require.NotNil(t, status.LastResult)

	require.NoError(t, m.StartBuild(BuildRequest{}),
		"manager must accept a new build after a panicked one")
	waitFor(t, func() bool { return !m.Status().Running }, "second build never finished")
}

// TestManagerActivateAndRetireUnknownIDPropagateNotFound guards the HTTP
// route mapping (embeddingsActionError in internal/server): Activate and
// Retire must propagate GenerationByID's ErrGenerationNotFound unwrapped
// enough for errors.Is to still match it, rather than losing the sentinel
// on the way up.
func TestManagerActivateAndRetireUnknownIDPropagateNotFound(t *testing.T) {
	ix := openTestIndex(t)
	ctx := t.Context()
	src := twoDocSource()
	gen := fakeGeneration("fake-model")
	m := NewManager(ix, src, soloEncoders(fakeBuildEncoder()), gen)

	err := m.Activate(ctx, 999, false)
	require.ErrorIs(t, err, ErrGenerationNotFound)

	err = m.Retire(ctx, 999, false)
	assert.ErrorIs(t, err, ErrGenerationNotFound)
}

func TestManagerActivateAndRetireRefuseWhileBuildRunning(t *testing.T) {
	ix := openTestIndex(t)
	ctx := t.Context()
	src := twoDocSource()
	gen := fakeGeneration("fake-model")
	release := make(chan struct{})
	m := NewManager(ix, src, soloEncoders(blockingEncoder(release)), gen)

	require.NoError(t, m.StartBuild(BuildRequest{}))
	waitFor(t, func() bool { return m.Status().Running }, "build never reported running")

	err := m.Activate(ctx, 1, true)
	require.ErrorIs(t, err, ErrBuildRunning)

	err = m.Retire(ctx, 1, true)
	require.ErrorIs(t, err, ErrBuildRunning)

	close(release)
	waitFor(t, func() bool { return !m.Status().Running }, "build never finished")
}

func TestManagerGenerationsSearchEndpoint(t *testing.T) {
	ix := openTestIndex(t)
	ctx := t.Context()
	genA, genB := fakeGeneration("model-a"), fakeGeneration("model-b")
	builder := NewManager(ix, twoDocSource(), soloEncoders(fakeBuildEncoder()), genA)
	t.Cleanup(builder.Shutdown)
	_, err := builder.TryBuild(ctx, BuildRequest{})
	require.NoError(t, err)
	fpB, err := ix.EnsureGeneration(ctx, genB, sqlitevec.StateBuilding)
	require.NoError(t, err)
	idB := generationIDByFingerprint(t, ix, fpB)

	space := legacySpace(genA.Fingerprint())
	var resolveErr, endpointErr error
	var activate bool
	var revision string
	calls := 0
	m := NewResolvingManager(ix, EncoderSet{}, genA, func(ctx context.Context) (BuildTarget, error) {
		if activate {
			require.NoError(t, builder.Activate(ctx, idB, true))
			space = legacySpace(genB.Fingerprint())
		}
		return BuildTarget{Space: space, CorpusRevision: revision}, resolveErr
	}, SearchReport{Endpoint: func(context.Context) (string, error) {
		calls++
		return "https://example.com/v1", endpointErr
	}, RevisionFresh: func(completed, want string) bool { return completed == "r1" && want == "r2" }})
	t.Cleanup(m.Shutdown)

	gens, err := m.Generations(ctx)
	require.NoError(t, err)
	require.Len(t, gens, 2)
	assert.Equal(t, "https://example.com/v1", gens[0].SearchEndpoint)
	assert.Empty(t, gens[1].SearchEndpoint)
	assert.Equal(t, 1, calls)

	endpointErr = errors.New("unavailable")
	gens, err = m.Generations(ctx)
	require.NoError(t, err)
	assert.Empty(t, gens[0].SearchEndpoint)
	endpointErr = nil
	resolveErr = errors.New("unavailable")
	gens, err = m.Generations(ctx)
	require.NoError(t, err)
	assert.Empty(t, gens[0].SearchEndpoint)
	resolveErr = nil
	space = legacySpace(genA.Fingerprint())
	revision = "r2"
	gens, err = m.Generations(ctx)
	require.NoError(t, err)
	assert.Empty(t, gens[0].SearchEndpoint, "no completed revision")
	require.NoError(t, ix.metaSet(ctx, completedCorpusRevisionMetaKey+gens[0].key, "r1"))
	gens, err = m.Generations(ctx)
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/v1", gens[0].SearchEndpoint, "lag search accepts")
	revision = ""
	activate = true
	gens, err = m.Generations(ctx)
	require.NoError(t, err)
	require.Len(t, gens, 2)
	if gens[0].Model != genA.Model {
		gens[0], gens[1] = gens[1], gens[0]
	}
	require.Equal(t, genA.Model, gens[0].Model)
	assert.Empty(t, gens[0].SearchEndpoint)
}
