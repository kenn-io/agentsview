package sync

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/antigravity"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type summaryScanFactory struct {
	parser.ProviderFactory
	observe func()
}

func (f summaryScanFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return summaryScanProvider{f.ProviderFactory.NewProvider(cfg), cfg.Roots[0], f.observe}
}

type summaryScanProvider struct {
	parser.Provider
	root    string
	observe func()
}

func (p summaryScanProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	_, err := antigravity.AntigravitySummaryDigests(parser.WithSharedContainerScanObserver(ctx, p.observe), p.root)
	return nil, err
}

func TestStalledCLISummaryDoesNotBlockEditorSync(t *testing.T) {
	old := providerDiscoveryStallTimeout
	providerDiscoveryStallTimeout = time.Second
	t.Cleanup(func() { providerDiscoveryStallTimeout = old })
	editor, cli := t.TempDir(), t.TempDir()
	dbtest.WriteAntigravityTitleTranscript(t, editor, "hello")
	testjsonl.WriteAntigravitySummaries(t, cli, nil)
	archive := openTestDB(t)
	e := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{
		parser.AgentAntigravity: {editor}, parser.AgentAntigravityCLI: {cli},
	}, Machine: "host-a"})
	t.Cleanup(e.Close)
	started, release := make(chan struct{}), make(chan struct{})
	factories := e.writer.Sources().ProviderFactories
	factories[parser.AgentAntigravityCLI] = summaryScanFactory{factories[parser.AgentAntigravityCLI], func() { close(started); <-release }}
	done := make(chan SyncStats, 1)
	go func() { done <- e.SyncAll(t.Context(), nil) }()
	select {
	case stats := <-done:
		close(release)
		require.Eventually(t, func() bool { return !e.discovery.pending(parser.AgentAntigravityCLI, []string{cli}) }, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, 1, stats.Synced)
		require.Equal(t, 1, stats.providerFailures)
	case <-time.After(5 * time.Second):
		close(release)
		<-done
		require.FailNow(t, "editor sync waited for CLI summary read")
	}
	select {
	case <-started:
	default:
		require.FailNow(t, "CLI did not read its summary store")
	}
	session, err := archive.GetSession(t.Context(), "antigravity:"+dbtest.AntigravityTitleID)
	require.NoError(t, err)
	require.NotNil(t, session)
}

// stalledDiscoveryProviderFactory builds providers whose Discover blocks in a
// way context cancellation cannot interrupt, like os.ReadDir on a wedged
// volume, until the test releases it.
type stalledDiscoveryProviderFactory struct {
	syncfixture.S3ProviderFactory
	release chan struct{}
	calls   *atomic.Int32
}

func (f stalledDiscoveryProviderFactory) NewProvider(
	parser.ProviderConfig,
) parser.Provider {
	base, ok := f.S3ProviderFactory.NewProvider(
		parser.ProviderConfig{},
	).(syncfixture.S3Provider)
	if !ok {
		panic("unexpected provider type")
	}
	return stalledDiscoveryProvider{
		S3Provider: base,
		release:    f.release,
		calls:      f.calls,
	}
}

type stalledDiscoveryProvider struct {
	syncfixture.S3Provider
	release chan struct{}
	calls   *atomic.Int32
}

func (p stalledDiscoveryProvider) Discover(
	ctx context.Context,
) ([]parser.SourceRef, error) {
	p.calls.Add(1)
	<-p.release
	return p.S3Provider.Discover(ctx)
}

func newStalledDiscoveryEngine(
	t *testing.T,
) (e *Engine, release chan struct{}, calls *atomic.Int32) {
	t.Helper()
	old := providerDiscoveryStallTimeout
	providerDiscoveryStallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { providerDiscoveryStallTimeout = old })

	release = make(chan struct{})
	calls = new(atomic.Int32)
	const root = "s3://bucket/remote-box/raw/claude"
	inner := syncfixture.S3ProviderFactory{URI: root + "/proj/session.jsonl"}
	factory := stalledDiscoveryProviderFactory{inner, release, calls}
	e = NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine: "central",
		ProviderFactories: []parser.ProviderFactory{
			factory,
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(e.Close)
	return e, release, calls
}

