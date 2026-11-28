package main

import (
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
			backend, cleanup, err := resolveArchiveQueryBackendWithConfig(t.Context(), cfg, archiveQueryPolicy{NoSync: !hosted, ReadOnlyDaemon: archiveQueryRejectReadOnlyDaemon})
			require.NoError(t, err)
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
