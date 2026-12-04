package remotesync

import (
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	"go.kenn.io/agentsview/internal/worktree"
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

func writeTestGitRepo(t *testing.T, dir, remoteURL, branch string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
	var cfg string
	if remoteURL != "" {
		cfg = "[remote \"origin\"]\n\turl = " + remoteURL + "\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "config"), []byte(cfg), 0o644))
	if branch == "" {
		branch = "main"
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/"+branch+"\n"), 0o644))
}

func querySessionSnapshotRemote(t *testing.T, database *db.DB, storedID string) (project, gitRemote string) {
	t.Helper()
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), `
		SELECT project, git_remote
		FROM session_project_identity_snapshots
		WHERE session_id = ?`, storedID).Scan(&project, &gitRemote))
	return project, gitRemote
}

func queryToolCallTouches(t *testing.T, database *db.DB, storedID string) []export.ProjectReference {
	t.Helper()
	rows, err := database.Reader().QueryContext(t.Context(), `
		SELECT repository_touches
		FROM tool_calls
		WHERE session_id = ? AND repository_touches IS NOT NULL AND repository_touches != ''
		ORDER BY id`, storedID)
	require.NoError(t, err)
	defer rows.Close()
	var out []export.ProjectReference
	for rows.Next() {
		var raw string
		require.NoError(t, rows.Scan(&raw))
		var decoded []export.ProjectReference
		require.NoError(t, json.Unmarshal([]byte(raw), &decoded))
		out = append(out, decoded...)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestRemoteSyncOriginMetadataRemoteChangePreservesAuthoritativeOlderSessions(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	repoDir := filepath.Join(root, "code", "shared-checkout")
	writeTestGitRepo(t, repoDir, "https://github.com/example/repo-a.git", "main")

	claudeDir := filepath.Join(root, "claude-projects")
	sess1ID := "019eb791-cf7d-75c1-8439-9ed74c123001"
	sess1Path := filepath.Join(claudeDir, "proj", sess1ID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sess1Path), 0o755))
	require.NoError(t, os.WriteFile(sess1Path, []byte(testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("work on repo a", "2026-07-28T10:00:00Z", repoDir),
		testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "done"}}, "2026-07-28T10:01:00Z"),
	)), 0o644))

	remoteDBPath := filepath.Join(root, "remote.db")
	remoteDB := dbtest.OpenTestDBAt(t, remoteDBPath)
	syncRemote := func() {
		eng := syncpkg.NewEngine(t.Context(), remoteDB, syncpkg.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
			Machine:   "local",
		})
		stats := eng.SyncAll(t.Context(), nil)
		eng.Close()
		require.Zero(t, stats.Failed)
	}
	syncRemote()

	remoteCfg := config.Config{
		DataDir:   root,
		DBPath:    remoteDBPath,
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
	}
	srv := startRemoteOriginServer(t, remoteCfg, remoteDB, true, nil)

	collectorDir := t.TempDir()
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))
	runCollector := func() {
		prep, prepErr := RemoteSync{
			Host:    "workbox",
			Source:  HTTPSource{URL: srv.URL},
			DataDir: collectorDir,
			DB:      collectorDB,
		}.Prepare(t.Context())
		require.NoError(t, prepErr)
		_, impErr := prep.ImportActive(t.Context())
		require.NoError(t, impErr)
		require.NoError(t, prep.Close())
	}
	runCollector()

	_, remote1 := querySessionSnapshotRemote(t, collectorDB, "workbox~"+sess1ID)
	assert.Equal(t, "https://github.com/example/repo-a.git", remote1)

	// Change the checkout's remote from A to B and index a new session on the
	// source. Source retains A on sess1 while sess2 and path observations get B.
	writeTestGitRepo(t, repoDir, "https://github.com/example/repo-b.git", "main")
	sess2ID := "019eb791-cf7d-75c1-8439-9ed74c123002"
	sess2Path := filepath.Join(claudeDir, "proj", sess2ID+".jsonl")
	require.NoError(t, os.WriteFile(sess2Path, []byte(testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("work on repo b", "2026-07-28T11:00:00Z", repoDir),
		testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "done"}}, "2026-07-28T11:01:00Z"),
	)), 0o644))
	syncRemote()

	// Incremental collector sync must assign B to sess2 without overwriting
	// sess1's historical remote A via path-level fallback.
	runCollector()
	_, remote1After := querySessionSnapshotRemote(t, collectorDB, "workbox~"+sess1ID)
	_, remote2After := querySessionSnapshotRemote(t, collectorDB, "workbox~"+sess2ID)
	assert.Equal(t, "https://github.com/example/repo-a.git", remote1After)
	assert.Equal(t, "https://github.com/example/repo-b.git", remote2After)
}

func TestRemoteSyncOriginMetadataStripsCredentialsFromLiveResponseAndCache(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	secretRepo := filepath.Join(root, "code", "secret-repo")
	writeTestGitRepo(t, secretRepo, "https://alice:super-secret-token@github.com/example/secret-repo.git?token=leak#frag", "main")

	claudeDir := filepath.Join(root, "claude-projects")
	sessID := "019eb791-cf7d-75c1-8439-9ed74c123010"
	sessPath := filepath.Join(claudeDir, "proj", sessID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sessPath), 0o755))
	require.NoError(t, os.WriteFile(sessPath, []byte(testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("check secret repo", "2026-07-28T10:00:00Z", secretRepo),
		testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "ok"}}, "2026-07-28T10:01:00Z"),
	)), 0o644))

	remoteCfg := config.Config{
		DataDir:   root,
		DBPath:    filepath.Join(root, "missing.db"),
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
	}

	var capturedResponses []string
	innerSrv := startRemoteOriginServer(t, remoteCfg, nil, true, nil)
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, reqErr := http.NewRequestWithContext(r.Context(), r.Method, innerSrv.URL+r.URL.RequestURI(), r.Body)
		if !assert.NoError(t, reqErr) {
			http.Error(w, reqErr.Error(), http.StatusInternalServerError)
			return
		}
		req.Header = r.Header.Clone()
		resp, doErr := innerSrv.Client().Do(req)
		if !assert.NoError(t, doErr) {
			http.Error(w, doErr.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		raw, readErr := io.ReadAll(resp.Body)
		if !assert.NoError(t, readErr) {
			http.Error(w, readErr.Error(), http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/api/v1/remote-sync/origin-metadata" {
			plain := raw
			if resp.Header.Get("Content-Encoding") == "gzip" {
				gz, gzErr := gzip.NewReader(strings.NewReader(string(raw)))
				if !assert.NoError(t, gzErr) {
					http.Error(w, gzErr.Error(), http.StatusInternalServerError)
					return
				}
				plain, readErr = io.ReadAll(gz)
				if !assert.NoError(t, readErr) {
					_ = gz.Close()
					http.Error(w, readErr.Error(), http.StatusInternalServerError)
					return
				}
				assert.NoError(t, gz.Close())
			}
			capturedResponses = append(capturedResponses, string(plain))
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
	}))
	t.Cleanup(proxySrv.Close)

	collectorDir := t.TempDir()
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))
	prep, err := RemoteSync{
		Host:    "workbox",
		Source:  HTTPSource{URL: proxySrv.URL},
		DataDir: collectorDir,
		DB:      collectorDB,
	}.Prepare(t.Context())
	require.NoError(t, err)
	_, err = prep.ImportActive(t.Context())
	require.NoError(t, err)
	require.NoError(t, prep.Close())

	require.NotEmpty(t, capturedResponses)
	for _, body := range capturedResponses {
		assert.NotContains(t, body, "super-secret-token")
		assert.NotContains(t, body, "alice:")
		assert.NotContains(t, body, "token=leak")
		assert.NotContains(t, body, "#frag")
	}

	cacheBytes, err := os.ReadFile(mirrorOriginMetadataPath(MirrorDir(collectorDir, "workbox")))
	require.NoError(t, err)
	cacheStr := string(cacheBytes)
	assert.NotContains(t, cacheStr, "super-secret-token")
	assert.NotContains(t, cacheStr, "alice:")
	assert.NotContains(t, cacheStr, "token=leak")
	assert.NotContains(t, cacheStr, "#frag")
	assert.Contains(t, cacheStr, "https://github.com/example/secret-repo.git")

	_, gotRemote := querySessionSnapshotRemote(t, collectorDB, "workbox~"+sessID)
	assert.Equal(t, "https://github.com/example/secret-repo.git", gotRemote)
}

