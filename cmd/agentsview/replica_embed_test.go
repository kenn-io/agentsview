package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/archivepush"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/storage"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/vector"
)

// embedPushReplica is a PostgreSQL-named replica whose pusher exports the
// vector source the push hands it, the way the real vector phase does.
type embedPushReplica struct {
	clitest.RecipeProvider
	mu           stdsync.Mutex
	events       []string
	opens        int
	pushed       []storage.VectorGenerationInfo
	planned      []storage.VectorGenerationInfo
	skipped      []bool
	source       storage.VectorPushSource
	sessions     []db.Session
	options      []storage.PushOptions
	reopen       bool
	beforeReopen func()
	beforeExport func() error
}

func (r *embedPushReplica) record(event string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *embedPushReplica) setGenerations(gens []storage.VectorGenerationInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Gens = gens
}

func (r *embedPushReplica) VectorGenerations(
	context.Context, storage.ReplicaStore,
) ([]storage.VectorGenerationInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Gens, nil
}

func (r *embedPushReplica) OpenStore(context.Context, storage.ReplicaTarget) (storage.ReplicaStore, error) {
	r.mu.Lock()
	r.opens++
	r.mu.Unlock()
	return embedRecipeStore{}, nil
}

func (r *embedPushReplica) NewPusher(
	_ context.Context, _ storage.ReplicaTarget, archive *archivedb.DB, opts storage.PusherOptions,
) (storage.Pusher, error) {
	r.record("connect")
	r.source = opts.VectorSource
	return &embedExportSpy{replica: r, archive: archive}, nil
}

type embedRecipeStore struct{ storage.ReplicaStore }

func (embedRecipeStore) Close() error { return nil }

// embedExportSpy observes the source boundary after the session phase.
type embedExportSpy struct {
	replica *embedPushReplica
	archive *archivedb.DB
}

func (p *embedExportSpy) EnsureSchema(context.Context) error { return nil }

func (p *embedExportSpy) PushWithOptions(ctx context.Context, opts storage.PushOptions, _ func(storage.PushProgress)) (storage.PushResult, error) {
	p.replica.record("push")
	p.replica.options = append(p.replica.options, opts)
	page, err := p.archive.ListSessions(ctx, db.SessionFilter{})
	if err != nil {
		return storage.PushResult{}, err
	}
	p.replica.sessions = page.Sessions
	res := storage.PushResult{SessionsPushed: len(page.Sessions)}
	if p.replica.beforeExport != nil {
		if err := p.replica.beforeExport(); err != nil {
			return res, err
		}
	}
	// With reopen set, the vector phase runs twice, the way a re-entered
	// phase would prepare and export again.
	for attempt := 0; ; attempt++ {
		if preparer, ok := p.replica.source.(storage.VectorExportPreparer); ok {
			planned, building, err := preparer.PlannedGeneration(ctx)
			if err != nil {
				return res, err
			}
			if building {
				p.replica.planned = append(p.replica.planned, planned)
			}
			if err := preparer.PrepareExport(ctx); err != nil {
				return res, err
			}
		}
		export, ok, err := p.replica.source.BeginExport(ctx, nil)
		if err != nil && !errors.Is(err, storage.ErrVectorSourceNotReady) {
			return res, err
		}
		res.Vectors.Skipped = !ok
		if ok {
			p.replica.pushed = append(p.replica.pushed, export.Generation())
			if err := export.Close(); err != nil {
				return res, err
			}
		}
		if !p.replica.reopen || attempt == 1 {
			break
		}
		p.replica.beforeReopen()
	}
	p.replica.skipped = append(p.replica.skipped, res.Vectors.Skipped)
	return res, nil
}

func (p *embedExportSpy) Close() error { return nil }

func embedTarget() storage.ConfiguredReplica {
	return storage.ConfiguredReplica{Target: storage.ReplicaTarget{
		URL: "postgres://hub.example/agentsview", PushVectors: true,
	}}
}

