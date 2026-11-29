package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/postgres"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/vector"
)

func TestHostedArchiveReadOnlyAndMissing(t *testing.T) {
	for _, present := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "existing"}[present], func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), RawSync: config.RawSyncConfig{Hosted: true}}
			if present {
				d, err := db.OpenIsolated(t.Context(), cfg.DBPath)
				require.NoError(t, err)
				require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: "fixture", Agent: "claude", Project: "fixture", Machine: "device"}))
				require.NoError(t, d.Close())

			}
			d, lock, err := openServeDBWith(t.Context(), cfg, nil)
			require.NoError(t, err)
			require.Nil(t, lock)
			require.True(t, d.ReadOnly())
			if !present {
				_, err := d.GetDailyUsage(t.Context(), db.UsageFilter{})
				require.NoError(t, err)
			}
			if present {
				session, err := d.GetSession(t.Context(), "fixture")
				require.NoError(t, err)
				require.Equal(t, "fixture", session.ID)
			}
			require.Error(t, d.UpsertSession(t.Context(), db.Session{ID: "other"}))
			require.NoError(t, d.Close())
			if !present {
				cacheFiles, err := filepath.Glob("usage-cache-*.db*")
				require.NoError(t, err)
				require.Empty(t, cacheFiles)
				_, err = os.Stat(cfg.DBPath)
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

// interruptedCompaction is a pending compaction manifest and its original
// backup. The primary database is missing or an unreadable partial install.
type interruptedCompaction struct {
	dbPath, primary, manifestPath, backupPath string
	manifest, backup                          []byte
}

// requireUntouched proves nothing recovered the interrupted compaction: the
// manifest and backup are byte-identical, recovery is still pending, and a
// missing primary database was not restored from the backup.
func (c interruptedCompaction) requireUntouched(t *testing.T) {
	t.Helper()
	afterManifest, err := os.ReadFile(c.manifestPath)
	require.NoError(t, err)
	assert.Equal(t, c.manifest, afterManifest)
	afterBackup, err := os.ReadFile(c.backupPath)
	require.NoError(t, err)
	assert.Equal(t, c.backup, afterBackup)
	pending, err := db.CompactRecoveryPending(c.dbPath)
	require.NoError(t, err)
	assert.True(t, pending)
	if c.primary == "missing" {
		require.NoFileExists(t, c.dbPath)
	}
}

func interruptedCompactionFixture(t *testing.T, cfg config.Config, archiveOnly bool, primary string) interruptedCompaction {
	t.Helper()
	dir := cfg.DataDir
	database, err := db.OpenIsolated(t.Context(), cfg.DBPath)
	require.NoError(t, err)
	if archiveOnly {
		require.NoError(t, database.EnableArchiveOnly(t.Context()))
	}
	require.NoError(t, database.Close())
	inspection, err := sql.Open("sqlite3", cfg.DBPath)
	require.NoError(t, err)
	defer inspection.Close()
	var version int
	require.NoError(t, inspection.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version))
	rows, err := inspection.QueryContext(t.Context(), `SELECT type, name, COALESCE(sql, '') FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type, name`)
	require.NoError(t, err)
	defer rows.Close()
	schema := sha256.New()
	for rows.Next() {
		var kind, name, statement string
		require.NoError(t, rows.Scan(&kind, &name, &statement))
		fmt.Fprintf(schema, "%s\x00%s\x00%s\n", kind, name, statement)
	}
	require.NoError(t, rows.Err())
	counts := map[string]int64{}
	for _, table := range []string{"sessions", "messages", "tool_calls", "tool_result_events", "recall_entries", "recall_evidence"} {
		var count int64
		require.NoError(t, inspection.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&count))
		counts[table] = count
	}
	require.NoError(t, inspection.Close())
	backup, err := os.ReadFile(cfg.DBPath)
	require.NoError(t, err)
	opDir := filepath.Join(dir, "compact-staging", "agentsview-compact-interrupted")
	require.NoError(t, os.MkdirAll(opDir, 0o700))
	backupPath := filepath.Join(opDir, "sessions.original.db")
	require.NoError(t, os.Rename(cfg.DBPath, backupPath))
	if primary == "unreadable" {
		require.NoError(t, os.WriteFile(cfg.DBPath, []byte("interrupted install"), 0o600))
	}
	digest := sha256.Sum256(backup)
	manifest, err := json.Marshal(map[string]any{
		"version": 1, "phase": "prepared", "database_path": cfg.DBPath,
		"original_backup_path": backupPath, "compacted_path": filepath.Join(opDir, "sessions.compacted.db"),
		"installing_path": cfg.DBPath + ".installing", "original_sha256": hex.EncodeToString(digest[:]),
		"original_bytes": len(backup), "compacted_sha256": hex.EncodeToString(digest[:]),
		"expected_compacted_bytes": len(backup), "expected_user_version": version,
		"expected_schema_hash": hex.EncodeToString(schema.Sum(nil)), "expected_counts": counts,
	})
	require.NoError(t, err)
	manifestPath := filepath.Join(dir, "compact-recovery.json")
	require.NoError(t, os.WriteFile(manifestPath, manifest, 0o600))
	return interruptedCompaction{
		dbPath: cfg.DBPath, primary: primary, manifestPath: manifestPath, backupPath: backupPath,
		manifest: manifest, backup: backup,
	}
}

