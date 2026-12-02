package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/archivesource"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/server"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// reportingDaemon is a writable daemon serving reporting exports. It records
// each sync request so a test can check what the export asked for.
type reportingDaemon struct {
	dataDir string
	ep      testDaemonEndpoint
	mu      sync.Mutex
	syncs   []url.Values
}

func newReportingDaemon(t *testing.T, cfg config.Config, database *db.DB, engine *agentsync.Engine, options ...server.Option) *reportingDaemon {
	t.Helper()
	d := &reportingDaemon{dataDir: cfg.DataDir}
	ts := httptest.NewUnstartedServer(nil)
	cfg.Port = ts.Listener.Addr().(*net.TCPAddr).Port
	handler := server.New(cfg, database, engine, append(options, server.WithBaseContext(t.Context()))...).Handler()
	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sync" {
			d.mu.Lock()
			d.syncs = append(d.syncs, r.URL.Query())
			d.mu.Unlock()
		}
		handler.ServeHTTP(w, r)
	})
	ts.Start()
	t.Cleanup(ts.Close)
	d.ep = serverEndpoint(t, ts)
	return d
}

func (d *reportingDaemon) publish() error {
	_, err := WriteDaemonRuntime(d.dataDir, d.ep.Host, d.ep.Port, "test", false)
	return err
}

// requireFullSyncs checks that the exports made n sync requests, each
// for a waited, complete pass over local sources.
func (d *reportingDaemon) requireFullSyncs(t *testing.T, n int) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	require.Len(t, d.syncs, n)
	for _, query := range d.syncs {
		assert.Equal(t, "true", query.Get("wait"))
		assert.Empty(t, query.Get("local_only"))
		assert.Empty(t, query.Get("changes_only"))
	}
}

func writeReportingGeminiSession(t *testing.T, root, id string) {
	t.Helper()
	path := reloadGeminiSessionPath(root, id)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	message := testjsonl.GeminiAssistantMsg("reply", "2026-08-09T10:01:00Z", "hello", &testjsonl.GeminiMsgOpts{Model: "gemini-test"})
	message["tokens"] = map[string]int{"input": 700, "output": 50}
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.GeminiSessionJSON(id, "project", "2026-08-09T10:00:00Z", "2026-08-09T10:01:00Z", []map[string]any{message})), 0o644))
}

func exportReportingHour(t *testing.T) (string, error) {
	t.Helper()
	return exportReportingHourContext(t.Context())
}

func exportReportingHourContext(ctx context.Context) (string, error) {
	root := newExportReportingTestRoot(time.Date(2026, 8, 10, 0, 0, 0, 0, time.UTC))
	var stdout bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"export", "hour", "2026-08-09-10"})
	err := root.ExecuteContext(ctx)
	return stdout.String(), err
}

// signalWriter closes waiting on its first write.
type signalWriter struct {
	once    sync.Once
	waiting chan struct{}
}

func (w *signalWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.waiting) })
	return len(p), nil
}

func requireReportingInputTokens(t *testing.T, stdout string, want int64) {
	t.Helper()
	var hour export.ReportingHour
	require.NoError(t, json.Unmarshal([]byte(stdout), &hour))
	assert.Equal(t, want, hour.Usage.Totals.InputTokens)
}

func requireReportingArchiveNotCurrent(t *testing.T, dataDir, stdout string, err error) {
	t.Helper()
	var diagnostic *cliDiagnosticError
	require.ErrorAs(t, err, &diagnostic)
	assert.Equal(t, cliUnavailableExitCode, diagnostic.code)
	require.ErrorContains(t, err, "local archive "+filepath.Join(dataDir, "sessions.db")+" is not current")
	assert.Empty(t, stdout)
}

