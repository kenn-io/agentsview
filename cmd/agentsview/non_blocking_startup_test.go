package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/agentsview/internal/vector"
	"go.kenn.io/kit/embedlocal"
)

func TestDeferredLiveVectorServingDoesNotBlockStartup(t *testing.T) {
	clitest.SetTestHome(t, t.TempDir())
	dir := clitest.DataDir(t)
	require.NoError(t, embedlocal.RecordChoice())
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))

	inspectEntered := make(chan struct{})
	inspectRelease := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(inspectRelease) }) }
	t.Cleanup(release)

	oldInstall := vectors.InstallLocalEmbeddings
	t.Cleanup(func() { vectors.InstallLocalEmbeddings = oldInstall })
	vectors.InstallLocalEmbeddings = func(ctx context.Context, _ embedlocal.InstallOptions) (embedlocal.Installation, error) {
		enteredOnce.Do(func() { close(inspectEntered) })
		select {
		case <-inspectRelease:
			return embedlocal.Installation{}, errors.New("model missing")
		case <-ctx.Done():
			return embedlocal.Installation{}, ctx.Err()
		}
	}

	// Constructor returns immediately without touching local embeddings or vectors.db.
	owner, err := vectors.NewDeferredLiveVectorServing(t.Context(), cfg, database, nil, config.LoadReadOnly)
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close()) }()

	// Disabled vector serving must NOT report Busy before startup finishes so
	// EmbeddingsSettings renders Disabled instead of spinning.
	status, err := owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.False(t, status.Busy, "disabled vector serving must not report Busy before startup finishes")

	owner.Start()
	select {
	case <-inspectEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "deferred vector startup did not begin in background")
	}

	// Status remains responsive and non-blocking while background init is blocked.
	status, err = owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.False(t, status.Busy)

	release()
	owner.WaitStartup()

	status, err = owner.SetupStatus(t.Context())
	require.NoError(t, err)
	assert.False(t, status.Busy)
}

type startupReadFactory struct {
	parser.ProviderFactory
	liveEntered chan struct{}
	liveRelease <-chan struct{}
	liveParsed  chan struct{}
	batchGate   *startupBatchGate
}

func (f startupReadFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return startupReadProvider{Provider: f.ProviderFactory.NewProvider(cfg), liveEntered: f.liveEntered, liveRelease: f.liveRelease, liveParsed: f.liveParsed, batchGate: f.batchGate}
}

// startupBatchGate leaves later reads pending after the live handoff.
type startupBatchGate struct {
	firstRelease <-chan struct{}
	firstEntered chan struct{}
	laterRelease <-chan struct{}
	firstWorkers int32
	batchReads   atomic.Int32
}

type startupReadProvider struct {
	parser.Provider
	liveEntered chan struct{}
	liveRelease <-chan struct{}
	liveParsed  chan struct{}
	batchGate   *startupBatchGate
}

func (p startupReadProvider) DiscoverEach(ctx context.Context, visit func(parser.SourceRef) error) error {
	discover := p.Provider.(parser.StreamingDiscoverer).DiscoverEach
	var rest []parser.SourceRef
	if err := discover(ctx, func(src parser.SourceRef) error {
		if filepath.Base(src.DisplayPath) == "session-aaa.json" {
			return visit(src)
		}
		rest = append(rest, src)
		return nil
	}); err != nil {
		return err
	}
	for _, src := range rest {
		if err := visit(src); err != nil {
			return err
		}
	}
	return nil
}

func (p startupReadProvider) SourceForReconciliation(ctx context.Context, path, project string) (parser.SourceRef, bool, error) {
	return p.Provider.(parser.ReconciliationSourceResolver).SourceForReconciliation(ctx, path, project)
}