func TestRemoteSyncOriginMetadataUsageOnlySourceAndCollector(t *testing.T) {
	t.Run("import from usage-only source preserves deleted checkout touches", func(t *testing.T) {
		fx := createRemoteOriginFixture(t)
		remoteDBPath := filepath.Join(fx.root, "remote-usage.db")
		remoteDB, err := db.OpenWithArchiveContent(t.Context(), remoteDBPath, config.ArchiveContentUsage)
		require.NoError(t, err)
		t.Cleanup(func() { _ = remoteDB.Close() })

		remoteEngine := syncpkg.NewEngine(t.Context(), remoteDB, syncpkg.EngineConfig{
			AgentDirs:      map[parser.AgentType][]string{parser.AgentClaude: {fx.claudeDir}},
			Machine:        "local",
			ArchiveContent: config.ArchiveContentUsage,
		})
		stats := remoteEngine.SyncAll(t.Context(), nil)
		remoteEngine.Close()
		require.Equal(t, 1, stats.Synced)

		// Delete both checkouts on the source after indexing into the usage-only archive.
		require.NoError(t, os.RemoveAll(fx.worktreeDir))
		require.NoError(t, os.RemoveAll(fx.libRepo))

		remoteCfg := config.Config{
			DataDir:   fx.root,
			DBPath:    remoteDBPath,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {fx.claudeDir}},
		}
		srv := startRemoteOriginServer(t, remoteCfg, remoteDB, true, nil)

		collectorDir := t.TempDir()
		collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))
		prep, err := RemoteSync{
			Host:    "workbox",
			Source:  HTTPSource{URL: srv.URL},
			DataDir: collectorDir,
			DB:      collectorDB,
		}.Prepare(t.Context())
		require.NoError(t, err)
		_, err = prep.ImportActive(t.Context())
		require.NoError(t, err)
		require.NoError(t, prep.Close())

		assertCollectorSessionOriginPreserved(t, collectorDB, "workbox", fx.rawSessionID, fx.mainRepo)
	})

	t.Run("catch-up into usage-only collector adds touches without raw tool_use_id", func(t *testing.T) {
		fx := createRemoteOriginFixture(t)
		remoteDBPath := filepath.Join(fx.root, "remote-full.db")
		remoteDB := dbtest.OpenTestDBAt(t, remoteDBPath)
		remoteEngine := syncpkg.NewEngine(t.Context(), remoteDB, syncpkg.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {fx.claudeDir}},
			Machine:   "local",
		})
		stats := remoteEngine.SyncAll(t.Context(), nil)
		remoteEngine.Close()
		require.Equal(t, 1, stats.Synced)

		remoteCfg := config.Config{
			DataDir:   fx.root,
			DBPath:    remoteDBPath,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {fx.claudeDir}},
		}
		oldSrv := startRemoteOriginServer(t, remoteCfg, remoteDB, false, nil)
		newSrv := startRemoteOriginServer(t, remoteCfg, remoteDB, true, nil)

		collectorDir := t.TempDir()
		collectorDB, err := db.OpenWithArchiveContent(
			t.Context(), filepath.Join(collectorDir, "collector-usage.db"), config.ArchiveContentUsage,
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = collectorDB.Close() })

		// Sync 1 without origin metadata: usage-only collector discards touchless calls.
		prep1, err := RemoteSync{
			Host:    "workbox",
			Source:  HTTPSource{URL: oldSrv.URL},
			DataDir: collectorDir,
			DB:      collectorDB,
		}.Prepare(t.Context())
		require.NoError(t, err)
		_, err = prep1.ImportActive(t.Context())
		require.NoError(t, err)
		require.NoError(t, prep1.Close())

		storedID := "workbox~" + fx.rawSessionID
		assert.Empty(t, queryToolCallTouches(t, collectorDB, storedID))

		// Sync 2 on idle mirror with origin metadata: catch-up populates touches
		// without persisting the raw tool_use_id in the usage-only archive.
		prep2, err := RemoteSync{
			Host:    "workbox",
			Source:  HTTPSource{URL: newSrv.URL},
			DataDir: collectorDir,
			DB:      collectorDB,
		}.Prepare(t.Context())
		require.NoError(t, err)
		_, err = prep2.ImportActive(t.Context())
		require.NoError(t, err)
		require.NoError(t, prep2.Close())

		touches := queryToolCallTouches(t, collectorDB, storedID)
		require.Len(t, touches, 1)
		assert.Equal(t, "github.com/example/demo-lib", touches[0].Identity.NormalizedRemote)

		var storedToolUseID string
		require.NoError(t, collectorDB.Reader().QueryRowContext(t.Context(), `
			SELECT COALESCE(tool_use_id, '') FROM tool_calls
			WHERE session_id = ? AND repository_touches IS NOT NULL LIMIT 1`, storedID).Scan(&storedToolUseID))
		assert.NotEqual(t, "tool-lib-1", storedToolUseID)
		assert.True(t, storedToolUseID == "" || strings.HasPrefix(storedToolUseID, "touch:"))
	})

	t.Run("shifted-ordinal codex catch-up matches unique tool_use_id", func(t *testing.T) {
		collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(t.TempDir(), "collector.db"))
		storedID := "workbox~codex:shifted-1"
		require.NoError(t, collectorDB.UpsertSession(t.Context(), db.Session{
			ID:      storedID,
			Project: "demo_app",
			Machine: "workbox",
			Agent:   string(parser.AgentCodex),
		}))
		require.NoError(t, collectorDB.ReplaceSessionMessages(t.Context(), storedID, []db.Message{
			{SessionID: storedID, Ordinal: 0, Role: "user", Content: "hi"},
			{
				SessionID: storedID, Ordinal: 5, Role: "assistant", Content: "running tool",
				HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					SessionID: storedID, ToolUseID: "call_codex_unique",
					ToolName: "exec_command", Category: "Bash", CallIndex: 0,
				}},
			},
		}))

		libRef := export.ProjectReference{
			DisplayLabel: "demo_lib",
			Resolution:   export.ProjectResolutionResolved,
			Identity: &export.ProjectIdentity{
				Key:              "git_remote:github.com/example/demo-lib",
				Kind:             export.ProjectKindGitRemote,
				NormalizedRemote: "github.com/example/demo-lib",
				RepositoryKey:    "git_remote:github.com/example/demo-lib",
			},
		}
		updated, err := collectorDB.ApplyRemoteOriginMetadata(t.Context(), "workbox", db.RemoteOriginMetadataApply{
			RepositoryTouches: []db.RemoteOriginRepositoryTouch{{
				SessionID:         "codex:shifted-1",
				MessageOrdinal:    2, // shifted relative to collector ordinal 5
				CallIndex:         0,
				ToolUseID:         "call_codex_unique",
				RepositoryTouches: []export.ProjectReference{libRef},
			}},
		})
		require.NoError(t, err)
		assert.Equal(t, 1, updated)
		touches := queryToolCallTouches(t, collectorDB, storedID)
		require.Len(t, touches, 1)
		assert.Equal(t, "github.com/example/demo-lib", touches[0].Identity.NormalizedRemote)
	})
}