// An idle daemon has not read files written under a polled root, a Gemini
// tmp directory reached through a symlink, and no watcher event reports them.
func TestExportReportingCatchesUpIdleDaemon(t *testing.T) {
	for _, slow := range []bool{false, true} {
		name := "fresh"
		if slow {
			name = "catch-up exceeds wait budget"
		}
		t.Run(name, func(t *testing.T) {
			dataDir := testDataDir(t)
			root, polled := t.TempDir(), t.TempDir()
			requireSymlinkOrSkip(t, polled, filepath.Join(root, "tmp"))
			cfg := config.Config{DataDir: dataDir, DBPath: filepath.Join(dataDir, "sessions.db"), Host: "127.0.0.1", AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
			database := dbtest.OpenTestDBAt(t, cfg.DBPath)
			engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: cfg.AgentDirs, Machine: "test-machine"})
			t.Cleanup(engine.Close)
			engine.SyncAll(t.Context(), nil)
			ingestion := newDaemonIngestion(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
			t.Cleanup(ingestion.Stop)
			pauseAfterStartup(t, ingestion)
			for i := range 3 {
				writeReportingGeminiSession(t, root, "overnight-"+strconv.Itoa(i))
			}
			daemon := newReportingDaemon(t, cfg, database, engine, server.WithIngestionFreshness(ingestion),
				server.WithLocalSyncRunner(ingestion.foregroundSync(newForegroundSyncRunner(t.Context(), cfg, engine, database, nil))))
			require.NoError(t, daemon.publish())

			if slow {
				entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
				go func() {
					defer close(finished)
					_ = engine.RunExclusive(func() error { close(entered); <-release; return nil })
				}()
				<-entered
				stdout, err := exportReportingHour(t)
				close(release)
				<-finished
				requireReportingArchiveNotCurrent(t, dataDir, stdout, err)
			}
			stdout, err := exportReportingHour(t)
			require.NoError(t, err)
			requireReportingInputTokens(t, stdout, 2100)
			daemon.requireFullSyncs(t, map[bool]int{false: 1, true: 2}[slow])
		})
	}
}

func TestExportReportingIncompleteSync(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stats agentsync.SyncStats
		err   error
	}{
		{name: "error", err: errors.New("source sync failed")},
		{name: "failed", stats: agentsync.SyncStats{Failed: 1}},
		{name: "aborted", stats: agentsync.SyncStats{Aborted: true}},
		{name: "deferred", stats: agentsync.SyncStats{Deferred: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := testDataDir(t)
			cfg := config.Config{DataDir: dataDir, DBPath: filepath.Join(dataDir, "sessions.db"), Host: "127.0.0.1"}
			database := dbtest.OpenTestDBAt(t, cfg.DBPath)
			var runs atomic.Int32
			daemon := newReportingDaemon(t, cfg, database, nil, server.WithLocalSyncRunner(func(context.Context, func(agentsync.Progress)) (agentsync.SyncStats, error) {
				runs.Add(1)
				return tc.stats, tc.err
			}))
			require.NoError(t, daemon.publish())
			stdout, err := exportReportingHour(t)
			requireReportingArchiveNotCurrent(t, dataDir, stdout, err)
			assert.EqualValues(t, 1, runs.Load())
			daemon.requireFullSyncs(t, 1)
		})
	}
}