func (p startupReadProvider) Parse(ctx context.Context, req parser.ParseRequest) (parser.ParseOutcome, error) {
	if filepath.Base(req.Source.DisplayPath) != "session-aaa.json" {
		if strings.HasPrefix(filepath.Base(req.Source.DisplayPath), "session-batch-") {
			if p.batchGate.batchReads.Add(1) <= p.batchGate.firstWorkers {
				p.batchGate.firstEntered <- struct{}{}
				select {
				case <-p.batchGate.firstRelease:
				case <-ctx.Done():
				}
			} else {
				select {
				case <-p.batchGate.laterRelease:
				case <-ctx.Done():
				}
			}
		}
		return p.Provider.Parse(ctx, req)
	}
	select {
	case p.liveEntered <- struct{}{}:
	default:
	}
	select {
	case <-p.liveRelease:
	case <-ctx.Done():
	}
	outcome, err := p.Provider.Parse(ctx, req)
	select {
	case p.liveParsed <- struct{}{}:
	default:
	}
	return outcome, err
}

func TestIncrementalStartupReadsLiveWrite(t *testing.T) {
	runtimetest.IsolateServeTestHome(t)
	dataDir := t.TempDir()
	root := filepath.Join(t.TempDir(), "gemini")
	cfg := config.Config{DataDir: dataDir, DBPath: filepath.Join(dataDir, "sessions.db"), InstallationID: "0123456789abcdef0123456789abcdef", AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
	cfg.Host = "127.0.0.1"
	writeReloadGeminiSession(t, root, "aaa")
	var seed bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &seed))
	// Match internal/sync's worker limit so this holds the full first wave on
	// machines with fewer than eight CPUs, while extra sessions keep startup busy.
	firstWorkers := min(max(runtime.NumCPU(), 2), 8)
	for i := range firstWorkers + 1 {
		writeReloadGeminiSession(t, root, fmt.Sprintf("batch-%02d", i))
	}
	// Make the archived live session eligible for a startup read.
	require.NoError(t, os.WriteFile(reloadGeminiSessionPath(root, "aaa"), []byte(testjsonl.GeminiSessionJSON("aaa", "project", "2026-08-09T10:00:00Z", "2026-08-09T10:01:00Z", []map[string]any{
		testjsonl.GeminiUserMsg("user", "2026-08-09T10:00:00Z", "before restart"),
	})), 0o644))
	liveEntered := make(chan struct{}, 1)
	liveRelease, firstRelease := make(chan struct{}), make(chan struct{})
	releaseLive := sync.OnceFunc(func() { close(liveRelease) })
	defer releaseLive()
	releaseFirst := sync.OnceFunc(func() { close(firstRelease) })
	defer releaseFirst()
	factory, ok := providers.FactoryByType(parser.AgentGemini)
	require.True(t, ok)
	liveParsed := make(chan struct{}, 1)
	laterRelease := make(chan struct{})
	releaseLater := sync.OnceFunc(func() { close(laterRelease) })
	defer releaseLater()
	gate := &startupBatchGate{firstRelease: firstRelease, firstEntered: make(chan struct{}, firstWorkers), laterRelease: laterRelease, firstWorkers: int32(firstWorkers)}
	path := reloadGeminiSessionPath(root, "aaa")
	watchersEntered, watchersRelease := make(chan struct{}), make(chan struct{})
	releaseWatchers := sync.OnceFunc(func() { close(watchersRelease) })
	defer releaseWatchers()
	var ingestion *daemonIngestion
	base := startRestartServe(t, cfg, serveOptions{
		providerFactories: []parser.ProviderFactory{startupReadFactory{ProviderFactory: factory, liveEntered: liveEntered, liveRelease: liveRelease, liveParsed: liveParsed, batchGate: gate}},
		configureIngestion: func(d *daemonIngestion) {
			ingestion = d
			d.startWatchersFn = func(c config.Config) *ingestionWatchers {
				close(watchersEntered)
				<-watchersRelease
				return d.startWatchers(c)
			}
		},
	})
	select {
	case <-watchersEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "watcher setup did not start")
	}
	select {
	case <-liveEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "startup did not start reading the live session")
	}
	releaseLive()
	select {
	case <-liveParsed:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "startup did not finish reading the live session")
	}
	for range firstWorkers {
		select {
		case <-gate.firstEntered:
		case <-time.After(10 * time.Second):
			require.FailNow(t, "startup did not fill the first batch")
		}
	}
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.GeminiSessionJSON("aaa", "project", "2026-08-09T10:00:00Z", "2026-08-09T10:02:00Z", []map[string]any{
		testjsonl.GeminiUserMsg("user", "2026-08-09T10:00:00Z", "hello from live"),
		testjsonl.GeminiUserMsg("user", "2026-08-09T10:02:00Z", "new live message"),
	})), 0o644))
	releaseWatchers()
	require.Eventually(t, func() bool {
		ingestion.mu.Lock()
		defer ingestion.mu.Unlock()
		return ingestion.watchers != nil && !ingestion.engine.StartupReconciled()
	}, 10*time.Second, 10*time.Millisecond, "monitoring must attach while startup is still pending")
	response := make(chan struct {
		status int
		body   []byte
		err    error
	}, 1)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/sessions/gemini:aaa/messages", nil)
	require.NoError(t, err)
	request.Header.Set("Origin", base)
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	go func() {
		resp, err := client.Do(request)
		result := struct {
			status int
			body   []byte
			err    error
		}{err: err}
		if err == nil {
			result.status = resp.StatusCode
			result.body, result.err = io.ReadAll(resp.Body)
			result.err = errors.Join(result.err, resp.Body.Close())
		}
		response <- result
	}()
	// The daemon registers the refresh before its goroutine queues for the lock.
	// Releasing workers in that gap lets startup admit the blocked final read,
	// so the request exhausts its refresh budget and returns archived messages.
	require.Eventually(t, ingestion.engine.LiveSyncWaiting, 10*time.Second, 10*time.Millisecond)
	releaseFirst()
	result := <-response
	require.NoError(t, result.err)
	require.Equal(t, http.StatusOK, result.status)
	require.Contains(t, string(result.body), "new live message")
	require.Contains(t, restartGet(t, base+"/api/v1/sync/status"), `"startup_pending":true`)
}

