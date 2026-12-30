package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/server"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func writeRestartSession(t *testing.T, cfg config.Config, id string) string {
	t.Helper()
	path := filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "-home-proj0", id+".jsonl")
	content := testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-02T00:00:00Z", id).AddClaudeAssistant("2026-01-02T00:00:01Z", "reply").AddClaudeUser("2026-01-02T00:00:02Z", "follow up").String()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

// startRestartServe runs an ordinary serve and returns its base URL once the
// runtime record is published.
func startRestartServe(t *testing.T, cfg config.Config, opts serveOptions) string {
	t.Helper()
	base, _ := startRestartServeOnEvents(t, cfg, opts)
	return base
}

func restartGet(t *testing.T, url string) string {
	t.Helper()
	return restartGetBody(t, 10*time.Second, url)
}

// restartUntimedGet reads a 200 response body with no client time limit.
func restartUntimedGet(t *testing.T, url string) string {
	t.Helper()
	return restartGetBody(t, 0, url)
}

func restartGetBody(t *testing.T, timeout time.Duration, url string) string {
	t.Helper()
	resp, err := restartRequest(t, timeout, http.MethodGet, url, "", "")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	return string(body)
}

func restartContents(t *testing.T, url string) []string {
	t.Helper()
	var response struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal([]byte(restartUntimedGet(t, url)), &response))
	contents := make([]string, 0, len(response.Messages))
	for _, message := range response.Messages {
		contents = append(contents, message.Content)
	}
	return contents
}

// startRestartServeOnEvents runs an ordinary serve and returns its base URL
// once the runtime write returns, plus a channel closed when the server exits.
// No clock bounds the start or the stop: a failed runtime write fails the test
// with its error, and a hang ends in the package's go test timeout.
func startRestartServeOnEvents(t *testing.T, cfg config.Config, opts serveOptions) (string, <-chan struct{}) {
	t.Helper()
	type published struct {
		base string
		err  error
	}
	ready := make(chan published, 1)
	original := daemonctl.WriteDaemonRuntimeWithAuthAndNoSync
	daemonctl.WriteDaemonRuntimeWithAuthAndNoSync = func(lifetime *runtimestate.DaemonLifetime, dataDir, host string, port int, version, browserURL string, readOnly, requireAuth, noSync bool, explicitPort *int, caddyPID ...int) (string, error) {
		path, err := original(lifetime, dataDir, host, port, version, browserURL, readOnly, requireAuth, noSync, explicitPort, caddyPID...)
		select {
		case ready <- published{fmt.Sprintf("http://%s:%d", host, port), err}:
		default:
		}
		return path, err
	}
	t.Cleanup(func() { daemonctl.WriteDaemonRuntimeWithAuthAndNoSync = original })
	ctx, cancel := context.WithCancel(t.Context())
	exited := make(chan struct{})
	var serveErr error
	go func() {
		defer close(exited)
		serveErr = runServe(ctx, cfg, opts, 0)
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
	})
	select {
	case p := <-ready:
		require.NoError(t, p.err, "runtime record write failed")
		return p.base, exited
	case <-exited:
		require.FailNow(t, "server exited before publishing its address", "%v", serveErr)
	}
	return "", nil
}

// waitRestartEvent waits for an event, failing at once if the server exits first.
func waitRestartEvent(t *testing.T, event <-chan struct{}, exited <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-event:
	case <-exited:
		require.FailNow(t, "server exited before "+what)
	}
}