func TestExportReportingCachedFailureKeepsArchiveStale(t *testing.T) {
	dataDir := testDataDir(t)
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
	t.Setenv(syncWorkerChildEnvVar, "1")
	geminiRoot, piebaldRoot := t.TempDir(), t.TempDir()
	cfg := config.Config{DataDir: dataDir, DBPath: filepath.Join(dataDir, "sessions.db"), Host: "127.0.0.1", AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {geminiRoot}, parser.AgentPiebald: {piebaldRoot}}}
	database, lock := openTestWriteDB(t, cfg)
	engine := agentsync.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	ingestion := newDaemonIngestion(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
	t.Cleanup(ingestion.Stop)
	pauseAfterStartup(t, ingestion)

	source, err := sql.Open("sqlite3", filepath.Join(piebaldRoot, parser.PiebaldDBFilename))
	require.NoError(t, err)
	_, err = source.ExecContext(t.Context(), `CREATE TABLE chats (id INTEGER PRIMARY KEY, created_at TEXT, updated_at TEXT, is_deleted INTEGER, message_count INTEGER);
		INSERT INTO chats VALUES (1, '2026-08-09T10:00:00Z', '2026-08-09T10:01:00Z', 0, 1)`)
	require.NoError(t, err)
	require.NoError(t, source.Close())
	writeReportingGeminiSession(t, geminiRoot, "first")
	writeReportingGeminiSession(t, geminiRoot, "second")

	var workers atomic.Int32
	restore := stubLaunchSyncWorker(t, func(ctx context.Context, c config.Config, request syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
		workers.Add(1)
		var wire bytes.Buffer
		workerErr := runSyncWorkerContext(ctx, c, request, &wire)
		result, err := readWorkerResult(&wire, nil)
		return result, errors.Join(workerErr, err)
	})
	defer restore()
	runner := func(ctx context.Context, _ func(agentsync.Progress)) (agentsync.SyncStats, error) {
		stats, _, err := runForegroundWorkerSyncPass(ctx, t.Context(), cfg, engine, database, lock, nil)
		return stats, err
	}
	daemon := newReportingDaemon(t, cfg, database, engine, server.WithIngestionFreshness(ingestion), server.WithLocalSyncRunner(ingestion.foregroundSync(runner)))
	require.NoError(t, daemon.publish())
	stdout, err := exportReportingHour(t)
	requireReportingArchiveNotCurrent(t, dataDir, stdout, err)
	stdout, err = exportReportingHour(t)
	assert.EqualValues(t, 2, workers.Load())
	daemon.requireFullSyncs(t, 2)
	requireReportingArchiveNotCurrent(t, dataDir, stdout, err)
}

func TestExportReportingImportsAttachedHistoryWithWorker(t *testing.T) {
	for _, offline := range []bool{false, true} {
		name := "attached history"
		if offline {
			name = "unreachable archive"
		}
		t.Run(name, func(t *testing.T) {
			cfg := testConfigWithClaudeFixture(t)
			t.Setenv("AGENTSVIEW_DATA_DIR", cfg.DataDir)
			t.Setenv(syncWorkerChildEnvVar, "1")
			cfg.Host = "127.0.0.1"
			cfg.ArchiveSources = []config.ArchiveSource{archiveSourceCommandFixture(t)}
			if offline {
				cfg.ArchiveSources[0].Repository = filepath.Join(t.TempDir(), "missing")
			}
			database, lock := openTestWriteDB(t, cfg)
			engine := agentsync.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
			t.Cleanup(engine.Close)
			engine.SyncAll(t.Context(), nil)
			ingestion := newDaemonIngestion(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
			attached, err := archivesource.NewManager(t.Context(), cfg, database, engine, ingestion.FlushPending)
			require.NoError(t, err)
			t.Cleanup(attached.Close)
			t.Cleanup(ingestion.Stop)
			ingestion.attached = attached
			pauseAfterStartup(t, ingestion)
			var workers atomic.Int32
			restore := stubLaunchSyncWorker(t, func(ctx context.Context, c config.Config, request syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
				workers.Add(1)
				var wire bytes.Buffer
				workerErr := runSyncWorkerContext(ctx, c, request, &wire)
				result, err := readWorkerResult(&wire, nil)
				return result, errors.Join(workerErr, err)
			})
			defer restore()
			runner := func(ctx context.Context, _ func(agentsync.Progress)) (agentsync.SyncStats, error) {
				stats, _, err := runForegroundWorkerSyncPass(ctx, t.Context(), cfg, engine, database, lock, nil)
				return stats, err
			}
			daemon := newReportingDaemon(t, cfg, database, engine, server.WithIngestionFreshness(ingestion), server.WithArchiveSources(attached),
				server.WithLocalSyncRunner(ingestion.foregroundSync(withAttachedSources(attached, runner))))
			require.NoError(t, daemon.publish())
			stdout, err := exportReportingHour(t)
			assert.EqualValues(t, 1, workers.Load())
			daemon.requireFullSyncs(t, 1)
			if offline {
				requireReportingArchiveNotCurrent(t, cfg.DataDir, stdout, err)
				return
			}
			require.NoError(t, err)
			messages, err := database.GetAllMessages(t.Context(), attachedSessionID)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, "archived message", messages[0].Content)
		})
	}
}