func TestStartupSessionRefreshSkipsLockForCurrentTranscript(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	root := filepath.Join(dir, "source")
	cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}
	const id = "startup-session"
	path := filepath.Join(root, "project", id+".jsonl")
	dbtest.WriteTestFile(t, path, []byte(testjsonl.ClaudeUserJSON("first", "2026-01-01T00:00:00Z")+"\n"))
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := agentsync.NewEngine(ctx, database, agentsync.EngineConfig{AgentDirs: cfg.AgentDirs})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	ingestion := newDaemonIngestionDeferred(ctx, cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
	t.Cleanup(ingestion.Stop)

	// A forced sync would queue here even for an unchanged transcript.
	require.NoError(t, engine.RunExclusive(func() error {
		done := ingestion.sessionRefresh(id)
		require.Eventually(t, func() bool {
			select {
			case <-done:
				return true
			default:
				return engine.LiveSyncWaiting()
			}
		}, 10*time.Second, 10*time.Millisecond)
		require.False(t, engine.LiveSyncWaiting())
		return nil
	}))
}

func TestStartupSessionRefreshDuringScopedUpgrade(t *testing.T) {
	runtimetest.IsolateServeTestHome(t)
	cfg := clitest.ConfigWithClaudeFixture(t)
	const id = "upgrade-session"
	path := writeRestartSession(t, cfg, id)
	const unchanged = "unchanged-session"
	writeRestartSession(t, cfg, unchanged)
	var seed bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &seed))
	clitest.PromoteScopedUpgrade(t, cfg.DBPath)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-02T00:00:03Z", "while closed").String())
	require.NoError(t, errors.Join(err, f.Close()))

	database, _ := openTestWriteDB(t, cfg)
	require.NoError(t, database.SetSessionDataVersions([]string{id, unchanged}, clitest.ScopedUpgradeFixtureVersion))
	engine := agentsync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	t.Cleanup(engine.Close)
	ingestion := newDaemonIngestionDeferred(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
	t.Cleanup(ingestion.Stop)
	ingestion.RefreshSessionDuringStartupCatchup(t.Context(), unchanged)
	assert.Equal(t, clitest.ScopedUpgradeFixtureVersion, database.GetSessionDataVersion(t.Context(), unchanged))
	ingestion.RefreshSessionDuringStartupCatchup(t.Context(), id)
	session, err := database.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 4, session.MessageCount)
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), id))
}