type stubOriginMetaSource struct {
	Source
	onOrigin func(ctx context.Context, req OriginMetadataRequest) (OriginMetadataResponse, error)
}

func (s stubOriginMetaSource) OriginMetadata(ctx context.Context, req OriginMetadataRequest) (OriginMetadataResponse, error) {
	return s.onOrigin(ctx, req)
}

func TestRemoteSyncOriginMetadataInterruptedSyncAndInterleavedPathResponses(t *testing.T) {
	t.Run("interrupted sync preserves cached update on subsequent sync with newer delta", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)

		repoA := filepath.Join(root, "code", "repo-a")
		repoB := filepath.Join(root, "code", "repo-b")
		writeTestGitRepo(t, repoA, "https://github.com/example/repo-a.git", "main")
		writeTestGitRepo(t, repoB, "https://github.com/example/repo-b.git", "main")

		claudeDir := filepath.Join(root, "claude-projects")
		sess1ID := "019eb791-cf7d-75c1-8439-9ed74c123021"
		sess2ID := "019eb791-cf7d-75c1-8439-9ed74c123022"
		require.NoError(t, os.MkdirAll(filepath.Join(claudeDir, "p"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "p", sess1ID+".jsonl"), []byte(testjsonl.JoinJSONL(
			testjsonl.ClaudeUserJSON("s1", "2026-07-28T10:00:00Z", repoA),
			testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "ok"}}, "2026-07-28T10:01:00Z"),
		)), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "p", sess2ID+".jsonl"), []byte(testjsonl.JoinJSONL(
			testjsonl.ClaudeUserJSON("s2", "2026-07-28T10:02:00Z", repoB),
			testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "ok"}}, "2026-07-28T10:03:00Z"),
		)), 0o644))

		remoteDBPath := filepath.Join(root, "remote.db")
		remoteDB := dbtest.OpenTestDBAt(t, remoteDBPath)
		eng := syncpkg.NewEngine(t.Context(), remoteDB, syncpkg.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
			Machine:   "local",
		})
		stats := eng.SyncAll(t.Context(), nil)
		eng.Close()
		require.Equal(t, 2, stats.Synced)

		remoteCfg := config.Config{
			DataDir:   root,
			DBPath:    remoteDBPath,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		}
		srv := startRemoteOriginServer(t, remoteCfg, remoteDB, true, nil)

		collectorDir := t.TempDir()
		collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))

		// Sync 1: baseline succeeds.
		prep1, err := RemoteSync{Host: "workbox", Source: HTTPSource{URL: srv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
		require.NoError(t, err)
		_, err = prep1.ImportActive(t.Context())
		require.NoError(t, err)
		require.NoError(t, prep1.Close())

		// Update 2: reassign sess1 on source, Prepare caches it, then cancel before ImportActive!
		_, err = remoteDB.AssignSessionProject(t.Context(), sess1ID, "reassigned_s1")
		require.NoError(t, err)
		prep2, err := RemoteSync{Host: "workbox", Source: HTTPSource{URL: srv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
		require.NoError(t, err)
		require.NoError(t, prep2.Close()) // simulate interruption before ImportActive

		// Update 3: reassign sess2 on source before retry.
		_, err = remoteDB.AssignSessionProject(t.Context(), sess2ID, "reassigned_s2")
		require.NoError(t, err)

		// Sync 3: retry must apply BOTH cached update 2 and fresh update 3.
		prep3, err := RemoteSync{Host: "workbox", Source: HTTPSource{URL: srv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
		require.NoError(t, err)
		_, err = prep3.ImportActive(t.Context())
		require.NoError(t, err)
		require.NoError(t, prep3.Close())

		s1, err := collectorDB.GetSessionFull(t.Context(), "workbox~"+sess1ID)
		require.NoError(t, err)
		s2, err := collectorDB.GetSessionFull(t.Context(), "workbox~"+sess2ID)
		require.NoError(t, err)
		assert.Equal(t, "reassigned_s1", s1.Project)
		assert.Equal(t, "reassigned_s2", s2.Project)
	})

	t.Run("interleaved session and touch updates on path response are applied", func(t *testing.T) {
		fx := createRemoteOriginFixture(t)
		remoteDBPath := filepath.Join(fx.root, "remote.db")
		remoteDB := dbtest.OpenTestDBAt(t, remoteDBPath)
		eng := syncpkg.NewEngine(t.Context(), remoteDB, syncpkg.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {fx.claudeDir}},
			Machine:   "local",
		})
		stats := eng.SyncAll(t.Context(), nil)
		eng.Close()
		require.Equal(t, 1, stats.Synced)

		// Add a second session transcript on disk that is NOT in remoteDB yet,
		// so the collector must make a follow-up path resolution request.
		extraRepo := filepath.Join(fx.root, "code", "extra-repo")
		writeTestGitRepo(t, extraRepo, "https://github.com/example/extra-repo.git", "main")
		sess2ID := "019eb791-cf7d-75c1-8439-9ed74c123025"
		require.NoError(t, os.WriteFile(filepath.Join(fx.claudeDir, "encoded-worktree", sess2ID+".jsonl"), []byte(testjsonl.JoinJSONL(
			testjsonl.ClaudeUserJSON("extra", "2026-07-28T13:00:00Z", extraRepo),
			testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "ok"}}, "2026-07-28T13:01:00Z"),
		)), 0o644))

		remoteCfg := config.Config{
			DataDir:   fx.root,
			DBPath:    remoteDBPath,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {fx.claudeDir}},
		}
		srv := startRemoteOriginServer(t, remoteCfg, remoteDB, true, nil)

		collectorDir := t.TempDir()
		collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))

		// Sync 1 baseline.
		prep1, err := RemoteSync{Host: "workbox", Source: HTTPSource{URL: srv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
		require.NoError(t, err)
		_, err = prep1.ImportActive(t.Context())
		require.NoError(t, err)
		require.NoError(t, prep1.Close())

		// Add a third transcript to trigger a delta scan + path probe on Sync 2,
		// and mutate remoteDB right between the initial OriginMetadata call and
		// the follow-up Paths call.
		sess3ID := "019eb791-cf7d-75c1-8439-9ed74c123026"
		require.NoError(t, os.WriteFile(filepath.Join(fx.claudeDir, "encoded-worktree", sess3ID+".jsonl"), []byte(testjsonl.JoinJSONL(
			testjsonl.ClaudeUserJSON("extra 3", "2026-07-28T14:00:00Z", extraRepo),
			testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "ok"}}, "2026-07-28T14:01:00Z"),
		)), 0o644))

		httpSrc := HTTPSource{URL: srv.URL}
		calls := 0
		wrapped := stubOriginMetaSource{
			Source: httpSrc,
			onOrigin: func(ctx context.Context, req OriginMetadataRequest) (OriginMetadataResponse, error) {
				calls++
				if calls == 2 && len(req.Paths) > 0 {
					_, assignErr := remoteDB.AssignSessionProject(ctx, fx.rawSessionID, "interleaved_project")
					require.NoError(t, assignErr)
				}
				return httpSrc.OriginMetadata(ctx, req)
			},
		}

		prep2, err := RemoteSync{Host: "workbox", Source: wrapped, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
		require.NoError(t, err)
		_, err = prep2.ImportActive(t.Context())
		require.NoError(t, err)
		require.NoError(t, prep2.Close())
		assert.GreaterOrEqual(t, calls, 2)

		s1, err := collectorDB.GetSessionFull(t.Context(), "workbox~"+fx.rawSessionID)
		require.NoError(t, err)
		assert.Equal(t, "interleaved_project", s1.Project)
	})
}