func TestExportReportingWaitsForStartingDaemon(t *testing.T) {
	for _, publish := range []bool{true, false} {
		name := "runtime appears"
		if !publish {
			name = "runtime never appears"
		}
		t.Run(name, func(t *testing.T) {
			dataDir := testDataDir(t)
			cfg := config.Config{DataDir: dataDir, DBPath: filepath.Join(dataDir, "sessions.db"), Host: "127.0.0.1"}
			database := dbtest.OpenTestDBAt(t, cfg.DBPath)
			MarkDaemonStarting(t.Context(), dataDir)
			t.Cleanup(func() { UnmarkDaemonStarting(dataDir) })
			newStartupStateWriter(dataDir, time.Now).SetPhase("Opening archive")
			daemon := newReportingDaemon(t, cfg, database, nil)
			// The export reports startup progress once it finds only the start lock.
			progress := &signalWriter{waiting: make(chan struct{})}
			published := make(chan error, 1)
			go func() {
				select {
				case <-progress.waiting:
				case <-t.Context().Done():
					return
				}
				if publish {
					published <- daemon.publish()
				} else {
					published <- nil
				}
			}()
			started := time.Now()
			stdout, err := exportReportingHourContext(context.WithValue(t.Context(), daemonProgressContextKey{}, progress))
			select {
			case <-progress.waiting:
			default:
				require.FailNow(t, "the export did not wait for the starting daemon", "%v", err)
			}
			require.NoError(t, <-published)
			if publish {
				require.NoError(t, err)
				assert.NotEmpty(t, stdout)
				daemon.requireFullSyncs(t, 1)
				return
			}
			requireReportingArchiveNotCurrent(t, dataDir, stdout, err)
			require.ErrorContains(t, err, "the daemon is unavailable")
			assert.Less(t, time.Since(started), ingestionWaitBudget+time.Second)
		})
	}
}

func TestExportReportingIncompatibleDaemon(t *testing.T) {
	for _, tc := range []struct {
		name, key, value, want string
	}{
		{"older API", runtimeAPIVersion, strconv.Itoa(daemonAPIVersion - 1), "restart the daemon"},
		{"older data", runtimeDataVersion, strconv.Itoa(db.CurrentDataVersion() - 1), "restart the daemon"},
		{"newer API", runtimeAPIVersion, strconv.Itoa(daemonAPIVersion + 1), staleClientUpgradeHint()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := testDataDir(t)
			writeLiveRuntime(t, dataDir, false, withRuntimeMetadata(tc.key, tc.value))
			stdout, err := exportReportingHour(t)
			require.ErrorContains(t, err, tc.want)
			assert.Empty(t, stdout)
		})
	}
}

func TestExportReportingNoSyncDaemon(t *testing.T) {
	dataDir := testDataDir(t)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	ts := httptest.NewUnstartedServer(nil)
	cfg := config.Config{Host: "127.0.0.1", Port: ts.Listener.Addr().(*net.TCPAddr).Port}
	handler := server.New(cfg, database, nil).Handler()
	var syncCalls atomic.Int32
	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sync" {
			syncCalls.Add(1)
		}
		handler.ServeHTTP(w, r)
	})
	ts.Start()
	t.Cleanup(ts.Close)
	writeRuntimeRecordFixture(t, dataDir, runtimeRecordForEndpoint(serverEndpoint(t, ts), withRuntimeMetadata(runtimeNoSync, "true")))
	stdout, _, err := executeExportSessionsCommand(newExportReportingTestRoot(time.Date(2026, 8, 10, 0, 0, 0, 0, time.UTC)), "export", "hour", "2026-08-09-10")
	require.NoError(t, err)
	assert.NotEmpty(t, stdout)
	assert.Zero(t, syncCalls.Load())
}