func TestStartupSessionRefreshSkipsClosedWriter(t *testing.T) {
	t.Parallel()
	cfg := clitest.ConfigWithClaudeFixture(t)
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := agentsync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	t.Cleanup(engine.Close)
	ingestion := newDaemonIngestionDeferred(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
	t.Cleanup(ingestion.Stop)
	require.NoError(t, database.CloseWriter())

	// Hold the sync lock so any refresh started by the request stays queued.
	require.NoError(t, engine.RunExclusive(func() error {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		ingestion.RefreshSessionDuringStartupCatchup(ctx, "session0")
		ingestion.mu.Lock()
		defer ingestion.mu.Unlock()
		assert.Empty(t, ingestion.refreshing)
		return nil
	}))
}

func TestStartupSessionRefreshCatchupGate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending bool
		want    int
	}{
		{name: "settled", want: 1},
		{name: "watcher catch-up pending", pending: true, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, "source")
			cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
			writeReloadGeminiSession(t, root, "aaa")
			database := dbtest.OpenTestDBAt(t, cfg.DBPath)
			engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: cfg.AgentDirs})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			require.True(t, engine.StartupReconciled())
			ingestion := newDaemonIngestionDeferred(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
			defer ingestion.Stop()
			if tc.pending {
				ingestion.StartWatchers()
				require.Eventually(t, func() bool {
					ingestion.mu.Lock()
					defer ingestion.mu.Unlock()
					return ingestion.watchers != nil && ingestion.catchupOnOpen
				}, 10*time.Second, 10*time.Millisecond)
				locked, unlock, released := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				release := sync.OnceFunc(func() { close(unlock) })
				defer release()
				go func() {
					released <- engine.RunExclusive(func() error {
						close(locked)
						<-unlock
						return nil
					})
				}()
				<-locked
				first := ingestion.sessionRefresh("gemini:aaa")
				require.NotNil(t, first)
				assert.Equal(t, first, ingestion.sessionRefresh("gemini:aaa"))
				release()
				require.NoError(t, <-released)
				<-first
			}
			require.NoError(t, os.WriteFile(reloadGeminiSessionPath(root, "aaa"), []byte(testjsonl.GeminiSessionJSON("aaa", "project", "2026-08-09T10:00:00Z", "2026-08-09T10:02:00Z", []map[string]any{
				testjsonl.GeminiUserMsg("user", "2026-08-09T10:00:00Z", "hello from aaa"),
				testjsonl.GeminiUserMsg("user", "2026-08-09T10:02:00Z", "new during watcher catch-up"),
			})), 0o644))
			ingestion.RefreshSessionDuringStartupCatchup(t.Context(), "gemini:aaa")
			after, err := database.GetSessionFull(t.Context(), "gemini:aaa")
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Equal(t, tc.want, after.MessageCount)
			if tc.pending {
				ingestion.OpenWatcherDispatch()
				require.Eventually(t, func() bool {
					ingestion.mu.Lock()
					defer ingestion.mu.Unlock()
					return !ingestion.watcherCatchupPending
				}, 10*time.Second, 10*time.Millisecond)
			}
		})
	}
}

func TestDeferredLiveVectorServingSerializesPauseAndSetupWithStartup(t *testing.T) {
	clitest.SetTestHome(t, t.TempDir())
	dir := clitest.DataDir(t)
	require.NoError(t, embedlocal.RecordChoice())
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))

	inspectEntered := make(chan struct{})
	inspectRelease := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	releaseInspect := func() { releaseOnce.Do(func() { close(inspectRelease) }) }
	t.Cleanup(releaseInspect)

	oldInstall := vectors.InstallLocalEmbeddings
	t.Cleanup(func() { vectors.InstallLocalEmbeddings = oldInstall })
	vectors.InstallLocalEmbeddings = func(ctx context.Context, _ embedlocal.InstallOptions) (embedlocal.Installation, error) {
		enteredOnce.Do(func() { close(inspectEntered) })
		select {
		case <-inspectRelease:
			return embedlocal.Installation{}, errors.New("model missing")
		case <-ctx.Done():
			return embedlocal.Installation{}, ctx.Err()
		}
	}

	owner, err := vectors.NewDeferredLiveVectorServing(t.Context(), cfg, database, server.NewIdleTracker(0, func() {}), config.LoadReadOnly)
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close()) }()

	// Calling Setup before Start runs must not race or overwrite startupDone.
	require.ErrorIs(t, owner.Setup(0), vector.ErrBuildRunning)

	owner.Start()
	select {
	case <-inspectEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "deferred vector startup did not begin")
	}

	// PauseBuilds must wait for deferred startup to finish before acquiring locks.
	waited := make(chan struct{})
	paused := make(chan func(), 1)
	pauseErr := make(chan error, 1)
	go func() {
		rel, _, pErr := owner.PauseBuilds(t.Context(), func() {
			select {
			case <-waited:
			default:
				close(waited)
			}
		})
		if pErr != nil {
			pauseErr <- pErr
			return
		}
		paused <- rel
	}()

	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "PauseBuilds did not wait on pending deferred startup")
	}

	releaseInspect()
	select {
	case rel := <-paused:
		rel()
	case pErr := <-pauseErr:
		require.NoError(t, pErr)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "PauseBuilds did not resume after deferred startup finished")
	}
}