// Every hosted entry point must refuse an interrupted compaction without
// recovering it. Open and startup (the runServe entry point) run on an ordinary
// archive. Watch and backfill run on an archive-only one, where the ordinary
// publish path would otherwise mask a missing refusal. Both must also fail
// before any request or checkpoint, which runRawSyncWithoutHostWork asserts.
func TestHostedRefusesPendingCompaction(t *testing.T) {
	const want = "interrupted archive compaction requires recovery"
	for _, tc := range []struct {
		name        string
		archiveOnly bool
		run         func(*testing.T, config.Config) error
	}{
		{"open", false, func(t *testing.T, cfg config.Config) error {
			t.Helper()
			_, err := openReadOnlyDB(t.Context(), cfg)
			return err
		}},
		{"startup", false, func(t *testing.T, cfg config.Config) error {
			t.Helper()
			// Real runServe on explicit fixture paths. It must return the
			// refusal before it serves, recovers or publishes a daemon. The
			// bound turns a missing refusal into a failure instead of a hang.
			isolateServeTestHome(t)
			cfg.Host, cfg.Port = "127.0.0.1", 0
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			err := runServe(ctx, cfg, serveOptions{}, 0)
			assert.Nil(t, FindDaemonRuntime(t.Context(), cfg.DataDir), "a refused startup publishes no daemon")
			return err
		}},
		{"watch", true, func(t *testing.T, cfg config.Config) error {
			t.Helper()
			return runRawSyncWithoutHostWork(t, cfg, "watch")
		}},
		{"backfill", true, func(t *testing.T, cfg config.Config) error {
			t.Helper()
			return runRawSyncWithoutHostWork(t, cfg, "backfill")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfigWithClaudeFixture(t)
			cfg.RawSync.Hosted = true
			t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
			pending := interruptedCompactionFixture(t, cfg, tc.archiveOnly, "missing")
			require.ErrorContains(t, tc.run(t, cfg), want)
			pending.requireUntouched(t)
		})
	}
}