func TestRestartDoesNotWaitForIdleCatchup(t *testing.T) {
	f := newIngestionLifecycleFixture(t)
	f.ingestion.Suspend()
	f.ingestion.applying.Wait()
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		_ = f.engine.RunExclusive(func() error { close(entered); <-release; return nil })
	}()
	<-entered
	defer func() { close(release); <-finished }()
	ts := serveIngestionArchive(t, f.cfg, f.database, f.engine, f.ingestion,
		server.WithDaemonRestart(func(context.Context, config.Config) error { return nil }))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/v1/daemon/restart", nil)
	require.NoError(t, err)
	req.Header.Set("Origin", ts.URL)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.True(t, f.ingestion.Pending())
}

func TestIdleDirectReadWakesDaemon(t *testing.T) {
	for _, slow := range []bool{false, true} {
		name := "fresh"
		if slow {
			name = "catch-up exceeds wait budget"
		}
		t.Run(name, func(t *testing.T) {
			f := newIngestionLifecycleFixture(t)
			f.cfg.DataDir = t.TempDir()
			pauseAfterStartup(t, f.ingestion)
			writeReloadGeminiSession(t, f.root, "overnight")
			collectWhilePaused(f.ingestion, reloadGeminiSessionPath(f.root, "overnight"))
			ts := serveIngestionArchive(t, f.cfg, f.database, f.engine, f.ingestion)
			ep := serverEndpoint(t, ts)
			_, err := WriteDaemonRuntime(f.cfg.DataDir, ep.Host, ep.Port, "test", false)
			require.NoError(t, err)

			unblock := func() {}
			if slow {
				entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
				unblock = sync.OnceFunc(func() { close(release); <-finished })
				defer unblock()
				go func() {
					defer close(finished)
					_ = f.engine.RunExclusive(func() error { close(entered); <-release; return nil })
				}()
				<-entered
			}

			stderr := captureStderr(t, func() {
				ensureFreshData(t.Context(), f.cfg, f.database, false)
			})

			assert.True(t, f.ingestion.Active(), "the direct reader wakes daemon collection")
			if slow {
				assert.Equal(t, apiclient.ArchiveStaleWarning+"\n", stderr)
			} else {
				assert.Empty(t, stderr)
			}
			unblock()
			f.ingestion.applying.Wait()
			assert.True(t, sessionImported(t, f.database, "gemini:overnight"),
				"the wake syncs the change collected during the pause")
		})
	}
}

func TestIdleDirectReadSkipsSyncWhileDaemonOwnsArchive(t *testing.T) {
	for _, state := range []string{"request fails", "starting", "incompatible"} {
		t.Run(state, func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			root := t.TempDir()
			cfg := config.Config{DataDir: runtimeTestDir(t), Host: "127.0.0.1", AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
			var reads atomic.Int64
			switch state {
			case "request fails":
				ts := httptest.NewUnstartedServer(nil)
				cfg.Port = ts.Listener.Addr().(*net.TCPAddr).Port
				daemon := server.New(cfg, database, nil).Handler()
				ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/v1/codex-cloud/status" {
						reads.Add(1)
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					daemon.ServeHTTP(w, r)
				})
				ts.Start()
				t.Cleanup(ts.Close)
				_, err := WriteDaemonRuntime(cfg.DataDir, cfg.Host, cfg.Port, "test", false)
				require.NoError(t, err)
			case "starting":
				MarkDaemonStarting(t.Context(), cfg.DataDir)
				t.Cleanup(func() { UnmarkDaemonStarting(cfg.DataDir) })
			case "incompatible":
				writeLiveRuntime(t, cfg.DataDir, false, withRuntimeAPIVersion(0))
			}
			writeReloadGeminiSession(t, root, "overnight")

			stderr := captureStderr(t, func() {
				ensureFreshData(t.Context(), cfg, database, false)
			})

			assert.Equal(t, apiclient.ArchiveStaleWarning+"\n", stderr)
			if state == "request fails" {
				assert.Equal(t, int64(1), reads.Load(), "the reader attempts to wake the running daemon")
			}
			messages, err := database.GetAllMessages(t.Context(), "gemini:overnight")
			require.NoError(t, err)
			assert.Empty(t, messages, "the daemon owns ingestion even when a wake request cannot succeed")
		})
	}
}

