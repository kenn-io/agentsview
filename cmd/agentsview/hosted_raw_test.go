package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/storage"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
)

func seedHostedArchive(t *testing.T, dbPath string) {
	t.Helper()
	ctx := t.Context()
	w, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	require.NoError(t, w.UpsertSession(ctx, db.Session{
		ID:                   "claude:hosted-seed-1",
		Agent:                "claude",
		Project:              "demo",
		FirstMessage:         new("hello hosted archive"),
		StartedAt:            new(now),
		EndedAt:              new(now),
		MessageCount:         3,
		UserMessageCount:     2,
		TotalOutputTokens:    100,
		HasTotalOutputTokens: true,
	}))
	require.NoError(t, w.InsertMessages(ctx, []db.Message{
		{
			SessionID: "claude:hosted-seed-1",
			Ordinal:   0,
			Role:      "user",
			Content:   "hello hosted archive",
			Timestamp: now,
		},
		{
			SessionID:    "claude:hosted-seed-1",
			Ordinal:      1,
			Role:         "assistant",
			Content:      "hosted archive message",
			Model:        "claude-sonnet-4-5-20250929",
			TokenUsage:   jsontext.Value(`{"input_tokens":50,"output_tokens":100}`),
			OutputTokens: 100,
			Timestamp:    now,
		},
		{
			SessionID: "claude:hosted-seed-1",
			Ordinal:   2,
			Role:      "user",
			Content:   "follow up",
			Timestamp: now,
		},
	}))
	require.NoError(t, w.Close())
}