func TestReplicaPushEmbedPushesSessionsThenVectors(t *testing.T) {
	for _, adopted := range []bool{false, true} {
		t.Run(fmt.Sprintf("adopted=%v", adopted), func(t *testing.T) {
			replica := &embedPushReplica{}
			endpoint := clitest.NewEmbeddingsStubServer(t, 4)
			handler := endpoint.Config.Handler
			endpoint.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Len(t, replica.sessions, 3, "sessions land before embedding requests")
				handler.ServeHTTP(w, r)
			})
			t.Cleanup(endpoint.Close)
			cfg := clitest.ConfigWithClaudeFixture(t)
			server := config.VectorEmbeddingsServerConfig{
				Endpoint: endpoint.URL + "/v1", BatchSize: 16, Concurrency: 1,
				Timeout: "10s", MaxRetries: 1,
			}
			published := publishedRecipe()
			if adopted {
				cfg.Vector.Embed.BackstopInterval = "24h"
				cfg.DeploymentEmbeddings = &server
				replica.Gens = []storage.VectorGenerationInfo{published}
			} else {
				cfg.Vector = clitest.VectorTestConfig(cfg.DataDir).Vector
				cfg.Vector.Embeddings = clitest.PublishedRecipeConfig("published-model")
				cfg.Vector.Embeddings.Servers = map[string]config.VectorEmbeddingsServerConfig{"local": server}
			}
			backend := &localArchiveWriteBackend{
				appCfg: cfg, database: dbtest.OpenTestDBAt(t, cfg.DBPath),
				ensurePricing: func(context.Context, *archivedb.DB) error { return nil },
			}
			var result storage.PushResult
			var err error
			clitest.CaptureStdout(t, func() {
				result, err = backend.ReplicaPush(t.Context(), replica, embedTarget(), ReplicaPushConfig{Embed: true}, nil, nil)
			})
			require.NoError(t, err)
			assert.Equal(t, 3, result.SessionsPushed)
			assert.False(t, result.Vectors.Skipped)
			assert.Equal(t, []string{"connect", "push"}, replica.events)
			assert.Equal(t, []bool{false}, replica.skipped)
			require.Len(t, replica.pushed, 1)
			assert.Equal(t, published.Fingerprint, replica.pushed[0].Fingerprint)
			require.Len(t, replica.planned, 1, "the push plans the generation before building")
			assert.Equal(t, replica.pushed[0], replica.planned[0],
				"the planned generation is the one the build exports")
			if adopted {
				assert.Nil(t, replica.pushed[0].Params)
			} else {
				assert.Equal(t, published.Params, replica.pushed[0].Params)
			}
			assert.NoFileExists(t, filepath.Join(cfg.DataDir, "config.toml"))
			replica.options = nil
			replica.reopen = true
			replica.beforeReopen = func() {
				// A second build would fail on the write lock held here.
				held, err := runtimestate.TryAcquireNamedLock(cfg.DataDir, runtimestate.VectorsWriteLockFile)
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, held.Close()) })
			}
			clitest.CaptureStdout(t, func() {
				result, err = backend.ReplicaPush(t.Context(), replica, embedTarget(), ReplicaPushConfig{Full: true, Embed: true}, nil, nil)
			})
			require.NoError(t, err)
			assert.Equal(t, 3, result.SessionsPushed)
			require.Len(t, replica.options, 1)
			assert.True(t, replica.options[0].Full)
			assert.Len(t, replica.pushed, 3)
		})
	}
	t.Run("build failure follows session push", func(t *testing.T) {
		cfg := clitest.ConfigWithClaudeFixture(t)
		cfg.Vector = clitest.VectorTestConfig(cfg.DataDir).Vector
		replica := &embedPushReplica{}
		backend := &localArchiveWriteBackend{
			appCfg: cfg, database: dbtest.OpenTestDBAt(t, cfg.DBPath),
			ensurePricing: func(context.Context, *archivedb.DB) error { return nil },
		}
		var result storage.PushResult
		var err error
		clitest.CaptureStdout(t, func() {
			result, err = backend.ReplicaPush(t.Context(), replica, embedTarget(), ReplicaPushConfig{Embed: true}, nil, nil)
		})
		require.ErrorContains(t, err, "building embeddings")
		assert.Equal(t, []string{"connect", "push"}, replica.events)
		assert.Equal(t, 3, result.SessionsPushed)
		cfg.PG = config.PGConfig{URL: embedTarget().Target.URL, MachineName: "test-machine"}
		replica.Replica = pgReplica{}
		output := clitest.CaptureStdout(t, func() {
			err = runReplicaPushTarget(t.Context(), replica, backend, cfg, ReplicaPushConfig{Embed: true}, storage.ReplicaTargetRef{})
		})
		require.ErrorContains(t, err, "building embeddings")
		assert.Contains(t, output, "Pushed 3 sessions, 0 messages")
	})
	t.Run("published recipes=0 fails before local work", func(t *testing.T) {
		cfg := clitest.ConfigWithClaudeFixture(t)
		cfg.DeploymentEmbeddings = clitest.DeploymentRecipeConfig().DeploymentEmbeddings
		replica := &embedPushReplica{}
		archive := dbtest.OpenTestDBAt(t, cfg.DBPath)
		backend := &localArchiveWriteBackend{
			appCfg: cfg, database: archive,
			ensurePricing: func(context.Context, *archivedb.DB) error { return nil },
		}
		var result storage.PushResult
		var err error
		clitest.CaptureStdout(t, func() {
			result, err = backend.ReplicaPush(t.Context(), replica, embedTarget(), ReplicaPushConfig{Embed: true}, nil, nil)
		})
		require.ErrorContains(t, err, "semantic recipe adoption requires exactly one")
		assert.Empty(t, replica.events, "the push never connects")
		assert.Zero(t, result.SessionsPushed)
		page, err := archive.ListSessions(t.Context(), db.SessionFilter{})
		require.NoError(t, err)
		assert.Empty(t, page.Sessions, "the local sync never runs")
	})
}