func TestDeferredLiveVectorServingSetupSucceedsWhenStartupEnablesSearch(t *testing.T) {
	clitest.SetTestHome(t, t.TempDir())
	dir := clitest.DataDir(t)
	require.NoError(t, embedlocal.RecordChoice())
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))

	inspectEntered := make(chan struct{})
	inspectRelease := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	releaseInspect := func() { releaseOnce.Do(func() { close(inspectRelease) }) }
	t.Cleanup(releaseInspect)

	oldInstall := vectors.InstallLocalEmbeddings
	t.Cleanup(func() { vectors.InstallLocalEmbeddings = oldInstall })
	vectors.InstallLocalEmbeddings = func(ctx context.Context, _ embedlocal.InstallOptions) (embedlocal.Installation, error) {
		enteredOnce.Do(func() { close(inspectEntered) })
		select {
		case <-inspectRelease:
			return embedlocal.Installation{}, nil
		case <-ctx.Done():
			return embedlocal.Installation{}, ctx.Err()
		}
	}

	owner, err := vectors.NewDeferredLiveVectorServing(t.Context(), cfg, database, server.NewIdleTracker(0, func() {}), config.LoadReadOnly)
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close()) }()

	owner.Start()
	select {
	case <-inspectEntered:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "deferred vector startup did not begin")
	}

	// Setup called while deferred startup is auto-enabling shared local embeddings
	// must wait for startup and return nil rather than failing with 400.
	waited := make(chan struct{})
	setupErr := make(chan error, 1)
	go func() {
		setupErr <- owner.SetupWithWait(0, func() { close(waited) })
	}()
	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "Setup did not wait on pending deferred startup")
	}

	releaseInspect()
	select {
	case err := <-setupErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "Setup did not return after deferred startup auto-enabled search")
	}
	assert.NotNil(t, owner.Manager(""))
}

func TestDeferredLiveVectorServingReplaysEarlyNotifyToScheduler(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID:      "embed-replay-1",
		Project: "demo",
		Machine: "local",
		Agent:   "claude",
	}))
	require.NoError(t, database.ReplaceSessionMessages(ctx, "embed-replay-1", []db.Message{
		{SessionID: "embed-replay-1", Ordinal: 0, Role: "user", Content: "early notification must wake the embedding scheduler"},
	}))

	var embedRequests atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embedRequests.Add(1)
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.UnmarshalRead(r.Body, &req)
		data := make([]map[string]any, max(len(req.Input), 1))
		for i := range data {
			data[i] = map[string]any{"index": i, "embedding": []float32{0.1, 0.2, 0.3}}
		}
		w.Header().Set("Content-Type", "application/json")
		testutil.RespondJSON(t, w, map[string]any{"data": data})
	}))
	t.Cleanup(stub.Close)

	oldDebounce := vectors.EmbedDebounceInterval
	vectors.EmbedDebounceInterval = 10 * time.Millisecond
	t.Cleanup(func() { vectors.EmbedDebounceInterval = oldDebounce })

	cfg := clitest.VectorTestConfig(dataDir)
	runAfterSync := true
	cfg.Vector.Embed.RunAfterSync = &runAfterSync
	cfg.Vector.Embed.BackstopInterval = "-1s"
	srvCfg := cfg.Vector.Embeddings.Servers["local"]
	srvCfg.Endpoint = stub.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = srvCfg

	owner, err := vectors.NewDeferredLiveVectorServing(ctx, cfg, database, nil, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close()) }()

	// Enabled vector serving reports Busy and retryable ErrSemanticTransient until Start finishes.
	status, err := owner.SetupStatus(ctx)
	require.NoError(t, err)
	assert.True(t, status.Busy)
	_, searchErr := database.SearchContent(ctx, db.ContentSearchFilter{Pattern: "early", Mode: "semantic"})
	require.ErrorIs(t, searchErr, db.ErrSemanticTransient)

	// Buffer a sync notification before Start runs.
	owner.Notify(false)
	owner.Start()
	owner.WaitStartup()

	// The replayed Notify must trigger an embedding HTTP request without waiting on the 24h backstop.
	require.Eventually(t, func() bool {
		return embedRequests.Load() > 0
	}, 10*time.Second, 50*time.Millisecond, "replayed Notify must wake the scheduler and hit the embeddings endpoint")
}

