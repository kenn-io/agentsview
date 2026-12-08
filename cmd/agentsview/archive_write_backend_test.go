package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	stdsync "sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivepush"
	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/clickhouse"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/storage"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/kit/stacktest"
)

// TestDaemonPushHeartbeat pins the daemon-delegated push's client-side
// output: an immediate delegation announcement, elapsed-time heartbeats
// while the blocking POST is in flight, and silence after stop.
func TestDaemonPushHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		orig := daemonPushHeartbeatInterval
		daemonPushHeartbeatInterval = 5 * time.Millisecond
		t.Cleanup(func() { daemonPushHeartbeatInterval = orig })

		var out syncBuffer
		stop := startDaemonPushHeartbeatTo(&out, "PostgreSQL")
		var stopOnce stdsync.Once
		stopHeartbeat := func() { stopOnce.Do(stop) }
		t.Cleanup(stopHeartbeat)
		assert.Contains(t, out.String(),
			"Pushing to PostgreSQL via the local daemon")

		synctest.Sleep(daemonPushHeartbeatInterval)
		require.Contains(t, out.String(),
			"still pushing to PostgreSQL via the daemon",
			"heartbeat line must appear")

		stopHeartbeat()
		settled := out.String()
		synctest.Sleep(20 * time.Millisecond)
		assert.Equal(t, settled, out.String(), "no output after stop")
	})
}

// TestDaemonPushProgressSilencesHeartbeat pins that the first streamed
// progress event stops the elapsed-time heartbeat for good: once the daemon
// starts reporting real progress, heartbeat lines must not interleave with
// the in-place progress line.
func TestDaemonPushProgressSilencesHeartbeat(t *testing.T) {
	out := captureStdout(t, func() {
		synctest.Test(t, func(t *testing.T) {
			orig := daemonPushHeartbeatInterval
			daemonPushHeartbeatInterval = 50 * time.Millisecond
			t.Cleanup(func() { daemonPushHeartbeatInterval = orig })

			onProgress, finish := daemonPushProgress(
				"PostgreSQL", newReplicaPushProgressPrinter(),
			)
			onProgress(storage.PushProgress{SessionsDone: 1, SessionsTotal: 2})
			synctest.Sleep(150 * time.Millisecond)
			finish()
		})
	})

	assert.Contains(t, out, "Pushing to PostgreSQL via the local daemon")
	assert.Contains(t, out, "Pushing... 1/2 sessions")
	assert.NotContains(t, out, "still pushing",
		"heartbeat must stay silent after the first progress event")
}

// A push waiting for another push on the daemon says so once. The heartbeat
// keeps running, because the wait can be long and sends no progress.
func TestDaemonPushProgressReportsWaitingForAnotherPush(t *testing.T) {
	out := captureStdout(t, func() {
		synctest.Test(t, func(t *testing.T) {
			orig := daemonPushHeartbeatInterval
			daemonPushHeartbeatInterval = 50 * time.Millisecond
			t.Cleanup(func() { daemonPushHeartbeatInterval = orig })

			onProgress, finish := daemonPushProgress(
				"PostgreSQL",
				func(storage.PushProgress) {
					assert.Fail(t, "a waiting report is not push progress")
				},
			)
			onProgress(storage.PushProgress{Phase: storage.PushPhaseWaiting})
			onProgress(storage.PushProgress{Phase: storage.PushPhaseWaiting})
			synctest.Sleep(75 * time.Millisecond)
			finish()
		})
	})

	assert.Equal(t, 1, strings.Count(out, "Waiting for another push on the daemon to finish"))
	assert.Contains(t, out, "still pushing to PostgreSQL via the daemon")
}

// A push that waits on a local sync says so each time the daemon reports the
// wait, and the report is not push progress.
func TestDaemonPushProgressReportsWaitingForTheLocalSync(t *testing.T) {
	out := captureStdout(t, func() {
		onProgress, finish := daemonPushProgress(
			"PostgreSQL",
			func(storage.PushProgress) {
				assert.Fail(t, "a waiting report is not push progress")
			},
		)
		onProgress(storage.PushProgress{Phase: storage.PushPhaseWaitingForSync})
		finish()
	})

	assert.Equal(t, 1, strings.Count(out, "Waiting for a local sync on the daemon to finish"))
}

// syncBuffer is a mutex-guarded bytes.Buffer: the heartbeat goroutine writes
// while the test reads.
type syncBuffer struct {
	mu  stdsync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestLocalArchiveWriteBackendPGPushStopsAfterCanceledLocalSync(t *testing.T) {
	testLocalArchivePushStopsAfterCanceledSync(t,
		func(backend *localArchiveWriteBackend, ctx context.Context) error {
			_, err := backend.ReplicaPush(
				ctx, pgReplica{}, storage.ConfiguredReplica{}, ReplicaPushConfig{}, nil, nil,
			)
			return err
		})
}

// connectedPGReplica is a PostgreSQL replica that connects without a server.
// onPush, when set, runs as the copy starts.
type connectedPGReplica struct {
	pgReplica
	onPush func()
}

func (r connectedPGReplica) NewPusher(
	context.Context, storage.ReplicaTarget, *db.DB, storage.PusherOptions,
) (storage.Pusher, error) {
	return pushFuncTarget(r.onPush), nil
}

type pushFuncTarget func()

func (pushFuncTarget) EnsureSchema(context.Context) error { return nil }
func (f pushFuncTarget) PushWithOptions(
	context.Context, storage.PushOptions, func(storage.PushProgress),
) (storage.PushResult, error) {
	if f != nil {
		f()
	}
	return storage.PushResult{}, nil
}
func (pushFuncTarget) Close() error { return nil }

func TestLocalPGPushEnsuresPricingBeforeCopy(t *testing.T) {
	backend := testLocalArchiveWriteBackend(t)
	backend.ensurePricing = func(_ context.Context, database *db.DB) error {
		require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{
			ModelPattern:  "new-model",
			InputPerMTok:  money.MustParseDollars("2"),
			OutputPerMTok: money.MustParseDollars("8"),
		}}))
		return nil
	}

	copied := false
	_, err := backend.ReplicaPush(
		t.Context(), connectedPGReplica{onPush: func() {
			copied = true
			rate, err := backend.database.GetModelPricing("new-model")
			require.NoError(t, err)
			require.NotNil(t, rate, "pricing must refresh before the copy")
			assert.Equal(t, money.MustParseDollars("8"), rate.OutputPerMTok)
		}},
		storage.ConfiguredReplica{Target: storage.ReplicaTarget{URL: unreachablePGURL}},
		ReplicaPushConfig{}, nil, nil,
	)

	require.NoError(t, err)
	assert.True(t, copied)
}