type discoveryPass struct {
	files    []parser.DiscoveredFile
	failures []providerDiscoveryFailure
}

// runDiscoveryPass runs one discovery pass and fails the test if it does not
// return, which is what a pass blocked on a wedged volume looks like.
func runDiscoveryPass(t *testing.T, e *Engine) discoveryPass {
	t.Helper()
	done := make(chan discoveryPass, 1)
	go func() {
		files, failures, _, err := e.discoverProviderSources(t.Context(), nil, make(map[string]parser.SQLiteContainerState))
		assert.NoError(t, err)
		done <- discoveryPass{files, failures}
	}()
	select {
	case got := <-done:
		return got
	case <-time.After(10 * time.Second):
		require.FailNow(t, "discoverProviderSources did not return while "+
			"a provider's Discover was blocked in an uninterruptible call")
		return discoveryPass{}
	}
}

func TestDiscoverProviderSourcesBoundsStalledProvider(t *testing.T) {
	e, release, _ := newStalledDiscoveryEngine(t)
	t.Cleanup(func() { close(release) })

	got := runDiscoveryPass(t, e)
	assert.Empty(t, got.files)
	require.Len(t, got.failures, 1)
	assert.Equal(t, parser.AgentClaude, got.failures[0].agent)
	require.ErrorContains(t, got.failures[0].err, "blocked")
	assert.True(t, e.discovery.pending(parser.AgentClaude, []string{"s3://bucket/remote-box/raw/claude"}),
		"auxiliary source reads must be skipped while discovery is blocked")
}

func TestStalledDiscoveryIsNotRepeatedEveryPass(t *testing.T) {
	e, release, calls := newStalledDiscoveryEngine(t)
	t.Cleanup(func() { close(release) })

	for range 3 {
		got := runDiscoveryPass(t, e)
		require.Len(t, got.failures, 1)
	}
	assert.EqualValues(t, 1, calls.Load(),
		"a blocked volume must cost one in-flight Discover, not one per pass")
}

func TestSlowDiscoveryResultIsKeptForNextPass(t *testing.T) {
	e, release, calls := newStalledDiscoveryEngine(t)

	first := runDiscoveryPass(t, e)
	require.Len(t, first.failures, 1)

	// The volume answers: the slow call finishes, and the next pass uses its
	// result instead of discarding it and starting over.
	close(release)
	require.Eventually(t, func() bool {
		return !e.discovery.pending(parser.AgentClaude, []string{"s3://bucket/remote-box/raw/claude"})
	}, 5*time.Second, 5*time.Millisecond)

	second := runDiscoveryPass(t, e)
	assert.Len(t, second.failures, 1)
	assert.Len(t, second.files, 1)
	assert.EqualValues(t, 1, calls.Load())

	third := runDiscoveryPass(t, e)
	assert.Empty(t, third.failures)
	assert.EqualValues(t, 2, calls.Load())
}