func TestRemoteSyncOriginMetadataIdleCatchUpAndLiveFallbackEdgeCases(t *testing.T) {
	t.Run("dbless idle catch-up repairs existing tool calls and subsequent idle skips mirror reparse", func(t *testing.T) {
		fx := createRemoteOriginFixture(t)
		remoteCfg := config.Config{
			DataDir:   fx.root,
			DBPath:    filepath.Join(fx.root, "missing.db"),
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {fx.claudeDir}},
		}
		oldSrv := startRemoteOriginServer(t, remoteCfg, nil, false, nil)

		var recordedReqs []OriginMetadataRequest
		delegate := startRemoteOriginServer(t, remoteCfg, nil, true, nil)
		newSrv := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/remote-sync/origin-metadata" {
				var req OriginMetadataRequest
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				recordedReqs = append(recordedReqs, req)
				meta, err := ServeOriginMetadata(r.Context(), remoteCfg, nil, req)
				if !assert.NoError(t, err) {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.MarshalWrite(w, meta))
				return
			}
			proxyReq, err := http.NewRequestWithContext(r.Context(), r.Method, delegate.URL+r.URL.RequestURI(), r.Body)
			if !assert.NoError(t, err) {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			proxyReq.Header = r.Header.Clone()
			resp, err := delegate.Client().Do(proxyReq)
			if !assert.NoError(t, err) {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			for k, vals := range resp.Header {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}))
		t.Cleanup(newSrv.Close)

		collectorDir := t.TempDir()
		collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))

		// Sync 1 without origin metadata: imports session & call without touches.
		prep1, err := RemoteSync{Host: "workbox", Source: HTTPSource{URL: oldSrv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
		require.NoError(t, err)
		_, err = prep1.ImportActive(t.Context())
		require.NoError(t, err)
		require.NoError(t, prep1.Close())
		assert.Empty(t, queryToolCallTouches(t, collectorDB, "workbox~"+fx.rawSessionID))

		// Sync 2 on idle mirror WITH origin metadata: repairs BOTH session identity
		// and existing tool-call repository_touches without reparsing for import.
		prep2, err := RemoteSync{Host: "workbox", Source: HTTPSource{URL: newSrv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
		require.NoError(t, err)
		stats2, err := prep2.ImportActive(t.Context())
		require.NoError(t, err)
		require.NoError(t, prep2.Close())
		assert.Zero(t, stats2.SessionsSynced)
		assertCollectorSessionOriginPreserved(t, collectorDB, "workbox", fx.rawSessionID, fx.mainRepo)

		cacheAfter2 := loadOriginMetadataCache(MirrorDir(collectorDir, "workbox"))
		assert.True(t, cacheAfter2.MirrorScanned)

		// Sync 3 on idle mirror: MirrorScanned is persisted, so no path probes
		// or mirror rescans occur (only the single lightweight DB check).
		recordedReqs = nil
		prep3, err := RemoteSync{Host: "workbox", Source: HTTPSource{URL: newSrv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
		require.NoError(t, err)
		_, err = prep3.ImportActive(t.Context())
		require.NoError(t, err)
		require.NoError(t, prep3.Close())
		require.Len(t, recordedReqs, 1)
		assert.Empty(t, recordedReqs[0].Paths)
	})

	t.Run("stale remote DB still probes newer sessions and appended tool calls", func(t *testing.T) {
		fx := createRemoteOriginFixture(t)
		remoteDBPath := filepath.Join(fx.root, "remote.db")
		remoteDB := dbtest.OpenTestDBAt(t, remoteDBPath)
		eng := syncpkg.NewEngine(t.Context(), remoteDB, syncpkg.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {fx.claudeDir}},
			Machine:   "local",
		})
		stats := eng.SyncAll(t.Context(), nil)
		eng.Close()
		require.Equal(t, 1, stats.Synced)

		// After remoteDB stops indexing (e.g. SSH-only or --no-sync host):
		// 1. Append a new tool call to the existing session touching extra-lib.
		// 2. Write a brand-new session in a separate repo.
		extraLib := filepath.Join(fx.root, "code", "extra-lib")
		writeTestGitRepo(t, extraLib, "https://github.com/example/extra-lib.git", "main")
		extraFile := filepath.Join(extraLib, "extra.go")
		require.NoError(t, os.WriteFile(extraFile, []byte("package extra\n"), 0o644))

		origBytes, err := os.ReadFile(fx.sessionPath)
		require.NoError(t, err)
		appended := string(origBytes) + testjsonl.JoinJSONL(
			testjsonl.ClaudeUserJSON("also inspect extra-lib", "2026-07-28T12:04:00Z", fx.worktreeDir),
			testjsonl.ClaudeAssistantJSON([]map[string]any{
				{"type": "tool_use", "id": "tool-extra-2", "name": "Read", "input": map[string]any{"file_path": extraFile}},
			}, "2026-07-28T12:05:00Z"),
		)
		require.NoError(t, os.WriteFile(fx.sessionPath, []byte(appended), 0o644))

		newRepo := filepath.Join(fx.root, "code", "brand-new")
		writeTestGitRepo(t, newRepo, "https://github.com/example/brand-new.git", "main")
		sess2ID := "019eb791-cf7d-75c1-8439-9ed74c123030"
		require.NoError(t, os.WriteFile(filepath.Join(fx.claudeDir, "encoded-worktree", sess2ID+".jsonl"), []byte(testjsonl.JoinJSONL(
			testjsonl.ClaudeUserJSON("work on brand new", "2026-07-28T12:10:00Z", newRepo),
			testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "ok"}}, "2026-07-28T12:11:00Z"),
		)), 0o644))

		remoteCfg := config.Config{
			DataDir:   fx.root,
			DBPath:    remoteDBPath,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {fx.claudeDir}},
		}
		srv := startRemoteOriginServer(t, remoteCfg, remoteDB, true, nil)

		collectorDir := t.TempDir()
		collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))
		prep, err := RemoteSync{Host: "workbox", Source: HTTPSource{URL: srv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
		require.NoError(t, err)
		_, err = prep.ImportActive(t.Context())
		require.NoError(t, err)
		require.NoError(t, prep.Close())

		// Session 1 must have BOTH original demo-lib touch (from DB) and newly
		// appended extra-lib touch (from live path probe).
		touches := queryToolCallTouches(t, collectorDB, "workbox~"+fx.rawSessionID)
		remotes := map[string]bool{}
		for _, ref := range touches {
			if ref.Identity != nil {
				remotes[ref.Identity.NormalizedRemote] = true
			}
		}
		assert.True(t, remotes["github.com/example/demo-lib"], "missing demo-lib in %v", remotes)
		assert.True(t, remotes["github.com/example/extra-lib"], "missing extra-lib in %v", remotes)

		// Session 2 (absent from stale remote DB) must resolve live to brand-new.
		_, remote2 := querySessionSnapshotRemote(t, collectorDB, "workbox~"+sess2ID)
		assert.Equal(t, "https://github.com/example/brand-new.git", remote2)
	})

	t.Run("dbless nested checkout revalidation and deleted checkout preservation", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)

		parentRepo := filepath.Join(root, "workspace")
		nestedRepo := filepath.Join(parentRepo, "nested-app")
		writeTestGitRepo(t, parentRepo, "https://github.com/example/parent-repo.git", "main")
		writeTestGitRepo(t, nestedRepo, "https://github.com/example/nested-v1.git", "main")

		claudeDir := filepath.Join(root, "claude-projects")
		require.NoError(t, os.MkdirAll(filepath.Join(claudeDir, "p"), 0o755))
		writeSess := func(id, cwd, ts string) {
			require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "p", id+".jsonl"), []byte(testjsonl.JoinJSONL(
				testjsonl.ClaudeUserJSON("work", ts, cwd),
				testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "ok"}}, ts),
			)), 0o644))
		}

		s1 := "019eb791-cf7d-75c1-8439-9ed74c123041"
		s2 := "019eb791-cf7d-75c1-8439-9ed74c123042"
		s3 := "019eb791-cf7d-75c1-8439-9ed74c123043"
		s4 := "019eb791-cf7d-75c1-8439-9ed74c123044"

		remoteCfg := config.Config{
			DataDir:   root,
			DBPath:    filepath.Join(root, "missing.db"),
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		}
		srv := startRemoteOriginServer(t, remoteCfg, nil, true, nil)

		collectorDir := t.TempDir()
		collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))
		syncCollector := func() {
			prep, prepErr := RemoteSync{Host: "workbox", Source: HTTPSource{URL: srv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
			require.NoError(t, prepErr)
			_, impErr := prep.ImportActive(t.Context())
			require.NoError(t, impErr)
			require.NoError(t, prep.Close())
		}

		// Sync 1: caches parent repo.
		writeSess(s1, parentRepo, "2026-07-28T10:00:00Z")
		syncCollector()
		_, r1 := querySessionSnapshotRemote(t, collectorDB, "workbox~"+s1)
		assert.Equal(t, "https://github.com/example/parent-repo.git", r1)

		// Sync 2: nested checkout inside cached parent MUST be probed and not
		// inherit parent-repo.
		writeSess(s2, nestedRepo, "2026-07-28T11:00:00Z")
		syncCollector()
		_, r2 := querySessionSnapshotRemote(t, collectorDB, "workbox~"+s2)
		assert.Equal(t, "https://github.com/example/nested-v1.git", r2)

		// Sync 3: changing nested checkout's remote revalidates for new session
		// while preserving s2's earlier remote.
		writeTestGitRepo(t, nestedRepo, "https://github.com/example/nested-v2.git", "main")
		writeSess(s3, nestedRepo, "2026-07-28T12:00:00Z")
		syncCollector()
		_, r2After := querySessionSnapshotRemote(t, collectorDB, "workbox~"+s2)
		_, r3 := querySessionSnapshotRemote(t, collectorDB, "workbox~"+s3)
		assert.Equal(t, "https://github.com/example/nested-v1.git", r2After)
		assert.Equal(t, "https://github.com/example/nested-v2.git", r3)

		// Sync 4: deleting nested checkout preserves cached nested-v2 evidence.
		require.NoError(t, os.RemoveAll(nestedRepo))
		writeSess(s4, nestedRepo, "2026-07-28T13:00:00Z")
		syncCollector()
		_, r4 := querySessionSnapshotRemote(t, collectorDB, "workbox~"+s4)
		assert.Equal(t, "https://github.com/example/nested-v2.git", r4)
	})
}