// An explicit --no-sync reaches the daemon backend, so a saved-session query
// never refreshes from sources. The hosted forcing of the same policy is owned
// by TestHostedDaemonSessionUsageWaitDoesNotWaitForLocalRebuild.
func TestDaemonArchiveQueryRetainsNoSyncPolicy(t *testing.T) {
	dir := t.TempDir()
	var syncRequests, statusRequests int
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/codex:stored":
			writeJSONResponse(w, `{"id":"codex:stored","agent":"codex","project":"fixture"}`)
		case "/api/v1/sessions/codex:stored/usage":
			writeJSONResponse(w, `{"session_id":"codex:stored","agent":"codex","total_output_tokens":42,"has_token_data":true}`)
		case "/api/v1/sessions/codex:missing":
			http.NotFound(w, r)
		case "/api/v1/sessions/sync":
			syncRequests++
			w.WriteHeader(http.StatusForbidden)
		case "/api/v1/sync/status":
			statusRequests++
			writeJSONResponse(w, `{"startup_pending":true,"archive_stale":true}`)
		default:
			assert.Failf(t, "unexpected request", "%s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	registerTestRuntime(t, dir, ts.URL, false)
	cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db")}
	var backend archiveQueryBackend
	var cleanup func()
	var err error
	warning := captureStderr(t, func() {
		backend, cleanup, err = resolveArchiveQueryBackendWithConfig(t.Context(), cfg, archiveQueryPolicy{NoSync: true, ReadOnlyDaemon: archiveQueryRejectReadOnlyDaemon})
	})
	require.NoError(t, err)
	assert.Empty(t, warning)
	t.Cleanup(cleanup)
	stderr := captureStderr(t, func() {
		out, code, err := backend.SessionUsage(t.Context(), sessionUsageQuery{SessionID: "codex:stored"})
		require.NoError(t, err)
		require.NotNil(t, out)
		assert.Equal(t, tokenUseExitOK, code)
		assert.Equal(t, 42, out.TotalOutputTokens)
		assert.False(t, out.RefreshIncomplete)
		out, code, err = backend.SessionUsage(t.Context(), sessionUsageQuery{SessionID: "codex:missing"})
		require.NoError(t, err)
		assert.Nil(t, out)
		assert.Equal(t, tokenUseExitNotFound, code)
	})
	assert.Empty(t, stderr)
	assert.Zero(t, syncRequests)
	assert.Zero(t, statusRequests)
}

func TestHostedSemanticSearchDoesNotEncode(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected encoding", http.StatusInternalServerError)
	}))
	t.Cleanup(endpoint.Close)
	cfg := vectorTestConfig(dir)
	cfg.RawSync.Hosted = true
	server := cfg.Vector.Embeddings.Servers["local"]
	server.Endpoint = endpoint.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = server
	ix, err := vector.OpenSpec(t.Context(), cfg.Vector.ResolvedDBPath(dir), vector.MessageIndexSpec(), false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	require.NoError(t, ix.Close())
	database, err := db.OpenIsolated(t.Context(), cfg.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.Nil(t, installDirectVectorSearcher(t.Context(), cfg, database))
	serving, err := setupVectorServing(t.Context(), cfg, database, nil)
	require.NoError(t, err)
	require.Nil(t, serving.Close)
	_, err = database.SearchContent(t.Context(), db.ContentSearchFilter{Mode: "semantic", Pattern: "test"})
	require.ErrorIs(t, err, db.ErrSemanticUnavailable)
	require.Zero(t, calls.Load())
}

func TestHostedSchemaUpgradeGuidance(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), RawSync: config.RawSyncConfig{Hosted: true}}
	d, err := db.OpenIsolated(t.Context(), cfg.DBPath)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	conn, err := sql.Open("sqlite3", cfg.DBPath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "DROP TABLE cursor_account_polls")
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	_, err = openReadOnlyDB(t.Context(), cfg)
	require.ErrorContains(t, err, "Disable [raw_sync] hosted")
	assert.NotContains(t, err.Error(), "restart the daemon to let it run")
}

func TestHostedPGReadEntrypointsDisableLocalEncoding(t *testing.T) {
	for _, args := range [][]string{{"session", "search", "fixture", "--pg", "--semantic"}, {"mcp", "--pg"}} {
		t.Run(args[0], func(t *testing.T) {
			seedScopedConfigArchive(t)
			t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
			t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/archive")
			store := &postgres.Store{}
			stubPGReadStore(t, store)
			cmd := parseCommand(t, args)
			resolve := resolveService
			if args[0] == "mcp" {
				resolve = resolveMCPService
			}
			_, cleanup, err := resolve(cmd)
			require.NoError(t, err)
			t.Cleanup(cleanup)
			_, err = store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "fixture", Mode: "semantic"})
			require.ErrorIs(t, err, db.ErrSemanticUnavailable)
			assert.Contains(t, err.Error(), config.ErrHostedRawMode.Error())
		})
	}
}