func TestLocalReplicaPushUnreachableTargetStopsBeforeLocalSync(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replica storage.Replica
		url     string
		wantErr string
	}{
		{
			name:    "pg",
			replica: pgReplica{},
			url:     unreachablePGURL,
			wantErr: "pg ping",
		},
		{
			name:    "clickhouse native",
			replica: clickhouse.Backend{},
			url:     "clickhouse://127.0.0.1:1/agentsview",
			wantErr: "connecting to clickhouse",
		},
		{
			name:    "clickhouse http",
			replica: clickhouse.Backend{},
			url:     "http://127.0.0.1:1/agentsview",
			wantErr: "connecting to clickhouse",
		},
	} {
		for _, full := range []bool{false, true} {
			mode := "incremental"
			if full {
				mode = "full"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				backend := testLocalArchiveWriteBackend(t)
				syncCalls := 0
				original := coordinateLocalSyncRunner
				coordinateLocalSyncRunner = func(
					context.Context,
					config.Config,
					*db.DB,
					bool,
					syncpkg.ProgressFunc,
					bool,
					func() (syncpkg.RebuildOptions, syncpkg.RebuildCleanup, error),
					func(bool, bool) error,
				) (bool, syncpkg.SyncStats, error) {
					syncCalls++
					return false, syncpkg.SyncStats{}, nil
				}
				t.Cleanup(func() { coordinateLocalSyncRunner = original })

				pricingCalls := 0
				backend.ensurePricing = func(context.Context, *db.DB) error {
					pricingCalls++
					return nil
				}

				_, err := backend.ReplicaPush(
					t.Context(), tc.replica,
					storage.ConfiguredReplica{Target: storage.ReplicaTarget{
						URL:         tc.url,
						Schema:      "agentsview",
						MachineName: "test",
					}},
					ReplicaPushConfig{Full: full}, nil, nil,
				)

				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				_, notStarted := errors.AsType[storage.PushNotStartedError](err)
				assert.True(t, notStarted, "a failed connect must report push not started")
				assert.Zero(t, syncCalls, "unreachable target must fail before local discovery/sync")
				assert.Zero(t, pricingCalls, "unreachable target must fail before pricing refresh")
			})
		}
	}
}

func TestLocalPGWatchPusherUsesBackendPricingEnsure(t *testing.T) {
	backend := testLocalArchiveWriteBackend(t)
	ensureCalls := 0
	backend.ensurePricing = func(_ context.Context, database *db.DB) error {
		require.Same(t, backend.database, database)
		ensureCalls++
		return nil
	}
	target := &fakeTarget{}
	pusher := backend.newReplicaPusher(
		pgReplica{},
		func(context.Context) (storage.Pusher, error) { return target, nil },
	)

	require.NoError(t, pusher.push(
		t.Context(), reasonChange, false,
	))
	assert.Equal(t, 1, ensureCalls)
	assert.Equal(t, 1, target.pushes)
}

func TestLocalArchiveWriteBackendPGPushRejectsDeferredProcessing(t *testing.T) {
	backend := testLocalArchiveWriteBackend(t)
	original := coordinateLocalSyncRunner
	coordinateLocalSyncRunner = func(
		context.Context,
		config.Config,
		*db.DB,
		bool,
		syncpkg.ProgressFunc,
		bool,
		func() (syncpkg.RebuildOptions, syncpkg.RebuildCleanup, error),
		func(bool, bool) error,
	) (bool, syncpkg.SyncStats, error) {
		return false, syncpkg.SyncStats{Deferred: 1}, nil
	}
	t.Cleanup(func() { coordinateLocalSyncRunner = original })

	var err error
	captureStdout(t, func() {
		_, err = backend.ReplicaPush(
			t.Context(), connectedPGReplica{onPush: func() {
				assert.Fail(t, "a deferred archive must not reach an authoritative push")
			}},
			storage.ConfiguredReplica{Target: storage.ReplicaTarget{URL: unreachablePGURL}},
			ReplicaPushConfig{}, nil, nil,
		)
	})

	require.Error(t, err)
	require.ErrorContains(t, err, "local sync processing incomplete")
}

// A rebuild can install while a fork stays deferred. An offline attachment
// must not let that deferred archive reach an authoritative push.
func TestLocalArchiveWriteBackendPGPushRejectsDeferredRebuildWithOfflineAttachment(t *testing.T) {
	backend := testLocalArchiveWriteBackend(t)
	original := coordinateLocalSyncRunner
	coordinateLocalSyncRunner = func(
		context.Context,
		config.Config,
		*db.DB,
		bool,
		syncpkg.ProgressFunc,
		bool,
		func() (syncpkg.RebuildOptions, syncpkg.RebuildCleanup, error),
		func(bool, bool) error,
	) (bool, syncpkg.SyncStats, error) {
		return true, syncpkg.SyncStats{ArchiveRebuilt: true, Deferred: 1},
			archivesource.DrainError{Err: errors.New("attachment offline")}
	}
	t.Cleanup(func() { coordinateLocalSyncRunner = original })

	var err error
	captureStdout(t, func() {
		_, err = backend.ReplicaPush(
			t.Context(), connectedPGReplica{onPush: func() {
				assert.Fail(t, "a deferred archive must not reach an authoritative push")
			}},
			storage.ConfiguredReplica{Target: storage.ReplicaTarget{URL: unreachablePGURL}},
			ReplicaPushConfig{}, nil, nil,
		)
	})

	require.Error(t, err)
}

func TestRunPGWatchStartupSyncFallsBackAfterAbortedResync(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	missingPath := filepath.Join(t.TempDir(), "missing.jsonl")
	dbtest.SeedSession(t, database, "existing", "proj",
		func(s *db.Session) {
			s.FilePath = &missingPath
		})
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{})

	didResync, err := runPGWatchStartupSync(
		t.Context(), engine, true,
	)

	require.NoError(t, err)
	assert.True(t, didResync)
	assert.False(t, engine.LastSyncStats().Aborted)
	assert.False(t, engine.LastSync().IsZero())
}

type startupDiscoveryFailureFactory struct{ err error }

func (f startupDiscoveryFailureFactory) Definition() parser.AgentDef {
	return parser.AgentDef{Type: parser.AgentCowork, FileBased: true}
}

func (f startupDiscoveryFailureFactory) Capabilities() parser.Capabilities {
	return parser.Capabilities{}
}

func (f startupDiscoveryFailureFactory) NewProvider(
	cfg parser.ProviderConfig,
) parser.Provider {
	return &startupDiscoveryFailureProvider{
		Def: f.Definition(), Config: cfg,
		err: f.err,
	}
}