func TestRemoteSyncOriginMetadataIncrementalTouchAndProjectReassignment(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	mainRepo := filepath.Join(root, "code", "demo-app")
	localLib := filepath.Join(root, "code", "local-lib")
	writeTestGitRepo(t, mainRepo, "https://github.com/example/demo-app.git", "main")
	writeTestGitRepo(t, localLib, "", "main") // no Git remote initially
	libFile := filepath.Join(localLib, "lib.go")
	require.NoError(t, os.WriteFile(libFile, []byte("package locallib\n"), 0o644))

	claudeDir := filepath.Join(root, "claude-projects")
	sessAID := "019eb791-cf7d-75c1-8439-9ed74c123051"
	sessAPath := filepath.Join(claudeDir, "p", sessAID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sessAPath), 0o755))
	require.NoError(t, os.WriteFile(sessAPath, []byte(testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("read local lib", "2026-07-28T10:00:00Z", mainRepo),
		testjsonl.ClaudeAssistantJSON([]map[string]any{
			{"type": "tool_use", "id": "call-local-1", "name": "Read", "input": map[string]any{"file_path": libFile}},
		}, "2026-07-28T10:01:00Z"),
	)), 0o644))

	remoteDBPath := filepath.Join(root, "remote.db")
	remoteDB := dbtest.OpenTestDBAt(t, remoteDBPath)
	syncRemote := func() {
		eng := syncpkg.NewEngine(t.Context(), remoteDB, syncpkg.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
			Machine:   "local",
		})
		stats := eng.SyncAll(t.Context(), nil)
		eng.Close()
		require.Zero(t, stats.Failed)
	}
	syncRemote()

	// Insert a rootless local session on source (no cwd / no usable root path).
	sessBID := "019eb791-cf7d-75c1-8439-9ed74c123052"
	require.NoError(t, remoteDB.UpsertSession(t.Context(), db.Session{
		ID:      sessBID,
		Project: "initial_rootless",
		Machine: "local",
		Agent:   "claude",
	}))

	remoteCfg := config.Config{
		DataDir:   root,
		DBPath:    remoteDBPath,
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
	}
	srv := startRemoteOriginServer(t, remoteCfg, remoteDB, true, nil)

	collectorDir := t.TempDir()
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))
	// Pre-populate matching rootless session on collector so catch-up can update it.
	require.NoError(t, collectorDB.UpsertSession(t.Context(), db.Session{
		ID:      "workbox~" + sessBID,
		Project: "initial_rootless",
		Machine: "workbox",
		Agent:   "claude",
	}))

	runCollector := func() {
		prep, prepErr := RemoteSync{Host: "workbox", Source: HTTPSource{URL: srv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
		require.NoError(t, prepErr)
		_, impErr := prep.ImportActive(t.Context())
		require.NoError(t, impErr)
		require.NoError(t, prep.Close())
	}
	runCollector()

	// Verify Sync 1 captured machine_root touch on sessA and initial_rootless on sessB.
	touches1 := queryToolCallTouches(t, collectorDB, "workbox~"+sessAID)
	require.Len(t, touches1, 1)
	assert.Equal(t, export.ProjectKindMachineRoot, touches1[0].Identity.Kind)

	// Now on source (without initializing conversation export and without
	// changing the transcript):
	// 1. Add a Git remote to local-lib and update tool_calls.repository_touches
	//    in place (keeping the same tool_calls.id).
	// 2. Reassign the rootless session's project via AssignSessionProject.
	writeTestGitRepo(t, localLib, "https://github.com/example/upgraded-lib.git", "main")
	scope, err := remoteDB.RepositoryTouchScope(t.Context())
	require.NoError(t, err)
	normLocalLib, ok, err := export.NormalizeRootPath(localLib)
	require.NoError(t, err)
	require.True(t, ok)
	upgradedObs := export.ProjectIdentityObservation{
		Project:              "local_lib",
		Machine:              "local",
		RootPath:             normLocalLib,
		GitRemote:            "https://github.com/example/upgraded-lib.git",
		GitRemoteName:        "origin",
		RepositoryPath:       normLocalLib,
		WorktreeRelationship: export.WorktreeMain,
		RemoteResolution:     export.ProjectResolutionResolved,
		RemoteCandidateCount: 1,
	}
	upgradedRef, ok := export.RepositoryTouchReference(upgradedObs, scope)
	require.True(t, ok)
	fullRef := export.ResolveProjectReferenceFromObservation(upgradedObs, scope)
	upgradedRef.Identity.RootKey = fullRef.Identity.RootKey
	encodedUpgraded, err := json.Marshal([]export.ProjectReference{upgradedRef})
	require.NoError(t, err)
	require.NoError(t, remoteDB.Update(t.Context(), func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(t.Context(),
			`UPDATE tool_calls SET repository_touches = ? WHERE session_id = ? AND tool_use_id = 'call-local-1'`,
			string(encodedUpgraded), sessAID,
		)
		return execErr
	}))

	_, err = remoteDB.AssignSessionProject(t.Context(), sessBID, "reassigned_rootless")
	require.NoError(t, err)

	// Sync 2 on idle mirror must incrementally propagate BOTH the in-place
	// machine_root -> git_remote touch upgrade AND the rootless reassignment.
	runCollector()

	touches2 := queryToolCallTouches(t, collectorDB, "workbox~"+sessAID)
	require.Len(t, touches2, 1)
	assert.Equal(t, export.ProjectKindGitRemote, touches2[0].Identity.Kind)
	assert.Equal(t, "github.com/example/upgraded-lib", touches2[0].Identity.NormalizedRemote)

	sessB, err := collectorDB.GetSessionFull(t.Context(), "workbox~"+sessBID)
	require.NoError(t, err)
	require.NotNil(t, sessB)
	assert.Equal(t, "reassigned_rootless", sessB.Project)
}