func TestSettledDaemonAuditsChangedSessions(t *testing.T) {
	runtimetest.IsolateServeTestHome(t)
	cfg := clitest.ConfigWithClaudeFixture(t)
	cfg.Host = "127.0.0.1"
	cfg.NoSync = true
	ctx := t.Context()
	d, err := archivedb.Wrap(db.Open(ctx, cfg.DBPath))
	require.NoError(t, err)
	firstMessage := "Explain this function."
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "a", Project: "p", Machine: "m", Agent: "claude", FirstMessage: &firstMessage, UserMessageCount: 1}))
	require.NoError(t, d.Close())

	conn, err := sql.Open("agentsview_archive_sqlite3", cfg.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(ctx, `UPDATE sessions SET first_message = ? WHERE id = 'a'`, "You are a code reviewer. Review the code.")
	require.NoError(t, err)
	var audit int
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT automation_audit FROM sessions WHERE id = 'a'`).Scan(&audit))
	require.Equal(t, 1, audit)

	daemon, err := archivedb.Wrap(db.OpenDaemonWithProgress(ctx, cfg.DBPath, config.ArchiveContentFull, nil))
	require.NoError(t, err)
	require.False(t, daemon.DeferredMaintenancePending())
	require.NoError(t, daemon.Close())
	startRestartServe(t, cfg, serveOptions{})
	require.Eventually(t, func() bool {
		var automated bool
		err := conn.QueryRowContext(ctx, `SELECT automation_audit, is_automated FROM sessions WHERE id = 'a'`).Scan(&audit, &automated)
		return err == nil && audit == 0 && automated
	}, 30*time.Second, 20*time.Millisecond)
}

func TestServeRestartServesSessionsBeforeStartupSync(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		skip, fail, persisted bool
	}{
		{name: "scoped upgrade"},
		{name: "persisted scoped upgrade with skip initial sync", skip: true, persisted: true},
		{name: "scoped upgrade with incomplete pass", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtimetest.IsolateServeTestHome(t)
			t.Setenv(daemonctl.SyncWorkerChildEnvVar, "1")
			cfg := clitest.ConfigWithClaudeFixture(t)
			t.Setenv("AGENTSVIEW_DATA_DIR", cfg.DataDir)
			cfg.Host = "127.0.0.1"
			cfg.EventsCoalesceInterval = 0
			const sessionID = "visible-seed-0"
			path := writeRestartSession(t, cfg, sessionID)
			content := testjsonl.NewSessionBuilder().
				AddClaudeUser("2026-01-02T00:00:00Z", sessionID).
				AddClaudeAssistantUsage("2026-01-02T00:00:01Z", "reply", testjsonl.ClaudeAssistantUsage{
					MessageID: "message-a", RequestID: "request-a", Model: "claude-sonnet-4-5", InputTokens: 1234, OutputTokens: 42,
				}).
				AddClaudeUser("2026-01-02T00:00:02Z", "follow up").String()
			require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			var seed bytes.Buffer
			require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &seed))
			require.Contains(t, db.ScopedDataVersionProviders(clitest.ScopedUpgradeFixtureVersion, db.CurrentDataVersion()),
				parser.AgentClaude, "fixture must exercise a scoped upgrade that reparses Claude")
			conn, err := sql.Open("agentsview_archive_sqlite3", cfg.DBPath)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `UPDATE messages SET content='old transcript' WHERE session_id IN (SELECT id FROM sessions WHERE agent='claude') AND content LIKE 'visible-seed-%'`)
			require.NoError(t, err)
			if tc.persisted {
				_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET data_version=? WHERE agent='claude'`, clitest.ScopedUpgradeFixtureVersion)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', ?)`, db.CurrentDataVersion())
				require.NoError(t, err)
				var version int
				require.NoError(t, conn.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&version))
				require.Equal(t, db.CurrentDataVersion(), version)
			} else {
				_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET data_version=?`, clitest.ScopedUpgradeFixtureVersion)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), fmt.Sprintf(`PRAGMA user_version=%d`, clitest.ScopedUpgradeFixtureVersion))
				require.NoError(t, err)
			}
			require.NoError(t, conn.Close())
			writeRestartSession(t, cfg, "before-restart")
			if tc.fail {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
				require.NoError(t, err)
				_, err = f.WriteString(testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-02T00:00:03Z", "partial-commit").String())
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}

			root := t.TempDir()
			cfg.AgentDirs[parser.AgentGemini] = []string{root}
			workers := min(max(runtime.NumCPU(), 2), 8)
			for i := range workers + 1 {
				writeReloadGeminiSession(t, root, fmt.Sprintf("batch-%02d", i))
			}
			first, release := make(chan struct{}), make(chan struct{})
			releaseFirst := sync.OnceFunc(func() { close(first) })
			defer releaseFirst()
			releaseLast := sync.OnceFunc(func() { close(release) })
			defer releaseLast()
			gate := &startupBatchGate{firstEntered: make(chan struct{}, workers), firstRelease: first, firstWorkers: int32(workers), laterRelease: release}
			gemini, ok := providers.FactoryByType(parser.AgentGemini)
			require.True(t, ok)
			claude, ok := providers.FactoryByType(parser.AgentClaude)
			require.True(t, ok)
			factories := []parser.ProviderFactory{claude, startupReadFactory{ProviderFactory: gemini, batchGate: gate}}
			if tc.fail {
				cfg.AgentDirs[parser.AgentCowork] = []string{t.TempDir()}
				factories = append(factories, startupDiscoveryFailureFactory{err: errors.New("listing failed")})
			}
			// The first search repair task begins only after startup
			// reconciliation completes, and its return means the owed index
			// repair finished. One-shot closes keep the wrapper from blocking
			// when the repair loop runs again.
			startupDone, repairReturned := make(chan struct{}), make(chan struct{})
			var startupOnce, repairOnce sync.Once
			prevDeferredTask := runDeferredArchiveTaskFn
			runDeferredArchiveTaskFn = func(ctx context.Context, idleTracker *server.IdleTracker, name string, task func(context.Context) error) error {
				if name != "search index repair" {
					return prevDeferredTask(ctx, idleTracker, name, task)
				}
				startupOnce.Do(func() { close(startupDone) })
				err := prevDeferredTask(ctx, idleTracker, name, task)
				repairOnce.Do(func() { close(repairReturned) })
				return err
			}
			t.Cleanup(func() { runDeferredArchiveTaskFn = prevDeferredTask })
			// The report pings the daemon record; a missed ping on a slow
			// runner would skip the live daemon.
			runtimetest.LengthenRuntimeProbe(t)
			register := make(chan struct{})
			startWatchers := sync.OnceFunc(func() { close(register) })
			defer startWatchers()
			var ingestion *daemonIngestion
			base, exited := startRestartServeOnEvents(t, cfg, serveOptions{
				SkipInitialSync:   tc.skip,
				providerFactories: factories,
				configureIngestion: func(d *daemonIngestion) {
					ingestion = d
					if tc.fail {
						d.startWatchersFn = func(c config.Config) *ingestionWatchers {
							<-register
							return d.startWatchers(c)
						}
					}
				},
			})
			for range workers {
				select {
				case <-gate.firstEntered:
				case <-time.After(15 * time.Second):
					require.FailNow(t, "startup did not fill the first batch")
				}
			}
			require.Contains(t, restartUntimedGet(t, base+"/api/v1/sessions/sidebar-index?limit=500"), "visible-seed-0")
			statusBody := restartUntimedGet(t, base+"/api/v1/sync/status")
			require.Contains(t, statusBody, `"startup_pending":true`)
			var paused struct {
				WritesPaused bool `json:"writes_paused"`
			}
			require.NoError(t, json.Unmarshal([]byte(statusBody), &paused))
			require.False(t, paused.WritesPaused)
			require.Contains(t, statusBody, `"upgrade_pending":true`)
			if !tc.persisted && !tc.fail {
				engine, database := ingestion.engine, ingestion.database
				runner := newForegroundSyncRunner(t.Context(), cfg, engine, database, nil)
				_, err := runner(t.Context(), nil)
				require.ErrorIs(t, err, syncpkg.ErrSyncInProgress)
				require.ErrorIs(t, runArchiveAudit(t.Context(), cfg, engine, database, nil, nil, nil), syncpkg.ErrSyncInProgress)
				require.False(t, database.WriterClosed())

				require.Eventually(t, func() bool {
					ingestion.mu.Lock()
					defer ingestion.mu.Unlock()
					return ingestion.watchers != nil
				}, 10*time.Second, 10*time.Millisecond)
				flushed, err := ingestion.FlushChanges(t.Context())
				require.NoError(t, err)
				require.False(t, flushed, "live changes alone cannot cover files missed during watcher registration")
				writeRestartSession(t, cfg, "during-upgrade")
				require.Eventually(t, engine.LiveSyncWaiting, 15*time.Second, 10*time.Millisecond)
				// Let the admitted reads drain, but hold the final file until
				// the watcher has made the new session visible.
				releaseFirst()
				require.Eventually(t, func() bool {
					return strings.Contains(restartGet(t, base+"/api/v1/sessions/sidebar-index?limit=500"), "during-upgrade")
				}, 10*time.Second, 10*time.Millisecond)
				require.False(t, engine.StartupAttemptFinished())
				var stdout, stderr bytes.Buffer
				reportDone := make(chan error, 1)
				go func() {
					reportDone <- executeCLIWithLegacyFlagCompat([]string{"report", "usage", "daily", "--all", "--json", "--timezone", "UTC"}, &stdout, &stderr)
				}()
				select {
				case err := <-reportDone:
					require.NoError(t, err)
				case <-exited:
					require.FailNow(t, "server exited before the daily report returned")
				}
				assert.Contains(t, stdout.String(), `"inputTokens": 1234`)
			}
			resp, err := restartRequest(t, 15*time.Second, http.MethodGet, base+"/api/v1/events", "", "")
			require.NoError(t, err)
			defer resp.Body.Close()
			scanner := bufio.NewScanner(resp.Body)
			require.True(t, scanner.Scan())
			require.Contains(t, scanner.Text(), "events_ready")
			readSyncEvent := func() bool {
				for scanner.Scan() {
					if strings.Contains(scanner.Text(), `"scope":"sync"`) {
						return true
					}
				}
				return false
			}
			if tc.fail {
				// Startup has listed the files, but the watcher isn't attached yet.
				writeRestartSession(t, cfg, "registration-gap")
			}
			releaseFirst()
			releaseLast()
			if tc.fail {
				waitRestartEvent(t, startupDone, exited, "startup reconciliation")
				status := restartUntimedGet(t, base+"/api/v1/sync/status")
				require.Contains(t, status, `"startup_pending":true`)
				require.Contains(t, status, `"upgrade_pending":true`)
				require.Contains(t, status, `"writes_paused":false`)
				require.True(t, readSyncEvent(), "incomplete startup should invalidate session details: %v", scanner.Err())
				require.Contains(t, restartContents(t,
					base+"/api/v1/sessions/"+sessionID+"/messages"), "partial-commit")
				response, err := restartRequest(t, 0, http.MethodPut,
					base+"/api/v1/sessions/missing/star", "{}", "")
				require.NoError(t, err)
				assert.Equal(t, http.StatusNotFound, response.StatusCode,
					"writes should stay available after incomplete startup")
				require.NoError(t, response.Body.Close())
				startWatchers()
				ingestion.applying.Wait()
				require.Eventually(t, func() bool {
					return sessionImported(t, ingestion.database, "registration-gap")
				}, 10*time.Second, 50*time.Millisecond)
				return
			}
			require.True(t, readSyncEvent(), "committed sessions should emit an event: %v", scanner.Err())
			waitRestartEvent(t, startupDone, exited, "startup reconciliation")
			stale, _, _, err := db.ArchiveResyncState(t.Context(), cfg.DBPath)
			require.NoError(t, err)
			require.False(t, stale)
			status := restartUntimedGet(t, base+"/api/v1/sync/status")
			require.Contains(t, status, `"startup_pending":false`)
			require.Contains(t, status, `"writes_paused":false`)
			waitRestartEvent(t, repairReturned, exited, "search index repair")
			conn, err = sql.Open("agentsview_archive_sqlite3", cfg.DBPath)
			require.NoError(t, err)
			defer conn.Close()
			var state string
			require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT value FROM stats WHERE key='tool_substring_index_ready'").Scan(&state))
			require.Equal(t, "1:ready", state)
			require.Contains(t, restartUntimedGet(t, base+"/api/v1/sessions/sidebar-index?limit=500"), "before-restart")
			contents := restartContents(t, base+"/api/v1/sessions/"+sessionID+"/messages")
			require.Contains(t, contents, sessionID)
			require.NotContains(t, contents, "old transcript")
		})
	}
}

func TestServeStartupWithoutChangesDoesNotEmitSessions(t *testing.T) {
	runtimetest.IsolateServeTestHome(t)
	cfg := clitest.ConfigWithClaudeFixture(t)
	cfg.Host = "127.0.0.1"
	cfg.EventsCoalesceInterval = 0
	writeRestartSession(t, cfg, "visible-seed")
	var seed bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &seed))
	conn, err := sql.Open("agentsview_archive_sqlite3", cfg.DBPath)
	require.NoError(t, err)
	// Only the pending key is needed to exercise an upgrade that makes no changes.
	_, err = conn.ExecContext(t.Context(), `INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', ?)`, db.CurrentDataVersion())
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET data_version=? WHERE agent='claude'`, clitest.ScopedUpgradeFixtureVersion)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	// The archived provider is unavailable on restart, so reconciliation has no source to change.
	cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentCowork: {t.TempDir()}}
	release, started := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	factory := startupDiscoveryFailureFactory{beforeDiscover: sync.OnceFunc(func() {
		close(started)
		<-release
	})}
	base := startRestartServe(t, cfg, serveOptions{providerFactories: []parser.ProviderFactory{factory}})
	select {
	case <-started:
	case <-time.After(15 * time.Second):
		require.FailNow(t, "startup discovery did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/events", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	require.True(t, scanner.Scan())
	require.Contains(t, scanner.Text(), "events_ready")
	resume()
	require.Eventually(t, func() bool {
		return strings.Contains(restartGet(t, base+"/api/v1/sync/status"), `"startup_pending":false`)
	}, 2*time.Second, 100*time.Millisecond)
	for scanner.Scan() {
		assert.NotContains(t, scanner.Text(), `"scope":"sessions"`)
	}
}

func TestServeResumesPendingStartupWithoutWorker(t *testing.T) {
	for _, tc := range []struct {
		name        string
		firstImport bool
	}{
		{name: "first import", firstImport: true},
		{name: "restart"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtimetest.IsolateServeTestHome(t)
			var cfg config.Config
			var opts serveOptions
			releaseWatchers := func() {}
			defer func() { releaseWatchers() }()
			var targetEntered <-chan struct{}
			var releaseTarget func()
			if tc.firstImport {
				cfg = clitest.ConfigWithClaudeFixture(t)
				cfg.Host = "127.0.0.1"
				database := dbtest.OpenTestDBAt(t, cfg.DBPath)
				require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "saved", Agent: "claude", Machine: "local"}))
				require.NoError(t, database.SetSyncState(t.Context(), syncpkg.FirstImportPendingKey, "1"))
				require.NoError(t, database.Close())
			} else {
				dataDir := t.TempDir()
				root := filepath.Join(t.TempDir(), "gemini")
				cfg = config.Config{
					DataDir:        dataDir,
					DBPath:         filepath.Join(dataDir, "sessions.db"),
					InstallationID: "0123456789abcdef0123456789abcdef",
					AgentDirs:      map[parser.AgentType][]string{parser.AgentGemini: {root}},
					Host:           "127.0.0.1",
				}
				writeReloadGeminiSession(t, root, "aaa")
				var seed bytes.Buffer
				require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &seed))
				require.NoError(t, os.WriteFile(reloadGeminiSessionPath(root, "aaa"), []byte(testjsonl.GeminiSessionJSON("aaa", "project", "2026-08-09T10:00:00Z", "2026-08-09T10:02:00Z", []map[string]any{
					testjsonl.GeminiUserMsg("user", "2026-08-09T10:00:00Z", "hello from aaa"),
					testjsonl.GeminiUserMsg("user", "2026-08-09T10:02:00Z", "new startup message"),
				})), 0o644))
				factory, ok := providers.FactoryByType(parser.AgentGemini)
				require.True(t, ok)
				entered, release := make(chan struct{}, 1), make(chan struct{})
				releaseOnce := sync.OnceFunc(func() { close(release) })
				t.Cleanup(releaseOnce)
				targetEntered = entered
				releaseTarget = releaseOnce
				opts.providerFactories = []parser.ProviderFactory{startupReadFactory{
					ProviderFactory: factory,
					liveEntered:     entered,
					liveRelease:     release,
				}}
				// Keep the watcher from importing the fixture before startup does.
				watchersRelease := make(chan struct{})
				releaseWatchers = sync.OnceFunc(func() { close(watchersRelease) })
				opts.configureIngestion = func(d *daemonIngestion) {
					d.startWatchersFn = func(c config.Config) *ingestionWatchers {
						<-watchersRelease
						return d.startWatchers(c)
					}
				}
			}
			launched := make(chan struct{}, 1)
			restore := stubLaunchSyncWorker(t, func(context.Context, config.Config, syncWorkerRequest, func(workerLine)) (workerResult, error) {
				launched <- struct{}{}
				return workerResult{}, nil
			})
			t.Cleanup(restore)
			base := startRestartServe(t, cfg, opts)
			if !tc.firstImport {
				select {
				case <-targetEntered:
				case <-time.After(10 * time.Second):
					require.FailNow(t, "startup did not reach the changed session")
				}
				eventCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(eventCtx, http.MethodGet, base+"/api/v1/events", nil)
				require.NoError(t, err)
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				defer resp.Body.Close()
				scanner := bufio.NewScanner(resp.Body)
				require.True(t, scanner.Scan())
				require.Contains(t, scanner.Text(), "events_ready")
				releaseTarget()
				found := false
				for scanner.Scan() {
					if strings.Contains(scanner.Text(), `"scope":"sync"`) {
						found = true
						break
					}
				}
				require.NoError(t, scanner.Err())
				assert.True(t, found, "in-process startup should emit sync progress")
				releaseWatchers()
			}
			require.Eventually(t, func() bool {
				return strings.Contains(restartGet(t, base+"/api/v1/sync/status"), `"startup_pending":false`)
			}, 30*time.Second, 20*time.Millisecond)
			assert.Empty(t, launched, "startup should run in-process")
		})
	}
}