func TestHostedServeReadinessPreservesImageTextSkipsSharedEmbeddingServerAndGuardsRoutes(t *testing.T) {
	isolateServeTestHome(t)
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")

	dbPath := filepath.Join(dir, "sessions.db")
	seedHostedArchive(t, dbPath)

	// Insert image text rows so a broken ClearImageText background task would
	// either delete them or retry-fail against the read-only archive.
	rawConn, err := sql.Open("agentsview_archive_sqlite3", dbPath)
	require.NoError(t, err)
	_, err = rawConn.ExecContext(t.Context(),
		`INSERT INTO image_text_cache(image_hash, processor, provider, model, revision, text, succeeded) VALUES ('img1', 'ocr', 'glm', 'm', '1', 'preserved ocr text', 1)`)
	require.NoError(t, err)
	_, err = rawConn.ExecContext(t.Context(),
		`INSERT INTO image_text_occurrences(session_id, call_id, image_index, image_hash) VALUES ('claude:hosted-seed-1', 1, 0, 'img1')`)
	require.NoError(t, err)
	require.NoError(t, rawConn.Close())

	// Register a shared embedding server and verify hosted startup never probes
	// or encodes against it.
	var embedRequests atomic.Int32
	embedStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embedRequests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer embedStub.Close()
	require.NoError(t, embedlocal.RecordServer(t.Context(), embedlocal.Server{
		URL:        embedStub.URL + "/v1",
		Model:      "shared-model",
		Dimensions: 4,
		Apps:       []string{sharedServerApp},
	}))

	cfg := config.Config{
		DataDir:                dir,
		DBPath:                 dbPath,
		Host:                   "127.0.0.1",
		ArchiveContent:         config.ArchiveContentFull,
		EventsCoalesceInterval: 0,
		RawSync:                config.RawSyncConfig{Hosted: true},
	}

	var deferredMu sync.Mutex
	var deferredTasks []string
	prevDeferredTask := runDeferredArchiveTaskFn
	runDeferredArchiveTaskFn = func(ctx context.Context, idleTracker *server.IdleTracker, name string, task func(context.Context) error) error {
		deferredMu.Lock()
		deferredTasks = append(deferredTasks, name)
		deferredMu.Unlock()
		return prevDeferredTask(ctx, idleTracker, name, task)
	}
	t.Cleanup(func() { runDeferredArchiveTaskFn = prevDeferredTask })

	postListenScheduled := make(chan struct{})
	prevPostListen := onServePostListenScheduled
	onServePostListenScheduled = func() { close(postListenScheduled) }
	t.Cleanup(func() { onServePostListenScheduled = prevPostListen })

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runServe(ctx, cfg, serveOptions{}, 0) }()
	base := "http://127.0.0.1:" + strconv.Itoa(waitForRestartRuntime(t, dir).Port)
	select {
	case <-postListenScheduled:
	case <-time.After(30 * time.Second):
		require.FailNow(t, "hosted server did not finish post-listen setup")
	}

	// Sessions are readable from the frozen archive.
	sessionsBody := restartGet(t, base+"/api/v1/sessions")
	assert.Contains(t, sessionsBody, "claude:hosted-seed-1")

	// Version advertises read_only=true for the UI and must not advertise
	// friction_can_enable on a read-only hosted daemon.
	versionBody := restartGet(t, base+"/api/v1/version")
	assert.Contains(t, versionBody, `"read_only":true`)
	assert.NotContains(t, versionBody, `"friction_can_enable":true`)

	// Sync is blocked with 403 and ErrHostedRawMode.
	syncResp, err := restartTestRequest(t, http.MethodPost, base+"/api/v1/sync", "", "")
	require.NoError(t, err)
	syncBody, err := io.ReadAll(syncResp.Body)
	require.NoError(t, syncResp.Body.Close())
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, syncResp.StatusCode)
	assert.Contains(t, string(syncBody), config.ErrHostedRawMode.Error())

	// Embeddings status reports hosted unavailability without calling the shared server.
	embResp, err := restartTestRequest(t, http.MethodGet, base+"/api/v1/embeddings/status", "", "")
	require.NoError(t, err)
	embBody, err := io.ReadAll(embResp.Body)
	require.NoError(t, embResp.Body.Close())
	require.NoError(t, err)
	assert.Contains(t, string(embBody), config.ErrHostedRawMode.Error())
	assert.Zero(t, embedRequests.Load())

	// Shut down cleanly and verify no deferred writable maintenance ran and OCR rows survived.
	cancel()
	select {
	case serveErr := <-done:
		require.NoError(t, serveErr)
	case <-time.After(30 * time.Second):
		require.FailNow(t, "hosted server did not stop")
	}

	deferredMu.Lock()
	scheduled := append([]string(nil), deferredTasks...)
	deferredMu.Unlock()
	assert.Empty(t, scheduled, "hosted startup must not schedule deferred archive maintenance or image-text cleanup")

	verifyConn, err := sql.Open("agentsview_archive_sqlite3", dbPath)
	require.NoError(t, err)
	defer verifyConn.Close()
	var ocrCount int
	require.NoError(t, verifyConn.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM image_text_occurrences`).Scan(&ocrCount))
	assert.Equal(t, 1, ocrCount)
}

func TestHostedServeMissingArchiveArchiveOnlyNeedsResyncAndPendingCompaction(t *testing.T) {
	t.Run("missing archive opens empty read-only without creating sessions.db", func(t *testing.T) {
		isolateServeTestHome(t)
		dir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dir)
		t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")

		cfg := config.Config{
			DataDir:                dir,
			DBPath:                 filepath.Join(dir, "sessions.db"),
			Host:                   "127.0.0.1",
			ArchiveContent:         config.ArchiveContentFull,
			EventsCoalesceInterval: 0,
			RawSync:                config.RawSyncConfig{Hosted: true},
		}
		base := startRestartServe(t, cfg, serveOptions{})
		body := restartGet(t, base+"/api/v1/sessions")
		assert.Contains(t, body, `"sessions":[]`)

		_, err := os.Stat(cfg.DBPath)
		require.ErrorIs(t, err, os.ErrNotExist)

		// CLI read commands also use the empty-catalog fallback without creating sessions.db.
		var out, stderr bytes.Buffer
		require.NoError(t, executeCLIWithLegacyFlagCompat([]string{"archive", "sources"}, &out, &stderr))
		assert.Empty(t, out.String())
		writeExtractConfig(t, dir, "http://127.0.0.1:11434/v1")
		require.NoError(t, executeCLIWithLegacyFlagCompat([]string{"recall", "extract", "status", "--format", "json"}, &out, &stderr))
		assert.Contains(t, out.String(), `"eligible_backlog":0`)
		_, err = os.Stat(cfg.DBPath)
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("archive_only needing resync serves without launching rebuild", func(t *testing.T) {
		isolateServeTestHome(t)
		dir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dir)
		t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")

		dbPath := filepath.Join(dir, "sessions.db")
		seedHostedArchive(t, dbPath)
		conn, err := sql.Open("agentsview_archive_sqlite3", dbPath)
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(), `PRAGMA user_version = 1`)
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		w, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
		require.NoError(t, err)
		require.NoError(t, w.EnableArchiveOnly(t.Context()))
		require.NoError(t, w.Close())

		ro, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), dbPath))
		require.NoError(t, err)
		require.True(t, ro.NeedsResync(), "fixture must require reprocessing")
		archiveOnly, err := ro.IsArchiveOnly(t.Context())
		require.NoError(t, err)
		require.True(t, archiveOnly, "fixture must remain archive-only")
		require.NoError(t, ro.Close())

		cfg := config.Config{
			DataDir:                dir,
			DBPath:                 dbPath,
			Host:                   "127.0.0.1",
			ArchiveContent:         config.ArchiveContentFull,
			EventsCoalesceInterval: 0,
			RawSync:                config.RawSyncConfig{Hosted: true},
		}
		base := startRestartServe(t, cfg, serveOptions{})
		body := restartGet(t, base+"/api/v1/sessions")
		assert.Contains(t, body, "claude:hosted-seed-1")
	})

	t.Run("pending compaction refuses hosted startup without mutating manifest", func(t *testing.T) {
		isolateServeTestHome(t)
		dir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dir)
		t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")

		dbPath := filepath.Join(dir, "sessions.db")
		seedHostedArchive(t, dbPath)
		manifestPath := filepath.Join(dir, "compact-recovery.json")
		require.NoError(t, os.WriteFile(manifestPath, []byte(`{"stage":"pending"}`), 0o600))

		cfg := config.Config{
			DataDir: dir,
			DBPath:  dbPath,
			Host:    "127.0.0.1",
			RawSync: config.RawSyncConfig{Hosted: true},
		}
		err := runServe(t.Context(), cfg, serveOptions{}, 0)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "compaction requires recovery")
		var out, stderr bytes.Buffer
		err = executeCLIWithLegacyFlagCompat([]string{"archive", "sources"}, &out, &stderr)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "compaction requires recovery")
		_, statErr := os.Stat(manifestPath)
		require.NoError(t, statErr)
	})
}

func TestHostedCLIGuardsAndBoundaries(t *testing.T) {
	t.Run("write chokepoints refuse with ErrHostedRawMode", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dir)
		t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")

		cfg := config.Config{
			DataDir: dir,
			DBPath:  filepath.Join(dir, "sessions.db"),
			RawSync: config.RawSyncConfig{Hosted: true},
		}

		_, _, err := openWriteDBWith(t.Context(), cfg, openDB)
		require.ErrorIs(t, err, config.ErrHostedRawMode)

		_, _, err = resolveArchiveWriteBackend(t.Context(), cfg, transportIntentArchiveWrite)
		require.ErrorIs(t, err, config.ErrHostedRawMode)

		_, _, err = openWritableExtractDB(t.Context(), cfg, true)
		require.ErrorIs(t, err, config.ErrHostedRawMode)

		var workerOut bytes.Buffer
		err = runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "sync"}, &workerOut)
		require.ErrorIs(t, err, config.ErrHostedRawMode)

		// CLI commands routed through Cobra.
		for _, args := range [][]string{
			{"classifier", "rebuild"},
			{"db", "compact", "--yes"},
			{"index", "embeddings", "build"},
			{"index", "embeddings", "switch", "http://127.0.0.1:11434/v1", "--model", "m", "--dimension", "4"},
			{"index", "embeddings", "activate", "1"},
			{"archive", "import", "--spec", filepath.Join(dir, "spec.json"), "--seed"},
			{"capture", "run", "--provider", "claude", "--occurrence", "occ-1", "--capture-dir", filepath.Join(dir, "cap"), "--result", filepath.Join(dir, "res.json"), "--", "true"},
		} {
			var stdout, stderr bytes.Buffer
			err := executeCLIWithLegacyFlagCompat(args, &stdout, &stderr)
			require.ErrorIs(t, err, config.ErrHostedRawMode, "args=%v", args)
		}
	})

	t.Run("export refuses older archive schema without in-place upgrade", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "sessions.db")
		seedHostedArchive(t, dbPath)

		// Drop an export-upgradeable column so openExportReadOnlyDB would
		// upgrade the archive in place if the hosted guard were missing.
		conn, err := sql.Open("agentsview_archive_sqlite3", dbPath)
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(), `ALTER TABLE sessions DROP COLUMN start_cwd`)
		require.NoError(t, err)
		require.NoError(t, conn.Close())

		cfg := config.Config{
			DataDir: dir,
			DBPath:  dbPath,
			RawSync: config.RawSyncConfig{Hosted: true},
		}
		_, err = openExportReadOnlyDB(t.Context(), cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Disable [raw_sync] hosted")

		// Verify the upgradeable column is still absent.
		verifyConn, err := sql.Open("agentsview_archive_sqlite3", dbPath)
		require.NoError(t, err)
		defer verifyConn.Close()
		var count int
		require.NoError(t, verifyConn.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name='start_cwd'`).Scan(&count))
		assert.Zero(t, count)
	})

	t.Run("recordLaunchParent returns immediately without queuing pending file", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dir)
		t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")

		cmd := newMemoryCommand()
		start := time.Now()
		err := recordLaunchParent(t.Context(), cmd, "claude:child", "claude:parent", start)
		require.NoError(t, err)

		_, err = os.Stat(service.PendingLauncherPath(dir, "claude:child"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("shouldReplaceForLookup keeps temporary no-sync hosted daemon", func(t *testing.T) {
		idle := 5 * time.Minute
		rt := &DaemonRuntime{
			Record:      daemon.RuntimeRecord{Version: version},
			NoSync:      true,
			IdleTimeout: &idle,
		}
		cfg := &config.Config{
			CollectOnNoSync: true,
			DBPath:          filepath.Join(t.TempDir(), "sessions.db"),
			RawSync:         config.RawSyncConfig{Hosted: true},
		}
		assert.False(t, shouldReplaceForLookup(t.Context(), cfg, rt))
	})

	t.Run("blockHostedReplicaRead disables direct replica query encoder", func(t *testing.T) {
		store := &hostedFakeReplicaVectorStore{}
		cfg := config.Config{RawSync: config.RawSyncConfig{Hosted: true}}
		assert.True(t, blockHostedReplicaRead(cfg, store))
		assert.Equal(t, config.ErrHostedRawMode.Error(), store.reason)
	})
}

type hostedFakeReplicaVectorStore struct {
	storage.ReplicaStore
	reason string
}

func (f *hostedFakeReplicaVectorStore) SetSemanticUnavailableReason(reason string) {
	f.reason = reason
}

func (f *hostedFakeReplicaVectorStore) SetVectorSearcher(db.VectorSearcher) {}

func TestHostedQueryBackendAppliesNoSyncWarningAndFallbackPricing(t *testing.T) {
	t.Run("daemon session usage forces no_sync and skips wait", func(t *testing.T) {
		var syncCalls atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				syncCalls.Add(1)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer ts.Close()

		backend := daemonArchiveQueryBackend{
			tr:     transport{Mode: transportHTTP, URL: ts.URL},
			noSync: true,
			hosted: true,
		}
		out, code, err := backend.SessionUsage(t.Context(), sessionUsageQuery{
			SessionID: "claude:missing",
			Wait:      true,
		})
		require.NoError(t, err)
		assert.Equal(t, tokenUseExitNotFound, code)
		assert.Nil(t, out)
		assert.Zero(t, syncCalls.Load())
	})

	t.Run("offline hosted usage applies bundled pricing when model_pricing is empty", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "sessions.db")
		seedHostedArchive(t, dbPath)

		// Empty model_pricing to confirm hosted reads use bundled pricing in memory
		// without writing to model_pricing.
		conn, err := sql.Open("agentsview_archive_sqlite3", dbPath)
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(), `DELETE FROM model_pricing`)
		require.NoError(t, err)
		require.NoError(t, conn.Close())

		cfg := config.Config{
			DataDir: dir,
			DBPath:  dbPath,
			RawSync: config.RawSyncConfig{Hosted: true},
		}
		backend, cleanup, err := resolveArchiveQueryBackendWithConfig(t.Context(), cfg, archiveQueryPolicy{Offline: true})
		require.NoError(t, err)
		defer cleanup()

		report, err := backend.DailyUsage(t.Context(), dailyUsageQuery{
			Filter: usagedb.UsageFilter{From: "2026-05-01", To: "2026-05-31", Timezone: "UTC"},
		})
		require.NoError(t, err)
		assert.Positive(t, report.Totals.TotalCost.Microdollars)

		verifyConn, err := sql.Open("agentsview_archive_sqlite3", dbPath)
		require.NoError(t, err)
		defer verifyConn.Close()
		var pricingRows int
		require.NoError(t, verifyConn.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM model_pricing`).Scan(&pricingRows))
		assert.Zero(t, pricingRows)
	})
}

func TestHostedRawSyncStatusCoverageWarningsAndBackfillConfigErrors(t *testing.T) {
	t.Run("status lists S3 and active unsupported providers only", func(t *testing.T) {
		clearConfiguredAgentEnvVars(t)
		t.Setenv("CODEBUDDY_CONFIG_DIR", "")
		dir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dir)
		t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")
		isolateDefaultAgentDirs(t, t.TempDir())
		t.Setenv("T3CODE_HOME", t.TempDir())

		// Configure an S3 root on claude (which normally supports raw capture).
		configBody := "claude_project_dirs = [\"s3://bucket/claude\"]\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(configBody), 0o600))

		var out bytes.Buffer
		require.NoError(t, runRawSyncStatus(t.Context(), &out))
		var status struct {
			UnsupportedEnabledProviders []string `json:"unsupported_enabled_providers"`
		}
		require.NoError(t, json.Unmarshal(out.Bytes(), &status))
		assert.Equal(t, []string{string(parser.AgentClaude)}, status.UnsupportedEnabledProviders)

		// Without gaps, key is omitted.
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("claude_project_dirs = []\n"), 0o600))
		out.Reset()
		require.NoError(t, runRawSyncStatus(t.Context(), &out))
		assert.NotContains(t, out.String(), "unsupported_enabled_providers")
	})

	t.Run("hostedCoverageWarning reports archive attachments and remote hosts", func(t *testing.T) {
		cfg := config.Config{
			ArchiveSources: []config.ArchiveSource{{}},
			RemoteHosts:    []config.RemoteHost{{Host: "remote.example"}},
		}
		warning := hostedCoverageWarning(cfg)
		assert.Contains(t, warning, "archive attachments and remote host sync")
	})

	t.Run("raw-sync backfill surfaces invalid hosted env and config errors", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dir)
		t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "not-a-bool")

		var out bytes.Buffer
		err := runRawSyncBackfill(t.Context(), &out, rawSyncBackfillConfig{}, "")
		require.ErrorIs(t, err, config.ErrRawSyncHostedEnv)

		t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[raw_sync]\nhostd = true\n"), 0o600))
		err = runRawSyncBackfill(t.Context(), &out, rawSyncBackfillConfig{}, "")
		require.ErrorIs(t, err, config.ErrRawSyncConfig)
	})
}