func TestReplicaWatchEmbedRetriesAfterWriteLockClears(t *testing.T) {
	cfg := clitest.VectorTestConfig(t.TempDir())
	endpoint := clitest.NewEmbeddingsStubServer(t, cfg.Vector.Embeddings.Dimension)
	t.Cleanup(endpoint.Close)
	server := cfg.Vector.Embeddings.Servers["local"]
	server.Endpoint = endpoint.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = server
	cfg.Vector.Embed.BackstopInterval = "1s"
	// Only the message store's backstop build is under test; a recall build on
	// the same tick would contend for vectors.db.
	cfg.Vector.Embed.Recall = false
	archive := dbtest.OpenTestDBAt(t, cfg.DBPath)
	dbtest.SeedSessionWithMessages(t, archive, "s1", "project",
		[]db.Message{dbtest.UserMsg("s1", 0, "content after the lock clears")},
		func(s *db.Session) { s.EndedAt = new("2026-01-01T00:00:00Z") })
	held, err := runtimestate.TryAcquireNamedLock(cfg.DataDir, runtimestate.VectorsWriteLockFile)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, held.Close()) })
	embedder, err := newReplicaEmbedder(cfg, &embedPushReplica{}, embedTarget(), archive)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, embedder.Close()) })
	// With an hour-long lock retry, only a start that skips the retry
	// returns within the hang guard.
	oldRetryTimeout := daemonctl.VectorsWriteLockRetryTimeout
	daemonctl.VectorsWriteLockRetryTimeout = time.Hour
	t.Cleanup(func() { daemonctl.VectorsWriteLockRetryTimeout = oldRetryTimeout })
	var startErr error
	clitest.RequireReturns(t, "a start against a held lock", func() {
		startErr = embedder.startScheduler(t.Context())
	})
	require.ErrorIs(t, startErr, errEmbedWriteLockHeld,
		"a held lock fails the start without waiting out the lock retry")
	require.NoError(t, held.Close())
	require.NoError(t, embedder.startScheduler(t.Context()))
	require.Eventually(t, func() bool {
		export, ok, err := embedder.BeginExport(t.Context(), nil)
		if err != nil || !ok {
			return false
		}
		defer func() { assert.NoError(t, export.Close()) }()
		hashes, err := export.SessionDocHashes(t.Context(), nil)
		return err == nil && len(hashes) == 1
	}, 10*time.Second, 10*time.Millisecond)
}

func TestReplicaPushEmbedSettleAfter(t *testing.T) {
	ctx := t.Context()
	endpoint := clitest.NewEmbeddingsStubServer(t, 4)
	t.Cleanup(endpoint.Close)
	cfg := clitest.DeploymentRecipeConfig()
	cfg.DataDir = t.TempDir()
	cfg.DBPath = filepath.Join(cfg.DataDir, "sessions.db")
	cfg.DeploymentEmbeddings.Endpoint = endpoint.URL + "/v1"
	cfg.Vector.Embed.SettleAfter = time.Hour
	archive := dbtest.OpenTestDBAt(t, cfg.DBPath)
	dbtest.SeedSessionWithMessages(t, archive, "s1", "project",
		[]db.Message{dbtest.UserMsg("s1", 0, "initial")},
		func(s *db.Session) { s.EndedAt = new("2026-01-01T00:00:00Z") })
	replica := &embedPushReplica{Gens: []storage.VectorGenerationInfo{publishedRecipe()}}
	prepare := func() *replicaEmbedder {
		t.Helper()
		e, err := newReplicaEmbedder(cfg, replica, embedTarget(), archive)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, e.Close()) })
		e.buildOnPrepare = true
		require.NoError(t, e.PrepareExport(ctx))
		return e
	}
	first := prepare()
	export, ok, err := first.BeginExport(ctx, nil)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, export.Close())
	require.NoError(t, first.Close())

	require.NoError(t, archive.ReplaceSessionMessages(ctx, "s1",
		[]db.Message{dbtest.UserMsg("s1", 0, "edited")}))
	_, _, err = prepare().BeginExport(ctx, nil)
	require.ErrorIs(t, err, storage.ErrVectorSourceNotReady)
}