type startupDiscoveryFailureProvider struct {
	parser.ProviderBase
	err error
}

func (p *startupDiscoveryFailureProvider) Discover(
	context.Context,
) ([]parser.SourceRef, error) {
	return nil, p.err
}

func (p *startupDiscoveryFailureProvider) Parse(
	context.Context, parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, nil
}

func TestRunPGWatchStartupSyncReportsIncompleteDiscovery(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCowork: {root}},
		ProviderFactories: []parser.ProviderFactory{
			startupDiscoveryFailureFactory{err: errors.New("listing failed")},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	_, err := runPGWatchStartupSync(t.Context(), engine, false)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "discovery incomplete")
}

func TestLocalArchiveWriteBackendPGPushWatchCanceledStartupIsClean(t *testing.T) {
	backend := testLocalArchiveWriteBackend(t)

	err := backend.ReplicaPushWatch(
		canceledContext(), pgReplica{},
		storage.ConfiguredReplica{},
		ReplicaPushConfig{},
		nil,
		nil,
		time.Millisecond,
		time.Millisecond,
	)

	require.NoError(t, err)
}

type pushWatchOwnerCase struct {
	name string
	run  func(context.Context, *archivePushWatchHooks) error
	// runFull runs the watch with --full. Set for local owners only.
	runFull func(context.Context, *archivePushWatchHooks) error
	// database is the archive a local owner writes. Set for local owners only.
	database *db.DB
}

func pushWatchOwnerCases(t *testing.T) []pushWatchOwnerCase {
	t.Helper()
	// Keep SQLite setup outside the timed owner goroutines so channel deadlines
	// measure watch coordination rather than fixture creation on slow runners.
	localPostgreSQL := testLocalArchiveWriteBackend(t)
	return []pushWatchOwnerCase{
		{
			name: "daemon PostgreSQL",
			run: func(ctx context.Context, hooks *archivePushWatchHooks) error {
				return (daemonArchiveWriteBackend{watchHooks: hooks}).ReplicaPushWatch(
					ctx, pgReplica{}, storage.ConfiguredReplica{}, ReplicaPushConfig{}, nil, nil,
					time.Hour, time.Hour,
				)
			},
		},
		localPostgreSQLCase(localPostgreSQL),
	}
}

func localPostgreSQLCase(backend *localArchiveWriteBackend) pushWatchOwnerCase {
	run := func(full bool) func(context.Context, *archivePushWatchHooks) error {
		return func(ctx context.Context, hooks *archivePushWatchHooks) error {
			backend.watchHooks = hooks
			return backend.ReplicaPushWatch(
				ctx, pgReplica{}, storage.ConfiguredReplica{},
				ReplicaPushConfig{Full: full}, nil, nil,
				localPushWatchTestDebounce, time.Hour,
			)
		}
	}
	return pushWatchOwnerCase{
		name: "local PostgreSQL", run: run(false), runFull: run(true), database: backend.database,
	}
}

func TestDaemonPGPushWatchCopiesChangesAfterSuccessfulCatchup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPushWatchOwnerHarness()
		backend := daemonArchiveWriteBackend{watchHooks: h.hooks()}
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			done <- backend.ReplicaPushWatch(ctx, pgReplica{}, storage.ConfiguredReplica{}, ReplicaPushConfig{}, nil, nil, time.Hour, time.Hour)
		}()

		assert.Equal(t, pushWatchAttempt{index: 1, reason: reasonStartup}, receiveArchiveTest(t, h.attempts))
		receiveArchiveTest(t, h.opened)
		h.notify()
		h.fire <- time.Now()
		assert.Equal(t, pushWatchAttempt{index: 2, reason: reasonArchiveChange, noSourceSync: true}, receiveArchiveTest(t, h.attempts))

		h.floor <- time.Now()
		assert.Equal(t, pushWatchAttempt{index: 3, reason: reasonInterval}, receiveArchiveTest(t, h.attempts))
		cancel()
		require.NoError(t, receiveArchiveTest(t, done))
		assert.Equal(t, pushWatchAttempt{index: 4, reason: reasonShutdown}, receiveArchiveTest(t, h.attempts))
	})
}

func TestDaemonPGPushWatchLifecycleAlwaysSyncs(t *testing.T) {
	for _, order := range []string{"lifecycle only", "archive before lifecycle", "lifecycle before archive"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newPushWatchOwnerHarness()
				wake := make(chan struct{}, 1)
				backend := daemonArchiveWriteBackend{appCfg: config.Config{NoSync: true}, watchHooks: h.hooks()}
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				done := make(chan error, 1)
				go func() {
					done <- backend.ReplicaPushWatch(ctx, pgReplica{}, storage.ConfiguredReplica{}, ReplicaPushConfig{LifecycleWake: wake}, nil, nil, time.Hour, time.Hour)
				}()
				receiveArchiveTest(t, h.attempts)
				receiveArchiveTest(t, h.opened)
				if order == "archive before lifecycle" {
					h.notify()
					synctest.Wait()
				}
				wake <- struct{}{}
				synctest.Wait()
				if order == "lifecycle before archive" {
					h.notify()
					synctest.Wait()
				}
				h.fire <- time.Now()
				assert.Equal(t, pushWatchAttempt{index: 2, reason: reasonChange}, receiveArchiveTest(t, h.attempts))
				cancel()
				require.NoError(t, receiveArchiveTest(t, done))
			})
		})
	}
}

func TestDaemonPGPushWatchRetainsCatchupAfterStartupFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPushWatchOwnerHarness(1)
		backend := daemonArchiveWriteBackend{watchHooks: h.hooks()}
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() {
			done <- backend.ReplicaPushWatch(ctx, pgReplica{}, storage.ConfiguredReplica{}, ReplicaPushConfig{}, nil, nil, time.Hour, time.Hour)
		}()

		assert.Equal(t, pushWatchAttempt{index: 1, reason: reasonStartup}, receiveArchiveTest(t, h.attempts))
		synctest.Wait()
		h.notify()
		h.fire <- time.Now()
		assert.Equal(t, pushWatchAttempt{index: 2, reason: reasonStartup}, receiveArchiveTest(t, h.attempts))
		receiveArchiveTest(t, h.opened)
		h.fire <- time.Now()
		assert.Equal(t, pushWatchAttempt{index: 3, reason: reasonArchiveChange, noSourceSync: true}, receiveArchiveTest(t, h.attempts))

		cancel()
		require.NoError(t, receiveArchiveTest(t, done))
	})
}

