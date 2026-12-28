package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gofrs/flock"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/cli/syncutil"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/managedcaddy"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/storage"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/docbank/document/glmocr"
	"go.kenn.io/kit/stacktest"
)

type cursorSecretRecorder struct {
	secret []byte
}

func TestRepairMessageFTSRecoversAfterFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "archive.db")
		database, err := db.Open(t.Context(), path)
		require.NoError(t, err)
		require.NoError(t, database.DropFTS(t.Context()))
		require.NoError(t, database.Close())
		database, err = db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, database.Close()) })
		raw, err := sql.Open("sqlite3", path)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, raw.Close()) })
		_, err = raw.ExecContext(t.Context(), `CREATE TRIGGER fail_search_repair BEFORE INSERT ON stats WHEN NEW.key='message_search_corpus_version' BEGIN SELECT RAISE(ABORT, 'repair failed'); END`)
		require.NoError(t, err)
		failed, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			repairMessageFTS(t.Context(), nil, func(ctx context.Context) error {
				err := database.RepairMessageFTS(ctx)
				if err != nil {
					close(failed)
					<-resume
				}
				return err
			})
		}()
		<-failed
		assert.False(t, database.HasFTS(t.Context()))
		_, err = raw.ExecContext(t.Context(), `DROP TRIGGER fail_search_repair`)
		require.NoError(t, err)
		close(resume)
		<-done
		assert.True(t, database.HasFTS(t.Context()))
	})
}

func TestRepairMessageFTSRetryStopsOnCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var attempts atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			repairMessageFTS(ctx, nil, func(context.Context) error {
				attempts.Add(1)
				return errors.New("repair failed")
			})
		}()
		synctest.Wait()
		cancel()
		<-done
		assert.EqualValues(t, 1, attempts.Load())
	})
}

func TestDeferredMessageFTSHTTP(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{Host: "127.0.0.1", DBPath: filepath.Join(dir, "archive.db"), DataDir: dir, ArchiveContent: config.ArchiveContentFull}
	database, err := db.Open(t.Context(), cfg.DBPath)
	require.NoError(t, err)
	for id, content := range map[string]string{"first": "searchneedle deploy window", "second": "searchneedle deploy during the window"} {
		dbtest.SeedSession(t, database, id, "project", func(s *db.Session) {
			s.MessageCount = 2
			s.UserMessageCount = 2
			s.StartedAt = new("2025-01-15T10:00:00Z")
		})
		require.NoError(t, database.ReplaceSessionMessages(t.Context(), id, []db.Message{{SessionID: id, Role: "user", Content: content, Timestamp: "2025-01-15T10:00:00Z"}}))
	}
	require.NoError(t, database.DropFTS(t.Context()))
	require.NoError(t, database.Close())
	database, err = daemonctl.OpenDBWithOpener(t.Context(), cfg, db.OpenDaemonWithProgress, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	handler := server.New(cfg, database, nil).Handler()
	get := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1:0"+path, nil))
		return response
	}
	assert.Equal(t, http.StatusServiceUnavailable, get("/api/v1/search?q=searchneedle").Code)
	assert.Equal(t, http.StatusServiceUnavailable, get("/api/v1/search/content?pattern=deploy%20window").Code)
}

type usageCacheBackfillRecorder struct {
	started  chan struct{}
	release  chan struct{}
	waited   chan struct{}
	observer func()
}

func (recorder *usageCacheBackfillRecorder) SetUsageCacheNotificationWork(func() (func(), bool)) {}

func (recorder *usageCacheBackfillRecorder) SetUsageCacheBackfillStarted(
	observer func(),
) {
	recorder.observer = observer
}

func (recorder *usageCacheBackfillRecorder) StartUsageCacheBackfill(
	context.Context,
) error {
	close(recorder.started)
	if recorder.observer != nil {
		recorder.observer()
	}
	return nil
}

func (recorder *usageCacheBackfillRecorder) WaitUsageCacheBackfill(
	context.Context,
) error {
	close(recorder.waited)
	<-recorder.release
	return nil
}

func TestServeStartsUsageCacheBackfill(t *testing.T) {
	t.Parallel()
	recorder := &usageCacheBackfillRecorder{
		started: make(chan struct{}), release: make(chan struct{}),
		waited: make(chan struct{}),
	}
	idle := server.NewIdleTracker(time.Minute, func() {})
	startDaemonUsageCacheBackfill(t.Context(), recorder, idle)
	select {
	case <-recorder.started:
	case <-time.After(time.Second):
		require.FailNow(t, "usage cache backfill did not start")
	}
	select {
	case <-recorder.waited:
	case <-time.After(time.Second):
		require.FailNow(t, "usage cache backfill was not joined by tracked work")
	}
	close(recorder.release)
}

// Foreground servers and daemons with idle timeout disabled pass a nil
// tracker; the backfill must still start and join its wait goroutine.
func TestServeStartsUsageCacheBackfillWithoutIdleTracker(t *testing.T) {
	t.Parallel()
	recorder := &usageCacheBackfillRecorder{
		started: make(chan struct{}), release: make(chan struct{}),
		waited: make(chan struct{}),
	}
	startDaemonUsageCacheBackfill(t.Context(), recorder, nil)
	select {
	case <-recorder.started:
	case <-time.After(time.Second):
		require.FailNow(t, "usage cache backfill did not start")
	}
	select {
	case <-recorder.waited:
	case <-time.After(time.Second):
		require.FailNow(t, "usage cache backfill was not awaited without an idle tracker")
	}
	close(recorder.release)
}

func TestUsageNotificationHoldsIdleWorkAfterSync(t *testing.T) {
	path := filepath.Join(dbtest.MkdirTempWithCleanup(t), "archive.db")
	database := dbtest.OpenTestDBAt(t, path)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "session", Agent: "claude", Project: "project"}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "session", Ordinal: 0, Role: "assistant", Model: "model-a",
		Timestamp: "2026-08-10T09:00:00Z", TokenUsage: []byte(`{"input_tokens":10}`),
		ClaudeMessageID: "message-a", ClaudeRequestID: "request-a",
	}}))
	idled := make(chan struct{})
	shutdown := make(chan error, 1)
	tracker := server.NewIdleTracker(20*time.Millisecond, func() { //nolint:kennlint // deadlinetest: absence check; the held cache write keeps notification work active beyond the idle deadline
		close(idled)
		shutdown <- database.Close()
	})
	finishSync, ok := tracker.BeginWork()
	require.True(t, ok)
	defer finishSync()
	startDaemonUsageCacheBackfill(t.Context(), database, tracker)
	require.NoError(t, database.WaitUsageCacheBackfill(t.Context()))
	_, err := database.GetDailyUsage(t.Context(), db.UsageFilter{Timezone: "UTC"})
	require.NoError(t, err)
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(path), "usage-cache-v*.db"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	cache, err := sql.Open("sqlite3", paths[0])
	require.NoError(t, err)
	defer cache.Close()
	conn, err := cache.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), "BEGIN IMMEDIATE")
	require.NoError(t, err)
	defer func() { _, _ = conn.ExecContext(t.Context(), "ROLLBACK") }()
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "session", Ordinal: 1, Role: "assistant", Model: "model-a",
		Timestamp: "2026-08-10T10:00:00Z", TokenUsage: []byte(`{"input_tokens":7}`),
		ClaudeMessageID: "message-b", ClaudeRequestID: "request-b",
	}}))
	go tracker.Run(t.Context())
	idleFired := func() bool {
		select {
		case <-idled:
			return true
		default:
			return false
		}
	}
	assert.Never(t, idleFired, 50*time.Millisecond, time.Millisecond)
	finishSync()
	assert.Never(t, idleFired, 200*time.Millisecond, time.Millisecond, "idle shutdown cancelled the blocked notification rebuild")
	_, err = conn.ExecContext(t.Context(), "ROLLBACK")
	require.NoError(t, err)
	select {
	case <-idled:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "notification work did not release its idle lease")
	}
	select {
	case err := <-shutdown:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "idle shutdown did not finish")
	}
	reopened := dbtest.OpenTestDBAt(t, path)
	var revisionBefore, revisionAfter int64
	require.NoError(t, cache.QueryRowContext(t.Context(), "SELECT SUM(install_revision) FROM usage_rollup_installs").Scan(&revisionBefore))
	daily, err := reopened.GetDailyUsage(t.Context(), db.UsageFilter{Timezone: "UTC"})
	require.NoError(t, err)
	assert.Equal(t, 17, daily.Totals.InputTokens)
	require.NoError(t, cache.QueryRowContext(t.Context(), "SELECT SUM(install_revision) FROM usage_rollup_installs").Scan(&revisionAfter))
	assert.Equal(t, revisionBefore, revisionAfter, "request rebuilt totals after idle work drained")
}

func (recorder *cursorSecretRecorder) SetCursorSecret(secret []byte) {
	recorder.secret = append([]byte(nil), secret...)
}

func TestApplyRequiredCursorSecret(t *testing.T) {
	t.Parallel()
	recorder := &cursorSecretRecorder{}
	err := daemonctl.ApplyRequiredCursorSecret(recorder, config.Config{})
	require.ErrorContains(t, err, "cursor secret is not configured")

	want := []byte("configured cursor secret")
	err = daemonctl.ApplyRequiredCursorSecret(recorder, config.Config{
		CursorSecret: base64.StdEncoding.EncodeToString(want),
	})
	require.NoError(t, err)
	assert.Equal(t, want, recorder.secret)
}

func TestRuntimeWarningHelper(t *testing.T) {
	logOutput := clitest.CaptureLogOutput(t)
	var visible bytes.Buffer

	daemonctl.ReportRuntimeRecordWrite(
		&visible, errors.New("permission denied"),
		"keeping start lock as fallback",
		"To fix permissions, run: icacls <dir> /setowner <user>",
	)

	assert.Contains(t, visible.String(), "could not write daemon runtime record")
	assert.Contains(t, visible.String(), "icacls <dir> /setowner <user>")
	assert.Contains(t, logOutput.String(), "could not write daemon runtime record")
}

func TestServeRuntimeRecordWriteFailureWarnsVisibleAfterStartupRelease(t *testing.T) {
	out, err := runServeRuntimeWarningHelper(t, true, false)
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "could not write daemon runtime record")
	assert.Contains(t, string(out), "icacls <dir> /setowner <user>")
}

func TestServePublishesStartupLifetime(t *testing.T) {
	for _, tc := range []struct {
		name       string
		background bool
		want       string
	}{{"foreground", false, "startup lifetime: true 0s"}, {"automatic background", true, "startup lifetime: false 2s"}} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runServeRuntimeWarningHelper(t, false, tc.background)
			require.NoError(t, err, string(out))
			assert.Contains(t, string(out), tc.want)
			assert.NotContains(t, string(out), "could not write daemon runtime record")
		})
	}
}

func TestServeCommandMountsWritableServerAtBasePath(t *testing.T) {
	dataDir := t.TempDir()
	out, err := runRuntimeWarningHelperProcess(
		t, "serve base path", "TestRunServeRuntimeWarningHelperProcess",
		[]string{
			"AGENTSVIEW_RUN_SERVE_RUNTIME_WARNING_HELPER=1",
			"AGENTSVIEW_RUN_SERVE_BASE_PATH=/av",
			"AGENTSVIEW_DATA_DIR=" + dataDir,
		},
		"base path runtime record reached",
	)
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "base path runtime record reached")
}

func TestServeSkipInitialSyncStillReparsesStaleArchive(t *testing.T) {
	for _, kind := range []string{"data version", "archive only", "schema repair", "archive only schema repair"} {
		t.Run(kind, func(t *testing.T) {
			cfg := clitest.ConfigWithClaudeFixture(t)
			cfg.Host = "127.0.0.1"
			database, err := db.Open(t.Context(), cfg.DBPath)
			require.NoError(t, err)
			dbtest.SeedSessionWithMessages(t, database, "retained", "project", []db.Message{dbtest.UserMsg("retained", 0, "retained transcript")})
			if kind == "archive only" || kind == "archive only schema repair" {
				require.NoError(t, database.EnableArchiveOnly(t.Context()))
			}
			require.NoError(t, database.Close())
			if kind == "data version" || kind == "archive only" {
				markArchiveStale(t, cfg.DBPath)
			} else {
				conn, err := sql.Open("sqlite3", cfg.DBPath)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), "ALTER TABLE tool_calls DROP COLUMN result_content_length")
				require.NoError(t, err)
				require.NoError(t, conn.Close())
			}
			data, err := json.Marshal(cfg)
			require.NoError(t, err)
			out, err := runRuntimeWarningHelperProcess(t, "serve", "TestServeStaleArchiveHelperProcess", []string{
				"AGENTSVIEW_STALE_SERVE_CONFIG=" + string(data),
				"AGENTSVIEW_STALE_SERVE_SOURCES=" + cfg.AgentDirs[parser.AgentClaude][0],
				"AGENTSVIEW_STALE_SERVE_KIND=" + kind,
			}, "archive rebuild complete")
			require.NoError(t, err, string(out))
		})
	}
}