func TestHostedMutationCommandsRefuseBeforeWork(t *testing.T) {
	isolateHostedCLITest(t)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
	for _, args := range [][]string{
		{"index", "classifier", "rebuild"},
		{"index", "embeddings", "build"},
		{"index", "embeddings", "activate", "1"},
		{"db", "compact"},
	} {
		t.Run(strings.Join(args, "-"), func(t *testing.T) {
			var out, stderr bytes.Buffer
			err := executeCLIWithLegacyFlagCompat(args, &out, &stderr)
			require.ErrorIs(t, err, config.ErrHostedRawMode)
			assert.NotContains(t, stderr.String(), "Continue with staged")
			assert.NotContains(t, stderr.String(), "Estimated reclaimable")
		})
	}
}

func TestHostedServeCoverageWarningReachesStderrWithDebugLog(t *testing.T) {
	_, dir := isolateServeTestHome(t)
	cfg, err := config.Load(nil)
	require.NoError(t, err)
	cfg.Host, cfg.Port = "127.0.0.1", 0
	cfg.RawSync.Hosted = true
	cfg.AgentDirs[parser.AgentCodex] = []string{"s3://private-bucket/sessions"}
	cfg.ArchiveSources = []config.ArchiveSource{{Name: "private-archive", Directory: "/private-archive-path"}}
	cfg.RemoteHosts = []config.RemoteHost{{Host: "private-host"}}
	output := captureStderr(t, func() {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- runServe(ctx, cfg, serveOptions{}, 0) }()
		require.Eventually(t, func() bool { return FindDaemonRuntime(t.Context(), dir) != nil }, 30*time.Second, 100*time.Millisecond)
		cancel()
		require.NoError(t, <-done)
	})
	assert.Contains(t, output, "WARNING: hosted raw capture")
	debug, err := os.ReadFile(filepath.Join(dir, "debug.log"))
	require.NoError(t, err)
	assert.Contains(t, string(debug), "WARNING: hosted raw capture")
}

func TestHostedCompactDryRunRemainsAvailable(t *testing.T) {
	seedScopedConfigArchive(t)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
	var stdout, stderr bytes.Buffer
	err := executeCLIWithLegacyFlagCompat([]string{"db", "compact", "--dry-run"}, &stdout, &stderr)
	require.NoError(t, err, stderr.String())
	assert.Contains(t, stdout.String(), "Archive compaction estimate")
}

func TestHostedLocalEmbeddingsRuntimeUnavailable(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{Host: "127.0.0.1", Port: 12345, DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), RawSync: config.RawSyncConfig{Hosted: true}}
	database, err := db.OpenIsolated(t.Context(), cfg.DBPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	runtime := &liveVectorServing{cfg: cfg}
	srv := server.New(cfg, database, nil, runtime.ServerOptions()...)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:12345/api/v1/embeddings/build", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://127.0.0.1:12345")
	req.RemoteAddr = "127.0.0.1:1234"
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, req)
	assert.Equal(t, http.StatusNotImplemented, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), config.ErrHostedRawMode.Error())
}