type pushWatchAttempt struct {
	index        int
	reason       pushReason
	full         bool
	noSourceSync bool
}

type pushWatchOwnerHarness struct {
	mu           stdsync.Mutex
	partial      map[int]bool
	events       []string
	attempts     chan pushWatchAttempt
	opened       chan struct{}
	callback     syncpkg.WatchCallback
	notify       func()
	degraded     func([]string) error
	loop         *pushLoop
	fire         chan time.Time
	floor        chan time.Time
	openCount    int
	startupSyncs int
	attemptCount int
}

func newPushWatchOwnerHarness(partial ...int) *pushWatchOwnerHarness {
	h := &pushWatchOwnerHarness{
		partial:  make(map[int]bool, len(partial)),
		attempts: make(chan pushWatchAttempt, 8),
		opened:   make(chan struct{}, 2),
		fire:     make(chan time.Time, 2),
		floor:    make(chan time.Time, 2),
	}
	for _, index := range partial {
		h.partial[index] = true
	}
	return h
}

func (h *pushWatchOwnerHarness) hooks() *archivePushWatchHooks {
	return &archivePushWatchHooks{
		startArchiveNotifications: func(_ context.Context, notify func()) (func(), func()) {
			gate := &archiveNotificationGate{notify: notify}
			h.mu.Lock()
			h.events = append(h.events, "collect")
			h.notify = gate.changed
			h.mu.Unlock()
			return func() {}, func() {
				h.mu.Lock()
				h.openCount++
				h.events = append(h.events, "open")
				h.mu.Unlock()
				gate.open()
				h.opened <- struct{}{}
			}
		},
		startWatcher: func(
			_ config.Config, _ *syncpkg.Engine, callback syncpkg.WatchCallback,
			options syncpkg.WatcherOptions,
		) (func(), func(), []string) {
			h.record("collect")
			h.mu.Lock()
			h.callback = callback
			h.degraded = options.OnCoverageDegraded
			h.mu.Unlock()
			return func() {}, func() {
				h.mu.Lock()
				h.openCount++
				h.events = append(h.events, "open")
				h.mu.Unlock()
				h.opened <- struct{}{}
			}, nil
		},
		newLoop: func(
			label string, _ time.Duration, _ time.Duration,
			push func(context.Context, pushReason, *syncpkg.WatchBatch) error,
		) (*pushLoop, func()) {
			h.loop = &pushLoop{
				debounce: time.Hour,
				dirty:    make(chan struct{}, 1),
				floor:    h.floor,
				after:    func(time.Duration) <-chan time.Time { return h.fire },
				push:     push,
				label:    label,
			}
			return h.loop, func() {}
		},
		replicaPush: func(
			_ context.Context, reason pushReason, cfg ReplicaPushConfig,
		) (storage.PushResult, error) {
			attempt, partial := h.nextPGWatchAttempt(reason, cfg)
			if partial {
				return storage.PushResult{Errors: 1}, nil
			}
			return storage.PushResult{SessionsPushed: attempt}, nil
		},
		startupSync: func(
			context.Context, *syncpkg.Engine, bool,
		) (bool, error) {
			h.mu.Lock()
			h.startupSyncs++
			h.events = append(h.events, "startup-sync")
			h.mu.Unlock()
			return false, nil
		},
		newReplicaPusher: func(*syncpkg.Engine) *replicaPusher {
			target := &pushWatchPGTarget{harness: h}
			return &replicaPusher{
				session: archivepush.ReplicaSession{
					Connect: func(context.Context) (storage.Pusher, error) { return target, nil },
				},
			}
		},
	}
}

// retryAfterBackoff delivers an overdue floor tick to a loop that is backing
// off a failed push, then lets the retry delay expire. The tick must not start
// the retry itself.
func (h *pushWatchOwnerHarness) retryAfterBackoff() {
	h.floor <- time.Now()
	synctest.Wait()
	h.fire <- time.Now()
}

func (h *pushWatchOwnerHarness) record(event string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, event)
}

// nextLocalAttempt records a push from a local owner's pusher, which sees the
// full flag but not the loop's reason.
func (h *pushWatchOwnerHarness) nextLocalAttempt(full bool) (int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.nextAttemptWithOptionsLocked("", full, false)
}

func (h *pushWatchOwnerHarness) nextPGWatchAttempt(
	reason pushReason, cfg ReplicaPushConfig,
) (int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.nextAttemptWithOptionsLocked(reason, cfg.Full, cfg.NoSourceSync)
}

func (h *pushWatchOwnerHarness) nextAttemptWithOptionsLocked(
	reason pushReason,
	full, noSourceSync bool,
) (int, bool) {
	h.attemptCount++
	index := h.attemptCount
	h.events = append(h.events, "push")
	partial := h.partial[index]
	h.attempts <- pushWatchAttempt{
		index: index, reason: reason, full: full, noSourceSync: noSourceSync,
	}
	return index, partial
}

func (h *pushWatchOwnerHarness) pending() (bool, int) {
	return pushLoopPendingState(h.loop)
}

func pushLoopPendingState(loop *pushLoop) (bool, int) {
	loop.pendingMu.Lock()
	defer loop.pendingMu.Unlock()
	var waiters int
	for i := range loop.pendingTasks {
		waiters += len(loop.pendingTasks[i].waiters)
	}
	return len(loop.pendingTasks) > 0, waiters
}

func (h *pushWatchOwnerHarness) snapshot() ([]string, int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.events...), h.openCount, h.startupSyncs
}

func (h *pushWatchOwnerHarness) watcherCallback() syncpkg.WatchCallback {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.callback
}

func (h *pushWatchOwnerHarness) degradationCallback() func([]string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.degraded
}

type pushWatchPGTarget struct {
	harness *pushWatchOwnerHarness
}

func (*pushWatchPGTarget) EnsureSchema(context.Context) error { return nil }
func (t *pushWatchPGTarget) PushWithOptions(
	_ context.Context, opts storage.PushOptions, _ func(storage.PushProgress),
) (storage.PushResult, error) {
	attempt, partial := t.harness.nextLocalAttempt(opts.Full)
	if partial {
		return storage.PushResult{Errors: 1}, nil
	}
	return storage.PushResult{SessionsPushed: attempt}, nil
}
func (*pushWatchPGTarget) Close() error { return nil }

func isLocalEnginePushWatchOwner(name string) bool {
	return name == "local PostgreSQL"
}