func TestNativeTitleInvalidationSkipsRootListingWhileDiscoveryPending(t *testing.T) {
	var listed atomic.Int32
	for i := range nativeTitleSources {
		if nativeTitleSources[i].agent != parser.AgentAntigravityCLI {
			continue
		}
		orig := nativeTitleSources[i].expandRoots
		nativeTitleSources[i].expandRoots = func(root string) ([]string, error) {
			listed.Add(1)
			return orig(root)
		}
		t.Cleanup(func() { nativeTitleSources[i].expandRoots = orig })
	}
	root := t.TempDir()
	e := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravityCLI: {root},
		},
		Machine: "central",
	})
	t.Cleanup(e.Close)
	var stats SyncStats

	// Invalidation runs before the pass's bounded discovery, so it must
	// not list roots at all.
	e.invalidateNativeTitleCache(nil)
	require.Zero(t, listed.Load(), "invalidation must not list roots")

	e.discovery.mu.Lock()
	e.discovery.init()
	e.discovery.inflight["blocked"] = &discoveryAttempt{
		agent: parser.AgentAntigravityCLI,
		roots: []string{root},
		done:  make(chan struct{}),
	}
	e.discovery.mu.Unlock()
	require.True(t, e.discovery.pending(parser.AgentAntigravityCLI, []string{root}))

	e.reconcileNativeTitlesLocked(t.Context(), &stats)
	assert.Zero(t, listed.Load(),
		"a root whose discovery is blocked must not be listed under the sync lock")

	// A root replaced after the stall is not blocked by the old call.
	replacement := t.TempDir()
	assert.False(t, e.discovery.pending(parser.AgentAntigravityCLI, []string{replacement}))

	// Control: once discovery answers, the next reconcile lists the root.
	e.discovery.mu.Lock()
	close(e.discovery.inflight["blocked"].done)
	e.discovery.mu.Unlock()
	e.reconcileNativeTitlesLocked(t.Context(), &stats)
	assert.EqualValues(t, 1, listed.Load())
}

func TestStalledOpenCodeCaptureDoesNotBlockSync(t *testing.T) {
	path, _ := newCompositeContainerTestDB(t)
	roots := []string{filepath.Dir(path)}
	e := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: roots}, Machine: "host-a",
	})
	t.Cleanup(e.Close)
	old, stat := providerDiscoveryStallTimeout, sourcefile.StatSQLiteContainerState
	t.Cleanup(func() { providerDiscoveryStallTimeout, sourcefile.StatSQLiteContainerState = old, stat })
	providerDiscoveryStallTimeout = time.Second
	release := make(chan struct{})
	var calls atomic.Int32
	sourcefile.StatSQLiteContainerState = func(path string) (parser.SQLiteContainerState, bool) {
		calls.Add(1)
		<-release
		return stat(path)
	}
	done := make(chan SyncStats, 1)
	go func() { done <- e.SyncAll(t.Context(), nil) }()
	select {
	case stats := <-done:
		assert.Equal(t, 1, stats.providerFailures)
		assert.Len(t, runDiscoveryPass(t, e).failures, 1)
		assert.EqualValues(t, 1, calls.Load())
	case <-time.After(5 * time.Second):
		close(release)
		<-done
		require.FailNow(t, "full sync waited for the container snapshot")
	}
	close(release)
	require.Eventually(t, func() bool { return !e.discovery.pending(parser.AgentOpenCode, roots) }, 5*time.Second, 10*time.Millisecond)
	require.Empty(t, runDiscoveryPass(t, e).failures)
	assert.EqualValues(t, 2, calls.Load(), "a late capture is not a completed listing")
}

func discoverForTest(t *testing.T, g *discoveryGuard, p parser.Provider, root string, pre map[string]parser.SQLiteContainerState) ([]parser.SourceRef, error) {
	t.Helper()
	results, err := g.discoverAll(t.Context(), []discoveryRequest{{agent: parser.AgentClaude, roots: []string{root}, plan: discoveryPlan{
		capture: func() map[string]parser.SQLiteContainerState { return pre },
		prepare: func(map[string]parser.SQLiteContainerState) error { return nil },
		list: func(ctx context.Context, result *discoveryResult) {
			result.provider = p
			result.sources, result.err = p.Discover(ctx)
		},
	}}})
	require.NoError(t, err)
	return results[0].sources, results[0].err
}

func newStalledGuardProvider(
	release chan struct{}, calls *atomic.Int32,
) parser.Provider {
	return stalledDiscoveryProviderFactory{
		syncfixture.S3ProviderFactory{URI: "s3://bucket/box/raw/claude/p/s.jsonl"},
		release, calls,
	}.NewProvider(parser.ProviderConfig{})
}