func TestIdleAutomaticWakeReconcilesDeletedSource(t *testing.T) {
	f := newIngestionLifecycleFixture(t)
	pauseAfterStartup(t, f.ingestion)
	path := reloadGeminiSessionPath(f.root, "retained")
	require.NoError(t, os.Remove(path))
	collectWhilePaused(f.ingestion, path)
	before, err := f.database.GetSessionFull(t.Context(), "gemini:retained")
	require.NoError(t, err)
	require.NotNil(t, before)
	require.Nil(t, before.SourceMissingAt)

	require.True(t, f.ingestion.EnsureFresh(t.Context()))
	f.ingestion.applying.Wait()

	after, err := f.database.GetSessionFull(t.Context(), "gemini:retained")
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.NotNil(t, after.SourceMissingAt, "wake reconciles sources removed while collection was suspended")
	assert.Nil(t, after.DeletedAt, "missing sources retain their archived history")
	messages, err := f.database.GetAllMessages(t.Context(), "gemini:retained")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "hello from retained", messages[0].Content)
}

func TestIdleManualWakeReconcilesDeletedSource(t *testing.T) {
	f := newIngestionLifecycleFixture(t)
	pauseAfterStartup(t, f.ingestion)
	path := reloadGeminiSessionPath(f.root, "retained")
	require.NoError(t, os.Remove(path))
	collectWhilePaused(f.ingestion, path)
	runner := server.LocalSyncRunner(func(ctx context.Context, progress func(agentsync.Progress)) (agentsync.SyncStats, error) {
		return syncAllReleasingStartupMaintenance(ctx, f.engine, progress), nil
	})
	_, err := f.ingestion.foregroundSync(runner)(t.Context(), nil)
	require.NoError(t, err)
	f.ingestion.applying.Wait()

	after, err := f.database.GetSessionFull(t.Context(), "gemini:retained")
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.NotNil(t, after.SourceMissingAt, "manual wake reconciles sources deleted while suspended")
	assert.Nil(t, after.DeletedAt)
	messages, err := f.database.GetAllMessages(t.Context(), "gemini:retained")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "hello from retained", messages[0].Content)
}

func TestIdleWakeReleasesSkippedStartupMaintenance(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	root := t.TempDir()
	cfg := config.Config{Host: "127.0.0.1", SkipInitialSync: true, AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: cfg.AgentDirs, Machine: "test-machine", DeferStartupMaintenance: true,
	})
	t.Cleanup(engine.Close)
	tracker := server.NewIdleTracker(0, func() {})
	ingestion := newDaemonIngestion(t.Context(), cfg, engine, database, tracker, nil)
	t.Cleanup(ingestion.Stop)
	require.False(t, engine.StartupReconciled())
	ingestion.Suspend()
	ingestion.applying.Wait()
	writeReloadGeminiSession(t, root, "overnight")

	require.True(t, ingestion.EnsureFresh(t.Context()))
	ingestion.applying.Wait()
	require.True(t, sessionImported(t, database, "gemini:overnight"))
	requireStartupMaintenanceReleased(t, engine)

	assert.True(t, engine.StartupReconciled())
}