// daemonPushWatchOwnerCases returns the owners that delegate sync to the
// daemon. Their watcher dispatch waits for the startup push, and authoritative
// batches wait for a push acknowledgement; local owners sync on their own lane
// instead (see archive_push_decouple_test.go).
func daemonPushWatchOwnerCases(t *testing.T) []pushWatchOwnerCase {
	t.Helper()
	var daemon []pushWatchOwnerCase
	for _, owner := range pushWatchOwnerCases(t) {
		if !isLocalEnginePushWatchOwner(owner.name) {
			daemon = append(daemon, owner)
		}
	}
	return daemon
}

// localPushWatchTestDebounce is shorter than the floor interval so tests can
// tell the local sync retry apart from the periodic sync.
const localPushWatchTestDebounce = time.Minute

func localPushWatchOwnerCases(t *testing.T) []pushWatchOwnerCase {
	t.Helper()
	var local []pushWatchOwnerCase
	for _, owner := range pushWatchOwnerCases(t) {
		if isLocalEnginePushWatchOwner(owner.name) {
			local = append(local, owner)
		}
	}
	return local
}

func TestPushWatchProductionOwnersRetainPartialStartupUntilPeriodicSuccess(
	t *testing.T,
) {
	for _, owner := range daemonPushWatchOwnerCases(t) {
		t.Run(owner.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newPushWatchOwnerHarness(1)
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				done := make(chan error, 1)
				go func() { done <- owner.run(ctx, h.hooks()) }()

				first := receiveArchiveTest(t, h.attempts)
				require.Equal(t, 1, first.index)
				assert.Equal(t, reasonStartup, first.reason)
				synctest.Wait()
				pending, waiters := h.pending()
				require.True(t, pending && waiters == 0,
					"partial startup must stay queued for retry")
				select {
				case <-h.opened:
					require.Fail(t, "partial startup opened watcher dispatch")
				default:
				}

				h.retryAfterBackoff()
				second := receiveArchiveTest(t, h.attempts)
				require.Equal(t, 2, second.index)
				assert.Equal(t, reasonInterval, second.reason)
				receiveArchiveTest(t, h.opened)
				synctest.Wait()
				pending, waiters = h.pending()
				require.True(t, !pending && waiters == 0,
					"complete periodic push must drain startup work")

				events, opens, _ := h.snapshot()
				require.NotEmpty(t, events)
				assert.Equal(t, "collect", events[0],
					"watcher collection must precede startup work")
				assert.Equal(t, 1, opens)

				cancel()
				require.NoError(t, receiveArchiveTest(t, done))
			})
		})
	}
}

func TestDaemonPushWatchRetriesPartialArchiveChanges(t *testing.T) {
	for _, owner := range daemonPushWatchOwnerCases(t) {
		t.Run(owner.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newPushWatchOwnerHarness(2)
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				done := make(chan error, 1)
				go func() { done <- owner.run(ctx, h.hooks()) }()

				receiveArchiveTest(t, h.attempts)
				receiveArchiveTest(t, h.opened)
				h.notify()
				synctest.Wait()
				pending, waiters := h.pending()
				require.True(t, pending && waiters == 0)

				h.floor <- time.Now()
				second := receiveArchiveTest(t, h.attempts)
				assert.Equal(t, reasonInterval, second.reason)
				synctest.Wait()
				pending, waiters = h.pending()
				require.True(t, pending && waiters == 0)

				h.retryAfterBackoff()
				third := receiveArchiveTest(t, h.attempts)
				assert.Equal(t, reasonInterval, third.reason)
				synctest.Wait()
				pending, waiters = h.pending()
				require.True(t, !pending && waiters == 0)
				_, opens, _ := h.snapshot()
				assert.Equal(t, 1, opens)
				cancel()
				require.NoError(t, receiveArchiveTest(t, done))
			})
		})
	}
}

func TestLocalPushWatchOwnersFallbackUsesActiveIntervalFloor(t *testing.T) {
	for _, owner := range localPushWatchOwnerCases(t) {
		t.Run(owner.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newPushWatchOwnerHarness()
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				done := make(chan error, 1)
				go func() { done <- owner.run(ctx, h.hooks()) }()

				receiveArchiveTest(t, h.attempts)
				receiveArchiveTest(t, h.opened)
				degraded := h.degradationCallback()
				require.NotNil(t, degraded, "watcher collection receives a degradation owner")
				require.NoError(t, degraded([]string{"/root-a", "/root-a", "/root-b"}))
				synctest.Wait()
				pending, waiters := h.pending()
				require.True(t, pending && waiters == 0)

				h.floor <- time.Now()
				receiveArchiveTest(t, h.attempts)
				cancel()
				require.NoError(t, receiveArchiveTest(t, done))
			})
		})
	}
}

func indexOfEvent(events []string, want string) int {
	for i, event := range events {
		if event == want {
			return i
		}
	}
	return -1
}

func receiveArchiveTest[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	// Full archive rebuilds include disk I/O; this only guards against hangs.
	case <-time.After(30 * time.Second):
		stacktest.Dump(t)
		require.FailNow(t, "timed out waiting for archive watch result")
		var zero T
		return zero
	}
}

func TestPushWatchCollectingCallbackAcknowledgesOnlyReconciliationBatches(t *testing.T) {
	loop, _, _ := newTestLoop(func(context.Context, pushReason) error {
		return nil
	})

	require.NoError(t, notifyPushForWatchBatch(
		t.Context(), loop, syncpkg.WatchBatch{Paths: []string{"session.jsonl"}},
	), "ordinary changes only enqueue non-blocking work")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := notifyPushForWatchBatch(ctx, loop, syncpkg.WatchBatch{FullSync: true})
	require.ErrorIs(t, err, context.Canceled,
		"authoritative batches wait with the watcher worker context")
}

func TestDaemonPGPushWatchSuppressesRepeatedOpenCodeSHMOnlyBatches(t *testing.T) {
	root := t.TempDir()
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {root},
		},
	}
	pushes := make(chan pushReason, 3)
	loop, _, _ := newTestLoop(func(_ context.Context, reason pushReason) error {
		pushes <- reason
		return nil
	})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go loop.Run(ctx)
	batch := syncpkg.WatchBatch{
		Paths: []string{filepath.Join(root, "opencode.db-shm")},
	}
	for range 3 {
		require.NoError(t,
			notifyPushForWatchBatchWithConfig(ctx, loop, cfg, batch),
		)
		select {
		case reason := <-pushes:
			require.Failf(t, "SHM-only batches must not schedule a push",
				"received %q", reason)
		case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; an SHM-only batch must never schedule a push
		}
	}
	pending, _ := pushLoopPendingState(loop)
	assert.False(t, pending,
		"repeated opencode.db-shm batches must not mark the push loop dirty")
	t.Log("reason_change_attempts=0 path=opencode.db-shm")
}