func TestReplicaWatchEmbedAdoptsPublishedRecipe(t *testing.T) {
	endpoint := clitest.NewEmbeddingsStubServer(t, 4)
	t.Cleanup(endpoint.Close)
	cfg := clitest.DeploymentRecipeConfig()
	cfg.DataDir = t.TempDir()
	cfg.DBPath = filepath.Join(cfg.DataDir, "sessions.db")
	cfg.DeploymentEmbeddings.Endpoint = endpoint.URL + "/v1"
	cfg.Vector.Embed.BackstopInterval = "1s"
	cfg.Vector.Embed.SettleAfter = time.Hour
	archive := dbtest.OpenTestDBAt(t, cfg.DBPath)
	dbtest.SeedSessionWithMessages(t, archive, "s1", "project",
		[]db.Message{dbtest.UserMsg("s1", 0, "watched content")},
		func(s *db.Session) { s.EndedAt = new("2026-01-01T00:00:00Z") })
	replica := &embedPushReplica{}
	embedder, err := newReplicaEmbedder(cfg, replica, embedTarget(), archive)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, embedder.Close()) })
	pusher := testReplicaPusher(archivepush.ReplicaSession{
		Connect: func(ctx context.Context) (storage.Pusher, error) {
			return replica.NewPusher(ctx, storage.ReplicaTarget{}, archive, storage.PusherOptions{VectorSource: embedder})
		},
	})
	t.Cleanup(pusher.session.Close)
	require.NoError(t, pusher.push(t.Context(), reasonStartup, false))
	require.Error(t, embedder.startScheduler(t.Context()))
	assert.Equal(t, []bool{true}, replica.skipped)

	published := publishedRecipe()
	replica.setGenerations([]storage.VectorGenerationInfo{published})
	require.NoError(t, pusher.push(t.Context(), reasonChange, false))
	require.NoError(t, embedder.startScheduler(t.Context()))
	require.NotNil(t, embedder.serving.Scheduler)
	assert.Equal(t, time.Second, embedder.serving.Scheduler.Backstop)
	require.Eventually(t, func() bool {
		export, ok, err := embedder.BeginExport(t.Context(), nil)
		if err != nil || !ok {
			return false
		}
		return export.Close() == nil
	}, 10*time.Second, 10*time.Millisecond)

	replica.setGenerations(nil)
	require.NoError(t, pusher.push(t.Context(), reasonInterval, false))
	require.Len(t, replica.pushed, 1)
	assert.Equal(t, published.Fingerprint, replica.pushed[0].Fingerprint)
	assert.Nil(t, replica.pushed[0].Params)
	assert.Equal(t, []bool{true, true, false}, replica.skipped)
	assert.Equal(t, 2, replica.opens, "failed resolution retries, then stays pinned")

	require.NoError(t, archive.ReplaceSessionMessages(t.Context(), "s1",
		[]db.Message{dbtest.UserMsg("s1", 0, "edited content")}))
	require.Eventually(t, func() bool {
		manager := embedder.serving.Manager
		gens, err := manager.Generations(t.Context())
		status := manager.Status()
		return err == nil && len(gens) == 1 && gens[0].Missing == 1 &&
			!status.Running && status.LastError == "" && status.Total == 0
	}, 10*time.Second, 10*time.Millisecond)
}

func TestReplicaWatchEmbedSpacesRecipeLookups(t *testing.T) {
	cfg := clitest.DeploymentRecipeConfig()
	cfg.DataDir = t.TempDir()
	cfg.DBPath = filepath.Join(cfg.DataDir, "sessions.db")
	archive := dbtest.OpenTestDBAt(t, cfg.DBPath)
	replica := &embedPushReplica{}
	embedder, err := newReplicaEmbedder(cfg, replica, embedTarget(), archive)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, embedder.Close()) })
	embedder.resolveRetry = time.Hour
	var logs bytes.Buffer
	restoreTestLogOutput(t)
	log.SetOutput(&logs)

	embedder.ensureScheduler(t.Context())
	embedder.ensureScheduler(t.Context())
	assert.Equal(t, 1, replica.opens, "no second lookup before resolveRetry elapses")
	assert.Equal(t, 1, strings.Count(logs.String(), "embeddings not started"))

	replica.setGenerations([]storage.VectorGenerationInfo{publishedRecipe()})
	embedder.retryResolveAt = time.Time{}
	embedder.ensureScheduler(t.Context())
	assert.Equal(t, 2, replica.opens)
	require.NotNil(t, embedder.serving.Scheduler)
	assert.Contains(t, logs.String(), "pg watch: embeddings started")
}

func TestReplicaWatchEmbedRunsRecallScheduler(t *testing.T) {
	cfg := clitest.VectorTestConfig(t.TempDir())
	cfg.Vector.Embed.Recall = true
	archive := dbtest.OpenTestDBAt(t, cfg.DBPath)
	embedder, err := newReplicaEmbedder(cfg, &embedPushReplica{}, embedTarget(), archive)
	require.NoError(t, err)
	require.NoError(t, embedder.startScheduler(t.Context()))
	recall := embedder.serving.RecallScheduler
	require.NotNil(t, recall)
	require.Eventually(t, func() bool { return len(recall.Dirty) == 0 },
		10*time.Second, 10*time.Millisecond, "the recall scheduler consumes its startup signal")
	require.NoError(t, embedder.Close())
}

func TestReplicaEmbedderEmitNotifiesRecall(t *testing.T) {
	t.Parallel()
	cfg := clitest.VectorTestConfig(t.TempDir())
	embedder, err := newReplicaEmbedder(cfg, &embedPushReplica{}, embedTarget(), nil)
	require.NoError(t, err)
	notified := 0
	embedder.recallNotify = func() { notified++ }
	embedder.Emit("sync")
	assert.Equal(t, 1, notified)
}