func TestDiscoveryGuardDoesNotShareAcrossRootSets(t *testing.T) {
	old := providerDiscoveryStallTimeout
	providerDiscoveryStallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { providerDiscoveryStallTimeout = old })

	release := make(chan struct{})
	calls := new(atomic.Int32)
	t.Cleanup(func() { close(release) })
	var g discoveryGuard
	t.Cleanup(g.close)
	p := newStalledGuardProvider(release, calls)

	_, err := discoverForTest(t, &g, p, "/stalled", nil)
	require.ErrorContains(t, err, "blocked")
	_, err = discoverForTest(t, &g, p, "/stalled", nil)
	require.ErrorContains(t, err, "blocked")
	require.EqualValues(t, 1, calls.Load(), "same roots must not repeat the call")

	// A different root set must get its own call, not the stalled one's fate.
	_, err = discoverForTest(t, &g, p, "/replacement", nil)
	require.ErrorContains(t, err, "blocked")
	assert.EqualValues(t, 2, calls.Load(),
		"a replaced folder must not wait behind a stalled one")
}

func TestDiscoveryGuardCancelsListingOnCallerDeadline(t *testing.T) {
	t.Parallel()
	var g discoveryGuard
	t.Cleanup(g.close)
	started, stopped := make(chan struct{}), make(chan struct{})
	req := discoveryRequest{agent: parser.AgentClaude, roots: []string{"/r"}, plan: discoveryPlan{
		list: func(ctx context.Context, result *discoveryResult) {
			close(started)
			<-ctx.Done()
			close(stopped)
		},
	}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() { g.discoverAll(ctx, []discoveryRequest{req}); close(done) }()
	<-started
	<-done
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "discovery did not stop after caller deadline")
	}
}

func TestDiscoveryGuardCancelsListingWithSync(t *testing.T) {
	t.Parallel()
	var g discoveryGuard
	t.Cleanup(g.close)
	started := make(chan struct{})
	var calls atomic.Int32
	p := syncfixture.S3ProviderFactory{URI: "s3://bucket/box/raw/claude/p/s.jsonl"}.NewProvider(parser.ProviderConfig{})
	req := discoveryRequest{agent: parser.AgentClaude, roots: []string{"/r"}, plan: discoveryPlan{
		list: func(ctx context.Context, result *discoveryResult) {
			result.provider = p
			if calls.Add(1) == 1 {
				close(started)
				<-ctx.Done()
				result.err = ctx.Err()
				return
			}
			result.sources, result.err = p.Discover(ctx)
		},
	}}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan struct{})
	go func() { g.discoverAll(ctx, []discoveryRequest{req}); close(done) }()
	<-started
	g.mu.Lock()
	var attempt *discoveryAttempt
	for _, a := range g.inflight {
		attempt = a
	}
	g.mu.Unlock()
	require.NotNil(t, attempt)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "canceled sync did not return")
	}
	select {
	case <-attempt.done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "discovery did not stop after cancellation")
	}
	results, err := g.discoverAll(t.Context(), []discoveryRequest{req})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.NoError(t, results[0].err)
	assert.Len(t, results[0].sources, 1)
	assert.EqualValues(t, 2, calls.Load())
}

func TestDiscoveryGuardDropsLateResultFromOlderContainerSnapshot(t *testing.T) {
	old := providerDiscoveryStallTimeout
	providerDiscoveryStallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { providerDiscoveryStallTimeout = old })

	release := make(chan struct{})
	calls := new(atomic.Int32)
	var g discoveryGuard
	t.Cleanup(g.close)
	p := newStalledGuardProvider(release, calls)
	before := map[string]parser.SQLiteContainerState{"/db": {DBSize: 1}}
	after := map[string]parser.SQLiteContainerState{"/db": {DBSize: 2}}

	_, err := discoverForTest(t, &g, p, "/r", before)
	require.ErrorContains(t, err, "blocked")
	close(release)
	require.Eventually(t, func() bool { return !g.pending(parser.AgentClaude, []string{"/r"}) },
		5*time.Second, 5*time.Millisecond)

	// The database changed while discovery was stalled: the late listing is
	// stale for this pass, so it is discovered again.
	got, err := discoverForTest(t, &g, p, "/r", after)
	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.EqualValues(t, 2, calls.Load())
}