func TestDaemonPGPushWatchRelevancePreservesExplicitCurrentDirectoryRoot(t *testing.T) {
	workingDir, err := os.Getwd()
	require.NoError(t, err)
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {"."},
		},
	}
	loop, _, _ := newTestLoop(func(context.Context, pushReason) error {
		return errors.New("explicit current-directory roots must suppress SHM-only batches")
	})
	require.NoError(t, notifyPushForWatchBatchWithConfig(
		t.Context(), loop, cfg, syncpkg.WatchBatch{
			Paths: []string{filepath.Join(workingDir, "opencode.db-shm")},
		},
	))
	pending, _ := pushLoopPendingState(loop)
	assert.False(t, pending,
		"an explicit current-directory root must retain relevance coverage")
	t.Log("reason_change_attempts=0 root=. absolute_event=opencode.db-shm")
}

func TestDaemonPGPushWatchRetainsOpenCodeSHMWhenOverlappingUnsupportedProvider(t *testing.T) {
	root := t.TempDir()
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode:       {root},
			parser.AgentAntigravityCLI: {root},
		},
	}
	loop, _, _ := newTestLoop(func(context.Context, pushReason) error {
		return nil
	})
	require.NoError(t, notifyPushForWatchBatchWithConfig(
		t.Context(), loop, cfg, syncpkg.WatchBatch{
			Paths: []string{filepath.Join(root, "opencode.db-shm")},
		},
	))
	pending, _ := pushLoopPendingState(loop)
	assert.True(t, pending,
		"an unsupported overlapping provider must retain the notification")
	t.Log("notification_retained=unsupported_overlap path=opencode.db-shm")
}

func TestDaemonPGPushWatchSuppressesNonDataOpenCodeWALBatches(t *testing.T) {
	size := func(value int) *int { return &value }
	tests := []struct {
		name   string
		size   *int
		remove bool
	}{
		{name: "missing"},
		{name: "empty", size: size(0)},
		{name: "partial", size: size(3)},
		{name: "header-only", size: size(32)},
		{name: "removed", size: size(64), remove: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			walPath := filepath.Join(root, "opencode.db-wal")
			if tc.size != nil {
				require.NoError(t, os.WriteFile(walPath, make([]byte, *tc.size), 0o600))
			}
			if tc.remove {
				require.NoError(t, os.Remove(walPath))
			}

			cfg := config.Config{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentOpenCode: {root},
				},
			}
			loop, _, _ := newTestLoop(func(context.Context, pushReason) error {
				return errors.New("non-data WAL batches must not schedule a push")
			})
			require.NoError(t, notifyPushForWatchBatchWithConfig(
				t.Context(), loop, cfg, syncpkg.WatchBatch{Paths: []string{walPath}},
			))
			pending, _ := pushLoopPendingState(loop)
			assert.False(t, pending,
				"non-data WAL batches must not mark the push loop dirty")
			t.Logf("reason_change_attempts=0 wal=%s", tc.name)
		})
	}
}

func TestDaemonPGPushWatchRetainsDataBearingMixedBatches(t *testing.T) {
	root := t.TempDir()
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {root},
		},
	}
	walPath := filepath.Join(root, "opencode.db-wal")
	require.NoError(t, os.WriteFile(walPath, make([]byte, 33), 0o600))

	tests := []struct {
		name  string
		paths []string
	}{
		{
			name: "main database",
			paths: []string{
				filepath.Join(root, "opencode.db-shm"),
				filepath.Join(root, "opencode.db"),
			},
		},
		{
			name:  "framed WAL",
			paths: []string{filepath.Join(root, "opencode.db-shm"), walPath},
		},
		{
			name: "unknown sidecar",
			paths: []string{
				filepath.Join(root, "opencode.db-shm"),
				filepath.Join(root, "opencode.db-backup"),
			},
		},
		{
			name:  "wrong root",
			paths: []string{filepath.Join(t.TempDir(), "opencode.db-shm")},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			loop, _, _ := newTestLoop(func(context.Context, pushReason) error {
				return nil
			})
			require.NoError(t, notifyPushForWatchBatchWithConfig(
				t.Context(), loop, cfg, syncpkg.WatchBatch{Paths: tc.paths},
			))
			pending, _ := pushLoopPendingState(loop)
			assert.True(t, pending,
				"data-bearing or unclassified paths must retain notification")
			t.Logf("notification_retained=%s paths=%d", tc.name, len(tc.paths))
		})
	}
}

func TestDaemonPGPushWatchRetainsAmbiguousOverlappingRootBatch(t *testing.T) {
	root := t.TempDir()
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {root},
			parser.AgentKilo:     {root},
		},
	}
	loop, _, _ := newTestLoop(func(context.Context, pushReason) error {
		return nil
	})
	require.NoError(t, notifyPushForWatchBatchWithConfig(
		t.Context(), loop, cfg, syncpkg.WatchBatch{
			Paths: []string{filepath.Join(root, "opencode.db-shm")},
		},
	))
	pending, _ := pushLoopPendingState(loop)
	assert.True(t, pending,
		"ambiguous provider ownership must retain the notification")
	t.Log("notification_retained=ambiguous overlap paths=1")
}

func setupOpenCodeSHMRelevanceRoot(tb testing.TB, sessionFiles int) (string, config.Config) {
	tb.Helper()
	root := tb.TempDir()
	sessionRoot := filepath.Join(root, "storage", "session", "global")
	require.NoError(tb, os.MkdirAll(sessionRoot, 0o700))
	for i := range sessionFiles {
		require.NoError(tb, os.WriteFile(
			filepath.Join(sessionRoot, fmt.Sprintf("session-%d.json", i)),
			[]byte("{}"), 0o600,
		))
	}
	return root, config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {root},
		},
	}
}

func TestDaemonPGPushWatchRelevanceSuppressesUnrelatedSHM(t *testing.T) {
	t.Parallel()
	root, cfg := setupOpenCodeSHMRelevanceRoot(t, 8)
	loop, _, _ := newTestLoop(func(context.Context, pushReason) error {
		return errors.New("bounded SHM classification must suppress the push")
	})
	require.NoError(t, notifyPushForWatchBatchWithConfig(
		t.Context(), loop, cfg, syncpkg.WatchBatch{
			Paths: []string{filepath.Join(root, "opencode.db-shm")},
		},
	))
	pending, _ := pushLoopPendingState(loop)
	assert.False(t, pending)
}

