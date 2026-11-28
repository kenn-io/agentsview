package main

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/postgres"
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
			cacheFiles, err := filepath.Glob("usage-cache-*.db*")
			require.NoError(t, err)
			if !present {
				require.Empty(t, cacheFiles)
			}
			if !present {
				_, err := os.Stat(cfg.DBPath)
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

func TestHostedRefusesPendingCompaction(t *testing.T) {
	for _, present := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "existing"}[present], func(t *testing.T) {
			dir := t.TempDir()
			cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), RawSync: config.RawSyncConfig{Hosted: true}}
			if present {
				require.NoError(t, os.WriteFile(cfg.DBPath, []byte("archive"), 0600))
			}
			require.NoError(t, os.WriteFile(filepath.Join(dir, "compact-recovery.json"), []byte("pending"), 0600))
			_, err := openReadOnlyDB(t.Context(), cfg)
			require.ErrorContains(t, err, "interrupted archive compaction requires recovery")
			require.FileExists(t, filepath.Join(dir, "compact-recovery.json"))
		})
	}
}

func TestDaemonArchiveQueryRetainsNoSyncPolicy(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		name := "explicit_no_sync"
		if hosted {
			name = "hosted_forced_no_sync"
		}
		t.Run(name, func(t *testing.T) {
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
			registerTestRuntime(t, dir, ts.URL, hosted)
			cfg := config.Config{DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), RawSync: config.RawSyncConfig{Hosted: hosted}}
			var backend archiveQueryBackend
			var cleanup func()
			var err error
			warning := captureStderr(t, func() {
				backend, cleanup, err = resolveArchiveQueryBackendWithConfig(t.Context(), cfg, archiveQueryPolicy{NoSync: !hosted, ReadOnlyDaemon: archiveQueryRejectReadOnlyDaemon})
			})
			require.NoError(t, err)
			if hosted {
				assert.Equal(t, hostedLocalHistoryWarning+"\n", warning)
			} else {
				assert.Empty(t, warning)
			}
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
		})
	}
}

func TestHostedSemanticSearchDoesNotEncode(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); http.Error(w, "unexpected encoding", 500) }))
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

func TestHostedDirectMutationsRefused(t *testing.T) {
	dir := t.TempDir()
	cfg := vectorTestConfig(dir)
	cfg.RawSync.Hosted = true
	for _, pg := range []bool{false, true} {
		require.ErrorIs(t, runClassifierRebuild(t.Context(), cfg, io.Discard, pg), config.ErrHostedRawMode)
	}
	for _, retire := range []bool{false, true} {
		require.ErrorIs(t, directGenerationAction(t.Context(), cfg, vector.MessageIndexSpec(), 1, false, retire), config.ErrHostedRawMode)
	}
	_, err := os.Stat(cfg.Vector.ResolvedDBPath(dir))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestHostedDirectReplicaSearchUnavailable(t *testing.T) {
	cfg := vectorTestConfig(t.TempDir())
	cfg.RawSync.Hosted = true
	store := &postgres.Store{}
	wireReplicaReadVectorSearch(t.Context(), cfg, pgReplica{}, store)
	_, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "fixture", Mode: "semantic"})
	require.ErrorIs(t, err, db.ErrSemanticUnavailable)
	assert.Contains(t, err.Error(), config.ErrHostedRawMode.Error())
}

func TestHostedPGReadEntrypointsDisableLocalEncoding(t *testing.T) {
	for _, args := range [][]string{{"session", "search", "fixture", "--pg", "--semantic"}, {"mcp", "--pg"}} {
		t.Run(args[0], func(t *testing.T) {
			seedScopedConfigArchive(t)
			t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
			t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/archive")
			var calls atomic.Int32
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				http.Error(w, "unexpected encoding", http.StatusInternalServerError)
			}))
			t.Cleanup(endpoint.Close)
			t.Setenv("AGENTSVIEW_EMBEDDINGS_ENDPOINT", endpoint.URL)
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
			assert.Zero(t, calls.Load())
		})
	}
}