func TestDiscoveryStartsProvidersTogether(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var g discoveryGuard
		var wg sync.WaitGroup
		release := make(chan struct{})
		started := make(chan parser.AgentType, 3)
		done := make(chan []discoveryResult, 1)
		finished := make(chan struct{})
		defer func() {
			close(release)
			<-finished
			synctest.Wait()
			wg.Wait()
			g.close()
		}()
		reqs := make([]discoveryRequest, 0, 3)
		for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex, parser.AgentKiro} {
			reqs = append(reqs, discoveryRequest{agent: agent, roots: []string{string(agent)}, plan: discoveryPlan{list: func(_ context.Context, _ *discoveryResult) {
				wg.Add(1)
				defer wg.Done()
				started <- agent
				if agent != parser.AgentKiro {
					<-release
				}
			}}})
		}
		start := time.Now()
		go func() {
			defer close(finished)
			results, _ := g.discoverAll(t.Context(), reqs)
			done <- results
		}()
		synctest.Wait()
		require.Len(t, started, len(reqs))
		results := <-done
		require.Equal(t, providerDiscoveryStallTimeout, time.Since(start))
		require.Len(t, results, len(reqs))
		require.ErrorContains(t, results[0].err, "blocked")
		require.ErrorContains(t, results[1].err, "blocked")
		require.NoError(t, results[2].err)
	})
}

type growingDiscoveryFactory struct {
	syncfixture.S3ProviderFactory
	release chan struct{}
	calls   *atomic.Int32
	added   *atomic.Bool
}

func (f growingDiscoveryFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return growingDiscoveryProvider{Provider: f.S3ProviderFactory.NewProvider(cfg), release: f.release, calls: f.calls, added: f.added}
}

type growingDiscoveryProvider struct {
	parser.Provider
	release chan struct{}
	calls   *atomic.Int32
	added   *atomic.Bool
}

func (p growingDiscoveryProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	sources, err := p.Provider.Discover(ctx)
	if p.added.Load() {
		second := sources[0]
		second.Key += "2"
		second.DisplayPath += "2"
		sources = append(sources, second)
	}
	if p.calls.Add(1) == 1 {
		<-p.release
	}
	return sources, err
}

func TestLateListingRequiresFreshPass(t *testing.T) {
	e, release, calls := newStalledDiscoveryEngine(t)
	var added atomic.Bool
	root := "s3://bucket/remote-box/raw/claude"
	e.writer.Sources().ProviderFactories[parser.AgentClaude] = growingDiscoveryFactory{syncfixture.S3ProviderFactory{URI: root + "/proj/session.jsonl"}, release, calls, &added}
	require.Len(t, runDiscoveryPass(t, e).failures, 1)
	added.Store(true)
	close(release)
	require.Eventually(t, func() bool { return !e.discovery.pending(parser.AgentClaude, []string{root}) }, 5*time.Second, 5*time.Millisecond)
	late := runDiscoveryPass(t, e)
	require.Len(t, late.failures, 1)
	require.Len(t, late.files, 1)
	fresh := runDiscoveryPass(t, e)
	require.Empty(t, fresh.failures)
	require.Len(t, fresh.files, 2)
}