func TestDeferredLiveVectorServingRejectsInvalidBackstopInterval(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	cfg := config.Config{DataDir: dir}
	cfg.Vector.Enabled = true
	cfg.Vector.Embed.BackstopInterval = "not-a-duration"

	_, err := vectors.NewDeferredLiveVectorServing(t.Context(), cfg, database, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "backstop_interval")

	for _, valid := range []string{"off", "0s"} {
		t.Run("accepts_"+valid, func(t *testing.T) {
			cfg.Vector.Embed.BackstopInterval = valid
			owner, err := vectors.NewDeferredLiveVectorServing(t.Context(), cfg, database, nil, nil)
			require.NoError(t, err)
			require.NoError(t, owner.Close())
		})
	}
}

func TestDeferredLiveVectorServingCloseBeforeStartAndStartFailure(t *testing.T) {
	t.Run("close before start returns cleanly", func(t *testing.T) {
		dir := t.TempDir()
		database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
		cfg := config.Config{DataDir: dir}

		owner, err := vectors.NewDeferredLiveVectorServing(t.Context(), cfg, database, nil, nil)
		require.NoError(t, err)
		require.NoError(t, owner.Close())
		// Starting after Close must be a safe no-op.
		owner.Start()
		owner.WaitStartup()
	})

	t.Run("background start failure records error and unavailable reason", func(t *testing.T) {
		dir := t.TempDir()
		database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
		cfg := config.Config{DataDir: dir}
		cfg.Vector.Enabled = true
		cfg.Vector.Embed.BackstopInterval = "1h"
		// An invalid embeddings config (no server configured) triggers a SetupVectorServing error in background.
		cfg.Vector.Embeddings.Model = "test-model"

		owner, err := vectors.NewDeferredLiveVectorServing(t.Context(), cfg, database, nil, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, owner.Close()) }()

		assert.Contains(t, owner.UnavailableReason(), "still starting")
		_, err = database.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "hello", Mode: "semantic"})
		require.ErrorIs(t, err, db.ErrSemanticTransient)

		owner.Start()
		owner.WaitStartup()

		status, err := owner.SetupStatus(t.Context())
		require.NoError(t, err)
		assert.False(t, status.Busy)
		assert.NotEmpty(t, status.Error)
		assert.Contains(t, owner.UnavailableReason(), "could not start")

		_, err = database.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "hello", Mode: "semantic"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "could not start")
	})
}