// A hosted local daemon cannot ingest or rebuild, so --wait returns the saved
// archive promptly like a direct hosted read instead of polling a status that
// can never clear.
func TestHostedDaemonSessionUsageWaitDoesNotWaitForLocalRebuild(t *testing.T) {
	shortenSessionUsagePoll(t)
	previous := sessionUsageWaitTimeout
	sessionUsageWaitTimeout = 200 * time.Millisecond
	t.Cleanup(func() { sessionUsageWaitTimeout = previous })
	dir := t.TempDir()
	var statusRequests, syncRequests atomic.Int32
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sessions/codex:stored":
			writeJSONResponse(w, `{"id":"codex:stored","agent":"codex","project":"fixture"}`)
		case "/api/v1/sessions/codex:stored/usage":
			writeJSONResponse(w, `{"session_id":"codex:stored","agent":"codex","total_output_tokens":42,"has_token_data":true}`)
		case "/api/v1/sessions/codex:missing":
			http.NotFound(w, r)
		case "/api/v1/sessions/sync":
			syncRequests.Add(1)
			w.WriteHeader(http.StatusForbidden)
		case "/api/v1/sync/status":
			statusRequests.Add(1)
			writeJSONResponse(w, `{"archive_stale":true,"upgrade_pending":true}`)
		default:
			assert.Failf(t, "unexpected request", "%s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	registerTestRuntime(t, dir, ts.URL, false)
	cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), RawSync: config.RawSyncConfig{Hosted: true}}
	var backend archiveQueryBackend
	var cleanup func()
	var err error
	warning := captureStderr(t, func() {
		backend, cleanup, err = resolveArchiveQueryBackendWithConfig(t.Context(), cfg, archiveQueryPolicy{ReadOnlyDaemon: archiveQueryRejectReadOnlyDaemon})
	})
	require.NoError(t, err)
	assert.Equal(t, hostedLocalHistoryWarning+"\n", warning)
	t.Cleanup(cleanup)
	for _, tc := range []struct {
		name     string
		id       string
		wantCode int
	}{
		{"saved session", "codex:stored", tokenUseExitOK},
		{"missing session", "codex:missing", tokenUseExitNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr := captureStderr(t, func() {
				out, code, err := backend.SessionUsage(t.Context(), sessionUsageQuery{SessionID: tc.id, Wait: true})
				require.NoError(t, err)
				assert.Equal(t, tc.wantCode, code)
				if tc.wantCode == tokenUseExitOK {
					require.NotNil(t, out)
					assert.Equal(t, 42, out.TotalOutputTokens)
					assert.False(t, out.WaitIncomplete)
					assert.False(t, out.RefreshIncomplete)
				} else {
					assert.Nil(t, out)
				}
			})
			assert.Empty(t, stderr)
			assert.Zero(t, statusRequests.Load())
			assert.Zero(t, syncRequests.Load())
		})
	}
}

// Hosted mode launches the daemon with the caller's NoSync policy but never
// waits on its startup sync: the daemon owns no local ingestion. The counter
// sees any push, so removing the hosted guard fails the no-sync-false case
// directly, and no-sync-true keeps the launch policy covered.
// Both rows stay. no-sync-false is the only row where dropping the !hosted
// guard on the startup push makes pushes nonzero. no-sync-true is the only row
// where ignoring the explicit NoSync launch option on hosted configs (for
// example `policy.NoSync && !hosted` in resolveArchiveQueryTransport) leaves
// cfg.NoSync false at the launch, because this config sets Hosted directly and
// never passes through the serve path that forces NoSync. The non-hosted
// launch tests in transport_test.go cannot see a hosted-only condition.
func TestHostedUsageAutostartKeepsLaunchPolicy(t *testing.T) {
	for _, noSync := range []bool{false, true} {
		t.Run(fmt.Sprintf("no-sync-%t", noSync), func(t *testing.T) {
			dir := newAgentDataDir(t)
			var pushes atomic.Int32
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/api/v1/sync" {
					pushes.Add(1)
				}
				writeJSONResponse(w, `{}`)
			}))
			t.Cleanup(daemon.Close)
			daemonURL, err := url.Parse(daemon.URL)
			require.NoError(t, err)
			port, err := strconv.Atoi(daemonURL.Port())
			require.NoError(t, err)
			var started bool
			stubStartBackgroundServeForTransport(t, func(_ context.Context, cfg *config.Config, _ time.Duration, _ bool) (*DaemonRuntime, error) {
				started = true
				assert.Equal(t, noSync, cfg.NoSync)
				return &DaemonRuntime{Host: daemonURL.Hostname(), Port: port}, nil
			})
			cfg := config.Config{DataDir: dir, RawSync: config.RawSyncConfig{Hosted: true}}
			_, cleanup, err := resolveArchiveQueryBackendWithConfig(t.Context(), cfg, archiveQueryPolicy{AutoStart: true, NoSync: noSync})
			require.NoError(t, err)
			defer cleanup()
			assert.True(t, started)
			assert.Zero(t, pushes.Load(), "hosted autostart must not wait on a startup sync")
		})
	}
}