func TestDiscoveryGuardSharesInflightAcrossSourceMachines(t *testing.T) {
	old := providerDiscoveryStallTimeout
	providerDiscoveryStallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { providerDiscoveryStallTimeout = old })
	release := make(chan struct{})
	var calls atomic.Int32
	var g discoveryGuard
	t.Cleanup(g.close)
	t.Cleanup(func() { close(release) })
	p := newStalledGuardProvider(release, &calls)
	req := discoveryRequest{agent: parser.AgentClaude, roots: []string{"/r"}, sourceMachines: "a", plan: discoveryPlan{list: func(ctx context.Context, result *discoveryResult) {
		result.provider = p
		result.sources, result.err = p.Discover(ctx)
	}}}
	first, err := g.discoverAll(t.Context(), []discoveryRequest{req})
	require.NoError(t, err)
	require.ErrorContains(t, first[0].err, "blocked")
	req.sourceMachines = "b"
	second, err := g.discoverAll(t.Context(), []discoveryRequest{req})
	require.NoError(t, err)
	require.ErrorContains(t, second[0].err, "blocked")
	assert.EqualValues(t, 1, calls.Load())
	close(release)
	release = make(chan struct{})
	require.Eventually(t, func() bool { return !g.pending(parser.AgentClaude, []string{"/r"}) }, 5*time.Second, 5*time.Millisecond)
	third, err := g.discoverAll(t.Context(), []discoveryRequest{req})
	require.NoError(t, err)
	require.NoError(t, third[0].err)
	assert.False(t, third[0].late)
	assert.EqualValues(t, 2, calls.Load())
}

type blockingFactory struct {
	parser.ProviderFactory
	release <-chan struct{}
	calls   *atomic.Int32
}

func (f blockingFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return blockingProvider{Provider: f.ProviderFactory.NewProvider(cfg), release: f.release, calls: f.calls}
}

type blockingProvider struct {
	parser.Provider
	release <-chan struct{}
	calls   *atomic.Int32
}

func (p blockingProvider) Discover(ctx context.Context) ([]parser.SourceRef, error) {
	p.calls.Add(1)
	<-p.release
	return p.Provider.Discover(ctx)
}

func TestSyncAllRecoversStalledProvider(t *testing.T) {
	old := providerDiscoveryStallTimeout
	providerDiscoveryStallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { providerDiscoveryStallTimeout = old })
	editor, claude := t.TempDir(), t.TempDir()
	dbtest.WriteAntigravityTitleTranscript(t, editor, "hello")
	project := filepath.Join(claude, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	writeFirstImportClaudeSession(t, project, 0, time.Time{})
	archive := openTestDB(t)
	require.NoError(t, archive.UpsertSession(t.Context(), db.Session{ID: "stored", Agent: "claude", Project: "project", Machine: "host-a"}))
	e := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravity: {editor}, parser.AgentClaude: {claude}}, Machine: "host-a"})
	t.Cleanup(e.Close)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var calls atomic.Int32
	factories := e.writer.Sources().ProviderFactories
	factories[parser.AgentClaude] = blockingFactory{factories[parser.AgentClaude], release, &calls}
	first := e.SyncAll(t.Context(), nil)
	require.Equal(t, 1, first.providerFailures)
	require.Equal(t, 1, first.Synced)
	stored, err := archive.GetSession(t.Context(), "stored")
	require.NoError(t, err)
	require.NotNil(t, stored)
	healthy, err := archive.GetSession(t.Context(), "antigravity:"+dbtest.AntigravityTitleID)
	require.NoError(t, err)
	require.NotNil(t, healthy)
	second := e.SyncAll(t.Context(), nil)
	require.Equal(t, 1, second.providerFailures)
	require.EqualValues(t, 1, calls.Load())
	close(release)
	release = make(chan struct{})
	require.Eventually(t, func() bool { return !e.discovery.pending(parser.AgentClaude, []string{claude}) }, 5*time.Second, 5*time.Millisecond)
	late := e.SyncAll(t.Context(), nil)
	require.Equal(t, 1, late.providerFailures)
	require.Equal(t, 1, late.Synced)
	recovered, err := archive.GetSession(t.Context(), "session-000")
	require.NoError(t, err)
	require.NotNil(t, recovered)
	clean := e.SyncAll(t.Context(), nil)
	require.Zero(t, clean.providerFailures)
	require.EqualValues(t, 2, calls.Load())
}