func BenchmarkDaemonPGPushWatchRelevanceSHM(b *testing.B) {
	for _, sessionFiles := range []int{1, 64} {
		b.Run(fmt.Sprintf("sessions_%d", sessionFiles), func(b *testing.B) {
			root, cfg := setupOpenCodeSHMRelevanceRoot(b, sessionFiles)
			batch := syncpkg.WatchBatch{
				Paths: []string{filepath.Join(root, "opencode.db-shm")},
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				loop, _, _ := newTestLoop(func(context.Context, pushReason) error {
					return errors.New("bounded SHM classification must suppress the push")
				})
				require.NoError(b, notifyPushForWatchBatchWithConfig(
					b.Context(), loop, cfg, batch,
				))
				pending, _ := pushLoopPendingState(loop)
				require.False(b, pending)
			}
		})
	}
}

func TestPushWatchRelevancePreservesAuthoritativeBatches(t *testing.T) {
	root := t.TempDir()
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {root},
		},
	}
	tests := []struct {
		name        string
		batch       syncpkg.WatchBatch
		waitForPush bool
	}{
		{name: "FullSync", batch: syncpkg.WatchBatch{
			FullSync: true,
			Paths:    []string{filepath.Join(root, "opencode.db-shm")},
		}, waitForPush: true},
		{name: "LostEvents", batch: syncpkg.WatchBatch{
			LostEvents: true,
			Paths:      []string{filepath.Join(root, "opencode.db-shm")},
		}},
		{name: "ReconcileRoots", batch: syncpkg.WatchBatch{
			ReconcileRoots: []string{root},
			Paths:          []string{filepath.Join(root, "opencode.db-shm")},
		}, waitForPush: true},
		{name: "rename", batch: syncpkg.WatchBatch{
			Paths: []string{filepath.Join(root, "opencode.db-shm")},
			Renames: []syncpkg.WatchRename{{
				Path: filepath.Join(root, "opencode.db-shm"),
				Root: root, ItemType: syncpkg.ItemIsFile,
			}},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pushed := make(chan pushReason, 1)
			loop, fire, _ := newTestLoop(func(_ context.Context, reason pushReason) error {
				pushed <- reason
				return nil
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go loop.Run(ctx)
			if tc.waitForPush {
				done := make(chan error, 1)
				go func() {
					done <- notifyPushForWatchBatchWithConfig(ctx, loop, cfg, tc.batch)
				}()
				fire <- time.Now()
				require.NoError(t, <-done)
				assert.Equal(t, reasonChange, <-pushed)
			} else {
				require.NoError(t, notifyPushForWatchBatchWithConfig(t.Context(), loop, cfg, tc.batch))
			}
			if tc.waitForPush {
				pending, _ := pushLoopPendingState(loop)
				assert.False(t, pending)
			} else {
				pending, _ := pushLoopPendingState(loop)
				assert.True(t, pending)
			}
			t.Logf("authoritative=%s notification_retained=true", tc.name)
		})
	}
}

func TestResolveArchiveWriteBackendCopiesNoSyncRuntime(t *testing.T) {
	dataDir := t.TempDir()
	host, port := testPingServer(t)
	_, err := WriteDaemonRuntimeWithAuthAndNoSync(nil,
		dataDir, host, port, "test", "", false, false, true, nil,
	)
	require.NoError(t, err)
	t.Cleanup(func() { RemoveDaemonRuntime(dataDir) })

	backend, cleanup, err := resolveArchiveWriteBackend(
		t.Context(), config.Config{DataDir: dataDir}, transportIntentArchiveWrite)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	daemonBackend, ok := backend.(daemonArchiveWriteBackend)
	require.True(t, ok)
	assert.True(t, daemonBackend.appCfg.NoSync)
}

// canceledContext returns a context that has already been canceled.
func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// testLocalArchivePushStopsAfterCanceledSync asserts that a local push aborts
// with context.Canceled when its context is already canceled. push runs the
// backend-specific push call and returns its error.
func testLocalArchivePushStopsAfterCanceledSync(
	t *testing.T,
	push func(*localArchiveWriteBackend, context.Context) error,
) {
	t.Helper()
	backend := testLocalArchiveWriteBackend(t)

	var err error
	captureStdout(t, func() {
		err = push(backend, canceledContext())
	})

	require.ErrorIs(t, err, context.Canceled)
}

type noopPGTarget struct{}

func (noopPGTarget) EnsureSchema(context.Context) error { return nil }
func (noopPGTarget) PushWithOptions(
	context.Context, storage.PushOptions, func(storage.PushProgress),
) (storage.PushResult, error) {
	return storage.PushResult{}, nil
}
func (noopPGTarget) Close() error { return nil }

// The watcher's full recovery and rename promotion defer unavailable scopes
// to their polling probes, and pg watch's interval push is a plain SyncAll
// that never tombstones missed deletions. Local pg watch must therefore own
// those deferred scopes with a probe-gated authoritative poller: a root the
// watcher cannot cover (here a symlinked recursive root, the same obligation
// machinery that owns roots missing at startup on portable backends)
// registers a polling obligation, and the poller reconciles its scope
// authoritatively on ticks — with no watcher event and no floor push
// involved.
func TestLocalPGPushWatchGivesDeferredScopesAPollingOwner(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "sessions.db")
	database := dbtest.OpenTestDBAt(t, dbPath)
	target := t.TempDir()
	codexRoot := filepath.Join(t.TempDir(), "sessions")
	require.NoError(t, os.Symlink(target, codexRoot))

	backend := &localArchiveWriteBackend{
		appCfg: config.Config{
			DataDir:        dataDir,
			DBPath:         dbPath,
			InstallationID: "local",
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentCodex: {codexRoot},
			},
		},
		database: database,
	}

	ticks := make(chan time.Time, 1)
	owned := make(chan []string, 8)
	fire := make(chan time.Time)
	floor := make(chan time.Time)
	backend.watchHooks = &archivePushWatchHooks{
		newLoop: func(
			label string, _, _ time.Duration,
			push func(context.Context, pushReason, *syncpkg.WatchBatch) error,
		) (*pushLoop, func()) {
			return &pushLoop{
				debounce: time.Hour,
				dirty:    make(chan struct{}, 1),
				floor:    floor,
				after:    func(time.Duration) <-chan time.Time { return fire },
				push:     push,
				label:    label,
			}, func() {}
		},
		startupSync: func(context.Context, *syncpkg.Engine, bool) (bool, error) {
			return false, nil
		},
		newReplicaPusher: func(*syncpkg.Engine) *replicaPusher {
			return &replicaPusher{
				session: archivepush.ReplicaSession{
					Connect: func(context.Context) (storage.Pusher, error) { return noopPGTarget{}, nil },
				},
			}
		},
		newUnwatchedPoller: func(
			ctx context.Context, engine unwatchedPollSyncer,
		) unwatchedRootPoller {
			return newUnwatchedPollCoordinatorWithTicks(
				ctx, engine, ticks, func() {}, func(work func()) { work() },
				func(roots []string) {
					owned <- append([]string(nil), roots...)
				}, time.Now, time.After,
			)
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- backend.ReplicaPushWatch(
			ctx, pgReplica{}, storage.ConfiguredReplica{}, ReplicaPushConfig{}, nil, nil,
			time.Hour, time.Hour,
		)
	}()

	select {
	case roots := <-owned:
		assert.Contains(t, roots, codexRoot,
			"the unwatchable root's polling obligation must reach the pg watch poller")
	case err := <-done:
		require.FailNowf(t, "pg watch exited before registering obligations", "%v", err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "no polling obligation was registered for the unwatchable root")
	}

	// A session lands under the unwatched scope; only the poller's
	// authoritative tick can bring it into the archive.
	uuid := "d4e5f6a7-4444-4555-8666-777788889999"
	day := filepath.Join(codexRoot, "2026", "05", "04")
	require.NoError(t, os.MkdirAll(day, 0o755))
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			"2026-05-04T14:00:00Z", uuid, "/home/user/code/api",
			"codex_cli_rs",
		).
		AddCodexMessage("2026-05-04T14:00:01Z", "user", "hello").
		String()
	require.NoError(t, os.WriteFile(
		filepath.Join(day, "rollout-2026-05-04T14-31-58-"+uuid+".jsonl"),
		[]byte(content), 0o644,
	))

	require.Eventually(t, func() bool {
		select {
		case ticks <- time.Now():
		default:
		}
		session, err := database.GetSession(t.Context(), "codex:"+uuid)
		return err == nil && session != nil
	}, 10*time.Second, 20*time.Millisecond,
		"the returned root must be reconciled by the poller without watcher events or floor pushes")

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		require.FailNow(t, "pg watch did not shut down")
	}
}