func TestDeferredWatcherInstallCatchesFilesWrittenAfterStartupSync(t *testing.T) {
	for _, tc := range []struct {
		name               string
		openDispatchBefore bool
		sessionID          string
	}{
		{name: "dispatch opened before watcher install finishes", openDispatchBefore: true, sessionID: "gap-session-open"},
		{name: "dispatch opened after watcher install finishes", openDispatchBefore: false, sessionID: "gap-session-closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			geminiDir := filepath.Join(dir, "gemini")
			cfg := config.Config{
				DataDir:                dir,
				DBPath:                 filepath.Join(dir, "sessions.db"),
				SyncInterval:           10 * time.Millisecond,
				BackgroundSyncInterval: 10 * time.Millisecond,
				AgentDirs:              map[parser.AgentType][]string{parser.AgentGemini: {geminiDir}},
			}
			database := dbtest.OpenTestDBAt(t, cfg.DBPath)
			engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
				AgentDirs: cfg.AgentDirs,
			})
			t.Cleanup(engine.Close)

			ingestion := newDaemonIngestionDeferred(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
			defer ingestion.Stop()

			watchEntered := make(chan struct{})
			watchRelease := make(chan struct{})
			var releaseOnce sync.Once
			releaseWatch := func() { releaseOnce.Do(func() { close(watchRelease) }) }
			t.Cleanup(releaseWatch)

			ingestion.startWatchersFn = func(c config.Config) *ingestionWatchers {
				close(watchEntered)
				<-watchRelease
				return ingestion.startWatchers(c)
			}

			ingestion.StartWatchers()
			select {
			case <-watchEntered:
			case <-time.After(10 * time.Second):
				require.FailNow(t, "deferred watcher registration did not start")
			}

			_ = engine.SyncAll(t.Context(), nil)
			if tc.openDispatchBefore {
				ingestion.OpenWatcherDispatch()
				// While watcher installation has not finished, FlushChanges
				// must report incomplete coverage so CLI sync falls back to a
				// full pass instead of returning success with missed files.
				flushed, flushErr := ingestion.FlushChanges(t.Context())
				require.NoError(t, flushErr)
				assert.False(t, flushed, "FlushChanges must return false before deferred watchers are installed")
			}

			// Write a session file in the gap after startup sync completed and before
			// recursive watch registration finished.
			writeReloadGeminiSession(t, geminiDir, tc.sessionID)
			require.False(t, sessionImported(t, database, "gemini:"+tc.sessionID))

			releaseWatch()
			// Wait until StartWatchers finishes installWatchersLocked so the
			// openDispatchBefore=false subtest always exercises delayed catch-up.
			ingestion.applying.Wait()
			if !tc.openDispatchBefore {
				ingestion.OpenWatcherDispatch()
			}

			require.Eventually(t, func() bool {
				return sessionImported(t, database, "gemini:"+tc.sessionID)
			}, 10*time.Second, 50*time.Millisecond, "deferred watcher installation must catch files written after startup sync")
		})
	}
}

