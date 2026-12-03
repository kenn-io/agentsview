package remotesync

import (
	"compress/gzip"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type remoteOriginFixture struct {
	root          string
	mainRepo      string
	worktreeDir   string
	libRepo       string
	claudeDir     string
	sessionPath   string
	rawSessionID  string
	remoteInstall string
}

func createRemoteOriginFixture(t *testing.T) remoteOriginFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	mainRepo := filepath.Join(root, "code", "demo-app")
	require.NoError(t, os.MkdirAll(filepath.Join(mainRepo, ".git", "worktrees", "feat-auth"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(mainRepo, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/example/demo-app.git\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(mainRepo, ".git", "HEAD"),
		[]byte("ref: refs/heads/main\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(mainRepo, ".git", "worktrees", "feat-auth", "commondir"),
		[]byte("../..\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(mainRepo, ".git", "worktrees", "feat-auth", "HEAD"),
		[]byte("ref: refs/heads/feat/auth\n"),
		0o644,
	))

	worktreeDir := filepath.Join(root, "worktrees", "feat-auth")
	require.NoError(t, os.MkdirAll(worktreeDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(worktreeDir, ".git"),
		[]byte("gitdir: "+filepath.Join(mainRepo, ".git", "worktrees", "feat-auth")+"\n"),
		0o644,
	))

	libRepo := filepath.Join(root, "code", "demo-lib")
	require.NoError(t, os.MkdirAll(filepath.Join(libRepo, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(libRepo, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/example/demo-lib.git\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(libRepo, ".git", "HEAD"),
		[]byte("ref: refs/heads/main\n"),
		0o644,
	))
	libFile := filepath.Join(libRepo, "helper.go")
	require.NoError(t, os.WriteFile(libFile, []byte("package demolib\n"), 0o644))

	claudeDir := filepath.Join(root, "claude-projects")
	const rawSessionID = "019eb791-cf7d-75c1-8439-9ed74c1229f1"
	sessionPath := filepath.Join(claudeDir, "encoded-worktree", rawSessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
	content := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("check demo-app status", "2026-07-28T12:00:00Z", worktreeDir),
		testjsonl.ClaudeAssistantJSON([]map[string]any{
			{"type": "text", "text": "Looking at demo-app first."},
		}, "2026-07-28T12:01:00Z"),
		testjsonl.ClaudeUserJSON("now check demo-lib helper", "2026-07-28T12:02:00Z", worktreeDir),
		testjsonl.ClaudeAssistantJSON([]map[string]any{
			{"type": "tool_use", "id": "tool-lib-1", "name": "Read", "input": map[string]any{"file_path": libFile}},
		}, "2026-07-28T12:03:00Z"),
	)
	require.NoError(t, os.WriteFile(sessionPath, []byte(content), 0o644))

	return remoteOriginFixture{
		root:          root,
		mainRepo:      mainRepo,
		worktreeDir:   worktreeDir,
		libRepo:       libRepo,
		claudeDir:     claudeDir,
		sessionPath:   sessionPath,
		rawSessionID:  rawSessionID,
		remoteInstall: "11223344556677889900aabbccddeeff",
	}
}

func startRemoteOriginServer(
	t *testing.T,
	cfg config.Config,
	remoteDB *db.DB,
	advertiseOriginMetadata bool,
	originCalls *int,
) *httptest.Server {
	t.Helper()
	srv := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			targets, err := ResolveTargets(r.Context(), cfg)
			if !assert.NoError(t, err) {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			targets.OriginMetadata = advertiseOriginMetadata
			body, err := json.Marshal(targets)
			if !assert.NoError(t, err) {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		case "/api/v1/remote-sync/manifest":
			var req TargetSet
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
				http.Error(w, "bad manifest request", http.StatusBadRequest)
				return
			}
			manifest, err := ServeManifest(r.Context(), cfg, req)
			if !assert.NoError(t, err) {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			assert.NoError(t, json.MarshalWrite(gz, manifest))
			assert.NoError(t, gz.Close())
		case "/api/v1/remote-sync/origin-metadata":
			if originCalls != nil {
				*originCalls++
			}
			if !advertiseOriginMetadata {
				http.NotFound(w, r)
				return
			}
			var req OriginMetadataRequest
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
				http.Error(w, "bad origin metadata request", http.StatusBadRequest)
				return
			}
			meta, err := ServeOriginMetadata(r.Context(), cfg, remoteDB, req)
			if !assert.NoError(t, err) {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			assert.NoError(t, json.MarshalWrite(gz, meta))
			assert.NoError(t, gz.Close())
		case "/api/v1/remote-sync/archive":
			var req ArchiveRequest
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
				http.Error(w, "bad archive request", http.StatusBadRequest)
				return
			}
			plan, err := PlanArchive(r.Context(), cfg, req)
			if !assert.NoError(t, err) {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/x-tar")
			assert.NoError(t, plan.Write(r.Context(), w))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func assertCollectorSessionOriginPreserved(t *testing.T, collectorDB *db.DB, host, rawSessionID, wantMainRepo string) {
	t.Helper()
	storedID := host + "~" + rawSessionID
	sess, err := collectorDB.GetSessionFull(t.Context(), storedID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "demo_app", sess.Project)

	var snapProject, snapRemote, snapRepoPath, snapWorktreeRel string
	require.NoError(t, collectorDB.Reader().QueryRowContext(t.Context(), `
		SELECT project, git_remote, repository_path, worktree_relationship
		FROM session_project_identity_snapshots
		WHERE session_id = ?`, storedID).Scan(&snapProject, &snapRemote, &snapRepoPath, &snapWorktreeRel))
	assert.Equal(t, "demo_app", snapProject)
	assert.Equal(t, "https://github.com/example/demo-app.git", snapRemote)
	assert.Equal(t, wantMainRepo, snapRepoPath)
	assert.Equal(t, string(export.WorktreeLinked), snapWorktreeRel)

	rows, err := collectorDB.Reader().QueryContext(t.Context(), `
		SELECT repository_touches
		FROM tool_calls
		WHERE session_id = ? AND repository_touches IS NOT NULL AND repository_touches != ''`, storedID)
	require.NoError(t, err)
	defer rows.Close()
	var touches []export.ProjectReference
	for rows.Next() {
		var raw string
		require.NoError(t, rows.Scan(&raw))
		var decoded []export.ProjectReference
		require.NoError(t, json.Unmarshal([]byte(raw), &decoded))
		touches = append(touches, decoded...)
	}
	require.NoError(t, rows.Err())
	require.Len(t, touches, 1)
	require.NotNil(t, touches[0].Identity)
	assert.Equal(t, "github.com/example/demo-lib", touches[0].Identity.NormalizedRemote)
}

func TestRemoteSyncPreservesDBBackedOriginMetadataDeletedWorktreeAndExport(t *testing.T) {
	fx := createRemoteOriginFixture(t)

	remoteDBPath := filepath.Join(fx.root, "remote.db")
	remoteDB := dbtest.OpenTestDBAt(t, remoteDBPath)
	require.NoError(t, remoteDB.ConfigureArtifactLocalMachine(t.Context(), fx.remoteInstall))

	remoteEngine := syncpkg.NewEngine(t.Context(), remoteDB, syncpkg.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {fx.claudeDir},
		},
		Machine: "local",
	})
	remoteStats := remoteEngine.SyncAll(t.Context(), nil)
	remoteEngine.Close()
	require.Equal(t, 1, remoteStats.Synced)
	require.Zero(t, remoteStats.Failed)

	// Insert a third-party synced session into the remote archive; it must
	// never be published as originating from this remote host.
	require.NoError(t, remoteDB.UpsertSession(t.Context(), db.Session{
		ID:      "thirdparty~sess-1",
		Project: "thirdparty_project",
		Machine: "thirdparty",
		Agent:   "claude",
		Cwd:     "/other/thirdparty",
	}))
	require.NoError(t, remoteDB.UpsertProjectIdentityObservation(t.Context(), export.ProjectIdentityObservation{
		SessionID:            "thirdparty~sess-1",
		Project:              "thirdparty_project",
		Machine:              "thirdparty",
		RootPath:             "/other/thirdparty",
		GitRemote:            "https://github.com/example/thirdparty.git",
		WorktreeRelationship: export.WorktreeMain,
		RemoteResolution:     export.ProjectResolutionResolved,
		RemoteCandidateCount: 1,
		ObservedAt:           time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC),
	}))

	// Delete the linked worktree and lib checkout on the remote after the
	// remote synced its own archive; DB-backed origin metadata must still
	// preserve both the worktree attribution and cross-repo tool touches.
	require.NoError(t, os.RemoveAll(fx.worktreeDir))
	require.NoError(t, os.RemoveAll(fx.libRepo))

	remoteCfg := config.Config{
		DataDir:        fx.root,
		DBPath:         remoteDBPath,
		InstallationID: fx.remoteInstall,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {fx.claudeDir},
		},
	}

	var originCalls int
	srv := startRemoteOriginServer(t, remoteCfg, remoteDB, true, &originCalls)

	collectorDir := t.TempDir()
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))
	require.NoError(t, collectorDB.ConfigureArtifactLocalMachine(t.Context(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))

	prepared, err := RemoteSync{
		Host:    "workbox",
		Source:  HTTPSource{URL: srv.URL},
		DataDir: collectorDir,
		DB:      collectorDB,
	}.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })

	stats, err := prepared.ImportActive(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, stats.SessionsSynced)
	assert.Equal(t, 1, originCalls)
	assertCollectorSessionOriginPreserved(t, collectorDB, "workbox", fx.rawSessionID, fx.mainRepo)

	// Verify third-party remote host metadata was NOT leaked into cache.
	require.NotNil(t, prepared.originMetadata)
	_, leakedSession := prepared.originMetadata.Sessions["thirdparty~sess-1"]
	assert.False(t, leakedSession)
	_, leakedPath := prepared.originMetadata.Paths["/other/thirdparty"]
	assert.False(t, leakedPath)

	// Verify schema 8 --by-machine export reports both demo-app and demo-lib
	// under the remote's installation ID with real git remotes.
	day, err := collectorDB.ExportReportingDay(t.Context(), db.ReportingExportOptions{
		ByMachine:     true,
		Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
		Now:           time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC),
		SchemaVersion: 8,
	})
	require.NoError(t, err)
	require.True(t, day.HasData)
	hour := day.Hours[12]
	remotePart, ok := hour.Machines[fx.remoteInstall]
	require.True(t, ok, "expected remote installation %s in machines map: %v", fx.remoteInstall, hour.Machines)
	require.NotNil(t, remotePart.Joint)
	foundRemotes := map[string]bool{}
	for _, proj := range remotePart.Joint.Projects {
		if proj.Identity != nil && proj.Identity.NormalizedRemote != "" {
			foundRemotes[proj.Identity.NormalizedRemote] = true
		}
	}
	assert.True(t, foundRemotes["github.com/example/demo-app"], "missing demo-app in %v", foundRemotes)
	assert.True(t, foundRemotes["github.com/example/demo-lib"], "missing demo-lib in %v", foundRemotes)

	// Verify offline RebuildContributor preserves origin metadata after the
	// remote server is stopped and in-memory metadata is cleared.
	srv.Close()
	prepared.originMetadata = nil
	rebuildDB := dbtest.OpenTestDBAt(t, filepath.Join(t.TempDir(), "rebuild.db"))
	contributor, err := prepared.RebuildContributor(t.Context())
	require.NoError(t, err)
	rebuildEngine := syncpkg.NewEngine(t.Context(), rebuildDB, syncpkg.EngineConfig{})
	t.Cleanup(rebuildEngine.Close)
	rebuildStats, err := rebuildEngine.ResyncAllWithOptions(t.Context(), nil, syncpkg.RebuildOptions{
		Contributors: []syncpkg.RebuildContributor{contributor},
	})
	require.NoError(t, err)
	require.False(t, rebuildStats.Aborted, "%v", rebuildStats.Warnings)
	require.Zero(t, rebuildStats.Failed)
	assertCollectorSessionOriginPreserved(t, rebuildDB, "workbox", fx.rawSessionID, fx.mainRepo)
}

func TestRemoteSyncOriginMetadataCatchesUpExistingArchiveWhenMirrorIsIdle(t *testing.T) {
	fx := createRemoteOriginFixture(t)

	remoteDBPath := filepath.Join(fx.root, "remote.db")
	remoteDB := dbtest.OpenTestDBAt(t, remoteDBPath)
	require.NoError(t, remoteDB.ConfigureArtifactLocalMachine(t.Context(), fx.remoteInstall))

	remoteEngine := syncpkg.NewEngine(t.Context(), remoteDB, syncpkg.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {fx.claudeDir},
		},
		Machine: "local",
	})
	remoteStats := remoteEngine.SyncAll(t.Context(), nil)
	remoteEngine.Close()
	require.Equal(t, 1, remoteStats.Synced)

	remoteCfg := config.Config{
		DataDir:        fx.root,
		DBPath:         remoteDBPath,
		InstallationID: fx.remoteInstall,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {fx.claudeDir},
		},
	}

	// Sync 1: older remote without OriginMetadata capability.
	var oldCalls int
	oldSrv := startRemoteOriginServer(t, remoteCfg, remoteDB, false, &oldCalls)

	collectorDir := t.TempDir()
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))

	prep1, err := RemoteSync{
		Host:    "workbox",
		Source:  HTTPSource{URL: oldSrv.URL},
		DataDir: collectorDir,
		DB:      collectorDB,
	}.Prepare(t.Context())
	require.NoError(t, err)
	stats1, err := prep1.ImportActive(t.Context())
	require.NoError(t, err)
	require.NoError(t, prep1.Close())
	require.Equal(t, 1, stats1.SessionsSynced)
	assert.Zero(t, oldCalls, "collector must skip origin-metadata when remote does not advertise it")

	storedID := "workbox~" + fx.rawSessionID
	sessBefore, err := collectorDB.GetSessionFull(t.Context(), storedID)
	require.NoError(t, err)
	require.NotNil(t, sessBefore)
	assert.Equal(t, "feat_auth", sessBefore.Project, "without origin metadata, linked worktree falls back to folder basename")

	// Sync 2: upgraded remote advertises OriginMetadata, with 0 transcript changes.
	var newCalls int
	newSrv := startRemoteOriginServer(t, remoteCfg, remoteDB, true, &newCalls)
	prep2, err := RemoteSync{
		Host:    "workbox",
		Source:  HTTPSource{URL: newSrv.URL},
		DataDir: collectorDir,
		DB:      collectorDB,
	}.Prepare(t.Context())
	require.NoError(t, err)
	stats2, err := prep2.ImportActive(t.Context())
	require.NoError(t, err)
	require.NoError(t, prep2.Close())
	assert.Zero(t, stats2.SessionsSynced, "idle mirror does not reparse transcript files")
	assert.Equal(t, 1, newCalls)
	assertCollectorSessionOriginPreserved(t, collectorDB, "workbox", fx.rawSessionID, fx.mainRepo)
}

func TestRemoteSyncOriginMetadataLiveFallbackWithoutRemoteDB(t *testing.T) {
	fx := createRemoteOriginFixture(t)

	// Remote has no SQLite database on disk (headless SSH / --no-sync mode).
	remoteCfg := config.Config{
		DataDir:        fx.root,
		DBPath:         filepath.Join(fx.root, "missing.db"),
		InstallationID: fx.remoteInstall,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {fx.claudeDir},
		},
	}

	var originCalls int
	srv := startRemoteOriginServer(t, remoteCfg, nil, true, &originCalls)

	collectorDir := t.TempDir()
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))

	prepared, err := RemoteSync{
		Host:    "workbox",
		Source:  HTTPSource{URL: srv.URL},
		DataDir: collectorDir,
		DB:      collectorDB,
	}.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })

	stats, err := prepared.ImportActive(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, stats.SessionsSynced)
	assert.GreaterOrEqual(t, originCalls, 2, "initial DB check plus live path resolution")
	assertCollectorSessionOriginPreserved(t, collectorDB, "workbox", fx.rawSessionID, fx.mainRepo)

	// Confirm the missing DB file was never created on the remote.
	_, statErr := os.Stat(remoteCfg.DBPath)
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}