func testLocalArchiveWriteBackend(t *testing.T) *localArchiveWriteBackend {
	t.Helper()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "sessions.db")
	database := dbtest.OpenTestDBAt(t, dbPath)

	return &localArchiveWriteBackend{
		appCfg: config.Config{
			DataDir: dataDir,
			DBPath:  dbPath,
		},
		database: database,
	}
}

func TestResolveArchiveWriteBackendRequiresDaemon(t *testing.T) {
	for _, tt := range []struct {
		state       string
		wantErr     error
		wantMessage string
	}{
		{state: "absent", wantErr: errNoWritableDaemon},
		{state: "read-only", wantErr: db.ErrReadOnly, wantMessage: "is read-only"},
	} {
		t.Run(tt.state, func(t *testing.T) {
			dir := t.TempDir()
			cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), RequireDaemon: true}
			starts := 0
			stubStartBackgroundServeForTransport(t, func(context.Context, *config.Config, time.Duration, bool) (*DaemonRuntime, error) {
				starts++
				return nil, errors.New("unexpected autostart")
			})
			switch tt.state {
			case "read-only":
				host, port := testPingServer(t)
				writeDaemonRuntimeForTest(t, dir, host, port, version, true)
			}
			_, cleanup, err := resolveArchiveWriteBackend(t.Context(), cfg, transportIntentLongLived)
			if cleanup != nil {
				cleanup()
			}
			require.Error(t, err)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			}
			if tt.wantMessage != "" {
				require.ErrorContains(t, err, tt.wantMessage)
				require.NotErrorIs(t, err, errNoWritableDaemon)
			}
			assert.Zero(t, starts)
			assert.NoFileExists(t, cfg.DBPath)
		})
	}
}

// The title index may start a push. Retry log events update only the local
// archive; unrelated SQLite databases and lock files do not update anything.
func TestDaemonPushWatchIgnoresCodexHomeFiles(t *testing.T) {
	home := t.TempDir()
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {filepath.Join(home, "sessions")},
		},
	}
	for _, tc := range []struct {
		paths []string
		push  bool
	}{
		{[]string{filepath.Join(home, parser.CodexRetryLogFilename), filepath.Join(home, "state_5.sqlite-wal")}, false},
		{[]string{filepath.Join(home, parser.CodexRetryLogFilename+"-wal")}, false},
		{[]string{filepath.Join(home, parser.CodexSessionIndexFilename)}, true},
		{[]string{filepath.Join(home, parser.CodexRetryLogFilename), filepath.Join(home, parser.CodexSessionIndexFilename)}, true},
	} {
		loop, _, _ := newTestLoop(func(context.Context, pushReason) error { return nil })
		require.NoError(t, notifyPushForWatchBatchWithConfig(
			t.Context(), loop, cfg, syncpkg.WatchBatch{Paths: tc.paths},
		))
		pending, _ := pushLoopPendingState(loop)
		assert.Equal(t, tc.push, pending, "paths %v", tc.paths)
	}
}

func TestCodexRetryLogArchiveWatchSyncsWithoutPush(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(root, 0o700))
	dirs := map[parser.AgentType][]string{parser.AgentCodex: {root}}
	cfg := config.Config{AgentDirs: dirs}
	archive := dbtest.OpenTestDB(t)
	engine := syncpkg.NewEngine(ctx, archive, syncpkg.EngineConfig{AgentDirs: dirs, Machine: "local"})
	t.Cleanup(engine.Close)
	loop, _, _ := newTestLoop(func(context.Context, pushReason) error { return nil })
	lane := archiveSyncLane{engine: engine, loop: loop}
	path := filepath.Join(home, parser.CodexRetryLogFilename)
	store, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(ctx, `PRAGMA journal_mode=WAL;
		CREATE TABLE logs (id INTEGER PRIMARY KEY, ts INTEGER, ts_nanos INTEGER, level TEXT,
			target TEXT, feedback_log_body TEXT, thread_id TEXT);
		INSERT INTO logs VALUES (1, 1700000000, 0, 'WARN', 'codex_core::responses_retry',
			'stream disconnected - retrying sampling request (1/5 in 183ms)... retries=1 max_retries=5 sampling_error=Transport error.', '00000000-0000-4000-8000-000000000001')`)
	require.NoError(t, err)
	require.NoError(t, lane.watchCallback(cfg)(ctx, syncpkg.WatchBatch{Paths: []string{path + "-wal"}}))
	events, err := archive.ListCodexRetryEvents(ctx, db.CodexRetryFilter{})
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, "Transport error.", events[0].Reason)
	pending, _ := pushLoopPendingState(loop)
	assert.False(t, pending)
}