func TestDaemonIngestionFailedCatchupClearsPending(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("fixture needs enforced POSIX file permissions")
	}
	f := newIngestionLifecycleFixture(t)
	pauseAfterStartup(t, f.ingestion)
	writeReloadGeminiSession(t, f.root, "overnight")
	path := reloadGeminiSessionPath(f.root, "overnight")
	require.NoError(t, os.Chmod(path, 0))
	collectWhilePaused(f.ingestion, path)
	t.Cleanup(func() { require.NoError(t, os.Chmod(path, 0o600)) })
	_, err := os.ReadFile(path)
	require.ErrorIs(t, err, os.ErrPermission)
	logs := captureLogOutput(t)
	ts := serveIngestionArchive(t, f.cfg, f.database, f.engine, f.ingestion)
	headers, body := searchIngestionArchive(t, ts.URL, "overnight")
	f.ingestion.applying.Wait()
	f.ingestion.Stop()
	assert.NotContains(t, body, "hello from overnight")
	assert.Empty(t, headers.Get(apiclient.ArchiveStaleHeader))
	assert.False(t, f.ingestion.Pending(), "a finished wake pass clears pending even when a source fails")
	// The watcher can finish before the wake flush starts, leaving the failed
	// file waiting for retry. Its callback reports the failure in either order.
	assert.Contains(t, logs.String(), "watcher callback: changed-path sync incomplete: 1 source or archive failures")
}

func TestIdleManualWakeRunsOneFullPass(t *testing.T) {
	var lists atomic.Int64
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lists.Add(1)
		_, _ = io.WriteString(w, "<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>")
	}))
	defer remote.Close()
	t.Setenv("AWS_S3_ENDPOINT", remote.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "test-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
	t.Setenv("AWS_REGION", "us-east-1")
	cfg := testConfigWithClaudeFixture(t)
	cfg.Host = "127.0.0.1"
	cfg.AgentDirs[parser.AgentClaude] = append(cfg.AgentDirs[parser.AgentClaude], "s3://bucket/sessions")
	database, lock := openTestWriteDB(t, cfg)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{AgentDirs: cfg.AgentDirs, Machine: "test-machine"})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	ingestion := newDaemonIngestion(t.Context(), cfg, engine, database, server.NewIdleTracker(0, func() {}), nil)
	t.Cleanup(ingestion.Stop)
	ingestion.Suspend()
	ingestion.applying.Wait()
	lists.Store(0)
	restore := stubLaunchSyncWorker(t, func(ctx context.Context, c config.Config, request syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
		var wire bytes.Buffer
		workerErr := runSyncWorkerContext(ctx, c, request, &wire)
		result, err := readWorkerResult(&wire, nil)
		return result, errors.Join(workerErr, err)
	})
	defer restore()
	type readerResult struct {
		headers http.Header
		status  int
		lists   int64
		err     error
	}
	readers := make(chan readerResult, 1)
	var client *apiclient.Client
	runner := server.LocalSyncRunner(func(ctx context.Context, _ func(agentsync.Progress)) (agentsync.SyncStats, error) {
		response, err := client.GetAPIV1SearchWithResponse(ctx, &apiclient.GetAPIV1SearchRequestOptions{Query: &apiclient.GetAPIV1SearchQuery{Q: "hello"}})
		if err != nil {
			readers <- readerResult{err: err}
			return agentsync.SyncStats{}, err
		}
		readers <- readerResult{headers: response.HTTPResponse.Header, status: response.StatusCode, lists: lists.Load()}
		stats, _, err := runForegroundWorkerSyncPass(ctx, t.Context(), cfg, engine, database, lock, nil)
		return stats, err
	})
	ts := serveIngestionArchive(t, cfg, database, engine, ingestion, server.WithLocalSyncRunner(ingestion.foregroundSync(withAttachedSources(ingestion.attached, runner))))
	client, err := apiclient.NewHTTPClient(ts.URL, "", ts.Client())
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/sync", nil)
	require.NoError(t, err)
	request.Header.Set("Origin", ts.URL)
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusOK, response.StatusCode)
	assert.NotContains(t, string(body), "event: error")
	reader := <-readers
	require.NoError(t, reader.err)
	assert.Equal(t, http.StatusOK, reader.status)
	assert.Equal(t, "true", reader.headers.Get(apiclient.ArchiveStaleHeader))
	assert.Zero(t, reader.lists, "a concurrent reader shares the foreground pass instead of starting discovery")
	ingestion.applying.Wait()
	assert.Equal(t, int64(1), lists.Load(), "a manual sync can satisfy the pending catch-up in one pass")
}