func TestRemoteSyncOriginMetadataFailedRetryFetchStillAppliesPendingCache(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	repoA := filepath.Join(root, "code", "repo-a")
	repoB := filepath.Join(root, "code", "repo-b")
	writeTestGitRepo(t, repoA, "https://github.com/example/repo-a.git", "main")
	writeTestGitRepo(t, repoB, "https://github.com/example/repo-b.git", "main")

	claudeDir := filepath.Join(root, "claude-projects")
	sess1ID := "019eb791-cf7d-75c1-8439-9ed74c123061"
	sess2ID := "019eb791-cf7d-75c1-8439-9ed74c123062"
	sess2Path := filepath.Join(claudeDir, "p", sess2ID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Join(claudeDir, "p"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "p", sess1ID+".jsonl"), []byte(testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("s1", "2026-07-28T10:00:00Z", repoA),
		testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "ok"}}, "2026-07-28T10:01:00Z"),
	)), 0o644))
	require.NoError(t, os.WriteFile(sess2Path, []byte(testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("s2", "2026-07-28T10:02:00Z", repoB),
		testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "ok"}}, "2026-07-28T10:03:00Z"),
	)), 0o644))

	remoteDBPath := filepath.Join(root, "remote.db")
	remoteDB := dbtest.OpenTestDBAt(t, remoteDBPath)
	eng := syncpkg.NewEngine(t.Context(), remoteDB, syncpkg.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		Machine:   "local",
	})
	stats := eng.SyncAll(t.Context(), nil)
	eng.Close()
	require.Equal(t, 2, stats.Synced)

	remoteCfg := config.Config{
		DataDir:   root,
		DBPath:    remoteDBPath,
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
	}
	srv := startRemoteOriginServer(t, remoteCfg, remoteDB, true, nil)

	collectorDir := t.TempDir()
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))

	// Sync 1: baseline succeeds.
	prep1, err := RemoteSync{Host: "workbox", Source: HTTPSource{URL: srv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
	require.NoError(t, err)
	_, err = prep1.ImportActive(t.Context())
	require.NoError(t, err)
	require.NoError(t, prep1.Close())

	// Sync 2: source reassigns sess1; Prepare caches it, then aborts before ImportActive.
	_, err = remoteDB.AssignSessionProject(t.Context(), sess1ID, "cached_pending_project")
	require.NoError(t, err)
	prep2, err := RemoteSync{Host: "workbox", Source: HTTPSource{URL: srv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, prep2.Close())

	// Sync 3: sess2 transcript changes while the origin-metadata fetch fails.
	// Pending cached updates for sess1 must still be applied (not acknowledged unapplied).
	origS2, err := os.ReadFile(sess2Path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(sess2Path, []byte(string(origS2)+testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("more work", "2026-07-28T10:04:00Z", repoB),
		testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "done"}}, "2026-07-28T10:05:00Z"),
	)), 0o644))

	httpSrc := HTTPSource{URL: srv.URL}
	failingSrc := stubOriginMetaSource{
		Source: httpSrc,
		onOrigin: func(ctx context.Context, req OriginMetadataRequest) (OriginMetadataResponse, error) {
			return OriginMetadataResponse{}, &StatusError{Code: http.StatusInternalServerError, Status: "500 Internal Server Error"}
		},
	}
	prep3, err := RemoteSync{Host: "workbox", Source: failingSrc, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
	require.NoError(t, err)
	_, err = prep3.ImportActive(t.Context())
	require.NoError(t, err)
	require.NoError(t, prep3.Close())

	s1, err := collectorDB.GetSessionFull(t.Context(), "workbox~"+sess1ID)
	require.NoError(t, err)
	assert.Equal(t, "cached_pending_project", s1.Project)
}