func TestReplicaWatchEmbedKeepsFullVectorRepairAfterStartupFailure(t *testing.T) {
	for _, notReady := range []bool{false, true} {
		name := "startup failure"
		if notReady {
			name = "startup export not ready"
		}
		t.Run(name, func(t *testing.T) {
			replica := &embedPushReplica{}
			endpoint := clitest.NewEmbeddingsStubServer(t, 4)
			t.Cleanup(endpoint.Close)
			cfg := clitest.ConfigWithClaudeFixture(t)
			cfg.Vector.Embed.BackstopInterval = "24h"
			if notReady {
				cfg.Vector.Embed.BackstopInterval = "1s"
			}
			cfg.DeploymentEmbeddings = clitest.DeploymentRecipeConfig().DeploymentEmbeddings
			cfg.DeploymentEmbeddings.Endpoint = endpoint.URL + "/v1"
			archive := dbtest.OpenTestDBAt(t, cfg.DBPath)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var releaseBuild func()
			if notReady {
				replica.setGenerations([]storage.VectorGenerationInfo{publishedRecipe()})
				started := make(chan struct{})
				release := make(chan struct{})
				var once stdsync.Once
				var releaseOnce stdsync.Once
				releaseBuild = func() { releaseOnce.Do(func() { close(release) }) }
				defer releaseBuild()
				handler := endpoint.Config.Handler
				endpoint.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					once.Do(func() { close(started) })
					select {
					case <-release:
						handler.ServeHTTP(w, r)
					case <-r.Context().Done():
					}
				})
				replica.beforeExport = func() error {
					select {
					case <-started:
					case <-time.After(10 * time.Second):
						require.FailNow(t, "scheduler build never reached endpoint")
					}
					_, ok, err := replica.source.BeginExport(ctx, nil)
					require.True(t, err == nil || errors.Is(err, storage.ErrVectorSourceNotReady), "export only skips an unavailable index")
					require.False(t, ok, "startup cannot export while the scheduler is embedding")
					return nil
				}
			} else {
				replica.beforeExport = func() error { return errors.New("startup vector push failed") }
			}
			var loopPush func(context.Context, pushReason, *filewatch.WatchBatch) error
			var recoverPush func()
			backend := &localArchiveWriteBackend{
				appCfg: cfg, database: archive,
				ensurePricing: func(context.Context, *archivedb.DB) error { return nil },
				watchHooks: &archivePushWatchHooks{
					newLoop: func(label string, debounce, interval time.Duration, work func(context.Context, pushReason, *filewatch.WatchBatch) error) (*pushLoop, func()) {
						loopPush = work
						push := work
						if notReady {
							// Watcher dispatch opens before the startup push,
							// so recovery starts when that push returns.
							push = func(c context.Context, r pushReason, batch *filewatch.WatchBatch) error {
								err := work(c, r, batch)
								if r == reasonStartup {
									recoverPush()
								}
								return err
							}
						}
						loop, ticker := newPushLoopWithLabel(label, debounce, interval, push)
						if !notReady {
							loop.after = func(time.Duration) <-chan time.Time {
								recoverPush()
								return nil
							}
						}
						return loop, ticker.Stop
					},
					startupSync: func(ctx context.Context, engine *syncpkg.Engine, full bool) (bool, error) {
						require.True(t, full)
						_, err := runPGWatchStartupSync(ctx, engine, full)
						return true, err
					},
					startWatcher: func(config.Config, *syncpkg.Engine, filewatch.WatchCallback, filewatch.WatcherOptions) (func(), func(), []string) {
						recoverPush = func() {
							defer cancel()
							require.Len(t, replica.options, 1)
							assert.True(t, replica.options[0].Full)
							assert.True(t, replica.options[0].FullVectors)
							assert.Empty(t, replica.pushed)
							assert.Len(t, replica.sessions, 3, "sessions land despite the unavailable vectors")
							if notReady {
								assert.Equal(t, []bool{true}, replica.skipped)
							}
							replica.beforeExport = nil
							embedder := replica.source.(*replicaEmbedder)
							if notReady {
								releaseBuild()
							} else {
								replica.setGenerations([]storage.VectorGenerationInfo{publishedRecipe()})
								require.NoError(t, embedder.resolve(ctx))
								require.NoError(t, embedder.build(ctx))
							}
							require.Eventually(t, func() bool {
								export, ok, err := embedder.BeginExport(ctx, nil)
								return err == nil && ok && export.Close() == nil
							}, 10*time.Second, 10*time.Millisecond)
							require.NoError(t, loopPush(ctx, reasonChange, nil))
							require.Len(t, replica.options, 2)
							assert.False(t, replica.options[1].Full)
							assert.True(t, replica.options[1].FullVectors, "recovery still repairs unchanged chunks")
							assert.False(t, replica.options[1].ScopeVectorsToChangedSessions)
							require.Len(t, replica.pushed, 1)

							require.NoError(t, loopPush(ctx, reasonChange, nil))
							require.Len(t, replica.options, 3)
							assert.False(t, replica.options[2].Full)
							assert.False(t, replica.options[2].FullVectors, "a completed vector phase clears repair")
						}
						return func() {}, func() {}, nil
					},
				},
			}
			clitest.CaptureStdout(t, func() {
				require.NoError(t, backend.ReplicaPushWatch(ctx, replica, embedTarget(), ReplicaPushConfig{Full: true, Embed: true}, nil, nil, time.Hour, time.Hour))
			})
		})
	}
}