func TestServeLegacyImageTextAfterRestart(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	cfg.Host = "127.0.0.1"
	var restarted atomic.Bool
	release := make(chan struct{})
	ocrServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !restarted.Load() {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"model":"glm-ocr","deployment_fingerprint":%q,"json_result":[[{"index":0,"label":"text","content":"invoice marker"}]]}`, glmocr.DefaultDeploymentFingerprint)
	}))
	t.Cleanup(ocrServer.Close)
	t.Cleanup(func() { close(release) })
	cfg.ImageText = config.ImageTextConfig{Enabled: true, Endpoint: ocrServer.URL + "/glmocr/parse"}
	conn, err := sql.Open("sqlite3", cfg.DBPath)
	require.NoError(t, err)
	schema, err := os.ReadFile("testdata/legacy/schema-a0c95ef21.sql")
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), string(schema))
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `PRAGMA user_version = 166;
		INSERT INTO sessions(id, project) VALUES ('replacement', 'project'), ('retained-image', 'project');
		INSERT INTO messages(id, session_id, ordinal, role, content) VALUES (1, 'replacement', 0, 'user', 'old transcript'), (2, 'retained-image', 0, 'assistant', 'answer');
		INSERT INTO tool_calls(message_id, session_id, tool_name, category, result_content) VALUES (2, 'retained-image', 'Read', 'file', '[{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgppbWFnZQ=="}]');`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	database, err := db.Open(t.Context(), cfg.DBPath)
	require.NoError(t, err)
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "replacement", []db.Message{{SessionID: "replacement", Role: "user", Content: "updated transcript"}}))
	require.NoError(t, database.Close())
	data, err := json.Marshal(cfg)
	require.NoError(t, err)
	env := []string{
		"AGENTSVIEW_IMAGE_SERVE_CONFIG=" + string(data),
		"AGENTSVIEW_IMAGE_SERVE_SOURCES=" + cfg.AgentDirs[parser.AgentClaude][0],
	}
	out, err := runRuntimeWarningHelperProcess(t, "serve", "TestServeLegacyImageTextHelperProcess", env, "archive rebuild complete")
	require.NoError(t, err, string(out))
	restarted.Store(true)
	out, err = runRuntimeWarningHelperProcess(t, "serve restart", "TestServeLegacyImageTextHelperProcess", append(env, "AGENTSVIEW_IMAGE_SERVE_RESTART=1"), "archive rebuild complete")
	require.NoError(t, err, string(out))
}

func TestServeLegacyImageTextHelperProcess(t *testing.T) {
	data := os.Getenv("AGENTSVIEW_IMAGE_SERVE_CONFIG")
	if data == "" {
		return
	}
	t.Setenv("PATH", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	t.Setenv(daemonctl.SyncWorkerChildEnvVar, "1")
	localTransport := http.DefaultTransport
	transport := localTransport.(*http.Transport).Clone()
	transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("network disabled in test")
	}
	clitest.WithPricingCatalogTransport(t, transport)
	var cfg config.Config
	require.NoError(t, json.Unmarshal([]byte(data), &cfg))
	cfg.DBPath = filepath.Join(cfg.DataDir, "sessions.db")
	cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentClaude: {os.Getenv("AGENTSVIEW_IMAGE_SERVE_SOURCES")}}
	restore := stubLaunchSyncWorker(t, func(ctx context.Context, cfg config.Config, req syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
		var out bytes.Buffer
		err := runSyncWorkerContext(ctx, cfg, req, &out)
		return decodeSingleResult(t, &out), err
	})
	defer restore()
	original := daemonctl.WriteDaemonRuntimeWithAuthAndNoSync
	type readiness struct {
		base                      string
		fullRebuild, schemaRepair bool
		err                       error
	}
	ready := make(chan readiness, 1)
	daemonctl.WriteDaemonRuntimeWithAuthAndNoSync = func(lifetime *runtimestate.DaemonLifetime, dataDir, host string, port int, version, browserURL string, readOnly, requireAuth, noSync bool, explicitPort *int, caddyPID ...int) (string, error) {
		base := fmt.Sprintf("http://%s:%d", host, port)
		_, fullRebuild, schemaRepair, err := db.ArchiveResyncState(t.Context(), cfg.DBPath)
		path, writeErr := original(lifetime, dataDir, host, port, version, browserURL, readOnly, requireAuth, noSync, explicitPort, caddyPID...)
		ready <- readiness{base, fullRebuild, schemaRepair, err}
		return path, writeErr
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runServe(ctx, cfg, serveOptions{}, 0)
	}()
	defer func() { cancel(); <-done }()
	var state readiness
	select {
	case state = <-ready:
	case <-done:
		require.FailNow(t, "server stopped before readiness")
	case <-time.After(20 * time.Second):
		require.FailNow(t, "server did not become ready")
	}
	require.NoError(t, state.err)
	require.False(t, state.fullRebuild, "full rebuild must finish before readiness")
	require.False(t, state.schemaRepair, "schema repair must finish before readiness")
	base := state.base
	client := &http.Client{Timeout: 10 * time.Second, Transport: localTransport}
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/sync/status", nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		var status struct {
			StartupPending bool `json:"startup_pending"`
			UpgradePending bool `json:"upgrade_pending"`
		}
		return resp.StatusCode == http.StatusOK && json.UnmarshalRead(resp.Body, &status) == nil && !status.StartupPending && !status.UpgradePending
	}, 20*time.Second, time.Second)
	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/sessions/session0/messages", nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		return err == nil && resp.StatusCode == http.StatusOK && strings.Contains(string(body), "hello")
	}, 20*time.Second, time.Second)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/sessions/replacement/messages", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, string(body), "updated transcript")
	if os.Getenv("AGENTSVIEW_IMAGE_SERVE_RESTART") == "1" {
		require.Eventually(t, func() bool {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/search?q=invoice+marker&include_one_shot=true", nil)
			require.NoError(t, err)
			resp, err := client.Do(req)
			if err != nil {
				return false
			}
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, resp.Body.Close())
			return err == nil && resp.StatusCode == http.StatusOK && strings.Contains(string(body), "retained-image")
		}, 20*time.Second, time.Second)
	}
	fmt.Println("archive rebuild complete")
}

func TestServeStaleArchiveHelperProcess(t *testing.T) {
	data := os.Getenv("AGENTSVIEW_STALE_SERVE_CONFIG")
	if data == "" {
		return
	}
	t.Setenv("PATH", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	localTransport := http.DefaultTransport
	clitest.WithPricingCatalogTransport(t, clitest.PricingCatalogTransport{Requests: make(chan *http.Request, 16)})
	var cfg config.Config
	require.NoError(t, json.Unmarshal([]byte(data), &cfg))
	cfg.DBPath = filepath.Join(cfg.DataDir, "sessions.db")
	cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentClaude: {os.Getenv("AGENTSVIEW_STALE_SERVE_SOURCES")}}
	kind := os.Getenv("AGENTSVIEW_STALE_SERVE_KIND")
	release, launched, rebuilt := make(chan struct{}), make(chan struct{}), make(chan struct{})
	needsResync, _, _, err := db.ArchiveResyncState(t.Context(), cfg.DBPath)
	require.NoError(t, err)
	backgroundRebuild := kind == "data version" || kind == "archive only" || kind == "schema repair" || kind == "archive only schema repair" || kind == "" && needsResync
	if backgroundRebuild {
		stubLaunchSyncWorker(t, func(ctx context.Context, cfg config.Config, request syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
			defer close(rebuilt)
			require.Equal(t, "resync-build", request.Mode)
			close(launched)
			select {
			case <-release:
			case <-ctx.Done():
				return workerResult{}, ctx.Err()
			}
			var output bytes.Buffer
			err := runSyncWorkerContext(ctx, cfg, request, &output)
			require.NoError(t, err, output.String())
			result := decodeSingleResult(t, &output)
			require.Equal(t, "ok", result.Status)
			require.True(t, result.DiscoveryComplete)
			return result, err
		})
	}
	original := daemonctl.WriteDaemonRuntimeWithAuthAndNoSync
	daemonctl.WriteDaemonRuntimeWithAuthAndNoSync = func(lifetime *runtimestate.DaemonLifetime, dataDir, host string, port int, version, browserURL string, readOnly, requireAuth, noSync bool, explicitPort *int, caddyPID ...int) (string, error) {
		base := fmt.Sprintf("http://%s:%d", host, port)
		client := &http.Client{Timeout: 10 * time.Second, Transport: localTransport}
		if kind != "" {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/sessions/retained/messages", nil)
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Contains(t, string(body), "retained transcript")
		}
		if backgroundRebuild {
			select {
			case <-launched:
			case <-time.After(10 * time.Second):
				require.FailNow(t, "HTTP startup must hand off the rebuild before readiness")
			}
			select {
			case <-rebuilt:
				require.FailNow(t, "HTTP reads must arrive before the rebuild finishes")
			default:
			}
			close(release)
			<-rebuilt
			require.Eventually(t, func() bool {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/sync/status", nil)
				require.NoError(t, err)
				resp, err := client.Do(req)
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				var status struct {
					Progress *agentsync.Progress `json:"progress"`
				}
				if json.UnmarshalRead(resp.Body, &status) != nil || status.Progress != nil {
					return false
				}
				stale, _, _, err := db.ArchiveResyncState(t.Context(), cfg.DBPath)
				return err == nil && !stale
			}, 20*time.Second, 10*time.Millisecond, "replacement archive must be installed and fresh")
		}
		stale, _, _, err := db.ArchiveResyncState(t.Context(), cfg.DBPath)
		require.NoError(t, err)
		require.False(t, stale, "startup reconciliation must finish before readiness")
		if kind == "data version" || kind == "schema repair" {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/api/v1/sessions/session0/messages", nil)
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Contains(t, string(body), "hello")
		}
		fmt.Println("archive rebuild complete")
		return original(lifetime, dataDir, host, port, version, browserURL, readOnly, requireAuth, noSync, explicitPort, caddyPID...)
	}
	runServe(t.Context(), cfg, serveOptions{SkipInitialSync: true}, 0)
}

func TestPGServeRuntimeRecordWriteFailureWarnsVisible(t *testing.T) {
	out, err := runPGRuntimeWarningHelper(t)
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "could not write daemon runtime record")
}

func runServeRuntimeWarningHelper(
	t *testing.T, failWrite, background bool,
) ([]byte, error) {
	t.Helper()
	dataDir := t.TempDir()
	child := ""
	if background {
		child = "1"
	}
	marker := "runtime record write reached"
	if failWrite {
		// Wait for the remedy, which is emitted after the warning, so the parent
		// cannot stop the helper between the two lines under test.
		marker = "icacls <dir> /setowner <user>"
	}
	return runRuntimeWarningHelperProcess(
		t, "serve", "TestRunServeRuntimeWarningHelperProcess",
		[]string{
			"AGENTSVIEW_RUN_SERVE_RUNTIME_WARNING_HELPER=1",
			"AGENTSVIEW_RUN_SERVE_RUNTIME_WARNING_FAIL=" + strconv.FormatBool(failWrite),
			"AGENTSVIEW_DATA_DIR=" + dataDir,
			runtimestate.BackgroundChildEnvVar + "=" + child,
			daemonctl.PersistentDaemonEnvVar + "=false",
			"AGENTSVIEW_DAEMON_IDLE_TIMEOUT=2s",
		},
		marker,
	)
}

func runRuntimeWarningHelperProcess(
	t *testing.T, helperName, testName string, env []string, marker string,
) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+testName+"$")
	// The helper is killed once it prints the marker, so its own t.TempDir
	// cleanup never runs. Put its temp files under this test's temp dir.
	temp := t.TempDir()
	cmd.Env = append(os.Environ(), "TMPDIR="+temp, "TMP="+temp, "TEMP="+temp, "SystemTemp="+temp)
	cmd.Env = append(cmd.Env, env...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("pipe %s helper stdout: %w", helperName, err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("pipe %s helper stdin: %w", helperName, err)
	}
	defer stdin.Close()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s helper: %w", helperName, err)
	}

	var stdoutOutput bytes.Buffer
	observed := false
	var stopErr error
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := scanner.Text()
		stdoutOutput.WriteString(line)
		stdoutOutput.WriteByte('\n')
		if line == "runtime helper waiting for startup" {
			if _, err := io.WriteString(stdin, "start\n"); err != nil {
				stopErr = err
				cancel()
				break
			}
		}
		if !observed && strings.Contains(line, marker) {
			observed = true
			stopErr = cmd.Cancel()
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()

	combined := append([]byte(nil), stdoutOutput.Bytes()...)
	combined = append(combined, stderr.Bytes()...)
	if observed {
		if scanErr != nil {
			return combined, fmt.Errorf(
				"scan %s helper stdout after marker: %w\noutput:\n%s",
				helperName, scanErr, combined,
			)
		}
		if stopErr != nil {
			return combined, fmt.Errorf(
				"stop %s helper after stdout marker: %w\noutput:\n%s",
				helperName, stopErr, combined,
			)
		}
		if _, ok := errors.AsType[*exec.ExitError](waitErr); waitErr != nil && !ok {
			return combined, fmt.Errorf(
				"wait for stopped %s helper after stdout marker: %w\noutput:\n%s",
				helperName, waitErr, combined,
			)
		}
		return stdoutOutput.Bytes(), nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		stacktest.Dump(t)
		return combined, fmt.Errorf(
			"%s helper deadline expired before stdout marker %q: %w\noutput:\n%s",
			helperName, marker, ctx.Err(), combined,
		)
	}
	if scanErr != nil {
		return combined, fmt.Errorf(
			"scan %s helper stdout before marker %q: %w\noutput:\n%s",
			helperName, marker, scanErr, combined,
		)
	}
	if waitErr != nil {
		return combined, fmt.Errorf(
			"%s helper exited nonzero before stdout marker %q: %w\noutput:\n%s",
			helperName, marker, waitErr, combined,
		)
	}
	return combined, fmt.Errorf(
		"%s helper exited with status 0 before stdout marker %q\noutput:\n%s",
		helperName, marker, combined,
	)
}

func TestRunServeRuntimeWarningHelperProcess(t *testing.T) {
	if os.Getenv("AGENTSVIEW_RUN_SERVE_RUNTIME_WARNING_HELPER") != "1" {
		return
	}
	if os.Getenv("AGENTSVIEW_RUN_SERVE_RUNTIME_WARNING_FAIL") == "true" {
		daemonctl.WriteDaemonRuntimeWithAuthAndNoSync = func(
			*runtimestate.DaemonLifetime,
			string, string, int, string, string, bool, bool, bool, *int, ...int,
		) (string, error) {
			return "", errors.New("forced runtime-record write failure")
		}
	} else {
		original := daemonctl.WriteDaemonRuntimeWithAuthAndNoSync
		daemonctl.WriteDaemonRuntimeWithAuthAndNoSync = func(
			lifetime *runtimestate.DaemonLifetime,
			dataDir, host string, port int, version, browserURL string, readOnly,
			requireAuth, noSync bool, explicitPort *int, caddyPID ...int,
		) (string, error) {
			if snapshot := runtimestate.ReadStartupState(dataDir); snapshot != nil {
				fmt.Printf("startup lifetime: %t %s\n", snapshot.Persistent, snapshot.IdleTimeout)
			}
			path, err := original(
				lifetime, dataDir, host, port, version, browserURL, readOnly, requireAuth, noSync, explicitPort,
				caddyPID...,
			)
			if os.Getenv("AGENTSVIEW_RUN_SERVE_BASE_PATH") != "" {
				require.Equal(t, "http://viewer.example.test/av", browserURL)
				fmt.Println("base path runtime record reached")
			}
			fmt.Println("runtime record write reached")
			return path, err
		}
	}
	// This is only an orphan guard if the parent dies; normal completion is
	// driven by the parent observing the expected output on stdout.
	time.AfterFunc(2*time.Minute, func() { os.Exit(0) })
	fmt.Println("runtime helper waiting for startup")
	var signal string
	_, err := fmt.Fscanln(os.Stdin, &signal)
	require.NoError(t, err)
	require.Equal(t, "start", signal)
	if basePath := os.Getenv("AGENTSVIEW_RUN_SERVE_BASE_PATH"); basePath != "" {
		_, err := clitest.ExecuteCommand(
			newRootCommand(),
			"serve",
			"--host", "127.0.0.1",
			"--port", "0",
			"--public-url", "http://viewer.example.test",
			"--base-path", basePath,
			"--no-browser",
			"--no-sync",
		)
		require.NoError(t, err)
		return
	}
	cfg := config.Config{
		Host:    "127.0.0.1",
		Port:    0,
		DataDir: os.Getenv("AGENTSVIEW_DATA_DIR"),
		DBPath:  filepath.Join(os.Getenv("AGENTSVIEW_DATA_DIR"), "sessions.db"),
		NoSync:  true,
	}
	runServe(t.Context(), cfg, serveOptions{}, 0)
}

func runPGRuntimeWarningHelper(t *testing.T) ([]byte, error) {
	t.Helper()
	dataDir := t.TempDir()
	return runRuntimeWarningHelperProcess(
		t, "PostgreSQL", "TestRunPGRuntimeWarningHelperProcess",
		[]string{
			"AGENTSVIEW_RUN_PG_RUNTIME_WARNING_HELPER=1",
			"AGENTSVIEW_DATA_DIR=" + dataDir,
		},
		"could not write daemon runtime record",
	)
}

func TestRunPGRuntimeWarningHelperProcess(t *testing.T) {
	if os.Getenv("AGENTSVIEW_RUN_PG_RUNTIME_WARNING_HELPER") != "1" {
		return
	}
	daemonctl.WriteDaemonRuntimeWithAuth = func(
		string, string, int, string, string, bool, bool, ...int,
	) (string, error) {
		return "", errors.New("forced runtime-record write failure")
	}
	database := dbtest.OpenTestDBAt(
		t, filepath.Join(os.Getenv("AGENTSVIEW_DATA_DIR"), "pg.db"),
	)
	ctx, cancel := context.WithCancel(t.Context())
	listener, err := server.ListenAvailablePort(ctx, "127.0.0.1", 0)
	require.NoError(t, err)
	appCfg := config.Config{
		Host:    "127.0.0.1",
		Port:    listener.Addr().(*net.TCPAddr).Port,
		DataDir: os.Getenv("AGENTSVIEW_DATA_DIR"),
	}
	prepareReplicaServe = func(context.Context, storage.Replica, config.Config, string, *ReplicaPushConfig, bool) (replicaServeStartup, error) {
		return replicaServeStartup{
			cfg: appCfg, ctx: ctx,
			rtOpts: daemonctl.ServeRuntimeOptions{
				Mode: "pg-serve", RequestedPort: appCfg.Port, Listener: listener,
			},
			srv: server.New(
				appCfg, database, nil,
				server.WithBaseContext(ctx),
			),
			cleanup: func() { cancel(); _ = database.Close() },
		}, nil
	}
	// This is only an orphan guard if the parent dies; normal completion is
	// driven by the parent observing the warning on stdout.
	time.AfterFunc(2*time.Minute, func() { os.Exit(0) })
	runReplicaServe(t.Context(), pgReplica{}, appCfg, "", nil, false)
}

func TestMustLoadConfig(t *testing.T) {
	tests := []struct {
		name          string
		args          []string
		wantHost      string
		wantPort      int
		wantPublicURL string
		wantProxyMode string
	}{
		{
			name:          "DefaultArgs",
			args:          []string{},
			wantHost:      "127.0.0.1",
			wantPort:      8080,
			wantPublicURL: "",
			wantProxyMode: "",
		},
		{
			name:          "ExplicitFlags",
			args:          []string{"--host", "0.0.0.0", "--port", "9090", "--public-url", "https://viewer.example.test", "--proxy", "caddy", "--proxy-bind-host", "10.0.60.2", "--public-port", "9443", "--no-browser"},
			wantHost:      "0.0.0.0",
			wantPort:      9090,
			wantPublicURL: "https://viewer.example.test:9443",
			wantProxyMode: "caddy",
		},
		{
			name:          "PartialFlags",
			args:          []string{"--port", "3000"},
			wantHost:      "127.0.0.1",
			wantPort:      3000,
			wantPublicURL: "",
			wantProxyMode: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clitest.DataDir(t)
			cmd := newServeCommand()
			require.NoError(t, cmd.Flags().Parse(tt.args), "Parse")
			cfg := cli.MustLoadConfig(cmd)

			assert.Equal(t, tt.wantHost, cfg.Host)
			assert.Equal(t, tt.wantPort, cfg.Port)
			assert.Equal(t, tt.wantPublicURL, cfg.PublicURL)
			assert.Equal(t, tt.wantProxyMode, cfg.Proxy.Mode)

			assert.NotEmpty(t, cfg.DataDir, "DataDir should be set")
			wantDBPath := filepath.Join(cfg.DataDir, "sessions.db")
			assert.Equal(t, wantDBPath, cfg.DBPath)
		})
	}
}

func TestPrepareServeRuntimeConfigPortZeroUsesAssignedPort(t *testing.T) {
	cfg := config.Config{
		DataDir:   t.TempDir(),
		Host:      "127.0.0.1",
		Port:      0,
		PublicURL: "http://viewer.example:0",
	}

	var err error
	out := clitest.CaptureStdout(t, func() {
		cfg, err = daemonctl.PrepareServeRuntimeConfig(t.Context(),
			cfg,
			daemonctl.ServeRuntimeOptions{
				Mode:          "serve",
				RequestedPort: 0,
			},
		)
	})
	require.NoError(t, err, "prepareServeRuntimeConfig")
	assert.NotZero(t, cfg.Port, "Port remained literal 0")
	assert.NotContains(t, out, "Port 0 in use",
		"unexpected literal port 0 fallback message")
	assert.Contains(t, out, "Using available port",
		"missing ephemeral port message")
	wantURL := fmt.Sprintf("http://viewer.example:%d", cfg.Port)
	assert.Equal(t, wantURL, cfg.PublicURL)
	require.True(t, writeReplicaServeRuntimeRecord("pg", &daemonctl.ServeRuntime{
		Cfg: cfg, PublicURL: managedcaddy.BrowserURL(cfg),
	}))
	recordPath, err := runtimestate.RuntimeStore(cfg.DataDir).Path(os.Getpid())
	require.NoError(t, err)
	rt := runtimestate.DaemonRuntimeFromRecord(clitest.ReadRuntimeRecord(t, recordPath))
	assert.Equal(t, wantURL, rt.BrowserURL)
}

func TestSetupLogFileRotatesOversizedLog(t *testing.T) {
	dir := t.TempDir()
	restoreTestLogOutput(t)
	path := filepath.Join(dir, "debug.log")
	clitest.WriteTestFile(t, path, bytes.Repeat([]byte("x"), maxLogSize+1))

	setupLogFile(dir)

	assert.FileExists(t, path+".1")
}

func TestSetupDebugLogWriterDefersRotation(t *testing.T) {
	dir := t.TempDir()
	restoreTestLogOutput(t)
	path := filepath.Join(dir, "debug.log")
	content := bytes.Repeat([]byte("x"), maxLogSize+1)
	clitest.WriteTestFile(t, path, content)

	setupDebugLogWriter(dir)
	log.Print("early startup message")

	active, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(active, content))
	assert.Contains(t, string(active), "early startup message")
	assert.NoFileExists(t, path+".1")
}

func TestSetupDebugLogWriterWritesWithoutLock(t *testing.T) {
	dir := t.TempDir()
	// Close the logger before TempDir cleanup on Windows.
	restoreTestLogOutput(t)
	path := filepath.Join(dir, "debug.log")
	require.NoError(t, os.Mkdir(path+".rotate.lock", 0o700))

	setupDebugLogWriter(dir)
	log.Print("test-log-message")

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "test-log-message")
}

func TestSetupLogFileLiveWriterRotation(t *testing.T) {
	dir := t.TempDir()
	restoreTestLogOutput(t)
	setupLogFile(dir)
	path := filepath.Join(dir, "debug.log")
	clitest.WriteTestFile(t, path, bytes.Repeat([]byte("x\n"), maxLogSize/2+1))
	ctx, cancel := context.WithCancel(t.Context())
	first, done := make(chan struct{}), make(chan struct{})
	var writeErr error
	written := 0
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			writeErr = log.Output(1, fmt.Sprintf("rotation-message-%05d", written))
			if written == 0 {
				close(first)
			}
			if writeErr != nil {
				return
			}
			written++
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	<-first
	require.Eventually(t, func() bool {
		rotateLogFile(path, maxLogSize)
		_, err := os.Stat(path + ".1")
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)
	cancel()
	<-done
	require.NoError(t, writeErr)
	backup, err := os.ReadFile(path + ".1")
	require.NoError(t, err)
	active, err := os.ReadFile(path)
	require.NoError(t, err)
	counts := make(map[string]int)
	for line := range strings.SplitSeq(string(backup)+string(active), "\n") {
		if _, message, ok := strings.Cut(line, "rotation-message-"); ok {
			counts[message]++
		}
	}
	for i := range written {
		require.Equal(t, 1, counts[fmt.Sprintf("%05d", i)], "message %d must survive exactly once", i)
	}
}

func TestSetupLogFileOpenFailure(t *testing.T) {
	// Capture log output to verify warning is emitted.
	buf := clitest.CaptureLogOutput(t)

	// Pass a path that can't be opened (dir doesn't exist
	// and we use a file as the "dir").
	tmpFile := filepath.Join(t.TempDir(), "notadir")
	clitest.WriteTestFile(t, tmpFile, []byte("x"))

	setupLogFile(tmpFile)

	assert.Contains(t, buf.String(), "cannot open log file",
		"expected warning about log file")
}

func TestRotateLogFileTailAndMode(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "test.log")
	clitest.WriteTestFile(t, path, []byte("discarded prefix\nfirst retained line\nlast diagnostic\n"))
	clitest.WriteTestFile(t, path+".1", []byte("older log"))
	require.NoError(t, os.Chmod(path, 0o640))
	source, err := os.Stat(path)
	require.NoError(t, err)

	rotateLogFile(path, 36)

	retained, err := os.ReadFile(path + ".1")
	require.NoError(t, err)
	assert.Equal(t, "first retained line\nlast diagnostic\n", string(retained))
	backup, err := os.Stat(path + ".1")
	require.NoError(t, err)
	assert.Equal(t, source.Mode().Perm(), backup.Mode().Perm())
	active, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Empty(t, active)
}

func TestRotateLogFileLeavesActiveLog(t *testing.T) {
	for _, tc := range []struct {
		name      string
		limit     int64
		holdLock  bool
		symlink   bool
		backupDir bool
	}{
		{"held lock", 512, true, false, false},
		{"at size limit", 1025, false, false, false},
		{"symlink", 512, false, true, false},
		{"backup failure", 512, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "test.log")
			content := bytes.Repeat([]byte("line\n"), 205)
			clitest.WriteTestFile(t, path, content)
			rotationPath := path
			if tc.symlink {
				rotationPath = filepath.Join(dir, "link.log")
				clitest.RequireSymlinkOrSkip(t, path, rotationPath)
			}
			if tc.holdLock {
				clitest.WriteTestFile(t, path+".1", []byte("older log"))
				lock := flock.New(path + ".rotate.lock")
				require.NoError(t, lock.RLock())
				t.Cleanup(func() { require.NoError(t, lock.Close()) })
			}
			if tc.backupDir {
				require.NoError(t, os.Mkdir(path+".1", 0o755))
			}

			rotateLogFile(rotationPath, tc.limit)

			active, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, content, active)
			if tc.holdLock {
				backup, err := os.ReadFile(path + ".1")
				require.NoError(t, err)
				assert.Equal(t, "older log", string(backup))
			} else if !tc.backupDir {
				assert.NoFileExists(t, rotationPath+".1")
			}
		})
	}
}

func TestTruncateLogFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.log")

	// Write a file larger than the limit.
	big := bytes.Repeat([]byte("x"), 1024)
	clitest.WriteTestFile(t, path, big)

	// Truncate with limit smaller than file size.
	truncateLogFile(path, 512)

	info, err := os.Stat(path)
	require.NoError(t, err, "stat after truncate")
	assert.Equal(t, int64(0), info.Size())
}

func TestTruncateLogFileUnderLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.log")

	content := []byte("small log content")
	clitest.WriteTestFile(t, path, content)

	// File is under limit: should not be truncated.
	truncateLogFile(path, 1024)

	data, err := os.ReadFile(path)
	require.NoError(t, err, "read after truncate")
	assert.Equal(t, string(content), string(data), "content changed")
}

func TestTruncateLogFileSymlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "real.log")
	link := filepath.Join(dir, "link.log")

	// Write a target file larger than the limit.
	big := bytes.Repeat([]byte("x"), 1024)
	clitest.WriteTestFile(t, target, big)
	clitest.RequireSymlinkOrSkip(t, target, link)

	// Truncate via symlink: should be a no-op.
	truncateLogFile(link, 512)

	data, err := os.ReadFile(target)
	require.NoError(t, err, "read target")
	assert.Len(t, data, 1024, "symlink target was truncated")
}

func TestNewDaemonIdleTrackerUsesConfigTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv(runtimestate.BackgroundChildEnvVar, "1")
		fired := make(chan struct{})
		tracker := newDaemonIdleTracker(config.Config{DaemonIdleTimeout: 20 * time.Millisecond}, func() { close(fired) })
		require.NotNil(t, tracker)
		ctx := t.Context()
		go tracker.Run(ctx)
		select {
		case <-fired:
		case <-time.After(time.Second):
			require.FailNow(t, "idle tracker did not fire")
		}
	})
}

func TestNewDaemonIdleTrackerConfigZeroDisables(t *testing.T) {
	t.Setenv(runtimestate.BackgroundChildEnvVar, "1")
	tracker := newDaemonIdleTracker(config.Config{DaemonIdleTimeout: 0}, func() { require.FailNow(t, "idle tracker fired") })
	assert.Nil(t, tracker)
}

func TestNewDaemonIdleTrackerEnvOverridesConfig(t *testing.T) {
	t.Setenv(runtimestate.BackgroundChildEnvVar, "1")
	t.Setenv("AGENTSVIEW_DAEMON_IDLE_TIMEOUT", "0")
	tracker := newDaemonIdleTracker(config.Config{DaemonIdleTimeout: 20 * time.Minute}, func() { require.FailNow(t, "idle tracker fired") })
	assert.Nil(t, tracker)
}

type fakeUnwatchedPollSyncer struct {
	calls     int
	callRoots [][]string
}

func (f *fakeUnwatchedPollSyncer) ReconcileProviderRoots(
	_ context.Context, _ parser.AgentType, roots []string,
) error {
	f.calls++
	f.callRoots = append(f.callRoots, append([]string(nil), roots...))
	return nil
}

func (f *fakeUnwatchedPollSyncer) PollProviderRootsGrouped(
	ctx context.Context, groups []agentsync.ProviderRootsGroup, _ bool,
) error {
	return reconcileGroupsSequentially(ctx, groups, f.ReconcileProviderRoots)
}

func TestPollUnwatchedScopesOnceUsesScopedAuthoritativeReconciliation(t *testing.T) {
	t.Parallel()
	fake := &fakeUnwatchedPollSyncer{}
	roots := []string{"/tmp/claude", "/tmp/codex"}
	groups := map[parser.AgentType][]string{"": roots}

	require.NoError(t, pollUnwatchedScopesOnce(t.Context(), fake, groups, false))
	require.NoError(t, pollUnwatchedScopesOnce(t.Context(), fake, groups, false))

	require.Equal(t, 2, fake.calls)
	assert.Equal(t, roots, fake.callRoots[0])
	assert.Equal(t, roots, fake.callRoots[1])
}

func TestStartFileWatcherForwardsMinInterval(t *testing.T) {
	original := newFileWatcher
	t.Cleanup(func() { newFileWatcher = original })
	var got time.Duration
	newFileWatcher = func(
		_, minInterval time.Duration,
		_ filewatch.WatchCallback, _ []string, _ filewatch.WatcherOptions,
	) (*filewatch.Watcher, error) {
		got = minInterval
		return nil, errors.New("watcher not needed")
	}

	startFileWatcher(config.Config{}, time.Hour, nil, nil, filewatch.WatcherOptions{})

	assert.Equal(t, time.Hour, got)
}

func TestCollectWatchRootsPreservesDirsSharingWatchRoot(t *testing.T) {
	t.Parallel()
	parent := filepath.Join(t.TempDir(), "codex-state")
	require.NoError(t, os.Mkdir(parent, 0o755), "mkdir parent")

	sessionsDir := filepath.Join(parent, "sessions")
	archivedDir := filepath.Join(parent, "archived_sessions")
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {sessionsDir, archivedDir},
		},
	}

	roots, unwatchedDirs, _, _ := collectWatchRoots(cfg)

	assert.ElementsMatch(t, []string{sessionsDir, archivedDir}, unwatchedDirs,
		"missing roots retain polling until native activation completes")
	shared, ok := findCollectedWatchRoot(roots, parent)
	require.True(t, ok, "shared watch root should be represented once")
	assert.False(t, shared.recursive, "provider parent root is explicitly shallow")
	assert.True(t, shared.exists)
	assert.ElementsMatch(t, []watchScope{
		{agent: parser.AgentCodex, syncDir: sessionsDir},
		{agent: parser.AgentCodex, syncDir: archivedDir},
	}, shared.scopes)
	assert.ElementsMatch(t, []filewatch.WatchScope{
		{Agent: string(parser.AgentCodex), SyncDir: sessionsDir},
		{Agent: string(parser.AgentCodex), SyncDir: archivedDir},
	}, shared.registeredRoot().Scopes,
		"watcher registration must retain every configured polling scope")

	sessions, ok := findCollectedWatchRoot(roots, sessionsDir)
	require.True(t, ok, "missing sessions root remains in the logical plan")
	assert.True(t, sessions.recursive)
	assert.False(t, sessions.exists)
	assert.Equal(t, []watchScope{{agent: parser.AgentCodex, syncDir: sessionsDir}}, sessions.scopes)
	assert.Equal(t, []string{sessionsDir}, sessions.pendingPollingDirs)
	assert.Empty(t, sessions.persistentPollingDirs)

	archived, ok := findCollectedWatchRoot(roots, archivedDir)
	require.True(t, ok, "missing archive root remains in the logical plan")
	assert.True(t, archived.recursive)
	assert.False(t, archived.exists)
	assert.Equal(t, []watchScope{{agent: parser.AgentCodex, syncDir: archivedDir}}, archived.scopes)
	assert.Equal(t, []string{archivedDir}, archived.pendingPollingDirs)
	assert.Empty(t, archived.persistentPollingDirs)
}

func TestCollectWatchRootsOmitsLocallyDisabledProvider(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cfg := config.Config{
		DisabledAgents: []parser.AgentType{parser.AgentGemini},
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGemini: {root},
		},
	}

	roots, unwatched, symlinkGated, persistent := collectWatchRoots(cfg)

	assert.Empty(t, roots)
	assert.Empty(t, unwatched)
	assert.Empty(t, symlinkGated)
	assert.Empty(t, persistent)
}

func TestCollectWatchRootsPollsRecursiveSymlinkProviderRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	targetVSRoot := filepath.Join(t.TempDir(), "vs-target")
	sessionsRoot := filepath.Join(
		targetVSRoot, "SampleApp", "copilot-chat", "thread", "sessions",
	)
	require.NoError(t, os.MkdirAll(sessionsRoot, 0o755))
	clitest.RequireSymlinkOrSkip(t, targetVSRoot, filepath.Join(root, ".VS"))
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentVSCopilot: {root},
		},
	}

	roots, unwatchedDirs, _, _ := collectWatchRoots(cfg)

	require.Len(t, roots, 2)
	assert.Equal(t, root, roots[0].path)
	assert.False(t, roots[0].recursive)
	assert.True(t, roots[0].exists)
	assert.Equal(t, []watchScope{{agent: parser.AgentVSCopilot, syncDir: root}}, roots[0].scopes)
	assert.Equal(t,
		filepath.Join(root, ".VS", "SampleApp", "copilot-chat", "thread", "sessions"),
		roots[1].path,
	)
	assert.False(t, roots[1].recursive)
	assert.True(t, roots[1].exists)
	assert.Equal(t, []watchScope{{agent: parser.AgentVSCopilot, syncDir: root}}, roots[1].scopes)
	assert.ElementsMatch(t, []string{root}, unwatchedDirs)
}

// fakeEmitter records Emit calls; safe for concurrent use.
type fakeEmitter struct {
	count atomic.Int64
}

func (f *fakeEmitter) Emit(_ string) { f.count.Add(1) }

func TestStartRemoteHostSync_EmitsAfterSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		em := &fakeEmitter{}
		syncFn := func() (bool, error) { return true, nil }

		done := make(chan struct{})
		exited := make(chan struct{})
		interval := 10 * time.Millisecond
		go func() {
			runRemoteHostSyncLoop(t.Context(), "test-host", interval, syncFn, em, nil, done)
			close(exited)
		}()
		defer func() {
			close(done)
			synctest.Wait()
			<-exited
		}()

		synctest.Sleep(3 * interval)
		assert.Positive(t, em.count.Load(), "emitter should have been called at least once")
	})
}

func TestRemoteHostSyncFuncAllowsLocalWorkDuringFetch(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	entered, release := make(chan struct{}), make(chan struct{})
	syncFn := remoteHostSyncFunc(t.Context(), config.Config{}, database, engine,
		config.RemoteHost{Host: "test-host", Transport: config.RemoteTransportHTTP},
		func(context.Context, config.Config, *db.DB, config.RemoteHost, bool) (remotesync.SyncStats, error) {
			close(entered)
			<-release
			return remotesync.SyncStats{}, nil
		})
	done := make(chan error, 1)
	go func() { _, err := syncFn(); done <- err }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		close(release)
		require.FailNow(t, "remote fetch did not start")
	}
	localDone := make(chan error, 1)
	go func() {
		localDone <- engine.RunExclusive(func() error {
			_, err := database.InsertInsight(t.Context(), db.Insight{Type: "daily_activity", DateFrom: "2025-01-15", DateTo: "2025-01-15", Agent: "claude", Content: "summary"})
			return err
		})
	}()
	select {
	case err := <-localDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		close(release)
		require.FailNow(t, "local work blocked during fetch")
	}
	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "remote sync did not finish")
	}
}

type scheduledLockOrderRunner struct {
	held bool
}

func (r *scheduledLockOrderRunner) RunExclusiveCtx(_ context.Context, work func() error) error {
	return r.RunExclusive(work)
}

func (r *scheduledLockOrderRunner) RunExclusive(work func() error) error {
	if r.held {
		return errors.New("engine lock acquired recursively")
	}
	r.held = true
	defer func() { r.held = false }()
	return work()
}

func (r *scheduledLockOrderRunner) HoldExclusiveCtx(ctx context.Context) (func(), error) {
	if r.held {
		return nil, errors.New("engine lock acquired recursively")
	}
	r.held = true
	return func() { r.held = false }, nil
}

type scheduledLockOrderCleanupError struct {
	runner  *scheduledLockOrderRunner
	retries int
}

func (c *scheduledLockOrderCleanupError) Error() string { return "pending cleanup" }

func (c *scheduledLockOrderCleanupError) RetryCleanup() error {
	c.retries++
	if c.retries == 1 {
		return errors.New("retain pending cleanup")
	}
	return c.runner.RunExclusive(func() error { return nil })
}

func TestRemoteHostSyncFuncAcquiresHTTPCleanupBeforeEngine(t *testing.T) {
	originalRegistry := httpRemoteCleanupRegistry
	httpRemoteCleanupRegistry = new(remotesync.CleanupRegistry)
	t.Cleanup(func() { httpRemoteCleanupRegistry = originalRegistry })
	runner := &scheduledLockOrderRunner{}
	owner := &scheduledLockOrderCleanupError{runner: runner}
	_, seedErr := httpRemoteCleanupRegistry.Run(
		func() (remotesync.SyncStats, error) {
			return remotesync.SyncStats{}, owner
		},
	)
	require.Error(t, seedErr)
	originalHTTP := runRemoteHostSync
	httpCalls := 0
	runRemoteHostSync = func(
		ctx context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, _ bool, _ agentsync.ProgressFunc,
	) (remotesync.SyncStats, error) {
		release, err := agentsync.HoldWriteTurn(ctx)
		if err != nil {
			return remotesync.SyncStats{}, err
		}
		defer release()
		assert.True(t, runner.held)
		httpCalls++
		return remotesync.SyncStats{SessionsSynced: 1, ArchiveChanged: true}, nil
	}
	t.Cleanup(func() { runRemoteHostSync = originalHTTP })
	database := dbtest.OpenTestDB(t)
	syncFn := remoteHostSyncFunc(
		t.Context(), config.Config{}, database, runner,
		config.RemoteHost{Host: "http-host", Transport: config.RemoteTransportHTTP},
		func(
			ctx context.Context, cfg config.Config, database *db.DB,
			rh config.RemoteHost, full bool,
		) (remotesync.SyncStats, error) {
			return runRemoteSyncTransportWithCleanup(
				ctx, cfg, database, rh, full, false, nil,
			)
		},
	)

	changed, err := syncFn()

	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, 1, httpCalls)
	assert.Equal(t, 2, owner.retries,
		"retained cleanup must acquire the engine before scheduled work")
}

func TestRemoteHostSyncFuncUsesCallerContext(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{},
		Machine:   "local",
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	syncFn := remoteHostSyncFunc(
		ctx,
		config.Config{},
		database,
		engine,
		config.RemoteHost{Host: "test-host"},
		func(
			runCtx context.Context, _ config.Config, _ *db.DB,
			_ config.RemoteHost, _ bool,
		) (remotesync.SyncStats, error) {
			return remotesync.SyncStats{}, runCtx.Err()
		},
	)

	_, err := syncFn()

	require.ErrorIs(t, err, context.Canceled)
}

func TestRemoteHostSyncFuncDispatchesHTTPTransport(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{},
		Machine:   "local",
	})
	var called config.RemoteHost
	restore := stubRemoteHostSyncForTest(t, func(
		_ context.Context,
		rh config.RemoteHost,
		full bool,
	) (remotesync.SyncStats, error) {
		called = rh
		assert.False(t, full)
		return remotesync.SyncStats{SessionsSynced: 1, ArchiveChanged: true}, nil
	})
	defer restore()
	syncFn := remoteHostSyncFunc(
		t.Context(),
		config.Config{},
		database,
		engine,
		config.RemoteHost{
			Host:      "test-host",
			Transport: config.RemoteTransportHTTP,
			URL:       "https://test-host.example.test",
		},
		func(
			ctx context.Context, cfg config.Config, database *db.DB,
			rh config.RemoteHost, full bool,
		) (remotesync.SyncStats, error) {
			return runRemoteSyncTransportWithCleanup(
				ctx, cfg, database, rh, full, false, nil,
			)
		},
	)

	changed, err := syncFn()

	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, "https://test-host.example.test", called.URL)
}

func TestRemoteHostSyncFuncDoesNotForceFullWhenDatabaseNeedsResync(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	database, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	require.NoError(t, database.Close())

	raw, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), "PRAGMA user_version = 0")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	database, err = db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.True(t, database.NeedsResync())
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{},
		Machine:   "local",
	})

	gotFull := true
	syncFn := remoteHostSyncFunc(
		t.Context(),
		config.Config{},
		database,
		engine,
		config.RemoteHost{Host: "test-host"},
		func(
			_ context.Context, _ config.Config, _ *db.DB,
			_ config.RemoteHost, full bool,
		) (remotesync.SyncStats, error) {
			gotFull = full
			return remotesync.SyncStats{}, nil
		},
	)

	_, err = syncFn()

	require.NoError(t, err)
	assert.False(t, gotFull,
		"scheduled remote sync should let per-host version tracking rebuild without forcing explicit-full")
}

func TestCollectorOnlyScheduledRemoteSyncDoesNotLoopFullAfterUpgrade(t *testing.T) {
	remoteAgentDir := t.TempDir()
	projDir := filepath.Join(remoteAgentDir, "-home-proj")
	require.NoError(t, os.MkdirAll(projDir, 0o755))
	sessionFile := filepath.Join(projDir, "remote-sess.jsonl")
	require.NoError(t, os.WriteFile(sessionFile, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-01-01T00:00:00Z", "hello from remote").
		AddClaudeAssistant("2026-01-01T00:00:01Z", "hi from remote").
		String()), 0o644))

	remoteDataDir := t.TempDir()
	remoteDB, err := db.Open(t.Context(), filepath.Join(remoteDataDir, "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, remoteDB.Close()) })

	remoteCfg := config.Config{
		Host:      "127.0.0.1",
		DataDir:   remoteDataDir,
		AuthToken: "remote-token",
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {remoteAgentDir},
		},
	}
	var manifestRequests, archiveRequests atomic.Int32
	remoteHandler := server.New(remoteCfg, remoteDB, nil).Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/remote-sync/manifest":
			manifestRequests.Add(1)
		case "/api/v1/remote-sync/archive":
			archiveRequests.Add(1)
		}
		remoteHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	collectorDataDir := t.TempDir()
	collectorCfg := config.Config{
		DataDir:        collectorDataDir,
		DBPath:         filepath.Join(collectorDataDir, "sessions.db"),
		InstallationID: "0123456789abcdef0123456789abcdef",
		RemoteHosts: []config.RemoteHost{{
			Host:      "remote-box",
			Transport: config.RemoteTransportHTTP,
			URL:       ts.URL,
			Token:     "remote-token",
		}},
	}
	database, err := db.Open(t.Context(), collectorCfg.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() {
		if database != nil {
			require.NoError(t, database.Close())
		}
	})
	engine1 := agentsync.NewEngine(t.Context(), database, workerEngineConfig(collectorCfg))

	var lastStats remotesync.SyncStats
	newSyncFn := func(targetDB *db.DB, runner remoteSyncExclusiveRunner) func() (bool, error) {
		return remoteHostSyncFunc(
			t.Context(), collectorCfg, targetDB, runner, collectorCfg.RemoteHosts[0],
			func(
				ctx context.Context, cfg config.Config, d *db.DB,
				rh config.RemoteHost, full bool,
			) (remotesync.SyncStats, error) {
				stats, err := runRemoteSyncTransportWithCleanup(ctx, cfg, d, rh, full, false, nil)
				lastStats = stats
				return stats, err
			},
		)
	}

	syncFn := newSyncFn(database, engine1)
	changed, err := syncFn()
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, int32(1), manifestRequests.Load())
	assert.Equal(t, int32(1), archiveRequests.Load())

	// Simulate an upgrade bumping the archive data version.
	engine1.Close()
	require.NoError(t, database.Close())
	database = nil
	markArchiveStale(t, collectorCfg.DBPath)

	database, err = db.Open(t.Context(), collectorCfg.DBPath)
	require.NoError(t, err)
	require.True(t, database.NeedsResync())
	require.NoError(t, database.SetRemoteImportDataVersion(t.Context(), "remote-box", 1))
	engine := agentsync.NewEngine(t.Context(), database, workerEngineConfig(collectorCfg))
	t.Cleanup(engine.Close)

	// Even before a local resync clears NeedsResync(), scheduled remote syncs
	// must NOT force explicit-full or re-download unchanged archives.
	syncFn = newSyncFn(database, engine)
	_, err = syncFn()
	require.NoError(t, err)
	assert.Equal(t, remotesync.FullImportDataRebuild, lastStats.FullReason)
	assert.Equal(t, int32(1), archiveRequests.Load(),
		"upgraded remote sync must reuse its local mirror instead of re-downloading")

	// A second tick before NeedsResync() clears stays incremental.
	_, err = syncFn()
	require.NoError(t, err)
	assert.Empty(t, lastStats.FullReason)
	assert.Equal(t, int32(1), archiveRequests.Load())

	// Collector-only local resync clears NeedsResync() and keeps remote rows.
	resyncStats := engine.ResyncAll(t.Context(), nil)
	require.False(t, resyncStats.Aborted)
	assert.True(t, resyncStats.ArchiveRebuilt)
	assert.False(t, database.NeedsResync())
	assert.Equal(t, 1, resyncStats.OrphanedCopied)

	// First tick after DB replacement rebuilds from the local mirror once.
	_, err = syncFn()
	require.NoError(t, err)
	assert.Equal(t, remotesync.FullImportDataRebuild, lastStats.FullReason)
	assert.Equal(t, int32(1), archiveRequests.Load())

	// Next tick returns to incremental mode with zero full-rebuild work.
	_, err = syncFn()
	require.NoError(t, err)
	assert.Empty(t, lastStats.FullReason)
	assert.Equal(t, int32(1), archiveRequests.Load())
}

func TestStartRemoteHostSync_TracksRemoteWorkForIdleReaper(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		idleFired := make(chan struct{})
		idleTracker := server.NewIdleTracker(20*time.Millisecond, func() {
			close(idleFired)
		})
		ctx := t.Context()

		syncEntered := make(chan struct{}, 1)
		releaseSync := make(chan struct{})
		syncFn := func() (bool, error) {
			select {
			case syncEntered <- struct{}{}:
			default:
			}
			<-releaseSync
			return true, nil
		}

		done := make(chan struct{})
		exited := make(chan struct{})
		go func() {
			runRemoteHostSyncLoop(ctx, "test-host", time.Millisecond, syncFn, nil, idleTracker, done)
			close(exited)
		}()

		select {
		case <-syncEntered:
		case <-time.After(time.Second):
			require.FailNow(t, "remote sync did not enter")
		}
		go idleTracker.Run(ctx)

		select {
		case <-idleFired:
			require.FailNow(t, "idle tracker fired while remote sync was active")
		case <-time.After(80 * time.Millisecond):
		}

		close(releaseSync)
		close(done)
		select {
		case <-exited:
		case <-time.After(time.Second):
			require.FailNow(t, "remote sync loop did not exit")
		}
	})
}

func TestStartRemoteHostSync_ExitsOnContextCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	exited := make(chan struct{})
	syncCalled := make(chan struct{}, 1)
	go func() {
		runRemoteHostSyncLoop(
			ctx,
			"test-host",
			time.Hour,
			func() (bool, error) {
				syncCalled <- struct{}{}
				return false, nil
			},
			nil,
			nil,
			nil,
		)
		close(exited)
	}()

	cancel()

	select {
	case <-exited:
	case <-time.After(time.Second):
		require.FailNow(t, "remote sync loop did not exit after context cancel")
	}
	select {
	case <-syncCalled:
		require.FailNow(t, "sync ran before context cancel")
	default:
	}
}

func TestStartRemoteHostSync_EmitsSessionsScopeAfterSuccess(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		em := &clitest.ScopedEmitter{Scopes: make(chan string, 1)}
		syncFn := func() (bool, error) { return true, nil }

		done := make(chan struct{})
		exited := make(chan struct{})
		interval := 10 * time.Millisecond
		go func() {
			runRemoteHostSyncLoop(t.Context(), "test-host", interval, syncFn, em, nil, done)
			close(exited)
		}()
		defer func() {
			close(done)
			<-exited
		}()

		// Wait for the loop to start its ticker before advancing fake time.
		synctest.Wait()
		time.Sleep(interval)
		synctest.Wait()

		select {
		case scope := <-em.Scopes:
			assert.Equal(t, "sessions", scope)
		default:
			require.FailNow(t, "remote sync did not emit after its first tick")
		}
	})
}

func TestStartRemoteHostSync_NoEmitOnZeroSynced(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		em := &fakeEmitter{}
		syncFn := func() (bool, error) { return false, nil }

		done := make(chan struct{})
		exited := make(chan struct{})
		interval := 10 * time.Millisecond
		go func() {
			runRemoteHostSyncLoop(t.Context(), "test-host", interval, syncFn, em, nil, done)
			close(exited)
		}()
		defer func() {
			close(done)
			synctest.Wait()
			<-exited
		}()

		synctest.Sleep(3 * interval)
		assert.Zero(t, em.count.Load(), "emitter should not fire when no sessions synced")
	})
}

func TestStartRemoteHostSync_NoEmitOnError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		em := &fakeEmitter{}
		var calls atomic.Int32
		syncFn := func() (bool, error) {
			calls.Add(1)
			return true, errors.New("remote sync failure")
		}

		done := make(chan struct{})
		exited := make(chan struct{})
		interval := 10 * time.Millisecond
		go func() {
			runRemoteHostSyncLoop(t.Context(), "test-host", interval, syncFn, em, nil, done)
			close(exited)
		}()
		defer func() {
			close(done)
			synctest.Wait()
			<-exited
		}()

		synctest.Wait()
		synctest.Sleep(3 * interval)
		synctest.Wait()
		require.Positive(t, calls.Load(), "syncFn should run at least once")
		assert.Zero(t, em.count.Load(), "emitter should not fire when sync fails")
	})
}

func TestStartRemoteHostSync_NilEmitterSafe(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		syncFn := func() (bool, error) { return true, nil }

		done := make(chan struct{})
		exited := make(chan struct{})
		interval := 10 * time.Millisecond
		go func() {
			runRemoteHostSyncLoop(t.Context(), "test-host", interval, syncFn, nil, nil, done)
			close(exited)
		}()
		defer func() {
			close(done)
			synctest.Wait()
			<-exited
		}()

		synctest.Sleep(2 * interval)
	})
}

func TestCollectWatchRootsHermesSessionsWatchesStateDBParent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.Mkdir(sessionsDir, 0o755), "mkdir sessions")

	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentHermes: {sessionsDir},
		},
	}

	roots, unwatchedDirs, _, _ := collectWatchRoots(cfg)

	require.Empty(t, unwatchedDirs, "unwatched dirs before watcher setup")
	require.Len(t, roots, 2)
	assert.Equal(t, root, roots[0].path)
	assert.False(t, roots[0].recursive)
	assert.True(t, roots[0].exists)
	assert.Equal(t, []watchScope{{agent: parser.AgentHermes, syncDir: sessionsDir}}, roots[0].scopes)
	assert.Equal(t, sessionsDir, roots[1].path)
	assert.True(t, roots[1].recursive)
	assert.True(t, roots[1].exists)
	assert.Equal(t, []watchScope{{agent: parser.AgentHermes, syncDir: sessionsDir}}, roots[1].scopes)
}

func TestCollectWatchRootsWatchesHermesProfilesContainerRecursively(t *testing.T) {
	t.Parallel()
	profilesRoot := filepath.Join(t.TempDir(), ".hermes", "profiles")
	require.NoError(t, os.MkdirAll(profilesRoot, 0o755))
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentHermes: {profilesRoot},
		},
	}

	roots, unwatchedDirs, _, _ := collectWatchRoots(cfg)

	require.Empty(t, unwatchedDirs)
	require.Len(t, roots, 1)
	assert.Equal(t, profilesRoot, roots[0].path)
	assert.True(t, roots[0].recursive)
	assert.True(t, roots[0].exists)
	assert.Equal(t, []watchScope{{agent: parser.AgentHermes, syncDir: profilesRoot}}, roots[0].scopes)
}

func TestCollectWatchRootsCarriesAntigravityBrainDepthLimit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	brain := filepath.Join(root, "brain")
	require.NoError(t, os.MkdirAll(brain, 0o755))
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravity: {root},
		},
	}

	roots, _, _, _ := collectWatchRoots(cfg)

	got, ok := findCollectedWatchRoot(roots, brain)
	require.True(t, ok, "antigravity brain root not collected")
	assert.True(t, got.recursive)
	assert.Equal(t, 1, got.maxDepth)
	assert.Equal(t, []string{"*/.system_generated/logs"}, got.extraDirectories)
	registered := got.registeredRoot()
	assert.True(t, registered.Recursive)
	assert.Equal(t, 1, registered.MaxDepth)
	assert.Equal(t, []string{"*/.system_generated/logs"}, registered.ExtraDirectories)
}

func TestCollectWatchRootsUsesCoworkProviderRecursiveRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCowork: {root},
		},
	}

	roots, unwatchedDirs, _, _ := collectWatchRoots(cfg)

	require.Empty(t, unwatchedDirs, "cowork root should be watched directly")
	got, ok := findCollectedWatchRoot(roots, root)
	require.True(t, ok, "cowork provider WatchPlan root not collected")
	assert.True(t, got.recursive,
		"cowork provider recursive WatchPlan must override legacy ShallowWatch")
	assert.True(t, got.exists)
	assert.Equal(t, []watchScope{{agent: parser.AgentCowork, syncDir: root}}, got.scopes)
}

func TestCollectWatchRootsUsesGeminiProviderMetadataRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tmpRoot := filepath.Join(root, "tmp")
	require.NoError(t, os.Mkdir(tmpRoot, 0o755), "mkdir tmp")
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGemini: {root},
		},
	}

	roots, unwatchedDirs, _, _ := collectWatchRoots(cfg)

	require.Empty(t, unwatchedDirs, "all gemini provider roots exist")
	metadataRoot, ok := findCollectedWatchRoot(roots, root)
	require.True(t, ok, "gemini provider metadata root not collected")
	assert.False(t, metadataRoot.recursive)
	assert.True(t, metadataRoot.exists)
	tmp, ok := findCollectedWatchRoot(roots, tmpRoot)
	require.True(t, ok, "gemini provider recursive tmp root not collected")
	assert.True(t, tmp.recursive)
	assert.True(t, tmp.exists)
}

func TestCollectWatchRootsUsesAntigravityCLIHistoryRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, subdir := range []string{"brain", "cache", "conversations", "implicit"} {
		require.NoError(t, os.Mkdir(filepath.Join(root, subdir), 0o755))
	}
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravityCLI: {root},
		},
	}

	roots, unwatchedDirs, _, _ := collectWatchRoots(cfg)

	require.Empty(t, unwatchedDirs, "all antigravity cli provider roots exist")
	historyRoot, ok := findCollectedWatchRoot(roots, root)
	require.True(t, ok, "antigravity cli history.jsonl root not collected")
	assert.False(t, historyRoot.recursive)
	cache, ok := findCollectedWatchRoot(roots, filepath.Join(root, "cache"))
	require.True(t, ok, "antigravity cli workspace cache root not collected")
	assert.False(t, cache.recursive)
	conversations, ok := findCollectedWatchRoot(
		roots, filepath.Join(root, "conversations"),
	)
	require.True(t, ok, "antigravity cli conversations root not collected")
	assert.False(t, conversations.recursive)
	brain, ok := findCollectedWatchRoot(roots, filepath.Join(root, "brain"))
	require.True(t, ok, "antigravity cli brain root not collected")
	assert.True(t, brain.recursive)
}

func TestCollectWatchRootsIncludesDevinProviderRootsForNonFileAgent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "cli", "transcripts"), 0o755))
	clitest.WriteTestFile(t, filepath.Join(root, "cli", "sessions.db"), []byte("sqlite"))

	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentDevin: {root},
		},
	}

	roots, unwatchedDirs, _, _ := collectWatchRoots(cfg)

	require.Empty(t, unwatchedDirs)
	cliRoot, ok := findCollectedWatchRoot(roots, filepath.Join(root, "cli"))
	require.True(t, ok, "devin cli root not collected")
	assert.False(t, cliRoot.recursive)
	assert.True(t, cliRoot.exists)
	assert.Equal(t, []watchScope{{agent: parser.AgentDevin, syncDir: root}}, cliRoot.scopes)
	transcriptsRoot, ok := findCollectedWatchRoot(roots, filepath.Join(root, "cli", "transcripts"))
	require.True(t, ok, "devin transcripts root not collected")
	assert.False(t, transcriptsRoot.recursive)
	assert.True(t, transcriptsRoot.exists)
	assert.Equal(t, []watchScope{{agent: parser.AgentDevin, syncDir: root}}, transcriptsRoot.scopes)
}

func TestCollectWatchRootsTracksExactAgentsForSharedRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{
		parser.AgentClaude: {root},
		parser.AgentCodex:  {root},
	}}

	roots, unwatchedDirs, _, _ := collectWatchRoots(cfg)

	require.Empty(t, unwatchedDirs)
	shared, ok := findCollectedWatchRoot(roots, root)
	require.True(t, ok)
	assert.True(t, shared.recursive,
		"a recursive owner must preserve recursive physical coverage")
	assert.ElementsMatch(t, []watchScope{
		{agent: parser.AgentClaude, syncDir: root},
		{agent: parser.AgentCodex, syncDir: root},
	}, shared.scopes)
	assert.ElementsMatch(t, []filewatch.WatchScope{
		{Agent: string(parser.AgentClaude), SyncDir: root},
		{Agent: string(parser.AgentCodex), SyncDir: root},
	}, shared.registeredRoot().Scopes,
		"watcher registration must retain every rename-prefix owner")
}

func TestCollectWatchRootsPreservesMissingProviderRoots(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentDevin: {root},
		},
	}

	roots, unwatchedDirs, _, _ := collectWatchRoots(cfg)

	require.Len(t, roots, 2)
	cliRoot, ok := findCollectedWatchRoot(roots, filepath.Join(root, "cli"))
	require.True(t, ok)
	assert.False(t, cliRoot.recursive)
	assert.False(t, cliRoot.exists)
	assert.Equal(t, []watchScope{{agent: parser.AgentDevin, syncDir: root}}, cliRoot.scopes)
	transcriptsRoot, ok := findCollectedWatchRoot(roots, filepath.Join(root, "cli", "transcripts"))
	require.True(t, ok)
	assert.False(t, transcriptsRoot.recursive)
	assert.False(t, transcriptsRoot.exists)
	assert.Equal(t, []watchScope{{agent: parser.AgentDevin, syncDir: root}}, transcriptsRoot.scopes)
	assert.Equal(t, []string{root}, unwatchedDirs)
}

func TestPathCoveredByAnyWatchRootCreationDoesNotTreatShallowAncestorAsRecursive(t *testing.T) {
	t.Parallel()
	root := filepath.Clean(filepath.Join(t.TempDir(), "state"))
	shallowRoots := []watchRoot{{path: root, recursive: false, exists: true}}
	recursiveRoots := []watchRoot{{path: root, recursive: true, exists: true}}

	assert.True(t, pathCoveredByAnyWatchRootCreation(filepath.Join(root, "sessions"), shallowRoots),
		"shallow roots can observe immediate child creation")
	assert.False(t, pathCoveredByAnyWatchRootCreation(filepath.Join(root, "nested", "sessions"), shallowRoots),
		"shallow ancestors must not be treated like recursive watches")
	assert.True(t, pathCoveredByAnyWatchRootCreation(filepath.Join(root, "nested", "sessions"), recursiveRoots),
		"recursive roots cover nested missing roots")
}

func TestStartFileWatcherSuppressesPendingPollingWhenLifecycleIsOwned(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pending := watchRoot{
		path:               filepath.Join(root, "state", "sessions"),
		recursive:          true,
		scopes:             []watchScope{{agent: parser.AgentDevin, syncDir: root}},
		pendingPollingDirs: []string{root},
	}

	got := accountRegisteredWatchRoots(
		[]string{root}, []watchRoot{pending},
		[]filewatch.RecursiveWatchResult{{
			Watched:                   1,
			MissingRootLifecycleOwned: true,
		}},
	)

	assert.Empty(t, got,
		"native lifecycle ownership replaces the startup polling obligation")
	assert.Empty(t, watchPollingObligations(
		[]watchRoot{pending},
		[]filewatch.RecursiveWatchResult{{
			Watched:                   1,
			MissingRootLifecycleOwned: true,
		}},
		got,
		nil,
	), "owned missing roots must not schedule authoritative polling")
}

func TestStartupReconciliationHandlerCheckpointsBeforeOpeningDispatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	order := make([]string, 0, 2)
	handler := newStartupReconciliationHandler(
		ctx,
		func(got context.Context) error {
			assert.Equal(t, ctx, got)
			order = append(order, "checkpoint")
			return nil
		},
		func() { order = append(order, "open") },
	)

	handler(agentsync.SyncStats{}, nil)
	assert.Equal(t, []string{"checkpoint", "open"}, order)
}

func TestInitialSyncWatcherStartupOwnerReconciles(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	reconciled := make(chan agentsync.SyncStats, 1)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		OnStartupReconciled: func(stats agentsync.SyncStats, err error) {
			require.NoError(t, err)
			reconciled <- stats
		},
	})
	t.Cleanup(engine.Close)

	stats := runInitialSync(t.Context(), engine, nil)

	assert.False(t, stats.Aborted)
	select {
	case got := <-reconciled:
		assert.Equal(t, stats, got)
	case <-time.After(time.Second):
		require.FailNow(t, "initial sync did not reconcile watcher startup")
	}
}

func TestInitialResyncWatcherStartupOwnerReportsFirstIncompleteAttempt(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	missingPath := filepath.Join(t.TempDir(), "missing.jsonl")
	dbtest.SeedSession(t, database, "existing", "project", func(s *db.Session) {
		s.FilePath = &missingPath
	})
	type startupResult struct {
		stats agentsync.SyncStats
		err   error
	}
	reconciled := make(chan startupResult, 1)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		OnStartupReconciled: func(stats agentsync.SyncStats, err error) {
			reconciled <- startupResult{stats: stats, err: err}
		},
	})
	t.Cleanup(engine.Close)

	covered, stats := runInitialResync(t.Context(), engine, nil)

	assert.False(t, covered)
	assert.False(t, stats.Aborted, "incremental fallback is the successful owner")
	select {
	case got := <-reconciled:
		assert.True(t, got.stats.Aborted,
			"dispatch reports the first incomplete attempt without waiting for fallback")
		require.ErrorContains(t, got.err, "startup discovery incomplete")
	case <-time.After(time.Second):
		require.FailNow(t, "incomplete startup attempt was not reported")
	}
}

func TestStartupReconciliationHandlerKeepsDispatchClosedAfterCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	checkpointed := false
	opened := false
	handler := newStartupReconciliationHandler(
		ctx,
		func(context.Context) error { checkpointed = true; return nil },
		func() { opened = true },
	)

	handler(agentsync.SyncStats{}, nil)
	assert.False(t, checkpointed)
	assert.False(t, opened)
}

func TestStartupReconciliationHandlerCheckpointErrorStillOpensDispatch(t *testing.T) {
	t.Parallel()
	opened := false
	handler := newStartupReconciliationHandler(
		t.Context(),
		func(context.Context) error { return errors.New("checkpoint unavailable") },
		func() { opened = true },
	)

	handler(agentsync.SyncStats{}, nil)
	assert.True(t, opened,
		"committed reconciliation remains valid after a best-effort checkpoint error")
}

func TestStartupReconciliationHandlerPartialDiscoveryStillOpensDispatch(t *testing.T) {
	t.Parallel()
	checkpointed := false
	opened := false
	handler := newStartupReconciliationHandler(
		t.Context(),
		func(context.Context) error { checkpointed = true; return nil },
		func() { opened = true },
	)

	handler(agentsync.SyncStats{}, errors.New("one provider unavailable"))

	assert.False(t, checkpointed,
		"an incomplete startup pass must not checkpoint as authoritative")
	assert.True(t, opened,
		"a failed provider must not strand native watcher dispatch")
}

func TestStartupReconciliationHandlerLogsBusyCheckpointBeforeOpeningDispatch(
	t *testing.T,
) {
	logs := clitest.CaptureLogOutput(t)
	opened := false
	loggedBeforeOpen := false
	handler := newStartupReconciliationHandler(
		t.Context(),
		func(context.Context) error { return db.ErrWALCheckpointBusy },
		func() {
			loggedBeforeOpen = strings.Contains(
				logs.String(), db.ErrWALCheckpointBusy.Error(),
			)
			opened = true
		},
	)

	handler(agentsync.SyncStats{}, nil)

	assert.Contains(t, logs.String(), "post-sync wal checkpoint")
	assert.Contains(t, logs.String(), db.ErrWALCheckpointBusy.Error())
	assert.True(t, loggedBeforeOpen, "busy checkpoint must be logged before dispatch")
	assert.True(t, opened,
		"busy checkpoint is logged but committed reconciliation still opens dispatch")
}

func TestStartFileWatcherKeepsPollingWhenAnyPendingRootLacksCoverage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	roots := []watchRoot{
		{path: filepath.Join(root, "state", "sessions"), recursive: true, scopes: []watchScope{{agent: parser.AgentDevin, syncDir: root}}},
		{path: filepath.Join(root, "state", "archive"), recursive: true, scopes: []watchScope{{agent: parser.AgentDevin, syncDir: root}}},
	}

	got := accountRegisteredWatchRoots(
		[]string{root}, roots,
		[]filewatch.RecursiveWatchResult{{Watched: 1}, {Unwatched: 1, Err: errors.New("descriptor unavailable")}},
	)

	assert.Equal(t, []string{root}, got)
}

func TestStartFileWatcherKeepsPollingForIndependentReasonAfterPendingCoverage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	roots := []watchRoot{
		{
			path: filepath.Join(root, "state", "sessions"), recursive: true,
			scopes:             []watchScope{{agent: parser.AgentDevin, syncDir: root}},
			pendingPollingDirs: []string{root},
		},
		{
			path: root, exists: true,
			scopes:                []watchScope{{agent: parser.AgentDevin, syncDir: root}},
			persistentPollingDirs: []string{root},
		},
	}

	got := accountRegisteredWatchRoots(
		[]string{root}, roots,
		[]filewatch.RecursiveWatchResult{{
			Watched:                   1,
			MissingRootLifecycleOwned: true,
		}, {Watched: 1}},
	)

	assert.Equal(t, []string{root}, got,
		"covering a missing root must not erase an independent polling reason")
}

func TestWatchPollingObligationsMissingRootLifecycleCardinality(t *testing.T) {
	for _, rootCount := range []int{1, 128} {
		t.Run(fmt.Sprintf("roots=%d", rootCount), func(t *testing.T) {
			base := t.TempDir()
			roots := make([]watchRoot, 0, rootCount)
			owned := make([]filewatch.RecursiveWatchResult, 0, rootCount)
			portable := make([]filewatch.RecursiveWatchResult, 0, rootCount)
			unwatched := make([]string, 0, rootCount)
			for i := range rootCount {
				syncDir := filepath.Join(base, fmt.Sprintf("agent-%03d", i))
				roots = append(roots, watchRoot{
					path:               filepath.Join(syncDir, "sessions"),
					recursive:          true,
					scopes:             []watchScope{{agent: parser.AgentClaude, syncDir: syncDir}},
					pendingPollingDirs: []string{syncDir},
				})
				owned = append(owned, filewatch.RecursiveWatchResult{
					Watched:                   1,
					MissingRootLifecycleOwned: true,
				})
				portable = append(portable, filewatch.RecursiveWatchResult{})
				unwatched = append(unwatched, syncDir)
			}

			assert.Empty(t, watchPollingObligations(roots, owned, nil, nil),
				"native lifecycle work must remain independent of configured archive cardinality")
			assert.Len(t, watchPollingObligations(roots, portable, unwatched, nil), rootCount,
				"portable backends retain one obligation per uncovered missing root")
		})
	}
}

func TestOpenCodeFormatMissingRootsUseNativeLifecycleWithoutPolling(t *testing.T) {
	for _, rootCount := range []int{1, 128} {
		t.Run(fmt.Sprintf("roots=%d", rootCount), func(t *testing.T) {
			base := t.TempDir()
			dirs := make([]string, 0, rootCount)
			for i := range rootCount {
				dirs = append(dirs, filepath.Join(base, fmt.Sprintf("mimocode-%03d", i)))
			}
			cfg := config.Config{AgentDirs: map[parser.AgentType][]string{
				parser.AgentMiMoCode: dirs,
			}}

			roots, unwatched, _, persistentDirAgents := collectWatchRoots(cfg)
			require.Len(t, roots, rootCount)
			results := make([]filewatch.RecursiveWatchResult, len(roots))
			for i := range results {
				results[i] = filewatch.RecursiveWatchResult{
					Watched:                   1,
					MissingRootLifecycleOwned: true,
				}
			}
			unwatched = accountRegisteredWatchRoots(unwatched, roots, results)

			assert.Empty(t, watchPollingObligations(roots, results, unwatched, persistentDirAgents),
				"absent OpenCode-format providers must not add archive-scale polling")
		})
	}
}

func TestWatchPollingObligationsKeepPendingAndPersistentReasonsIndependent(t *testing.T) {
	t.Parallel()
	shared := filepath.Join(t.TempDir(), "shared")
	pendingPath := filepath.Join(shared, "pending")
	roots := []watchRoot{
		{
			path:               pendingPath,
			scopes:             []watchScope{{agent: parser.AgentDevin, syncDir: shared}},
			pendingPollingDirs: []string{shared},
		},
		{
			path: filepath.Join(shared, "existing"), exists: true,
			scopes:                []watchScope{{agent: parser.AgentDevin, syncDir: shared}},
			persistentPollingDirs: []string{shared},
		},
	}

	got := watchPollingObligations(
		roots,
		[]filewatch.RecursiveWatchResult{{Watched: 1}, {Watched: 1}},
		[]string{shared},
		map[string][]parser.AgentType{shared: {parser.AgentDevin}},
	)

	assert.Equal(t, []filewatch.PollingObligation{
		{
			Key:    pendingPath,
			Scopes: []filewatch.PollingScope{{Agent: "devin", Root: shared}},
			Probe:  pendingPath,
		},
		{
			Key:    "persistent:" + shared,
			Scopes: []filewatch.PollingScope{{Agent: "devin", Root: shared}},
			Probe:  shared,
		},
	}, got)
}

func TestWatchPollingObligationsCoverRegistrationFailureByLogicalRoot(t *testing.T) {
	t.Parallel()
	syncDir := t.TempDir()
	watchPath := filepath.Join(syncDir, "sessions")
	roots := []watchRoot{{
		path: watchPath, exists: true, recursive: true,
		scopes: []watchScope{{agent: parser.AgentClaude, syncDir: syncDir}},
	}}

	got := watchPollingObligations(
		roots,
		[]filewatch.RecursiveWatchResult{{Unwatched: 1, Err: errors.New("watch failed")}},
		[]string{syncDir},
		nil,
	)

	assert.Equal(t, []filewatch.PollingObligation{{
		Key:    "degraded:claude:" + watchPath,
		Scopes: []filewatch.PollingScope{{Agent: "claude", Root: syncDir}},
		Probe:  watchPath,
	}}, got)
}

// A persistent polling obligation probes the configured dir, which can still
// exist while a recursive symlink root's target holding every session is gone.
// The symlink obligation must gate the dir on the target itself so the poll
// coordinator defers the scope instead of reconciling the broken link as an
// empty discovery.
func TestSymlinkPollingObligationsGateDirsOnTargetAvailability(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	target := filepath.Join(t.TempDir(), "codex-target")
	require.NoError(t, os.MkdirAll(target, 0o755))
	symRoot := filepath.Join(parent, "sessions")
	clitest.RequireSymlinkOrSkip(t, target, symRoot)

	obligations := symlinkPollingObligations(map[string][]watchScope{
		symRoot: {{syncDir: parent}},
	})
	require.Equal(t, []filewatch.PollingObligation{{
		Key: "symlink:" + symRoot, Scopes: []filewatch.PollingScope{{Root: parent}}, Probe: symRoot,
	}}, obligations)

	combined := []pollingObligation{
		{Key: "persistent:" + parent, Scopes: []pollingScope{{Root: parent}}, Probe: parent},
		{
			Key:    obligations[0].Key,
			Scopes: []pollingScope{{Root: parent}},
			Probe:  obligations[0].Probe,
		},
	}
	assert.Equal(t, []string{parent}, availableUnwatchedPollRootsFlat(combined),
		"a working symlink target keeps the dir pollable")

	require.NoError(t, os.RemoveAll(target))
	assert.Empty(t, availableUnwatchedPollRootsFlat(combined),
		"a broken symlink target must defer the dir even though the dir itself exists")
}

// TestWatcherUnavailableFallbackDefersBrokenSymlinkScope guards the
// watcher-construction failure path: the coverage-degraded fallback poll
// covers every configured dir, and a configured dir can still exist while
// the recursive symlink root holding every session is broken. The failure
// path must register the symlink target gates too, or the fallback poll
// reconciles the dir as an authoritative empty discovery and tombstones
// every baselined session beneath the symlink.
func TestWatcherUnavailableFallbackDefersBrokenSymlinkScope(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	target := filepath.Join(t.TempDir(), "sessions-target")
	require.NoError(t, os.MkdirAll(target, 0o755))
	symRoot := filepath.Join(parent, "sessions")
	clitest.RequireSymlinkOrSkip(t, target, symRoot)
	other := requireExistingPollRoot(t, t.TempDir(), "other")

	syncer := &recordingUnwatchedPollSyncer{wake: make(chan struct{}, 3)}
	coordinator := newUnwatchedPollCoordinatorWithTicks(
		t.Context(), syncer, make(chan time.Time), func() {},
		func(run func()) { run() }, nil, time.Now,
		func(d time.Duration) <-chan time.Time {
			ch := make(chan time.Time, 1)
			ch <- time.Time{}
			return ch
		},
	)
	t.Cleanup(coordinator.Stop)
	options := filewatch.WatcherOptions{
		OnCoverageDegraded: func(roots []string) error {
			scopes := make([]pollingScope, 0, len(roots))
			for _, r := range roots {
				scopes = append(scopes, pollingScope{Root: r})
			}
			return coordinator.AddObligation(pollingObligation{
				Key: "watcher-fallback", Scopes: scopes,
			})
		},
		OnPollingRequired: func(obligation filewatch.PollingObligation) error {
			return coordinator.AddObligation(syncObligationToPoller(obligation))
		},
	}

	require.NoError(t, registerWatcherUnavailableObligations(
		options,
		nil,
		[]string{parent, other},
		map[string][]watchScope{symRoot: {{syncDir: parent}}},
		nil,
	))

	bothDirs := []string{parent, other}
	slices.Sort(bothDirs)
	coordinator.requestPoll()
	requirePollWithin(t, syncer.wake, time.Second)
	assert.Equal(t, [][]string{bothDirs}, syncer.snapshot(),
		"a working symlink target keeps the configured dir pollable")

	require.NoError(t, os.RemoveAll(target))
	coordinator.requestPoll()
	requirePollWithin(t, syncer.wake, time.Second)
	assert.Equal(t, [][]string{bothDirs, {other}}, syncer.snapshot(),
		"a broken symlink target must defer the configured dir from the fallback poll")

	require.NoError(t, os.MkdirAll(target, 0o755))
	coordinator.requestPoll()
	requirePollWithin(t, syncer.wake, time.Second)
	assert.Equal(t, [][]string{bothDirs, {other}, bothDirs}, syncer.snapshot(),
		"the deferred dir must resume once the symlink target returns")
}

// TestWatcherUnavailableFallbackDefersMissingNestedRootScope guards the same
// watcher-construction failure path for physical nested watch roots: a
// configured dir can exist while the nested root holding every session (for
// example Gemini's <dir>/tmp) is missing. The failure path must register the
// root-keyed probe obligations from watchPollingObligations too, or the
// fallback poll reconciles the dir as an authoritative empty discovery and
// tombstones every baselined session beneath the missing root.
func TestWatcherUnavailableFallbackDefersMissingNestedRootScope(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	nestedRoot := filepath.Join(parent, "tmp")
	other := requireExistingPollRoot(t, t.TempDir(), "other")

	syncer := &recordingUnwatchedPollSyncer{wake: make(chan struct{}, 4)}
	// passDone fires once per complete poll pass regardless of how many
	// per-agent ReconcileProviderRoots calls the pass makes. Waiting on
	// syncer.wake races when two agent groups fire: the empty-agent group
	// runs first, syncer.wake fires, and the test resumes before Gemini
	// records parent — intermittently failing the assertion.
	passDone := make(chan struct{}, 4)
	coordinator := newUnwatchedPollCoordinatorWithTicks(
		t.Context(), syncer, make(chan time.Time), func() {},
		func(run func()) {
			run()
			select {
			case passDone <- struct{}{}:
			default:
			}
		}, nil, time.Now,
		func(d time.Duration) <-chan time.Time {
			ch := make(chan time.Time, 1)
			ch <- time.Time{}
			return ch
		},
	)
	t.Cleanup(coordinator.Stop)
	options := filewatch.WatcherOptions{
		OnCoverageDegraded: func(roots []string) error {
			scopes := make([]pollingScope, 0, len(roots))
			for _, r := range roots {
				scopes = append(scopes, pollingScope{Root: r})
			}
			return coordinator.AddObligation(pollingObligation{
				Key: "watcher-fallback", Scopes: scopes,
			})
		},
		OnPollingRequired: func(obligation filewatch.PollingObligation) error {
			return coordinator.AddObligation(syncObligationToPoller(obligation))
		},
	}
	roots := []watchRoot{{
		path:               nestedRoot,
		recursive:          true,
		scopes:             []watchScope{{agent: parser.AgentGemini, syncDir: parent}},
		pendingPollingDirs: []string{parent},
	}}

	require.NoError(t, registerWatcherUnavailableObligations(
		options, roots, []string{parent, other}, nil, nil,
	))

	coordinator.requestPoll()
	requirePollWithin(t, passDone, time.Second)
	assert.Equal(t, [][]string{{other}}, syncer.snapshot(),
		"a missing nested watch root must defer the configured dir from the fallback poll")

	require.NoError(t, os.MkdirAll(nestedRoot, 0o755))
	snap1 := syncer.snapshot()
	coordinator.requestPoll()
	requirePollWithin(t, passDone, time.Second)
	// Per-agent polling: parent (gemini) and other ("") arrive as separate calls.
	// Collect everything new since poll 1.
	snap2 := syncer.snapshot()
	polled2 := make(map[string]bool)
	for _, call := range snap2[len(snap1):] {
		for _, d := range call {
			polled2[d] = true
		}
	}
	assert.True(t, polled2[parent],
		"the deferred dir must rejoin the poll once the nested root is restored")
	assert.True(t, polled2[other],
		"other must continue to be polled")
}

// TestWatcherUnavailableFallbackDefersNestedRootLostAfterRegistration guards
// the watcher-construction failure path for a nested physical root that still
// exists when the obligations are installed. Only roots already missing at
// collection time populate pendingPollingDirs, so without a probe obligation
// for every physical watch root a nested root that disappears after
// registration leaves its configured dir pollable, and the fallback poll would
// reconcile it as an authoritative empty discovery and tombstone every
// baselined session beneath it.
func TestWatcherUnavailableFallbackDefersNestedRootLostAfterRegistration(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	nestedRoot := filepath.Join(parent, "tmp")
	require.NoError(t, os.MkdirAll(nestedRoot, 0o755))
	other := requireExistingPollRoot(t, t.TempDir(), "other")

	syncer := &recordingUnwatchedPollSyncer{wake: make(chan struct{}, 3)}
	// passDone fires once per poll pass (after run() returns), regardless of how
	// many per-agent ReconcileProviderRoots calls the pass makes. This avoids a
	// timing hazard where syncer.wake (fired per-call) leaves a leftover signal
	// that causes requirePollWithin to return early for the next pass.
	passDone := make(chan struct{}, 3)
	coordinator := newUnwatchedPollCoordinatorWithTicks(
		t.Context(), syncer, make(chan time.Time), func() {},
		func(run func()) {
			run()
			select {
			case passDone <- struct{}{}:
			default:
			}
		}, nil, time.Now,
		func(d time.Duration) <-chan time.Time {
			ch := make(chan time.Time, 1)
			ch <- time.Time{}
			return ch
		},
	)
	t.Cleanup(coordinator.Stop)
	options := filewatch.WatcherOptions{
		OnCoverageDegraded: func(roots []string) error {
			scopes := make([]pollingScope, 0, len(roots))
			for _, r := range roots {
				scopes = append(scopes, pollingScope{Root: r})
			}
			return coordinator.AddObligation(pollingObligation{
				Key: "watcher-fallback", Scopes: scopes,
			})
		},
		OnPollingRequired: func(obligation filewatch.PollingObligation) error {
			return coordinator.AddObligation(syncObligationToPoller(obligation))
		},
	}
	roots := []watchRoot{{
		path:      nestedRoot,
		recursive: true,
		exists:    true,
		scopes:    []watchScope{{agent: parser.AgentGemini, syncDir: parent}},
	}}

	require.NoError(t, registerWatcherUnavailableObligations(
		options, roots, []string{parent, other}, nil, nil,
	))

	// Per-agent polling: parent (gemini) and other ("") arrive as separate calls.
	// Collect unique dirs across all calls within a pass to check coverage.
	collectPolled := func(calls [][]string) map[string]bool {
		m := make(map[string]bool)
		for _, c := range calls {
			for _, d := range c {
				m[d] = true
			}
		}
		return m
	}

	coordinator.requestPoll()
	requirePollWithin(t, passDone, time.Second)
	snap1 := syncer.snapshot()
	polled1 := collectPolled(snap1)
	assert.True(t, polled1[parent] && polled1[other],
		"a present nested watch root keeps the configured dir pollable")

	require.NoError(t, os.RemoveAll(nestedRoot))
	coordinator.requestPoll()
	requirePollWithin(t, passDone, time.Second)
	snap2 := syncer.snapshot()
	delta2 := snap2[len(snap1):]
	polled2 := collectPolled(delta2)
	for _, call := range delta2 {
		assert.NotContains(t, call, parent,
			"a nested root lost after registration must defer the configured dir")
	}
	// De-vacuumize: if a regression causes zero second-pass calls the loop above
	// passes vacuously. Assert other is present to catch over-suppression.
	assert.True(t, polled2[other],
		"the unaffected other dir must still be polled when the nested root is missing")

	require.NoError(t, os.MkdirAll(nestedRoot, 0o755))
	coordinator.requestPoll()
	requirePollWithin(t, passDone, time.Second)
	snap3 := syncer.snapshot()
	polled3 := collectPolled(snap3[len(snap2):])
	assert.True(t, polled3[parent] && polled3[other],
		"the deferred dir must rejoin the poll once the nested root is restored")
}

// TestRegisterWatcherUnavailableCoversDegradedWithoutPollingRequired
// when OnCoverageDegraded is set but OnPollingRequired is nil (as archive-watch
// callers do), registerWatcherUnavailableObligations must still call
// OnCoverageDegraded with all unwatched dirs.
//
// Pre-fix, the probeGated exclusion is applied unconditionally. Because
// every obligation returned by watchPollingObligations has a probe (the
// physical watch root path), probeGated ends up containing every scope root,
// and fallbackDirs is always empty → OnCoverageDegraded is silently never
// called and archive coverage is silently dropped.
//
// The fix: skip the probeGated exclusion when OnPollingRequired is nil, because
// without a named obligation owner the probe-gated obligations are NOT
// installed; the coverage-degraded fallback must cover all dirs.
func TestRegisterWatcherUnavailableCoversDegradedWithoutPollingRequired(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	// nestedRoot does not exist; it becomes the probe for parent's obligation.
	nestedRoot := filepath.Join(parent, "tmp")
	other := requireExistingPollRoot(t, t.TempDir(), "other")

	var degradedRoots []string
	options := filewatch.WatcherOptions{
		// OnPollingRequired is intentionally nil — archive-watch callers omit it.
		OnCoverageDegraded: func(roots []string) error {
			degradedRoots = append(degradedRoots, roots...)
			return nil
		},
	}
	roots := []watchRoot{{
		path:               nestedRoot,
		recursive:          true,
		scopes:             []watchScope{{agent: parser.AgentGemini, syncDir: parent}},
		pendingPollingDirs: []string{parent},
	}}

	require.NoError(t, registerWatcherUnavailableObligations(
		options, roots, []string{parent, other}, nil, nil,
	))

	// Pre-fix, probeGated excludes parent (its scope has a probe=nestedRoot
	// obligation) and other (its scope has a probe=other persistent obligation),
	// so fallbackDirs is empty and OnCoverageDegraded is never called.
	// Post-fix, the probeGated exclusion is skipped when OnPollingRequired
	// is nil, and OnCoverageDegraded receives all dirs.
	assert.Contains(t, degradedRoots, parent,
		"OnCoverageDegraded must cover parent even though it has a probe obligation, "+
			"when OnPollingRequired is nil")
	assert.Contains(t, degradedRoots, other,
		"OnCoverageDegraded must also cover other")
}

// TestWatcherUnavailableObligationsGateBeforeFallback snapshots the pollable
// roots after every synchronous registration step. The poll coordinator's
// ticker is already live when registerWatcherUnavailableObligations runs, so
// a tick landing between two registrations polls whatever is installed at
// that instant; the ungated watcher-fallback obligation must therefore land
// only after every probe gate, or the intermediate poll reconciles a scope
// whose missing nested root has no gate yet and tombstones its sessions.
func TestWatcherUnavailableObligationsGateBeforeFallback(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	nestedRoot := filepath.Join(parent, "tmp")
	other := requireExistingPollRoot(t, t.TempDir(), "other")

	var coordinator *sharedUnwatchedPollCoordinator
	var stepAvailable [][]string
	coordinator = newUnwatchedPollCoordinatorWithTicks(
		t.Context(),
		&recordingUnwatchedPollSyncer{wake: make(chan struct{}, 8)},
		make(chan time.Time), func() {}, func(run func()) { run() },
		func([]string) {
			stepAvailable = append(stepAvailable,
				availableUnwatchedPollRootsFlat(coordinator.currentPollObligations()))
		}, time.Now, time.After,
	)
	t.Cleanup(coordinator.Stop)
	options := filewatch.WatcherOptions{
		OnCoverageDegraded: func(roots []string) error {
			scopes := make([]pollingScope, 0, len(roots))
			for _, r := range roots {
				scopes = append(scopes, pollingScope{Root: r})
			}
			return coordinator.AddObligation(pollingObligation{
				Key: "watcher-fallback", Scopes: scopes,
			})
		},
		OnPollingRequired: func(obligation filewatch.PollingObligation) error {
			return coordinator.AddObligation(syncObligationToPoller(obligation))
		},
	}
	roots := []watchRoot{{
		path:               nestedRoot,
		recursive:          true,
		scopes:             []watchScope{{agent: parser.AgentGemini, syncDir: parent}},
		pendingPollingDirs: []string{parent},
	}}

	require.NoError(t, registerWatcherUnavailableObligations(
		options, roots, []string{parent, other}, nil, nil,
	))

	require.NotEmpty(t, stepAvailable)
	for step, available := range stepAvailable {
		assert.NotContains(t, available, parent,
			"registration step %d exposed a scope whose nested root is missing",
			step)
	}
	assert.Contains(t, stepAvailable[len(stepAvailable)-1], other,
		"the completed registration keeps unaffected dirs pollable")
}

func findCollectedWatchRoot(roots []watchRoot, path string) (watchRoot, bool) {
	path = filepath.Clean(path)
	for _, root := range roots {
		if filepath.Clean(root.path) == path {
			return root, true
		}
	}
	return watchRoot{}, false
}

func TestResyncCoversSignals(t *testing.T) {
	tests := []struct {
		name     string
		stats    agentsync.SyncStats
		fellBack bool
		want     bool
	}{
		{
			name:  "clean resync no orphans covers signals",
			stats: agentsync.SyncStats{Synced: 5},
			want:  true,
		},
		{
			name: "fell back to incremental sync needs backfill",
			stats: agentsync.SyncStats{
				Synced: 2, Aborted: true,
			},
			fellBack: true,
			want:     false,
		},
		{
			name: "orphans copied need backfill",
			stats: agentsync.SyncStats{
				Synced: 5, OrphanedCopied: 3,
			},
			want: false,
		},
		{
			name: "orphans copied even with fallback false",
			stats: agentsync.SyncStats{
				Synced: 0, OrphanedCopied: 1,
			},
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resyncCoversSignals(tc.stats, tc.fellBack)
			assert.Equal(t, tc.want, got)
		})
	}
}

type fakeSignalsBackfillMarker struct {
	calls int
	err   error
}

func (f *fakeSignalsBackfillMarker) MarkSignalsBackfillDone(ctx context.Context) error {
	f.calls++
	return f.err
}

func TestFinishInitialResyncMarksCoveredSignals(t *testing.T) {
	t.Parallel()
	marker := &fakeSignalsBackfillMarker{}

	finishInitialResync(t.Context(), marker, true)

	assert.Equal(t, 1, marker.calls)
}

func TestFinishInitialResyncSkipsMarkerWhenSignalsNeedBackfill(t *testing.T) {
	t.Parallel()
	marker := &fakeSignalsBackfillMarker{}

	finishInitialResync(t.Context(), marker, false)

	assert.Equal(t, 0, marker.calls)
}

func TestFormatAnomalySummary(t *testing.T) {
	tests := []struct {
		name        string
		anomalies   sessionwrite.AnomalyStats
		wantEmpty   bool
		wantContain []string
		wantOmit    []string
	}{
		{
			name:      "clean run omits the section",
			anomalies: sessionwrite.AnomalyStats{},
			wantEmpty: true,
		},
		{
			name: "malformed lines only",
			anomalies: sessionwrite.AnomalyStats{
				MalformedLinesByAgent: map[string]int{
					"claude": 3, "codex": 1,
				},
				MalformedLinesTotal: 4,
			},
			wantContain: []string{
				"Parser anomalies (this run):",
				"malformed lines: 4 total",
				"claude: 3",
				"codex: 1",
			},
			wantOmit: []string{"sanitized fields"},
		},
		{
			name: "sanitize fixes only, zero categories omitted",
			anomalies: sessionwrite.AnomalyStats{
				Sanitize: sessionwrite.SanitizeStats{
					ControlCharsStripped: 2,
					ModelClamped:         1,
				},
			},
			wantContain: []string{
				"sanitized fields: 3 total",
				"control chars stripped: 2",
				"model clamped: 1",
			},
			wantOmit: []string{
				"malformed lines",
				"tokens clamped",
				"role coerced",
				"timestamps blanked",
			},
		},
		{
			name: "both sections present",
			anomalies: sessionwrite.AnomalyStats{
				MalformedLinesByAgent: map[string]int{"gemini": 7},
				MalformedLinesTotal:   7,
				Sanitize: sessionwrite.SanitizeStats{
					TokensClamped:     4,
					TimestampsBlanked: 1,
				},
			},
			wantContain: []string{
				"malformed lines: 7 total",
				"gemini: 7",
				"sanitized fields: 5 total",
				"tokens clamped: 4",
				"timestamps blanked: 1",
			},
		},
		{
			name: "unknown schema sessions only",
			anomalies: sessionwrite.AnomalyStats{
				UnknownSchemaSessionsByAgent: map[string]int{
					"antigravity": 2, "antigravity-cli": 1,
				},
				UnknownSchemaSessionsTotal: 3,
			},
			wantContain: []string{
				"Parser anomalies (this run):",
				"unrecognized schema sessions: 3 total",
				"antigravity: 2",
				"antigravity-cli: 1",
			},
			wantOmit: []string{"malformed lines", "sanitized fields"},
		},
		{
			name: "gen_metadata without usage only",
			anomalies: sessionwrite.AnomalyStats{
				GenMetadataWithoutUsageByAgent: map[string]int{
					"antigravity": 1, "antigravity-cli": 2,
				},
				GenMetadataWithoutUsageTotal: 3,
			},
			wantContain: []string{
				"Parser anomalies (this run):",
				"gen_metadata without usage: 3 total",
				"antigravity: 1",
				"antigravity-cli: 2",
			},
			wantOmit: []string{
				"malformed lines",
				"unrecognized schema sessions",
				"sanitized fields",
			},
		},
		{
			name: "all sections present",
			anomalies: sessionwrite.AnomalyStats{
				MalformedLinesByAgent:          map[string]int{"gemini": 7},
				MalformedLinesTotal:            7,
				UnknownSchemaSessionsByAgent:   map[string]int{"antigravity": 2},
				UnknownSchemaSessionsTotal:     2,
				GenMetadataWithoutUsageByAgent: map[string]int{"antigravity-cli": 3},
				GenMetadataWithoutUsageTotal:   3,
				Sanitize: sessionwrite.SanitizeStats{
					TokensClamped:     4,
					TimestampsBlanked: 1,
				},
			},
			wantContain: []string{
				"malformed lines: 7 total",
				"gemini: 7",
				"unrecognized schema sessions: 2 total",
				"antigravity: 2",
				"gen_metadata without usage: 3 total",
				"antigravity-cli: 3",
				"sanitized fields: 5 total",
				"tokens clamped: 4",
				"timestamps blanked: 1",
			},
		},
		{
			name: "unsupported Trae layout only",
			anomalies: sessionwrite.AnomalyStats{
				UnsupportedSourceLayoutsByAgent: map[string]int{"trae": 2},
				UnsupportedSourceLayoutsTotal:   2,
			},
			wantContain: []string{
				"Parser anomalies (this run):",
				"unsupported source layouts: 2 total",
				"trae: 2",
			},
			wantOmit: []string{"malformed lines", "sanitized fields"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := syncutil.FormatAnomalySummary(tc.anomalies)
			if tc.wantEmpty {
				assert.Empty(t, got)
				return
			}
			for _, want := range tc.wantContain {
				assert.Contains(t, got, want)
			}
			for _, omit := range tc.wantOmit {
				assert.NotContains(t, got, omit)
			}
		})
	}
}

func TestPrintSyncSummaryAnomalySection(t *testing.T) {
	t.Run("clean run omits anomaly section", func(t *testing.T) {
		out := clitest.CaptureStdout(t, func() {
			syncutil.PrintSummary(agentsync.SyncStats{Synced: 3}, time.Now())
		})
		assert.Contains(t, out, "Sync complete: 3 sessions synced")
		assert.NotContains(t, out, "Parser anomalies")
	})

	t.Run("non-zero anomalies print the section", func(t *testing.T) {
		stats := agentsync.SyncStats{
			Synced: 2,
			Anomalies: sessionwrite.AnomalyStats{
				MalformedLinesByAgent: map[string]int{"claude": 5},
				MalformedLinesTotal:   5,
				Sanitize: sessionwrite.SanitizeStats{
					ControlCharsStripped: 2,
				},
			},
		}
		out := clitest.CaptureStdout(t, func() {
			syncutil.PrintSummary(stats, time.Now())
		})
		assert.Contains(t, out, "Parser anomalies (this run):")
		assert.Contains(t, out, "malformed lines: 5 total")
		assert.Contains(t, out, "claude: 5")
		assert.Contains(t, out, "control chars stripped: 2")
		// Anomaly section follows the one-line summary.
		idx := strings.Index(out, "Sync complete")
		anomalyIdx := strings.Index(out, "Parser anomalies")
		assert.Less(t, idx, anomalyIdx)
	})
}

func TestOpenReadOnlyDBRejectsStaleArchive(t *testing.T) {
	_, path := staleExportArchive(t)
	recovery, err := db.OpenReadOnly(t.Context(), path)
	require.NoError(t, err)
	assert.True(t, recovery.NeedsResync())
	require.NoError(t, recovery.Close())

	for _, tc := range []struct {
		name                           string
		allowScoped, promoted, wantErr bool
		version                        int
	}{
		{"strict promoted", false, true, true, 0},
		{"scoped unpromoted version 188", true, false, true, clitest.ScopedUpgradeFixtureVersion},
		{"scoped unpromoted version 204", true, false, true, 204},
		{"scoped unpromoted version 208", true, false, true, 208},
		{"scoped promoted", true, true, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.db")
			writer := dbtest.OpenTestDBAt(t, path)
			require.NoError(t, writer.Close())
			if tc.promoted {
				clitest.PromoteScopedUpgrade(t, path)
			} else {
				raw, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				_, err = raw.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", tc.version))
				require.NoError(t, err)
				require.NoError(t, raw.Close())
			}
			var reader *db.DB
			var err error
			if tc.allowScoped {
				reader, err = daemonctl.OpenReadOnlyDBAllowScoped(t.Context(), config.Config{DBPath: path})
			} else {
				reader, err = daemonctl.OpenReadOnlyDB(t.Context(), config.Config{DBPath: path})
			}
			if tc.wantErr {
				require.Error(t, err)
				assert.Nil(t, reader)
				assert.Contains(t, err.Error(), "agentsview daemon restart")
			} else {
				require.NoError(t, err)
				require.NoError(t, reader.Close())
			}
		})
	}
}

func TestOpenReadOnlyDBUpgradeAdvice(t *testing.T) {
	for _, schema := range []bool{false, true} {
		for _, state := range []string{"no daemon", "external startup", "own startup"} {
			t.Run(fmt.Sprintf("schema=%t/%s", schema, state), func(t *testing.T) {
				dataDir, path := staleExportArchive(t)
				if schema {
					raw, err := sql.Open("sqlite3", path)
					require.NoError(t, err)
					_, err = raw.ExecContext(t.Context(), "DROP INDEX idx_messages_usage_timestamp")
					require.NoError(t, err)
					require.NoError(t, raw.Close())
				}
				switch state {
				case "external startup":
					runtimetest.HoldExternalDaemonStartLock(t, dataDir)
				case "own startup":
					runtimestate.MarkDaemonStarting(t.Context(), dataDir)
					t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dataDir) })
				}
				reader, err := daemonctl.OpenReadOnlyDB(t.Context(), config.Config{DataDir: dataDir, DBPath: path})
				if reader != nil {
					t.Cleanup(func() { reader.Close() })
				}
				require.Error(t, err)
				assert.Nil(t, reader)
				if schema {
					assert.True(t, db.IsSchemaUpgradeRequired(err))
				}
				if state == "external startup" {
					assert.Contains(t, err.Error(), "AgentsView is starting and upgrading this archive")
					assert.NotContains(t, err.Error(), "daemon restart")
				} else {
					assert.Contains(t, err.Error(), "agentsview daemon restart")
					assert.NotContains(t, err.Error(), "AgentsView is starting")
				}
			})
		}
	}
}

// staleExportArchive seeds an archive in the test data dir whose data version
// is older than this binary, so read-only opens refuse it as needing resync.
func staleExportArchive(t *testing.T) (dataDir, path string) {
	t.Helper()
	dataDir = clitest.DataDir(t)
	path = filepath.Join(dataDir, "sessions.db")
	require.NoError(t, clitest.SeedExportSessionsArchiveAt(t, path).Close())
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), "PRAGMA user_version = 129")
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	return dataDir, path
}

var staleArchiveExportCommands = [][]string{
	{"export", "day", "2026-06-01"},
	{"export", "conversations", "changes"},
}

func busyExportDaemon(t *testing.T) clitest.DaemonEndpoint {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(ts.Close)
	return clitest.ServerEndpoint(t, ts)
}

func TestConversationExportStaleArchiveAdvice(t *testing.T) {
	const retry = "Try again once the archive rebuild finishes. If no rebuild is running, run `agentsview source sync`"
	for _, tc := range []struct {
		name   string
		daemon func(*testing.T) clitest.DaemonEndpoint
		opts   []clitest.RuntimeRecordOption
		want   string
	}{
		{name: "no daemon", want: "daemon restart"},
		{name: "busy daemon", daemon: busyExportDaemon, want: retry},
		{name: "read-only daemon", daemon: runtimetest.NewPingDaemon, opts: []clitest.RuntimeRecordOption{runtimetest.WithRuntimeReadOnly(true)}, want: "daemon restart"},
		{name: "older daemon", daemon: runtimetest.NewPingDaemon, opts: []clitest.RuntimeRecordOption{runtimetest.WithRuntimeAPIVersion(14)}, want: "daemon restart"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir, _ := staleExportArchive(t)
			if tc.daemon != nil {
				clitest.StartExternalLockHolderForHardKill(t, runtimestate.DaemonOwnerLockPath(dataDir))
				runtimetest.WriteRuntimeRecordFixture(t, dataDir, runtimetest.RuntimeRecordForEndpoint(tc.daemon(t), tc.opts...))
			} else if runtime.GOOS != "windows" {
				require.NoError(t, os.Chmod(dataDir, 0o750))
			}
			stdout, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
			require.ErrorContains(t, err, tc.want)
			assert.Empty(t, stdout)
			if tc.daemon == nil && runtime.GOOS != "windows" {
				info, err := os.Stat(dataDir)
				require.NoError(t, err)
				assert.Equal(t, os.FileMode(0o750), info.Mode().Perm())
			}
		})
	}
}

func TestExportDuringDaemonStartingSaysToWait(t *testing.T) {
	dataDir, _ := staleExportArchive(t)
	runtimetest.HoldExternalDaemonStartLock(t, dataDir)
	for _, args := range staleArchiveExportCommands {
		stdout, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), args...)
		require.Error(t, err, args)
		assert.Empty(t, stdout, args)
		assert.Contains(t, err.Error(), "archive data needs resync", args)
		assert.Contains(t, err.Error(), "AgentsView is starting and upgrading this archive. Try again once it's running.", args)
		assert.NotContains(t, err.Error(), "daemon restart", args)
	}
}

type watchSyncRecorder struct {
	pathCalls      [][]string
	pathErr        error
	lookupResults  map[string]bool
	lookupCalls    [][2]string
	reconcileCalls []watchReconcileCall
	reconcileRoots map[string][]string
	reconcileErr   error
	callOrder      []string
	ctxValue       any
}

type watchReconcileCall struct {
	roots      []string
	full       bool
	lostEvents bool
}

type watchRetryBatchError interface {
	error
	WatchRetryBatch() filewatch.WatchBatch
}

type scopedReconciliationError struct {
	roots []string
}

func (e scopedReconciliationError) Error() string { return "partial reconciliation" }

func (e scopedReconciliationError) ReconciliationRetryRoots() []string {
	return append([]string(nil), e.roots...)
}

// staticFullRoots stubs syncWatchBatch's probed recovery scope with a fixed
// available root list; no arguments means no scope is physically available.
func staticFullRoots(roots ...string) func() watchRecoveryScope {
	return func() watchRecoveryScope {
		return watchRecoveryScope{available: roots}
	}
}

func requireWatchRetryBatch(t *testing.T, err error) filewatch.WatchBatch {
	t.Helper()
	var retryErr watchRetryBatchError
	require.ErrorAs(t, err, &retryErr)
	return retryErr.WatchRetryBatch()
}

func (r *watchSyncRecorder) SyncPathsContext(ctx context.Context, paths []string) error {
	r.pathCalls = append(r.pathCalls, append([]string(nil), paths...))
	r.callOrder = append(r.callOrder, "paths")
	r.ctxValue = ctx.Value(watchSyncContextKey{})
	return r.pathErr
}

func (r *watchSyncRecorder) HasActiveSessionSourceBelow(ctx context.Context, agent, path string) (bool, error) {
	r.lookupCalls = append(r.lookupCalls, [2]string{agent, path})
	return r.lookupResults[agent+"\x00"+path], nil
}

func (r *watchSyncRecorder) ReconciliationRootsForAgent(agent string) []string {
	return append([]string(nil), r.reconcileRoots[agent]...)
}

func (r *watchSyncRecorder) ReconcileWatchRoots(
	ctx context.Context, roots []string, full bool,
) error {
	r.reconcileCalls = append(r.reconcileCalls, watchReconcileCall{
		roots: append([]string(nil), roots...),
		full:  full,
	})
	r.callOrder = append(r.callOrder, "reconcile")
	r.ctxValue = ctx.Value(watchSyncContextKey{})
	return r.reconcileErr
}

func (r *watchSyncRecorder) ReconcileWatchRootsAfterLostEvents(
	ctx context.Context, roots []string, full bool,
) error {
	r.reconcileCalls = append(r.reconcileCalls, watchReconcileCall{
		roots:      append([]string(nil), roots...),
		full:       full,
		lostEvents: true,
	})
	r.callOrder = append(r.callOrder, "reconcile")
	r.ctxValue = ctx.Value(watchSyncContextKey{})
	return r.reconcileErr
}

type watchSyncContextKey struct{}

func TestSyncWatchBatch(t *testing.T) {
	ctx := context.WithValue(t.Context(), watchSyncContextKey{}, "serve")
	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, "session.jsonl")
	require.NoError(t, os.WriteFile(filePath, []byte("session"), 0o600))
	dirPath := filepath.Join(tempDir, "renamed-dir")
	require.NoError(t, os.Mkdir(dirPath, 0o700))
	missingPath := filepath.Join(tempDir, "missing")
	root := filepath.Join(tempDir, "root")
	probedRoot := filepath.Join(tempDir, "probed-root")
	agent := string(parser.AgentCodex)

	t.Run("file rename uses changed path", func(t *testing.T) {
		recorder := &watchSyncRecorder{}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: filePath, Root: root, Agent: agent, ItemType: filewatch.ItemIsFile,
		}}}, staticFullRoots(probedRoot))

		require.NoError(t, err)
		assert.Equal(t, [][]string{{filePath}}, recorder.pathCalls)
		assert.Empty(t, recorder.lookupCalls)
		assert.Empty(t, recorder.reconcileCalls)
		assert.Equal(t, "serve", recorder.ctxValue)
	})

	t.Run("directory rename reconciles only owning provider roots", func(t *testing.T) {
		otherRoot := filepath.Join(tempDir, "other-root")
		recorder := &watchSyncRecorder{reconcileRoots: map[string][]string{
			agent: {root, otherRoot},
		}}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: dirPath, Root: root, Agent: agent, ItemType: filewatch.ItemIsDir,
		}}}, staticFullRoots(probedRoot, root, otherRoot))

		require.NoError(t, err)
		assert.Empty(t, recorder.pathCalls)
		assert.Empty(t, recorder.lookupCalls)
		assert.Equal(t, []watchReconcileCall{{roots: []string{root, otherRoot}}}, recorder.reconcileCalls)
	})

	t.Run("directory rename defers unavailable provider roots", func(t *testing.T) {
		otherRoot := filepath.Join(tempDir, "other-root")
		recorder := &watchSyncRecorder{reconcileRoots: map[string][]string{
			agent: {root, otherRoot},
		}}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: dirPath, Root: root, Agent: agent, ItemType: filewatch.ItemIsDir,
		}}}, staticFullRoots(probedRoot, root))

		require.NoError(t, err)
		assert.Empty(t, recorder.pathCalls)
		assert.Equal(t, []watchReconcileCall{{roots: []string{root}}}, recorder.reconcileCalls,
			"an unavailable sibling root must be deferred, not reconciled as empty")
	})

	t.Run("directory rename with no available provider root defers entirely", func(t *testing.T) {
		recorder := &watchSyncRecorder{reconcileRoots: map[string][]string{
			agent: {root},
		}}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: dirPath, Root: root, Agent: agent, ItemType: filewatch.ItemIsDir,
		}}}, staticFullRoots(probedRoot))

		require.NoError(t, err)
		assert.Empty(t, recorder.pathCalls)
		assert.Empty(t, recorder.reconcileCalls,
			"a fully unavailable provider scope defers to its polling probes instead of escalating")
	})

	t.Run("directory rename defers a root overlapping a deferred scope", func(t *testing.T) {
		nested := filepath.Join(root, "mounted")
		recorder := &watchSyncRecorder{reconcileRoots: map[string][]string{
			agent: {root},
		}}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: dirPath, Root: root, Agent: agent, ItemType: filewatch.ItemIsDir,
		}}}, func() watchRecoveryScope {
			return watchRecoveryScope{
				available: []string{filepath.Join(root, "sub")},
				deferred:  map[string]struct{}{nested: {}},
			}
		})

		require.NoError(t, err)
		assert.Empty(t, recorder.reconcileCalls,
			"a root whose expansion overlaps a deferred scope must be deferred with it")
	})

	t.Run("directory rename includes every shared-root owner", func(t *testing.T) {
		claude := string(parser.AgentClaude)
		claudeRoot := filepath.Join(tempDir, "claude-root")
		recorder := &watchSyncRecorder{reconcileRoots: map[string][]string{
			agent:  {root},
			claude: {claudeRoot},
		}}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{
			{Path: dirPath, Root: root, Agent: agent, ItemType: filewatch.ItemIsDir},
			{Path: dirPath, Root: root, Agent: claude, ItemType: filewatch.ItemIsDir},
		}}, staticFullRoots(probedRoot, root, claudeRoot))

		require.NoError(t, err)
		assert.Equal(t, []watchReconcileCall{{roots: []string{root, claudeRoot}}}, recorder.reconcileCalls)
	})

	t.Run("unknown rename stats file", func(t *testing.T) {
		recorder := &watchSyncRecorder{}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: filePath, Root: root, Agent: agent, ItemType: filewatch.ItemIsUnknown,
		}}}, staticFullRoots(probedRoot))

		require.NoError(t, err)
		assert.Equal(t, [][]string{{filePath}}, recorder.pathCalls)
		assert.Empty(t, recorder.lookupCalls)
		assert.Empty(t, recorder.reconcileCalls)
	})

	for _, tc := range []struct {
		name     string
		itemType filewatch.WatchItemType
		path     string
	}{
		{name: "directory metadata", itemType: filewatch.ItemIsDir, path: missingPath},
		{name: "unknown rename stats directory", itemType: filewatch.ItemIsUnknown, path: dirPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &watchSyncRecorder{}
			err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
				Path: tc.path, Root: root, Agent: agent, ItemType: tc.itemType,
			}}}, staticFullRoots(probedRoot))

			require.NoError(t, err)
			assert.Empty(t, recorder.pathCalls)
			assert.Empty(t, recorder.lookupCalls)
			assert.Equal(t, []watchReconcileCall{{roots: []string{probedRoot}}}, recorder.reconcileCalls)
		})
	}

	t.Run("missing unknown with active descendant reconciles fully", func(t *testing.T) {
		recorder := &watchSyncRecorder{lookupResults: map[string]bool{
			agent + "\x00" + missingPath: true,
		}}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: missingPath, Root: root, Agent: agent, ItemType: filewatch.ItemIsUnknown,
		}}}, staticFullRoots(probedRoot))

		require.NoError(t, err)
		assert.Empty(t, recorder.pathCalls)
		assert.Equal(t, [][2]string{{agent, missingPath}}, recorder.lookupCalls)
		assert.Equal(t, []watchReconcileCall{{roots: []string{probedRoot}}}, recorder.reconcileCalls)
	})

	t.Run("missing unknown without active descendant emits tombstone path", func(t *testing.T) {
		recorder := &watchSyncRecorder{}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: missingPath, Root: root, Agent: agent, ItemType: filewatch.ItemIsUnknown,
		}}}, staticFullRoots(probedRoot))

		require.NoError(t, err)
		assert.Equal(t, [][]string{{missingPath}}, recorder.pathCalls)
		assert.Equal(t, [][2]string{{agent, missingPath}}, recorder.lookupCalls)
		assert.Empty(t, recorder.reconcileCalls)
	})

	t.Run("overlapping unrelated agent source does not promote", func(t *testing.T) {
		recorder := &watchSyncRecorder{lookupResults: map[string]bool{
			string(parser.AgentClaude) + "\x00" + missingPath: true,
		}}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: missingPath, Root: root, Agent: agent, ItemType: filewatch.ItemIsUnknown,
		}}}, staticFullRoots(probedRoot))

		require.NoError(t, err)
		assert.Equal(t, [][2]string{{agent, missingPath}}, recorder.lookupCalls)
		assert.Equal(t, [][]string{{missingPath}}, recorder.pathCalls)
		assert.Empty(t, recorder.reconcileCalls)
	})

	t.Run("any exact shared-root owner can promote", func(t *testing.T) {
		claude := string(parser.AgentClaude)
		recorder := &watchSyncRecorder{lookupResults: map[string]bool{
			claude + "\x00" + missingPath: true,
		}}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{
			{Path: missingPath, Root: root, Agent: claude, ItemType: filewatch.ItemIsUnknown},
			{Path: missingPath, Root: root, Agent: agent, ItemType: filewatch.ItemIsUnknown},
		}}, staticFullRoots(probedRoot))

		require.NoError(t, err)
		assert.Equal(t, [][2]string{{claude, missingPath}, {agent, missingPath}}, recorder.lookupCalls)
		assert.Empty(t, recorder.pathCalls)
		assert.Equal(t, []watchReconcileCall{{roots: []string{probedRoot}}}, recorder.reconcileCalls)
	})

	t.Run("ordinary paths precede deduplicated root reconciliation", func(t *testing.T) {
		recorder := &watchSyncRecorder{}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{
			Paths:          []string{"/sessions/a.jsonl", "/sessions/b.jsonl"},
			ReconcileRoots: []string{"/sessions", "/sessions"},
		}, staticFullRoots(probedRoot))

		require.NoError(t, err)
		assert.Equal(t, []string{"paths", "reconcile"}, recorder.callOrder)
		assert.Equal(t, []watchReconcileCall{{roots: []string{"/sessions"}}}, recorder.reconcileCalls)
	})

	t.Run("root-count overflow reconciles available roots", func(t *testing.T) {
		recorder := &watchSyncRecorder{}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{
			FullSync: true, LostEvents: true,
		}, staticFullRoots(probedRoot))

		require.NoError(t, err)
		assert.Empty(t, recorder.pathCalls)
		assert.Equal(t, []watchReconcileCall{{
			roots: []string{probedRoot}, lostEvents: true,
		}}, recorder.reconcileCalls)
		assert.Equal(t, "serve", recorder.ctxValue)
	})

	t.Run("full recovery defers when no scope is physically available", func(t *testing.T) {
		recorder := &watchSyncRecorder{}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{
			FullSync: true, LostEvents: true,
		}, staticFullRoots())

		require.NoError(t, err)
		assert.Empty(t, recorder.pathCalls)
		assert.Empty(t, recorder.reconcileCalls,
			"unavailable scopes must be deferred, not reconciled as empty")
	})

	t.Run("reconciliation error is returned for watcher retry", func(t *testing.T) {
		reconcileErr := errors.New("provider discovery incomplete")
		recorder := &watchSyncRecorder{reconcileErr: reconcileErr}

		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{
			ReconcileRoots: []string{"/sessions"},
		}, staticFullRoots(probedRoot))

		require.ErrorContains(t, err, reconcileErr.Error())
		assert.Equal(t, []watchReconcileCall{{roots: []string{"/sessions"}}}, recorder.reconcileCalls)
	})

	t.Run("full reconciliation retries only failed provider roots", func(t *testing.T) {
		failedRoot := "/sessions/unavailable-provider"
		reconcileErr := scopedReconciliationError{roots: []string{failedRoot}}
		recorder := &watchSyncRecorder{reconcileErr: reconcileErr}

		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{
			FullSync: true, LostEvents: true,
		}, staticFullRoots(probedRoot))

		require.ErrorContains(t, err, reconcileErr.Error())
		assert.Equal(t, filewatch.WatchBatch{
			ReconcileRoots: []string{failedRoot},
			LostEvents:     true,
		}, requireWatchRetryBatch(t, err))
	})

	t.Run("full recovery failure without scope retries the full batch", func(t *testing.T) {
		reconcileErr := errors.New("provider discovery incomplete")
		recorder := &watchSyncRecorder{reconcileErr: reconcileErr}

		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{
			FullSync: true, LostEvents: true,
		}, staticFullRoots(probedRoot))

		require.ErrorContains(t, err, reconcileErr.Error())
		assert.Equal(t, filewatch.WatchBatch{FullSync: true, LostEvents: true},
			requireWatchRetryBatch(t, err),
			"the retry must stay full so the recovery re-probes availability")
	})

	t.Run("scoped lost-event retry keeps forced recovery", func(t *testing.T) {
		root := "/sessions/unavailable-provider"
		recorder := &watchSyncRecorder{}

		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{
			ReconcileRoots: []string{root},
			LostEvents:     true,
		}, staticFullRoots(probedRoot))

		require.NoError(t, err)
		assert.Equal(t, []watchReconcileCall{{
			roots: []string{root}, lostEvents: true,
		}}, recorder.reconcileCalls)
	})

	t.Run("changed path failure retains the exact bounded batch", func(t *testing.T) {
		pathErr := errors.New("archive write failed")
		recorder := &watchSyncRecorder{pathErr: pathErr}

		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{
			Paths: []string{"/sessions/a.jsonl", "/sessions/b.jsonl"},
		}, staticFullRoots(probedRoot))

		require.ErrorIs(t, err, pathErr)
		assert.Equal(t, filewatch.WatchBatch{
			Paths: []string{"/sessions/a.jsonl", "/sessions/b.jsonl"},
		}, requireWatchRetryBatch(t, err))
		assert.Empty(t, recorder.reconcileCalls)
	})

	t.Run("changed path failure retains pending root reconciliation", func(t *testing.T) {
		pathErr := errors.New("archive write failed")
		recorder := &watchSyncRecorder{pathErr: pathErr}

		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{
			Paths:          []string{"/sessions/a.jsonl"},
			ReconcileRoots: []string{"/sessions", "/sessions"},
		}, staticFullRoots(probedRoot))

		require.ErrorIs(t, err, pathErr)
		assert.Equal(t, filewatch.WatchBatch{
			Paths:          []string{"/sessions/a.jsonl"},
			ReconcileRoots: []string{"/sessions"},
		}, requireWatchRetryBatch(t, err))
		assert.Empty(t, recorder.reconcileCalls)
	})

	t.Run("changed path failure retains directory rename reconciliation", func(t *testing.T) {
		pathErr := errors.New("archive write failed")
		recorder := &watchSyncRecorder{pathErr: pathErr}

		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{
			Paths: []string{"/sessions/a.jsonl"},
			Renames: []filewatch.WatchRename{{
				Path: dirPath, Root: root, Agent: agent, ItemType: filewatch.ItemIsDir,
			}},
		}, staticFullRoots(probedRoot))

		require.ErrorIs(t, err, pathErr)
		assert.Equal(t, filewatch.WatchBatch{FullSync: true}, requireWatchRetryBatch(t, err))
		assert.Empty(t, recorder.reconcileCalls)
	})
}

type stubRetryRootsError struct {
	paths    []string
	roots    []string
	overflow bool
}

func (e *stubRetryRootsError) Error() string { return "reconciliation incomplete" }

func (e *stubRetryRootsError) ReconciliationRetryRoots() []string { return e.roots }
func (e *stubRetryRootsError) ReconciliationRetryPaths() []string { return e.paths }
func (e *stubRetryRootsError) ReconciliationRetryOverflow() bool  { return e.overflow }

// TestGapReconciliationRetryBatch pins the startup-gap classification: a gap
// reconciliation error carrying retry roots yields a scoped retry batch, and
// any other failure escalates to an authoritative full sync.
func TestGapReconciliationRetryBatch(t *testing.T) {
	scoped := gapReconciliationRetryBatch(fmt.Errorf(
		"gap: %w", &stubRetryRootsError{roots: []string{"/b", "/a", "/a"}},
	))
	assert.Equal(t, filewatch.WatchBatch{
		ReconcileRoots: []string{"/b", "/a"},
	}, scoped)

	typed := gapReconciliationRetryBatch(fmt.Errorf(
		"gap: %w", &stubRetryRootsError{
			paths: []string{"/sessions/child.jsonl", "/sessions/child.jsonl"},
			roots: []string{"/sessions/root"},
		},
	))
	assert.Equal(t, filewatch.WatchBatch{
		Paths:          []string{"/sessions/child.jsonl"},
		ReconcileRoots: []string{"/sessions/root"},
	}, typed)

	overflow := gapReconciliationRetryBatch(fmt.Errorf(
		"gap: %w", &stubRetryRootsError{paths: []string{"/child"}, overflow: true},
	))
	assert.Equal(t, filewatch.WatchBatch{FullSync: true}, overflow)

	full := gapReconciliationRetryBatch(errors.New("plain failure"))
	assert.Equal(t, filewatch.WatchBatch{FullSync: true}, full)

	empty := gapReconciliationRetryBatch(fmt.Errorf(
		"gap: %w", &stubRetryRootsError{},
	))
	assert.Equal(t, filewatch.WatchBatch{FullSync: true}, empty,
		"an empty retry scope must escalate to a full sync")
}

func TestSyncWatchBatchReportsClassifiedReconciliationRetryScope(t *testing.T) {
	ctx := t.Context()
	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, "session.jsonl")
	require.NoError(t, os.WriteFile(filePath, []byte("session"), 0o600))
	dirPath := filepath.Join(tempDir, "renamed-dir")
	require.NoError(t, os.Mkdir(dirPath, 0o700))
	missingPath := filepath.Join(tempDir, "missing")
	root := filepath.Join(tempDir, "root")
	probedRoot := filepath.Join(tempDir, "probed-root")
	agent := string(parser.AgentCodex)
	reconcileErr := errors.New("provider discovery incomplete")

	t.Run("unknown rename that stats as file retries roots", func(t *testing.T) {
		recorder := &watchSyncRecorder{reconcileErr: reconcileErr}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{
			Renames: []filewatch.WatchRename{{
				Path: filePath, Root: root, Agent: agent,
				ItemType: filewatch.ItemIsUnknown,
			}},
			ReconcileRoots: []string{root, root},
		}, staticFullRoots(probedRoot))

		require.ErrorIs(t, err, reconcileErr)
		assert.Equal(t, filewatch.WatchBatch{
			ReconcileRoots: []string{root},
		}, requireWatchRetryBatch(t, err))
		assert.Equal(t, [][]string{{filePath}}, recorder.pathCalls)
		assert.Empty(t, recorder.lookupCalls)
		assert.Equal(t, []watchReconcileCall{{roots: []string{root}}}, recorder.reconcileCalls)
	})

	t.Run("missing unknown rename with negative lookup retries roots", func(t *testing.T) {
		recorder := &watchSyncRecorder{reconcileErr: reconcileErr}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{
			Renames: []filewatch.WatchRename{{
				Path: missingPath, Root: root, Agent: agent,
				ItemType: filewatch.ItemIsUnknown,
			}},
			ReconcileRoots: []string{root, root},
		}, staticFullRoots(probedRoot))

		require.ErrorIs(t, err, reconcileErr)
		assert.Equal(t, filewatch.WatchBatch{
			ReconcileRoots: []string{root},
		}, requireWatchRetryBatch(t, err))
		assert.Equal(t, [][]string{{missingPath}}, recorder.pathCalls)
		assert.Equal(t, [][2]string{{agent, missingPath}}, recorder.lookupCalls)
		assert.Equal(t, []watchReconcileCall{{roots: []string{root}}}, recorder.reconcileCalls)
	})

	t.Run("directory rename retries full reconciliation", func(t *testing.T) {
		recorder := &watchSyncRecorder{reconcileErr: reconcileErr}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: dirPath, Root: root, Agent: agent,
			ItemType: filewatch.ItemIsDir,
		}}}, staticFullRoots(probedRoot))

		require.ErrorIs(t, err, reconcileErr)
		assert.Equal(t, filewatch.WatchBatch{FullSync: true}, requireWatchRetryBatch(t, err))
		assert.Empty(t, recorder.pathCalls)
		assert.Empty(t, recorder.lookupCalls)
		assert.Equal(t, []watchReconcileCall{{roots: []string{probedRoot}}}, recorder.reconcileCalls)
	})

	t.Run("missing unknown rename with positive lookup retries full reconciliation", func(t *testing.T) {
		recorder := &watchSyncRecorder{
			reconcileErr: reconcileErr,
			lookupResults: map[string]bool{
				agent + "\x00" + missingPath: true,
			},
		}
		err := syncWatchBatch(ctx, recorder, filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path: missingPath, Root: root, Agent: agent,
			ItemType: filewatch.ItemIsUnknown,
		}}}, staticFullRoots(probedRoot))

		require.ErrorIs(t, err, reconcileErr)
		assert.Equal(t, filewatch.WatchBatch{FullSync: true}, requireWatchRetryBatch(t, err))
		assert.Empty(t, recorder.pathCalls)
		assert.Equal(t, [][2]string{{agent, missingPath}}, recorder.lookupCalls)
		assert.Equal(t, []watchReconcileCall{{roots: []string{probedRoot}}}, recorder.reconcileCalls)
	})
}

// The serve daemon installs its default soft memory limit only when the
// operator has not set GOMEMLIMIT themselves.
func TestApplyServeMemoryLimit(t *testing.T) {
	t.Run("sets the default when GOMEMLIMIT is unset", func(t *testing.T) {
		t.Setenv("GOMEMLIMIT", "")
		var limits []int64
		applyServeMemoryLimit(func(limit int64) int64 {
			limits = append(limits, limit)
			return 0
		})
		assert.Equal(t, []int64{serveMemoryLimitBytes}, limits)
	})

	t.Run("respects an operator override", func(t *testing.T) {
		t.Setenv("GOMEMLIMIT", "1GiB")
		applyServeMemoryLimit(func(int64) int64 {
			assert.Fail(t, "an operator GOMEMLIMIT must leave the limit alone")
			return 0
		})
	})
}

// An absent configured root (unmounted volume, deleted directory) or a
// present root whose physical session subtree is missing (Gemini's
// <root>/tmp) streams an empty discovery without error, so the gap
// reconciliation and archive audit must defer those scopes instead of
// tombstoning every session beneath them.
func TestReconcileRootPathsDefersUnavailableScopes(t *testing.T) {
	t.Parallel()
	presentDir := t.TempDir()
	missingDir := filepath.Join(t.TempDir(), "gone")
	geminiRoot := t.TempDir()
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {presentDir, missingDir},
			parser.AgentGemini: {geminiRoot},
		},
	}

	paths := reconcileRootPaths(cfg)

	assert.Contains(t, paths, presentDir)
	assert.NotContains(t, paths, missingDir,
		"an absent configured root must be deferred, not reconciled as empty")
	assert.NotContains(t, paths, geminiRoot,
		"a configured dir whose physical session subtree is missing keeps that subtree as its probe")
	assert.NotContains(t, paths, filepath.Join(geminiRoot, "tmp"),
		"the missing physical subtree itself must not be reconciled")

	require.NoError(t, os.MkdirAll(filepath.Join(geminiRoot, "tmp"), 0o755))
	paths = reconcileRootPaths(cfg)
	assert.Contains(t, paths, filepath.Join(geminiRoot, "tmp"),
		"a present physical subtree rejoins the reconciliation scope")
}

// The engine expands a requested reconciliation root to every configured dir
// that is its ancestor or descendant, and the tombstone pass sweeps stored
// paths by root prefix. A present path whose expansion overlaps a deferred
// scope would therefore pull that scope back into an authoritative pass that
// reads it as empty, so the probe must defer the overlapping present path too.
func TestReconcileRootPathsDefersOverlapWithDeferredScopes(t *testing.T) {
	t.Run("present root over a deferred nested configured root", func(t *testing.T) {
		base := t.TempDir()
		nested := filepath.Join(base, "mounted")
		cfg := config.Config{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentClaude: {base, nested},
			},
		}

		paths := reconcileRootPaths(cfg)
		assert.NotContains(t, paths, base,
			"a present root whose engine expansion covers a deferred nested root must be deferred with it")

		require.NoError(t, os.MkdirAll(nested, 0o755))
		paths = reconcileRootPaths(cfg)
		assert.Contains(t, paths, base)
		assert.Contains(t, paths, nested,
			"both scopes rejoin the reconciliation once the nested root returns")
	})

	t.Run("present ancestor probe over another provider's deferred root", func(t *testing.T) {
		parent := t.TempDir()
		codexRoot := filepath.Join(parent, "codex")
		require.NoError(t, os.MkdirAll(codexRoot, 0o755))
		missingRoot := filepath.Join(parent, "other")
		cfg := config.Config{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentCodex:  {codexRoot},
				parser.AgentClaude: {missingRoot},
			},
		}

		paths := reconcileRootPaths(cfg)
		assert.Contains(t, paths, codexRoot)
		assert.NotContains(t, paths, parent,
			"Codex's shallow parent probe must not pull the sibling deferred scope back in")
	})
}

// A recursive provider root that is a symlink is skipped from watching and
// served by persistent polling, so it never joins the probed watch roots. Its
// availability must still gate the reconciliation scope: a broken symlink
// streams an empty discovery without error, and an overlapping present path
// (Codex's shallow parent probe) would otherwise expand into the unavailable
// scope and tombstone every baselined session beneath it.
func TestReconcileRootPathsDefersBrokenSymlinkRootScope(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	target := filepath.Join(t.TempDir(), "codex-target")
	require.NoError(t, os.MkdirAll(target, 0o755))
	codexRoot := filepath.Join(parent, "codex")
	clitest.RequireSymlinkOrSkip(t, target, codexRoot)
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexRoot},
		},
	}

	paths := reconcileRootPaths(cfg)
	assert.Contains(t, paths, codexRoot,
		"a symlink root with a present target stays available for reconciliation")
	assert.Contains(t, paths, parent,
		"the shallow parent probe stays available while the symlink target is present")

	require.NoError(t, os.RemoveAll(target))
	paths = reconcileRootPaths(cfg)
	assert.NotContains(t, paths, codexRoot,
		"a broken symlink root must not be reconciled as empty")
	assert.NotContains(t, paths, parent,
		"the shallow parent probe must not pull the broken symlink scope back in")

	require.NoError(t, os.MkdirAll(target, 0o755))
	paths = reconcileRootPaths(cfg)
	assert.Contains(t, paths, codexRoot,
		"a repaired symlink target rejoins the reconciliation scope")
	assert.Contains(t, paths, parent)
}

// A symlink target that cannot be statted at all (EACCES on POSIX, access
// denied on Windows) is not usable coverage either: the probe must defer the
// scope on any stat error, not just NotExist, or discovery would run over a
// root it cannot read.
func TestReconcileRootPathsDefersUnstatableSymlinkTargetScope(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("directory read permissions are not enforced on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	parent := t.TempDir()
	targetParent := t.TempDir()
	target := filepath.Join(targetParent, "codex-target")
	require.NoError(t, os.MkdirAll(target, 0o755))
	codexRoot := filepath.Join(parent, "codex")
	clitest.RequireSymlinkOrSkip(t, target, codexRoot)
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexRoot},
		},
	}

	require.Contains(t, reconcileRootPaths(cfg), codexRoot)

	require.NoError(t, os.Chmod(targetParent, 0o000))
	t.Cleanup(func() { _ = os.Chmod(targetParent, 0o755) })
	paths := reconcileRootPaths(cfg)
	assert.NotContains(t, paths, codexRoot,
		"a symlink target that cannot be statted must defer, not reconcile")
	assert.NotContains(t, paths, parent,
		"the shallow parent probe must not pull the unstatable scope back in")

	require.NoError(t, os.Chmod(targetParent, 0o755))
	assert.Contains(t, reconcileRootPaths(cfg), codexRoot,
		"a statable target rejoins the reconciliation scope")
}

// A watcher overflow forces a full recovery over every configured root. A
// configured root that is a symlink whose target was removed streams an empty
// discovery without error, so the recovery must defer that scope instead of
// marking every baselined session beneath it source-missing, while genuine
// deletions under present roots still update source state.
func TestSyncWatchBatchFullRecoveryDefersBrokenSymlinkRoot(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	claudeRoot := t.TempDir()
	parent := t.TempDir()
	target := filepath.Join(t.TempDir(), "codex-target")
	require.NoError(t, os.MkdirAll(target, 0o755))
	codexRoot := filepath.Join(parent, "codex")
	clitest.RequireSymlinkOrSkip(t, target, codexRoot)

	projDir := filepath.Join(claudeRoot, "-home-proj")
	require.NoError(t, os.MkdirAll(projDir, 0o755))
	claudeContent := func(text string) string {
		return testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-01-01T00:00:00Z", text).
			AddClaudeAssistant("2026-01-01T00:00:01Z", "ok").
			String()
	}
	deletedPath := filepath.Join(projDir, "claude-deleted.jsonl")
	require.NoError(t, os.WriteFile(
		deletedPath, []byte(claudeContent("delete me")), 0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "claude-kept.jsonl"),
		[]byte(claudeContent("keep me")), 0o644,
	))

	codexUUID := "f7a8b9ca-7890-1234-ef01-456789012345"
	codexDay := filepath.Join(target, "2026", "05", "04")
	require.NoError(t, os.MkdirAll(codexDay, 0o755))
	codexContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			"2026-05-04T14:00:00Z", codexUUID, "/home/user/code/api",
			"codex_cli_rs",
		).
		AddCodexMessage("2026-05-04T14:00:01Z", "user", "hello").
		String()
	require.NoError(t, os.WriteFile(
		filepath.Join(codexDay, "rollout-2026-05-04T14-31-58-"+codexUUID+".jsonl"),
		[]byte(codexContent), 0o644,
	))

	cfg := config.Config{
		DataDir:        dataDir,
		DBPath:         filepath.Join(dataDir, "sessions.db"),
		InstallationID: "local",
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
			parser.AgentCodex:  {codexRoot},
		},
	}
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: cfg.AgentDirs,
		Machine:   cfg.InstallationID,
	})
	t.Cleanup(engine.Close)

	// Baseline every source with an authoritative pass while the symlink works.
	require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), nil, true,
	))
	baselined, err := database.GetSession(t.Context(), "codex:"+codexUUID)
	require.NoError(t, err)
	require.NotNil(t, baselined, "the codex session must sync before the outage")

	// A genuine deletion under the present root; the symlink target vanishes.
	require.NoError(t, os.Remove(deletedPath))
	require.NoError(t, os.RemoveAll(target))

	require.NoError(t, syncWatchBatch(
		t.Context(), engine,
		filewatch.WatchBatch{FullSync: true, LostEvents: true},
		func() watchRecoveryScope { return probeWatchRecoveryScope(cfg) },
	))

	survivor, err := database.GetSessionFull(t.Context(), "codex:"+codexUUID)
	require.NoError(t, err)
	require.NotNil(t, survivor,
		"sessions under a broken symlink root must survive an unrelated overflow")
	assert.Nil(t, survivor.SourceMissingAt,
		"a deferred broken-symlink root must not change source state")
	kept, err := database.GetSession(t.Context(), "claude-kept")
	require.NoError(t, err)
	assert.NotNil(t, kept)
	deleted, err := database.GetSession(t.Context(), "claude-deleted")
	require.NoError(t, err)
	assert.NotNil(t, deleted,
		"a missing source under a present root must remain browsable")
	archived, err := database.GetSessionFull(t.Context(), "claude-deleted")
	require.NoError(t, err)
	require.NotNil(t, archived)
	assert.Nil(t, archived.DeletedAt)
	assert.Nil(t, archived.DeletionCause)
	assert.NotNil(t, archived.SourceMissingAt,
		"a genuine deletion under a present root must update source state")
}

// A watcher overflow forces a full recovery over every configured root. A
// root whose physical path is unavailable (unmounted volume, deleted provider
// dir) streams an empty discovery without error, so the recovery must defer
// that scope instead of marking every baselined session beneath it
// source-missing, while genuine deletions under present roots still update
// source state.
func TestSyncWatchBatchFullRecoveryDefersUnavailableRoots(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	claudeRoot := t.TempDir()
	codexRoot := filepath.Join(t.TempDir(), "volume")

	projDir := filepath.Join(claudeRoot, "-home-proj")
	require.NoError(t, os.MkdirAll(projDir, 0o755))
	claudeContent := func(text string) string {
		return testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-01-01T00:00:00Z", text).
			AddClaudeAssistant("2026-01-01T00:00:01Z", "ok").
			String()
	}
	deletedPath := filepath.Join(projDir, "claude-deleted.jsonl")
	require.NoError(t, os.WriteFile(
		deletedPath, []byte(claudeContent("delete me")), 0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "claude-kept.jsonl"),
		[]byte(claudeContent("keep me")), 0o644,
	))

	codexUUID := "f7a8b9ca-7890-1234-ef01-456789012345"
	codexDay := filepath.Join(codexRoot, "2026", "05", "04")
	require.NoError(t, os.MkdirAll(codexDay, 0o755))
	codexContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			"2026-05-04T14:00:00Z", codexUUID, "/home/user/code/api",
			"codex_cli_rs",
		).
		AddCodexMessage("2026-05-04T14:00:01Z", "user", "hello").
		String()
	require.NoError(t, os.WriteFile(
		filepath.Join(codexDay, "rollout-2026-05-04T14-31-58-"+codexUUID+".jsonl"),
		[]byte(codexContent), 0o644,
	))

	cfg := config.Config{
		DataDir:        dataDir,
		DBPath:         filepath.Join(dataDir, "sessions.db"),
		InstallationID: "local",
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeRoot},
			parser.AgentCodex:  {codexRoot},
		},
	}
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: cfg.AgentDirs,
		Machine:   cfg.InstallationID,
	})
	t.Cleanup(engine.Close)

	// Baseline every source with an authoritative pass while all roots exist.
	require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), nil, true,
	))
	baselined, err := database.GetSession(t.Context(), "codex:"+codexUUID)
	require.NoError(t, err)
	require.NotNil(t, baselined, "the codex session must sync before the outage")

	// A genuine deletion under the present root; the codex volume unmounts.
	require.NoError(t, os.Remove(deletedPath))
	require.NoError(t, os.RemoveAll(codexRoot))

	require.NoError(t, syncWatchBatch(
		t.Context(), engine,
		filewatch.WatchBatch{FullSync: true, LostEvents: true},
		func() watchRecoveryScope { return probeWatchRecoveryScope(cfg) },
	))

	survivor, err := database.GetSessionFull(t.Context(), "codex:"+codexUUID)
	require.NoError(t, err)
	require.NotNil(t, survivor,
		"sessions under an unavailable root must survive an unrelated overflow")
	assert.Nil(t, survivor.SourceMissingAt,
		"a deferred unavailable root must not change source state")
	kept, err := database.GetSession(t.Context(), "claude-kept")
	require.NoError(t, err)
	assert.NotNil(t, kept)
	deleted, err := database.GetSession(t.Context(), "claude-deleted")
	require.NoError(t, err)
	assert.NotNil(t, deleted,
		"a missing source under a present root must remain browsable")
	archived, err := database.GetSessionFull(t.Context(), "claude-deleted")
	require.NoError(t, err)
	require.NotNil(t, archived)
	assert.Nil(t, archived.DeletedAt)
	assert.Nil(t, archived.DeletionCause)
	assert.NotNil(t, archived.SourceMissingAt,
		"a genuine deletion under a present root must update source state")
}

// A configured root can nest inside another configured root of the same
// provider (e.g. a mounted volume under the session dir). When the nested
// root unmounts, the engine's expansion of the still-present outer root
// covers the nested scope, so a full recovery scoped to "available" roots
// would still read the nested scope as an empty discovery and tombstone its
// baselined sessions unless the overlapping outer root is deferred with it.
func TestSyncWatchBatchFullRecoveryDefersOverlappingUnavailableRoot(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	baseRoot := t.TempDir()
	nestedRoot := filepath.Join(baseRoot, "mounted")

	claudeContent := func(text string) string {
		return testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-01-01T00:00:00Z", text).
			AddClaudeAssistant("2026-01-01T00:00:01Z", "ok").
			String()
	}
	outerProj := filepath.Join(baseRoot, "-home-outer")
	require.NoError(t, os.MkdirAll(outerProj, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(outerProj, "claude-outer.jsonl"),
		[]byte(claudeContent("outer")), 0o644,
	))
	nestedProj := filepath.Join(nestedRoot, "-home-nested")
	require.NoError(t, os.MkdirAll(nestedProj, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(nestedProj, "claude-nested.jsonl"),
		[]byte(claudeContent("nested")), 0o644,
	))

	cfg := config.Config{
		DataDir:        dataDir,
		DBPath:         filepath.Join(dataDir, "sessions.db"),
		InstallationID: "local",
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {baseRoot, nestedRoot},
		},
	}
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: cfg.AgentDirs,
		Machine:   cfg.InstallationID,
	})
	t.Cleanup(engine.Close)

	// Baseline both scopes with an authoritative pass while all roots exist.
	require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), nil, true,
	))
	baselined, err := database.GetSession(t.Context(), "claude-nested")
	require.NoError(t, err)
	require.NotNil(t, baselined, "the nested session must sync before the outage")

	// The nested volume unmounts; the outer root stays present.
	require.NoError(t, os.RemoveAll(nestedRoot))

	require.NoError(t, syncWatchBatch(
		t.Context(), engine,
		filewatch.WatchBatch{FullSync: true, LostEvents: true},
		func() watchRecoveryScope { return probeWatchRecoveryScope(cfg) },
	))

	survivor, err := database.GetSession(t.Context(), "claude-nested")
	require.NoError(t, err)
	assert.NotNil(t, survivor,
		"sessions under an unavailable nested root must not be tombstoned via the overlapping outer root")
	outer, err := database.GetSession(t.Context(), "claude-outer")
	require.NoError(t, err)
	assert.NotNil(t, outer)
}

// A directory rename expands to every configured root of the owning provider
// because FSEvents may report only one endpoint of a cross-root move. A
// sibling root whose physical path is unavailable streams an empty discovery
// without error, so the promotion must keep only currently available roots:
// reconciling the unavailable sibling would tombstone every baselined session
// beneath it even though the rename happened under a healthy root.
func TestSyncWatchBatchDirectoryRenameDefersUnavailableProviderRoots(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	rootA := filepath.Join(t.TempDir(), "codex-a")
	rootB := filepath.Join(t.TempDir(), "volume")

	writeCodexSession := func(root, uuid string) {
		day := filepath.Join(root, "2026", "05", "04")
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
	}
	uuidA := "a1b2c3d4-1111-4222-8333-444455556666"
	uuidB := "b2c3d4e5-2222-4333-8444-555566667777"
	uuidC := "c3d4e5f6-3333-4444-8555-666677778888"
	writeCodexSession(rootA, uuidA)
	writeCodexSession(rootB, uuidB)

	cfg := config.Config{
		DataDir:        dataDir,
		DBPath:         filepath.Join(dataDir, "sessions.db"),
		InstallationID: "local",
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {rootA, rootB},
		},
	}
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
		AgentDirs: cfg.AgentDirs,
		Machine:   cfg.InstallationID,
	})
	t.Cleanup(engine.Close)

	// Baseline both roots with an authoritative pass while they exist.
	require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), nil, true,
	))
	baselined, err := database.GetSession(t.Context(), "codex:"+uuidB)
	require.NoError(t, err)
	require.NotNil(t, baselined, "the session under root B must sync before the outage")

	// Root B unmounts; a new session lands under the healthy root A, and a
	// directory rename under root A promotes the provider's roots.
	require.NoError(t, os.RemoveAll(rootB))
	writeCodexSession(rootA, uuidC)

	require.NoError(t, syncWatchBatch(
		t.Context(), engine,
		filewatch.WatchBatch{Renames: []filewatch.WatchRename{{
			Path:     filepath.Join(rootA, "2026"),
			Root:     rootA,
			Agent:    string(parser.AgentCodex),
			ItemType: filewatch.ItemIsDir,
		}}},
		func() watchRecoveryScope { return probeWatchRecoveryScope(cfg) },
	))

	survivor, err := database.GetSession(t.Context(), "codex:"+uuidB)
	require.NoError(t, err)
	assert.NotNil(t, survivor,
		"sessions under an unavailable sibling root must not be tombstoned by a rename under a healthy root")
	kept, err := database.GetSession(t.Context(), "codex:"+uuidA)
	require.NoError(t, err)
	assert.NotNil(t, kept)
	synced, err := database.GetSession(t.Context(), "codex:"+uuidC)
	require.NoError(t, err)
	assert.NotNil(t, synced,
		"the available root must still reconcile the rename authoritatively")
}

// TestOpenCodeSQLiteOnlyRootKeepsItsPollingFallback is the regression that a
// coverage-unit split can introduce silently. A SQLite-layout OpenCode root
// never grows a storage/ directory, so a polling obligation probed on that
// path could never be satisfied, and an unsatisfiable probe defers every other
// obligation sharing the configured dir. The root would then have neither
// native coverage nor polling.
func TestOpenCodeSQLiteOnlyRootKeepsItsPollingFallback(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "opencode")
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(root, "opencode.db"), []byte("db"), 0o600,
	))
	require.NoDirExists(t, filepath.Join(root, "storage"))

	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{
		parser.AgentOpenCode: {root},
	}}
	roots, unwatched, symlinkGated, persistentDirAgents := collectWatchRoots(cfg)

	// Degraded coverage is the only reason this root needs polling at all.
	// Registration skips a unit that does not exist, so its result stays
	// zero-valued.
	results := make([]filewatch.RecursiveWatchResult, len(roots))
	for i := range results {
		if roots[i].exists {
			results[i] = filewatch.RecursiveWatchResult{Unwatched: 1}
		}
	}
	obligations := watchPollingObligations(
		roots, results, unwatched, persistentDirAgents,
	)
	obligations = append(obligations, symlinkPollingObligations(symlinkGated)...)

	local := make([]pollingObligation, 0, len(obligations))
	for _, obligation := range obligations {
		local = append(local, syncObligationToPoller(obligation))
	}
	scopes, _ := availableUnwatchedPollScopes(local)
	assert.Equal(t, []string{root}, scopes[parser.AgentOpenCode],
		"degraded coverage on a SQLite-only root must still reach polling")
}

// TestOpenCodeAbsentRootPollsTheConfiguredDir covers the cold-start layout:
// nothing is installed yet, so the plan must leave one satisfiable probe on
// the configured dir rather than a deeper path that appears only afterwards.
func TestOpenCodeAbsentRootPollsTheConfiguredDir(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "not-installed")
	cfg := config.Config{AgentDirs: map[parser.AgentType][]string{
		parser.AgentOpenCode: {root},
	}}
	roots, unwatched, symlinkGated, persistentDirAgents := collectWatchRoots(cfg)

	obligations := watchPollingObligations(
		roots, make([]filewatch.RecursiveWatchResult, len(roots)),
		unwatched, persistentDirAgents,
	)
	obligations = append(obligations, symlinkPollingObligations(symlinkGated)...)
	require.NotEmpty(t, obligations)
	for _, obligation := range obligations {
		assert.Equal(t, filepath.Clean(root), filepath.Clean(obligation.Probe),
			"no obligation may be probed on a path deeper than the configured dir")
	}

	require.NoError(t, os.MkdirAll(root, 0o755))
	local := make([]pollingObligation, 0, len(obligations))
	for _, obligation := range obligations {
		local = append(local, syncObligationToPoller(obligation))
	}
	scopes, _ := availableUnwatchedPollScopes(local)
	assert.Equal(t, []string{root}, scopes[parser.AgentOpenCode],
		"the dir must become pollable as soon as it appears")
}

func TestCollectWatchRootsWatchesAliasHomeIndexes(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	primary := filepath.Join(base, "codex")
	alias := filepath.Join(base, "codex-alt")
	sessionsDir := filepath.Join(primary, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	require.NoError(t, os.MkdirAll(alias, 0o755))
	cfg := config.Config{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {sessionsDir},
		},
		ProviderMetadata: map[parser.AgentType]map[string][]string{
			parser.AgentCodex: {sessionsDir: {primary, alias}},
		},
	}

	roots, _, _, _ := collectWatchRoots(cfg)

	aliasRoot, ok := findCollectedWatchRoot(roots, alias)
	require.True(t, ok, "the alias home must be watched for session_index.jsonl")
	assert.False(t, aliasRoot.recursive)
}

func TestNoSyncRebuildNotice(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		noSync, archiveOnly, needsSync bool
		want                           bool
	}{
		{"no-sync with stale archive", true, false, true, true},
		{"no-sync with current archive", true, false, false, false},
		{"syncing daemon rebuilds at startup", false, false, true, false},
		{"archive-only rebuilds at startup", true, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notice := noSyncRebuildNotice(tc.noSync, tc.archiveOnly, tc.needsSync)
			if tc.want {
				assert.Contains(t, notice, "Click Sync")
			} else {
				assert.Empty(t, notice)
			}
		})
	}
}

func TestNewDaemonIdleTrackerExplicitLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv(runtimestate.BackgroundChildEnvVar, "1")
		t.Setenv("AGENTSVIEW_DAEMON_IDLE_TIMEOUT", "2s")
		stopped := false
		tracker := newDaemonIdleTracker(config.Config{SyncIdleAfter: time.Second, PersistentDaemon: true}, func() { stopped = true })
		require.NotNil(t, tracker)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go tracker.Run(ctx)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.False(t, stopped)
	})
}

func TestServeLifetimesReleaseDebugLog(t *testing.T) {
	_, dir := runtimetest.IsolateServeTestHome(t)
	cfg, err := config.Load(nil)
	require.NoError(t, err)
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.NoSync = true
	original := log.Writer()
	for range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- runServe(ctx, cfg, serveOptions{}, 0) }()
		require.Eventually(t, func() bool { return runtimestate.FindDaemonRuntime(t.Context(), dir) != nil }, 30*time.Second, 100*time.Millisecond)
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(30 * time.Second):
			require.FailNow(t, "server did not stop")
		}
		require.Same(t, original, log.Writer())
		if runtime.GOOS == "windows" {
			path := filepath.Join(dir, "debug.log")
			moved := filepath.Join(dir, "debug-moved.log")
			require.NoError(t, os.Rename(path, moved))
			require.NoError(t, os.Remove(moved))
		}
	}
}

func TestDeferredSearchIndexesBlockCatchup(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "gemini")
	cfg := config.Config{Host: "127.0.0.1", DBPath: filepath.Join(dir, "archive.db"), DataDir: dir, ArchiveContent: config.ArchiveContentFull, AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}}
	database, err := db.Open(t.Context(), cfg.DBPath)
	require.NoError(t, err)
	dbtest.SeedSession(t, database, "session", "project", func(s *db.Session) {
		s.UserMessageCount = 2
		s.StartedAt = new("2025-01-15T10:00:00Z")
	})
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "session", []db.Message{{SessionID: "session", Role: "user", Content: "needleexample"}}))
	require.NoError(t, database.DropFTS(t.Context()))
	require.NoError(t, database.Close())
	database, err = db.OpenDaemonWithProgress(t.Context(), cfg.DBPath, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{ArchiveContent: config.ArchiveContentFull, AgentDirs: cfg.AgentDirs})
	t.Cleanup(engine.Close)
	ingestion := newDaemonIngestion(t.Context(), cfg, engine, database, nil, nil)
	t.Cleanup(ingestion.Stop)
	pauseAfterStartup(t, ingestion)
	require.NoError(t, os.MkdirAll(filepath.Dir(reloadGeminiSessionPath(root, "overnight")), 0o755))
	require.NoError(t, os.WriteFile(reloadGeminiSessionPath(root, "overnight"), []byte(testjsonl.GeminiSessionJSON(
		"overnight", "project", "2026-08-09T10:00:00Z", "2026-08-09T10:01:00Z",
		[]map[string]any{testjsonl.GeminiUserMsg("first", "2026-08-09T10:00:00Z", "first"), testjsonl.GeminiUserMsg("second", "2026-08-09T10:01:00Z", "second")},
	)), 0o644))
	collectWhilePaused(ingestion, reloadGeminiSessionPath(root, "overnight"))
	require.True(t, database.SearchRepairPending())
	require.False(t, ingestion.EnsureFresh(t.Context()))
	require.NoError(t, database.RepairMessageFTS(t.Context()))
	require.True(t, ingestion.EnsureFresh(t.Context()))
	require.True(t, sessionImported(t, database, "gemini:overnight"))
}