func TestRemoteSyncOriginMetadataPathLookupFailureRetriesOnNextIdleSync(t *testing.T) {
	fx := createRemoteOriginFixture(t)
	remoteCfg := config.Config{
		DataDir:   fx.root,
		DBPath:    filepath.Join(fx.root, "missing.db"),
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {fx.claudeDir}},
	}
	srv := startRemoteOriginServer(t, remoteCfg, nil, true, nil)
	httpSrc := HTTPSource{URL: srv.URL}

	collectorDir := t.TempDir()
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))

	// Sync 1: fail follow-up path resolution. Discovery must stay incomplete
	// (MirrorScanned == false) so the next idle sync retries and repairs attribution.
	failPaths := true
	wrapped := stubOriginMetaSource{
		Source: httpSrc,
		onOrigin: func(ctx context.Context, req OriginMetadataRequest) (OriginMetadataResponse, error) {
			if failPaths && len(req.Paths) > 0 {
				return OriginMetadataResponse{}, &StatusError{Code: http.StatusServiceUnavailable, Status: "503 Service Unavailable"}
			}
			return httpSrc.OriginMetadata(ctx, req)
		},
	}

	prep1, err := RemoteSync{Host: "workbox", Source: wrapped, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
	require.NoError(t, err)
	_, err = prep1.ImportActive(t.Context())
	require.NoError(t, err)
	require.NoError(t, prep1.Close())

	cacheAfter1 := loadOriginMetadataCache(MirrorDir(collectorDir, "workbox"))
	assert.False(t, cacheAfter1.MirrorScanned)
	assert.Empty(t, queryToolCallTouches(t, collectorDB, "workbox~"+fx.rawSessionID))

	// Sync 2 on idle mirror after transient failure clears: repairs session + calls
	// and marks MirrorScanned == true.
	failPaths = false
	prep2, err := RemoteSync{Host: "workbox", Source: wrapped, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
	require.NoError(t, err)
	_, err = prep2.ImportActive(t.Context())
	require.NoError(t, err)
	require.NoError(t, prep2.Close())

	cacheAfter2 := loadOriginMetadataCache(MirrorDir(collectorDir, "workbox"))
	assert.True(t, cacheAfter2.MirrorScanned)
	assertCollectorSessionOriginPreserved(t, collectorDB, "workbox", fx.rawSessionID, fx.mainRepo)
}

func TestRemoteSyncOriginMetadataAuthoritativeCwdClearAndSyncMarker(t *testing.T) {
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(t.TempDir(), "collector.db"))
	const rawID = "cursor-sess-1"
	const storedID = "workbox~" + rawID

	_, err := collectorDB.CreateWorktreeProjectMapping(t.Context(), db.WorktreeProjectMapping{
		Machine:    "workbox",
		PathPrefix: "/old/workspace",
		Layout:     "explicit",
		Project:    "stale_rule_project",
		Enabled:    true,
	})
	require.NoError(t, err)

	require.NoError(t, collectorDB.UpsertSession(t.Context(), db.Session{
		ID:      storedID,
		Project: "stale_rule_project",
		Machine: "workbox",
		Agent:   "cursor",
		Cwd:     "/old/workspace/sub",
	}))
	const oldMarker = "2026-01-01T00:00:00.000Z"
	require.NoError(t, collectorDB.Update(t.Context(), func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(t.Context(), `
			UPDATE sessions
			SET created_at = ?, started_at = ?, ended_at = ?,
			    local_modified_at = ?, file_mtime = NULL
			WHERE id = ?`, oldMarker, oldMarker, oldMarker, oldMarker, storedID)
		return execErr
	}))

	var markerBefore string
	require.NoError(t, collectorDB.Reader().QueryRowContext(t.Context(),
		`SELECT COALESCE(sync_marker, '') FROM sessions WHERE id = ?`, storedID,
	).Scan(&markerBefore))
	assert.Equal(t, oldMarker, markerBefore)

	// Authoritative update clears cwd and sets project without transcript changes.
	n, err := collectorDB.ApplyRemoteOriginMetadata(t.Context(), "workbox", db.RemoteOriginMetadataApply{
		AuthoritativeSessionIDs: map[string]struct{}{rawID: {}},
		Sessions: []db.RemoteOriginSessionIdentity{{
			SessionID: rawID,
			Project:   "cleared_cursor_project",
			Cwd:       "",
		}},
	})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 1)

	sess, err := collectorDB.GetSessionFull(t.Context(), storedID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Empty(t, sess.Cwd)
	assert.Equal(t, "cleared_cursor_project", sess.Project)

	var markerAfter, localModAfter string
	require.NoError(t, collectorDB.Reader().QueryRowContext(t.Context(),
		`SELECT COALESCE(sync_marker, ''), COALESCE(local_modified_at, '') FROM sessions WHERE id = ?`, storedID,
	).Scan(&markerAfter, &localModAfter))
	assert.Greater(t, localModAfter, oldMarker)
	assert.Greater(t, markerAfter, oldMarker)
}