func TestReplicaWatchEmbedPushesSessionsWhileBuildWaits(t *testing.T) {
	started := make(chan struct{})
	var once stdsync.Once
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(started) })
		w.Header().Set("Retry-After", "3600")
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	}))
	t.Cleanup(endpoint.Close)
	cfg := clitest.ConfigWithClaudeFixture(t)
	cfg.DeploymentEmbeddings = clitest.DeploymentRecipeConfig().DeploymentEmbeddings
	cfg.DeploymentEmbeddings.Endpoint = endpoint.URL + "/v1"
	cfg.Vector.Embed.BackstopInterval = "1s"
	archive := dbtest.OpenTestDBAt(t, cfg.DBPath)
	replica := &embedPushReplica{Gens: []storage.VectorGenerationInfo{publishedRecipe()}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var push func(context.Context, pushReason, *filewatch.WatchBatch) error
	var engine *syncpkg.Engine
	var afterStartup func()
	backend := &localArchiveWriteBackend{
		appCfg: cfg, database: archive,
		ensurePricing: func(context.Context, *archivedb.DB) error { return nil },
		watchHooks: &archivePushWatchHooks{
			newLoop: func(label string, debounce, interval time.Duration, work func(context.Context, pushReason, *filewatch.WatchBatch) error) (*pushLoop, func()) {
				push = work
				loop, ticker := newPushLoopWithLabel(label, debounce, interval,
					func(c context.Context, r pushReason, batch *filewatch.WatchBatch) error {
						err := work(c, r, batch)
						if r == reasonStartup {
							afterStartup()
						}
						return err
					})
				return loop, ticker.Stop
			},
			startupSync: func(ctx context.Context, engine *syncpkg.Engine, full bool) (bool, error) {
				_, err := runPGWatchStartupSync(ctx, engine, full)
				return false, err
			},
			startWatcher: func(_ config.Config, e *syncpkg.Engine, _ filewatch.WatchCallback, _ filewatch.WatcherOptions) (func(), func(), []string) {
				engine = e
				// Watcher dispatch opens before the startup push, so the
				// scenario starts when that push returns.
				afterStartup = func() {
					// Shutdown ends the scenario even when an assertion below
					// fails, so the test goroutine never waits on a dead watch.
					defer cancel()
					select {
					case <-started:
					case <-time.After(10 * time.Second):
						require.FailNow(t, "build never reached endpoint")
					}
					content := testjsonl.NewSessionBuilder().
						AddClaudeUser("2026-01-01T00:00:00Z", "missed watcher event").
						String()
					require.NoError(t, os.WriteFile(filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "-home-proj0", "interval-session.jsonl"), []byte(content), 0o600))
					// Local sync runs apart from the push, as the sync lane does.
					engine.SyncAll(ctx, nil)
					require.NoError(t, push(ctx, reasonInterval, nil))
					session, err := archive.GetSession(ctx, "interval-session")
					require.NoError(t, err)
					require.NotNil(t, session)
					embedder := replica.source.(*replicaEmbedder)
					require.Len(t, embedder.serving.Scheduler.Dirty, 1)
					release := <-embedder.serving.Scheduler.Dirty
					release()
					require.NoError(t, push(ctx, reasonInterval, nil))
					assert.Empty(t, embedder.serving.Scheduler.Dirty, "interval pushes must leave the build debounce alone")
					assert.Equal(t, []string{"connect", "push", "push", "push"}, replica.events)
				}
				return func() {}, func() {}, nil
			},
		},
	}
	clitest.CaptureStdout(t, func() {
		pushDone := make(chan error, 1)
		go func() {
			pushDone <- backend.ReplicaPushWatch(ctx, replica, embedTarget(), ReplicaPushConfig{Embed: true}, nil, nil, time.Hour, time.Hour)
		}()
		var pushErr error
		select {
		case pushErr = <-pushDone:
			// Both cases can be ready at once; only a return before shutdown
			// is a failure.
			require.Error(t, ctx.Err(), "push watch returned before shutdown")
		case <-ctx.Done():
			// The build waits out an hour-long Retry-After unless shutdown
			// cancels it, so the watch returns within the guard only then.
			select {
			case pushErr = <-pushDone:
			case <-time.After(30 * time.Second): // hang guard; the event is the watch returning
				require.FailNow(t, "shutdown did not cancel the rate-limited build")
			}
		case <-time.After(2 * time.Minute): // hang guard; the event is the startup scenario finishing
			require.FailNow(t, "startup scenario never finished")
		}
		require.NoError(t, pushErr)
	})
}