func TestDeferredStartupHoldsIdleTrackerUntilInitCompletes(t *testing.T) {
	clitest.SetTestHome(t, t.TempDir())
	dir := clitest.DataDir(t)
	require.NoError(t, embedlocal.RecordChoice())
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	geminiDir := filepath.Join(dir, "gemini")
	cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentGemini: {geminiDir}}
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: cfg.AgentDirs,
	})
	t.Cleanup(engine.Close)

	tests := []struct {
		name        string
		blockWatch  bool
		blockVector bool
	}{
		{name: "watcher_init_blocks_idle", blockWatch: true},
		{name: "vector_init_blocks_idle", blockVector: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				idleFired := make(chan struct{})
				var idleOnce sync.Once
				// Under localModelUsable's one-minute timeout, so the stubbed
				// install call stays blocked while the tracker's timer runs.
				idleTracker := server.NewIdleTracker(10*time.Second, func() {
					idleOnce.Do(func() { close(idleFired) })
				})
				idleTracker.Touch()

				inspectEntered := make(chan struct{})
				inspectRelease := make(chan struct{})
				var inspectEnteredOnce, inspectReleaseOnce sync.Once
				releaseInspect := func() { inspectReleaseOnce.Do(func() { close(inspectRelease) }) }
				defer releaseInspect()
				if !tc.blockVector {
					releaseInspect()
				}

				oldInstall := vectors.InstallLocalEmbeddings
				defer func() { vectors.InstallLocalEmbeddings = oldInstall }()
				vectors.InstallLocalEmbeddings = func(ctx context.Context, _ embedlocal.InstallOptions) (embedlocal.Installation, error) {
					inspectEnteredOnce.Do(func() { close(inspectEntered) })
					select {
					case <-inspectRelease:
						return embedlocal.Installation{}, errors.New("model missing")
					case <-ctx.Done():
						return embedlocal.Installation{}, ctx.Err()
					}
				}

				vectorServe, err := vectors.NewDeferredLiveVectorServing(t.Context(), cfg, database, idleTracker, config.LoadReadOnly)
				require.NoError(t, err)
				defer func() { require.NoError(t, vectorServe.Close()) }()

				ingestion := newDaemonIngestionDeferred(t.Context(), cfg, engine, database, idleTracker, nil)
				defer ingestion.Stop()

				watchEntered := make(chan struct{})
				watchRelease := make(chan struct{})
				var watchReleaseOnce sync.Once
				releaseWatch := func() { watchReleaseOnce.Do(func() { close(watchRelease) }) }
				defer releaseWatch()
				if !tc.blockWatch {
					releaseWatch()
				}

				ingestion.startWatchersFn = func(config.Config) *ingestionWatchers {
					close(watchEntered)
					<-watchRelease
					return &ingestionWatchers{
						stopWatcher:   func() {},
						openDispatch:  func() {},
						pauseDispatch: func() {},
						queueRetry:    func(filewatch.WatchBatch) {},
						flushPending:  func(context.Context) error { return nil },
						flushRetry:    func(context.Context) error { return nil },
						poller:        newUnwatchedPollCoordinator(t.Context(), engine, idleTracker, nil),
					}
				}

				// Start both deferred initializers before launching idleTracker.Run, matching main.go.
				vectorServe.Start()
				ingestion.StartWatchers()

				runCtx, cancelRun := context.WithCancel(t.Context())
				runDone := make(chan struct{})
				go func() {
					defer close(runDone)
					idleTracker.Run(runCtx)
				}()
				defer func() {
					cancelRun()
					<-runDone
				}()

				<-inspectEntered
				<-watchEntered
				if !tc.blockVector {
					vectorServe.WaitStartup()
				}
				if !tc.blockWatch {
					ingestion.applying.Wait()
				}
				synctest.Wait()

				// Advance past the idle timeout while only the selected initializer holds its lease.
				time.Sleep(20 * time.Second)
				synctest.Wait()
				select {
				case <-idleFired:
					require.FailNow(t, "idle tracker fired while deferred initialization was still active")
				default:
				}

				// Once the blocked initializer completes, advancing the idle window fires shutdown.
				if tc.blockWatch {
					releaseWatch()
					ingestion.applying.Wait()
				}
				if tc.blockVector {
					releaseInspect()
					vectorServe.WaitStartup()
				}
				time.Sleep(10 * time.Second)
				synctest.Wait()
				select {
				case <-idleFired:
				default:
					require.FailNow(t, "idle tracker did not fire after deferred initialization completed")
				}
			})
		})
	}
}

func TestReplicaServeReachesReadinessBeforeStartBackgroundCompletes(t *testing.T) {
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "sessions.db"))
	ln, port := clitest.ListenLoopback(t)
	cfg := config.Config{
		DataDir: dir,
		Host:    "127.0.0.1",
		Port:    port,
	}
	srv := server.New(cfg, database, nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	bgStarted := make(chan struct{})
	bgRelease := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(bgRelease) }) }
	t.Cleanup(release)

	// startStoreBackground blocks synchronously until bgRelease closes. If
	// runPreparedReplicaServe invoked startStoreBackground before starting the
	// HTTP server on ln, the /api/ping request below would block forever
	// because http.Serve would never run while startStoreBackground is blocked.
	startup := replicaServeStartup{
		cfg:    cfg,
		ctx:    ctx,
		rtOpts: daemonctl.ServeRuntimeOptions{Mode: "pg-serve", Listener: ln},
		srv:    srv,
		cleanup: func() {
			cancel()
		},
		startStoreBackground: func() {
			close(bgStarted)
			select {
			case <-bgRelease:
			case <-ctx.Done():
			}
		},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- runPreparedReplicaServe("pg", startup)
	}()

	select {
	case <-bgStarted:
	case err := <-errCh:
		require.FailNowf(t, "replica serve exited early", "err=%v", err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "replica serve did not reach readiness and invoke startStoreBackground")
	}

	// HTTP /api/ping must answer 200 OK while startStoreBackground is still
	// synchronously blocked, proving HTTP serving started before it.
	reqCtx, reqCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer reqCancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+ln.Addr().String()+"/api/ping", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	release()
	cancel()
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			require.NoError(t, err)
		}
	case <-time.After(10 * time.Second):
		require.FailNow(t, "replica serve did not shut down cleanly")
	}
}