func TestRemoteSyncOriginMetadataSubfolderMappingDoesNotOverwriteRootAlias(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	monoRepo := filepath.Join(root, "code", "monorepo")
	billingDir := filepath.Join(monoRepo, "services", "billing")
	require.NoError(t, os.MkdirAll(billingDir, 0o755))
	writeTestGitRepo(t, monoRepo, "https://github.com/example/monorepo.git", "main")

	claudeDir := filepath.Join(root, "claude-projects")
	require.NoError(t, os.MkdirAll(filepath.Join(claudeDir, "p"), 0o755))
	sBilling := "019eb791-cf7d-75c1-8439-9ed74c123071"
	sRoot := "019eb791-cf7d-75c1-8439-9ed74c123072"
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "p", sBilling+".jsonl"), []byte(testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("billing", "2026-07-28T10:00:00Z", billingDir),
		testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "ok"}}, "2026-07-28T10:01:00Z"),
	)), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(claudeDir, "p", sRoot+".jsonl"), []byte(testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("root", "2026-07-28T11:00:00Z", monoRepo),
		testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "ok"}}, "2026-07-28T11:01:00Z"),
	)), 0o644))

	remoteCfg := config.Config{
		DataDir: root,
		DBPath:  filepath.Join(root, "missing.db"),
		WorktreeMappings: []worktree.Rule{{
			PathPrefix: billingDir,
			Layout:     "explicit",
			Project:    "billing_svc",
		}},
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
	}
	srv := startRemoteOriginServer(t, remoteCfg, nil, true, nil)

	collectorDir := t.TempDir()
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))
	prep, err := RemoteSync{Host: "workbox", Source: HTTPSource{URL: srv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
	require.NoError(t, err)
	_, err = prep.ImportActive(t.Context())
	require.NoError(t, err)
	require.NoError(t, prep.Close())

	gotBilling, err := collectorDB.GetSessionFull(t.Context(), "workbox~"+sBilling)
	require.NoError(t, err)
	gotRoot, err := collectorDB.GetSessionFull(t.Context(), "workbox~"+sRoot)
	require.NoError(t, err)
	assert.Equal(t, "billing_svc", gotBilling.Project)
	assert.Equal(t, "monorepo", gotRoot.Project)
}

func TestRemoteSyncOriginMetadataLocalRepoMatchesSessionAndToolCallsInV8Export(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	localRepo := filepath.Join(root, "code", "local-only")
	writeTestGitRepo(t, localRepo, "", "main") // no Git remote
	localFile := filepath.Join(localRepo, "main.go")
	require.NoError(t, os.WriteFile(localFile, []byte("package main\n"), 0o644))

	claudeDir := filepath.Join(root, "claude-projects")
	sessID := "019eb791-cf7d-75c1-8439-9ed74c123081"
	sessPath := filepath.Join(claudeDir, "p", sessID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sessPath), 0o755))
	require.NoError(t, os.WriteFile(sessPath, []byte(testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("reply one without tools", "2026-07-28T12:00:00Z", localRepo),
		testjsonl.ClaudeAssistantJSON([]map[string]any{{"type": "text", "text": "answering directly"}}, "2026-07-28T12:01:00Z"),
		testjsonl.ClaudeUserJSON("reply two reads same local repo", "2026-07-28T12:02:00Z", localRepo),
		testjsonl.ClaudeAssistantJSON([]map[string]any{
			{"type": "tool_use", "id": "call-local-same", "name": "Read", "input": map[string]any{"file_path": localFile}},
		}, "2026-07-28T12:03:00Z"),
	)), 0o644))

	const remoteInstall = "223344556677889900aabbccddeeff11"
	remoteDBPath := filepath.Join(root, "remote.db")
	remoteDB := dbtest.OpenTestDBAt(t, remoteDBPath)
	require.NoError(t, remoteDB.ConfigureArtifactLocalMachine(t.Context(), remoteInstall))
	eng := syncpkg.NewEngine(t.Context(), remoteDB, syncpkg.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		Machine:   "local",
	})
	stats := eng.SyncAll(t.Context(), nil)
	eng.Close()
	require.Equal(t, 1, stats.Synced)

	remoteCfg := config.Config{
		DataDir:        root,
		DBPath:         remoteDBPath,
		InstallationID: remoteInstall,
		AgentDirs:      map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
	}
	srv := startRemoteOriginServer(t, remoteCfg, remoteDB, true, nil)

	collectorDir := t.TempDir()
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDir, "collector.db"))
	require.NoError(t, collectorDB.ConfigureArtifactLocalMachine(t.Context(), "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"))
	prep, err := RemoteSync{Host: "workbox", Source: HTTPSource{URL: srv.URL}, DataDir: collectorDir, DB: collectorDB}.Prepare(t.Context())
	require.NoError(t, err)
	_, err = prep.ImportActive(t.Context())
	require.NoError(t, err)
	require.NoError(t, prep.Close())

	day, err := collectorDB.ExportReportingDay(t.Context(), db.ReportingExportOptions{
		ByMachine:     true,
		Date:          time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC),
		Now:           time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC),
		SchemaVersion: 8,
	})
	require.NoError(t, err)
	require.True(t, day.HasData)
	remotePart, ok := day.Hours[12].Machines[remoteInstall]
	require.True(t, ok)
	require.NotNil(t, remotePart.Joint)

	machineRootKeys := map[string]struct{}{}
	for _, entry := range remotePart.Joint.Projects {
		if entry.Identity != nil && entry.Identity.Kind == export.ProjectKindMachineRoot {
			machineRootKeys[entry.Identity.Key] = struct{}{}
		}
	}
	assert.Len(t, machineRootKeys, 1, "expected session fallback and tool-call touches to share one machine_root identity, got %v", machineRootKeys)
}