func TestReplicaPushEmbedUsesLocalWriterWithoutDaemon(t *testing.T) {
	setup := func(t *testing.T) (string, *int) {
		t.Helper()
		dataDir := t.TempDir()
		isolateDeploymentEnv(t)
		t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
		t.Setenv("AGENTSVIEW_NO_DAEMON", "")
		clitest.ClearConfiguredAgentEnvVars(t)
		clitest.IsolateDefaultAgentDirs(t, dataDir)
		restoreTestLogOutput(t)
		starts := 0
		daemontest.StubStartBackgroundServeForTransport(t, func(
			context.Context, *config.Config, time.Duration, bool,
		) (*runtimestate.DaemonRuntime, error) {
			starts++
			return nil, errors.New("pg push --embed must not start a daemon")
		})
		return dataDir, &starts
	}

	t.Run("push connects through the local writer", func(t *testing.T) {
		dataDir, starts := setup(t)
		endpoint := clitest.NewEmbeddingsStubServer(t, 3)
		t.Cleanup(endpoint.Close)
		clitest.WriteTestConfig(t, dataDir, fmt.Sprintf(`
[pg]
url = "postgres://agentsview@127.0.0.1:1/agentsview?connect_timeout=1"
allow_insecure = true

[vector]
enabled = true

[vector.embeddings]
model = "test-model"
dimension = 3

[vector.embeddings.servers.local]
endpoint = %q
`, endpoint.URL+"/v1"))
		dbtest.SeedSessionWithMessages(t, dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db")),
			"s1", "project", []db.Message{dbtest.UserMsg("s1", 0, "local content")},
			func(s *db.Session) { s.EndedAt = new("2026-01-01T00:00:00Z") })

		var err error
		clitest.CaptureStdout(t, func() {
			err = runReplicaPush(t.Context(), pgReplica{}, ReplicaPushConfig{Embed: true}, "")
		})
		require.Error(t, err, "the unreachable hub fails before building")
		require.NotErrorIs(t, err, errEmbedNeedsLocalArchive)
		assert.Zero(t, *starts, "no daemon is started")
		assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dataDir, ""), "no daemon runtime file appears")
	})

	t.Run("watch resolves the local writer", func(t *testing.T) {
		dataDir, starts := setup(t)
		clitest.WriteTestConfig(t, dataDir, `
[pg]
url = "postgres://agentsview@127.0.0.1:1/agentsview"
allow_insecure = true
`)
		// Neither [vector] nor a deployment endpoint: the local writer's
		// embedder rejects the request before the watch loop starts.
		err := runReplicaPushWatch(t.Context(), pgReplica{}, ReplicaPushConfig{Embed: true}, "")
		require.Error(t, err)
		require.NotErrorIs(t, err, errEmbedNeedsLocalArchive)
		assert.Zero(t, *starts)
		assert.Nil(t, runtimestate.FindDaemonRuntime(t.Context(), dataDir, ""))
	})

	for _, watch := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale live daemon watch=%v", watch), func(t *testing.T) {
			dataDir, starts := setup(t)
			clitest.WriteTestConfig(t, dataDir, `
[pg]
url = "postgres://agentsview@127.0.0.1:1/agentsview"
allow_insecure = true
`)
			clitest.SetTestVersion(t, "v1.1.0-2-g123456")
			pushed := 0
			daemon := pushRuntimeServer(t, "/api/v1/push/pg", func(w http.ResponseWriter, _ *http.Request) {
				pushed++
				writeTestJSON(t, w, storage.PushResult{})
			})
			host, port := clitest.SplitTestServerURL(t, daemon.URL)
			runtimetest.WriteDaemonRuntime(t, dataDir, host, port, "v1.1.0-3-gabcdef", false)

			var err error
			if watch {
				err = runReplicaPushWatch(t.Context(), pgReplica{}, ReplicaPushConfig{Embed: true}, "")
			} else {
				clitest.CaptureStdout(t, func() {
					err = runReplicaPush(t.Context(), pgReplica{}, ReplicaPushConfig{Embed: true}, "")
				})
			}
			require.ErrorIs(t, err, errEmbedNeedsLocalArchive)
			assert.Zero(t, *starts, "a stale daemon is rejected, not replaced")
			assert.Zero(t, pushed)
		})
	}
}

func TestReplicaPushEmbedRejectedThroughDaemon(t *testing.T) {
	requests := 0
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	t.Cleanup(daemon.Close)
	backend := newDaemonArchiveWriteBackendForTest(config.Config{DataDir: t.TempDir()}, daemon.URL)

	_, err := backend.ReplicaPush(t.Context(), pgReplica{}, embedTarget(),
		ReplicaPushConfig{Embed: true}, nil, nil)
	require.ErrorIs(t, err, errEmbedNeedsLocalArchive)
	assert.Contains(t, err.Error(), "agentsview daemon stop")
	err = backend.ReplicaPushWatch(t.Context(), pgReplica{}, embedTarget(),
		ReplicaPushConfig{Embed: true}, nil, nil, time.Second, time.Second)
	require.ErrorIs(t, err, errEmbedNeedsLocalArchive)
	assert.Zero(t, requests)
}

func TestReplicaPushEmbedFlagValidation(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"pg", "push", "--embed", "--no-vectors"}, want: "--embed cannot be combined with --no-vectors"},
		{args: []string{"pg", "push", "--embed", "--all"}, want: "--embed cannot be combined with --all"},
		{args: []string{"pg", "push", "--embed", "--all", "--watch"}, want: "--embed cannot be combined with --all"},
		{args: []string{"pg", "push", "--watch", "--embed", "--no-start-daemon"}, want: "--embed cannot be combined with --no-start-daemon"},
		{args: []string{"clickhouse", "push", "--no-start-daemon"}, want: "--no-start-daemon requires --watch"},
		{args: []string{"clickhouse", "push", "--embed"}, want: "unknown flag: --embed"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			isolateDeploymentEnv(t)
			root := newRootCommand()
			root.SetArgs(tc.args)
			root.SetOut(&bytes.Buffer{})
			root.SetErr(&bytes.Buffer{})
			require.ErrorContains(t, root.ExecuteContext(t.Context()), tc.want)
		})
	}

	enabled := clitest.VectorTestConfig(t.TempDir())
	disabled := enabled
	disabled.Vector.Enabled = false
	usageOnly := enabled
	usageOnly.ArchiveContent = config.ArchiveContentUsage
	noTargetVectors := embedTarget()
	noTargetVectors.Target.PushVectors = false
	for _, tc := range []struct {
		name   string
		cfg    config.Config
		target storage.ConfiguredReplica
		want   string
	}{
		{name: "disabled vector without endpoint", cfg: disabled, want: "[vector] enabled"},
		{name: "usage-only archive", cfg: usageOnly, want: "usage-only"},
		{name: "push_vectors false", cfg: enabled, target: noTargetVectors, want: "push_vectors = false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := tc.target
			if target.Target.URL == "" {
				target = embedTarget()
			}
			_, err := newReplicaEmbedder(tc.cfg, pgReplica{}, target, nil)
			require.ErrorContains(t, err, tc.want)
			if tc.name == "disabled vector without endpoint" {
				assert.Contains(t, err.Error(), "AGENTSVIEW_EMBEDDINGS_ENDPOINT")
			}
		})
	}
}

func TestReplicaEmbedderExportsOnlyTheRecipeGeneration(t *testing.T) {
	cfg := clitest.VectorTestConfig(t.TempDir())
	cfg.Vector.Embed.Recall = false
	endpoint := clitest.NewEmbeddingsStubServer(t, cfg.Vector.Embeddings.Dimension)
	t.Cleanup(endpoint.Close)
	server := cfg.Vector.Embeddings.Servers["local"]
	server.Endpoint = endpoint.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = server
	archive := dbtest.OpenTestDBAt(t, cfg.DBPath)
	dbtest.SeedSessionWithMessages(t, archive, "s1", "project",
		[]db.Message{dbtest.UserMsg("s1", 0, "content embedded under the old recipe")},
		func(s *db.Session) { s.EndedAt = new("2026-01-01T00:00:00Z") })
	require.NoError(t, vectors.RunEmbeddingsBuildDirect(t.Context(), io.Discard, cfg, vector.BuildRequest{}))

	current, err := newReplicaEmbedder(cfg, &embedPushReplica{}, embedTarget(), archive)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, current.Close()) })
	export, ok, err := current.BeginExport(t.Context(), nil)
	require.NoError(t, err)
	require.True(t, ok, "the recipe's own generation exports")
	require.NoError(t, export.Close())

	changed := cfg
	changed.Vector.Embeddings.QueryPrefix = "query: "
	pending, err := newReplicaEmbedder(changed, &embedPushReplica{}, embedTarget(), archive)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, pending.Close()) })
	export, ok, err = pending.BeginExport(t.Context(), nil)
	require.ErrorIs(t, err, storage.ErrVectorSourceNotReady,
		"an older active generation is not the recipe's vectors")
	assert.False(t, ok)
	assert.Nil(t, export)
}

func publishedRecipe() storage.VectorGenerationInfo {
	gen := vectors.VectorGeneration(clitest.PublishedRecipeConfig("published-model"))
	return storage.VectorGenerationInfo{
		Fingerprint: gen.Fingerprint(), Model: gen.Model, Dimension: gen.Dimensions,
		Params: maps.Clone(gen.Params),
	}
}
