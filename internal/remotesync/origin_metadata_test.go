package remotesync_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/server"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func initTestGitRepoWithWorktree(t *testing.T, baseDir, repoName, remoteURL, worktreeName, branch string) (string, string) {
	t.Helper()
	repoDir := filepath.Join(baseDir, repoName)
	wtDir := filepath.Join(baseDir, worktreeName)
	require.NoError(t, os.MkdirAll(repoDir, 0o755))

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test User",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test User",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v failed: %s", args, string(out))
	}

	runGit(repoDir, "init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644))
	runGit(repoDir, "add", "README.md")
	runGit(repoDir, "commit", "-m", "initial")
	if remoteURL != "" {
		runGit(repoDir, "remote", "add", "origin", remoteURL)
	}
	runGit(repoDir, "worktree", "add", "-b", branch, wtDir)
	return repoDir, wtDir
}

// writePiSession writes a Pi session whose header records cwd.
// Rewriting the same id appends turns.
func writePiSession(t *testing.T, root, id, cwd string, turns ...string) string {
	t.Helper()
	dir := filepath.Join(root, "--repos-worktree--")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "2026-07-04T10-00-00-000Z_"+id+".jsonl")
	header, err := json.Marshal(map[string]any{
		"type": "session", "version": 3, "id": id,
		"timestamp": "2026-07-04T10:00:00Z", "cwd": cwd,
	})
	require.NoError(t, err)
	b := testjsonl.NewSessionBuilder().AddRaw(string(header))
	at := time.Date(2026, 7, 4, 10, 0, 1, 0, time.UTC)
	for i, turn := range turns {
		b.AddRaw(fmt.Sprintf(`{"type":"message","id":"u%d","timestamp":%q,`+
			`"message":{"role":"user","content":[{"type":"text","text":%q}]}}`,
			i, at.Format(time.RFC3339), turn))
		at = at.Add(5 * time.Second)
		b.AddRaw(fmt.Sprintf(`{"type":"message","id":"a%d","parentId":"u%d",`+
			`"timestamp":%q,"message":{"role":"assistant",`+
			`"content":[{"type":"text","text":"ok"}]}}`,
			i, i, at.Format(time.RFC3339)))
		at = at.Add(5 * time.Second)
	}
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))
	return path
}

// Seed historical origin metadata independently of the current checkout.
func seedOriginWorktree(t *testing.T, archive *db.DB, id, project, machine, repo, worktree, remote string) {
	t.Helper()
	require.NoError(t, archive.UpsertProjectIdentityObservation(t.Context(), export.ProjectIdentityObservation{
		SessionID: id, Project: project, Machine: machine, RootPath: worktree,
		GitRemote: remote, GitRemoteName: "origin", RepositoryPath: repo,
		WorktreeRootPath: worktree, WorktreeName: filepath.Base(worktree),
		WorktreeRelationship: export.WorktreeLinked, ObservedAt: time.Now(),
	}))
}

func TestRemoteSyncOriginMetadataHTTPWorktreeCatchUpAndUpdates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	root := t.TempDir()
	sourceDataDir := filepath.Join(root, "source-data")
	collectorDataDir := filepath.Join(root, "collector-data")
	require.NoError(t, os.MkdirAll(sourceDataDir, 0o755))
	require.NoError(t, os.MkdirAll(collectorDataDir, 0o755))

	repoDir, wtDir := initTestGitRepoWithWorktree(
		t, filepath.Join(root, "repos"),
		"widgets", "https://user:secret@example.com/acme/widgets.git",
		"widgets-wt", "feat/sync",
	)

	piRoot := filepath.Join(root, "source-pi")
	sess1Path := writePiSession(t, piRoot, "sess-1", wtDir, "first turn in worktree")

	const (
		sourceInstallID    = "0123456789abcdef0123456789abcdef"
		collectorInstallID = "fedcba9876543210fedcba9876543210"
	)
	sourceDB := dbtest.OpenTestDBAt(t, filepath.Join(sourceDataDir, "sessions.db"))
	_, err := sourceDB.EnsureInstallationIdentity(ctx, sourceInstallID)
	require.NoError(t, err)
	sourceCfg := config.Config{
		Host:           "127.0.0.1",
		Port:           0,
		DataDir:        sourceDataDir,
		DBPath:         filepath.Join(sourceDataDir, "sessions.db"),
		InstallationID: sourceInstallID,
		AuthToken:      "remote-token",
		RequireAuth:    true,
		AgentDirs:      map[parser.AgentType][]string{parser.AgentPi: {piRoot}},
	}
	sourceEngine := syncpkg.NewEngine(ctx, sourceDB, syncpkg.EngineConfig{
		AgentDirs: sourceCfg.AgentDirs,
		Machine:   sourceInstallID,
	})
	sourceStats := sourceEngine.SyncAll(ctx, nil)
	sourceEngine.Close()
	require.Zero(t, sourceStats.Failed)
	seedOriginWorktree(t, sourceDB, "pi:sess-1", "widgets", sourceInstallID, repoDir, wtDir, "https://example.com/acme/widgets.git")

	// Confirm source captured the linked worktree and sanitized Git remote.
	srcSnaps, err := sourceDB.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"pi:sess-1"})
	require.NoError(t, err)
	require.Contains(t, srcSnaps, "pi:sess-1")
	assert.Equal(t, "widgets", srcSnaps["pi:sess-1"].Project)
	assert.Equal(t, "https://example.com/acme/widgets.git", srcSnaps["pi:sess-1"].GitRemote)
	assert.Equal(t, export.WorktreeLinked, srcSnaps["pi:sess-1"].WorktreeRelationship)

	srv := server.New(sourceCfg, sourceDB, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDataDir, "sessions.db"))
	_, err = collectorDB.EnsureInstallationIdentity(ctx, collectorInstallID)
	require.NoError(t, err)
	source := remotesync.HTTPSource{URL: ts.URL, Token: "remote-token"}
	runSync := func() remotesync.SyncStats {
		t.Helper()
		prepared, err := (remotesync.RemoteSync{
			Host:    "devbox",
			Source:  source,
			DB:      collectorDB,
			DataDir: collectorDataDir,
		}).Prepare(ctx)
		require.NoError(t, err)
		defer func() { require.NoError(t, prepared.Close()) }()
		stats, err := prepared.ImportActive(ctx)
		require.NoError(t, err)
		return stats
	}

	// Sync 1: imports sess-1 with originating repository identity and project.
	runSync()
	s1, err := collectorDB.GetSession(ctx, "devbox~pi:sess-1")
	require.NoError(t, err)
	assert.Equal(t, "widgets", s1.Project)

	colSnaps, err := collectorDB.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"devbox~pi:sess-1"})
	require.NoError(t, err)
	require.Contains(t, colSnaps, "devbox~pi:sess-1")
	assert.Equal(t, "widgets", colSnaps["devbox~pi:sess-1"].Project)
	assert.Equal(t, "https://example.com/acme/widgets.git", colSnaps["devbox~pi:sess-1"].GitRemote)
	assert.Equal(t, export.WorktreeLinked, colSnaps["devbox~pi:sess-1"].WorktreeRelationship)

	// Reporting export (schema 8) resolves the synced session under the exact
	// same Git repository project key as the source archive.
	dayDate := time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 7, 5, 0, 0, 0, 0, time.UTC)
	srcDay, err := sourceDB.ExportReportingDay(ctx, db.ReportingExportOptions{
		ByMachine:     true,
		Date:          dayDate,
		Now:           now,
		SchemaVersion: export.ReportingTouchSchemaVersion,
	})
	require.NoError(t, err)
	colDay, err := collectorDB.ExportReportingDay(ctx, db.ReportingExportOptions{
		ByMachine:     true,
		Date:          dayDate,
		Now:           now,
		SchemaVersion: export.ReportingTouchSchemaVersion,
	})
	require.NoError(t, err)
	var srcKey, colKey string
	for _, entry := range srcDay.Hours[10].Joint.Projects {
		if entry.Resolution == export.ProjectResolutionResolved && entry.Identity != nil {
			srcKey = entry.Identity.Key
		}
	}
	for _, entry := range colDay.Hours[10].Joint.Projects {
		if entry.Resolution == export.ProjectResolutionResolved && entry.Identity != nil {
			colKey = entry.Identity.Key
		}
	}
	assert.NotEmpty(t, srcKey)
	assert.Equal(t, srcKey, colKey)

	// Sync 2: sess-1 grows on the remote while its remote snapshot does not
	// change (delta is empty). Re-importing must preserve "widgets" rather than
	// regressing to the worktree directory basename ("widgets-wt").
	require.Equal(t, sess1Path, writePiSession(t, piRoot, "sess-1", wtDir,
		"first turn in worktree", "second turn in worktree"))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sess1Path, future, future))

	runSync()
	s1After, err := collectorDB.GetSession(ctx, "devbox~pi:sess-1")
	require.NoError(t, err)
	assert.Equal(t, "widgets", s1After.Project)
	assert.Equal(t, 4, s1After.MessageCount)

	// Sync 3: a second session lands on disk BEFORE the source daemon indexes it.
	// Collector imports it initially unresolved, then catches up on an idle sync
	// once the source daemon indexes it.
	writePiSession(t, piRoot, "sess-2", wtDir, "late indexed session")

	runSync()
	s2Before, err := collectorDB.GetSession(ctx, "devbox~pi:sess-2")
	require.NoError(t, err)
	assert.Equal(t, "widgets_wt", s2Before.Project)

	// Source daemon now indexes sess-2, advancing its snapshot revision.
	sourceEngine2 := syncpkg.NewEngine(ctx, sourceDB, syncpkg.EngineConfig{
		AgentDirs: sourceCfg.AgentDirs,
		Machine:   sourceInstallID,
	})
	sourceStats2 := sourceEngine2.SyncAll(ctx, nil)
	sourceEngine2.Close()
	require.Zero(t, sourceStats2.Failed)
	seedOriginWorktree(t, sourceDB, "pi:sess-2", "widgets", sourceInstallID, repoDir, wtDir, "https://example.com/acme/widgets.git")

	// Idle sync (no transcript changes) catches up sess-2 from the delta!
	catchUp := runSync()
	assert.True(t, catchUp.ChangedArchive(),
		"a project-detail change alone must count as an archive change so replicas are pushed")
	s2After, err := collectorDB.GetSession(ctx, "devbox~pi:sess-2")
	require.NoError(t, err)
	assert.Equal(t, "widgets", s2After.Project)
	quiet := runSync()
	assert.False(t, quiet.ChangedArchive(), "an unchanged pull must stay quiet")

	colSnaps2, err := collectorDB.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"devbox~pi:sess-2"})
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/acme/widgets.git", colSnaps2["devbox~pi:sess-2"].GitRemote)
	assert.Equal(t, export.WorktreeLinked, colSnaps2["devbox~pi:sess-2"].WorktreeRelationship)
}

// writeCodexRollout writes a Codex rollout whose session_meta records the
// repository URL the session ran against. Rewriting the same id appends turns.
func writeCodexRollout(
	t *testing.T, sessionsRoot, id, cwd, remote string, turns ...string,
) string {
	t.Helper()
	dir := filepath.Join(sessionsRoot, "2026", "07", "04")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "rollout-2026-07-04T10-00-00-"+id+".jsonl")
	b := testjsonl.NewSessionBuilder().AddRaw(testjsonl.CodexSessionMetaWithFieldsJSON(
		id, cwd, "codex_cli_rs", "2026-07-04T10:00:00Z", map[string]any{
			"git": map[string]any{"repository_url": remote},
		},
	))
	at := time.Date(2026, 7, 4, 10, 0, 1, 0, time.UTC)
	for _, turn := range turns {
		b.AddCodexMessage(at.Format(time.RFC3339), "user", turn)
		at = at.Add(5 * time.Second)
		b.AddCodexMessage(at.Format(time.RFC3339), "assistant", "ok")
		at = at.Add(5 * time.Second)
	}
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))
	return path
}

// A Codex session records its repository URL, so a collector keeps that
// remote after the transcript grows. The linked worktree standing at its cwd
// today does not prove the checkout the session ran in, so it stays unknown.
func TestRemoteSyncOriginMetadataKeepsCodexRecordedRemote(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	root := t.TempDir()
	sourceDataDir := filepath.Join(root, "source-data")
	collectorDataDir := filepath.Join(root, "collector-data")
	require.NoError(t, os.MkdirAll(sourceDataDir, 0o755))
	require.NoError(t, os.MkdirAll(collectorDataDir, 0o755))
	_, wtDir := initTestGitRepoWithWorktree(
		t, filepath.Join(root, "repos"),
		"cogs", "https://example.com/acme/other-cogs.git",
		"cogs-wt", "feat/recorded",
	)

	const (
		uuid      = "019f0000-0000-7000-8000-000000000001"
		sessionID = "codex:" + uuid
		recorded  = "https://user:secret@example.com/acme/cogs.git"
		sanitized = "https://example.com/acme/cogs.git"
	)
	codexRoot := filepath.Join(root, "source-codex")
	writeCodexRollout(t, codexRoot, uuid, wtDir, recorded, "first turn")

	sourceDB := dbtest.OpenTestDBAt(t, filepath.Join(sourceDataDir, "sessions.db"))
	sourceCfg := config.Config{
		Host:        "127.0.0.1",
		DataDir:     sourceDataDir,
		DBPath:      filepath.Join(sourceDataDir, "sessions.db"),
		AuthToken:   "remote-token",
		RequireAuth: true,
		AgentDirs:   map[parser.AgentType][]string{parser.AgentCodex: {codexRoot}},
	}
	syncSource := func() {
		t.Helper()
		engine := syncpkg.NewEngine(ctx, sourceDB, syncpkg.EngineConfig{
			AgentDirs: sourceCfg.AgentDirs,
			Machine:   "local",
		})
		defer engine.Close()
		require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	}
	syncSource()

	srcSnaps, err := sourceDB.ListSessionProjectIdentitySnapshotsByID(ctx, []string{sessionID})
	require.NoError(t, err)
	require.Contains(t, srcSnaps, sessionID)
	assert.Equal(t, sanitized, srcSnaps[sessionID].GitRemote)
	assert.Equal(t, export.WorktreeUnknown, srcSnaps[sessionID].WorktreeRelationship)

	ts := httptest.NewServer(server.New(sourceCfg, sourceDB, nil).Handler())
	t.Cleanup(ts.Close)
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDataDir, "sessions.db"))
	runSync := func() {
		t.Helper()
		prepared, err := (remotesync.RemoteSync{
			Host:    "devbox",
			Source:  remotesync.HTTPSource{URL: ts.URL, Token: "remote-token"},
			DB:      collectorDB,
			DataDir: collectorDataDir,
		}).Prepare(ctx)
		require.NoError(t, err)
		_, err = prepared.ImportActive(ctx)
		require.NoError(t, err)
		require.NoError(t, prepared.Close())
	}
	collectorID := "devbox~" + sessionID
	assertRecorded := func() {
		t.Helper()
		snaps, err := collectorDB.ListSessionProjectIdentitySnapshotsByID(ctx, []string{collectorID})
		require.NoError(t, err)
		require.Contains(t, snaps, collectorID)
		assert.Equal(t, sanitized, snaps[collectorID].GitRemote)
		assert.Equal(t, export.WorktreeUnknown, snaps[collectorID].WorktreeRelationship)
	}

	runSync()
	assertRecorded()

	// Appended lines never repeat session_meta, so the grown transcript must
	// keep the remote the first parse recorded.
	writeCodexRollout(t, codexRoot, uuid, wtDir, recorded, "first turn", "second turn")
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(
		filepath.Join(codexRoot, "2026", "07", "04", "rollout-2026-07-04T10-00-00-"+uuid+".jsonl"),
		future, future))
	syncSource()
	runSync()
	session, err := collectorDB.GetSession(ctx, collectorID)
	require.NoError(t, err)
	assert.Equal(t, 4, session.MessageCount)
	assertRecorded()
}

type flakyOriginSource struct {
	remotesync.HTTPSource
	failOrigin atomic.Bool
	calls      atomic.Int32
}

func (f *flakyOriginSource) OriginMetadata(
	ctx context.Context, req remotesync.OriginMetadataRequest,
) (remotesync.OriginMetadataResponse, error) {
	f.calls.Add(1)
	if f.failOrigin.Load() {
		return remotesync.OriginMetadataResponse{}, errors.New("temporary origin metadata error")
	}
	return f.HTTPSource.OriginMetadata(ctx, req)
}

func TestRemoteSyncOriginMetadataRetryLegacyAndRebuild(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	root := t.TempDir()
	sourceDataDir := filepath.Join(root, "source-data")
	collectorDataDir := filepath.Join(root, "collector-data")
	require.NoError(t, os.MkdirAll(sourceDataDir, 0o755))
	require.NoError(t, os.MkdirAll(collectorDataDir, 0o755))

	repoDir, wtDir := initTestGitRepoWithWorktree(
		t, filepath.Join(root, "repos"),
		"gadgets", "https://example.com/acme/gadgets.git",
		"gadgets-wt", "feat/retry",
	)
	piRoot := filepath.Join(root, "source-pi")
	writePiSession(t, piRoot, "sess-r1", wtDir, "retry test")

	sourceDB := dbtest.OpenTestDBAt(t, filepath.Join(sourceDataDir, "sessions.db"))
	sourceCfg := config.Config{
		Host:        "127.0.0.1",
		Port:        0,
		DataDir:     sourceDataDir,
		DBPath:      filepath.Join(sourceDataDir, "sessions.db"),
		AuthToken:   "remote-token",
		RequireAuth: true,
		AgentDirs:   map[parser.AgentType][]string{parser.AgentPi: {piRoot}},
	}
	srcEngine := syncpkg.NewEngine(ctx, sourceDB, syncpkg.EngineConfig{
		AgentDirs: sourceCfg.AgentDirs,
		Machine:   "local",
	})
	require.Zero(t, srcEngine.SyncAll(ctx, nil).Failed)
	srcEngine.Close()
	seedOriginWorktree(t, sourceDB, "pi:sess-r1", "gadgets", "local", repoDir, wtDir, "https://example.com/acme/gadgets.git")

	srv := server.New(sourceCfg, sourceDB, nil)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDataDir, "sessions.db"))
	flaky := &flakyOriginSource{}
	flaky.HTTPSource = remotesync.HTTPSource{URL: ts.URL, Token: "remote-token"}
	flaky.failOrigin.Store(true)

	// Sync 1: origin metadata fetch fails transiently -> transcript sync still
	// succeeds, cursor does not advance.
	p1, err := (remotesync.RemoteSync{
		Host:    "devbox",
		Source:  flaky,
		DB:      collectorDB,
		DataDir: collectorDataDir,
	}).Prepare(ctx)
	require.NoError(t, err)
	_, err = p1.ImportActive(ctx)
	require.NoError(t, err)
	require.NoError(t, p1.Close())

	cursor1, err := collectorDB.LoadRemoteOriginMetadataCursor(ctx, "devbox")
	require.NoError(t, err)
	assert.Zero(t, cursor1.Revision)
	sBefore, err := collectorDB.GetSession(ctx, "devbox~pi:sess-r1")
	require.NoError(t, err)
	assert.Equal(t, "gadgets_wt", sBefore.Project)

	// Sync 2 (idle): origin metadata succeeds -> repairs sess-r1 and advances cursor.
	flaky.failOrigin.Store(false)
	p2, err := (remotesync.RemoteSync{
		Host:    "devbox",
		Source:  flaky,
		DB:      collectorDB,
		DataDir: collectorDataDir,
	}).Prepare(ctx)
	require.NoError(t, err)
	_, err = p2.ImportActive(ctx)
	require.NoError(t, err)
	require.NoError(t, p2.Close())

	sAfter, err := collectorDB.GetSession(ctx, "devbox~pi:sess-r1")
	require.NoError(t, err)
	assert.Equal(t, "gadgets", sAfter.Project)
	cursor2, err := collectorDB.LoadRemoteOriginMetadataCursor(ctx, "devbox")
	require.NoError(t, err)
	assert.Positive(t, cursor2.Revision)

	// Legacy mode (no persistent DataDir) also applies origin metadata.
	legacyDB := dbtest.OpenTestDBAt(t, filepath.Join(root, "legacy-collector.db"))
	pLegacy, err := (remotesync.RemoteSync{
		Host:   "devbox",
		Source: remotesync.HTTPSource{URL: ts.URL, Token: "remote-token"},
		DB:     legacyDB,
	}).Prepare(ctx)
	require.NoError(t, err)
	_, err = pLegacy.ImportActive(ctx)
	require.NoError(t, err)
	require.NoError(t, pLegacy.Close())

	sLegacy, err := legacyDB.GetSession(ctx, "devbox~pi:sess-r1")
	require.NoError(t, err)
	assert.Equal(t, "gadgets", sLegacy.Project)
	legacySnaps, err := legacyDB.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"devbox~pi:sess-r1"})
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/acme/gadgets.git", legacySnaps["devbox~pi:sess-r1"].GitRemote)

	// A full rebuild over an archive whose sessions never received origin
	// identity, as on the first sync after an upgrade. Copying historical
	// metadata restores the old unresolved snapshot, so the next sync must
	// receive every identity again and apply it.
	staleDataDir := filepath.Join(root, "stale-collector-data")
	require.NoError(t, os.MkdirAll(staleDataDir, 0o755))
	staleDB := dbtest.OpenTestDBAt(t, filepath.Join(staleDataDir, "sessions.db"))
	failing := &flakyOriginSource{}
	failing.HTTPSource = remotesync.HTTPSource{URL: ts.URL, Token: "remote-token"}
	failing.failOrigin.Store(true)
	pStale, err := (remotesync.RemoteSync{
		Host:    "devbox",
		Source:  failing,
		DB:      staleDB,
		DataDir: staleDataDir,
	}).Prepare(ctx)
	require.NoError(t, err)
	_, err = pStale.ImportActive(ctx)
	require.NoError(t, err)
	require.NoError(t, pStale.Close())
	sStale, err := staleDB.GetSession(ctx, "devbox~pi:sess-r1")
	require.NoError(t, err)
	require.Equal(t, "gadgets_wt", sStale.Project)

	source := remotesync.HTTPSource{URL: ts.URL, Token: "remote-token"}
	rebuiltDB := dbtest.OpenTestDBAt(t, filepath.Join(root, "rebuilt.db"))
	pRebuild, err := (remotesync.RemoteSync{
		Host:    "devbox",
		Source:  source,
		DB:      staleDB,
		DataDir: staleDataDir,
		Full:    true,
	}).Prepare(ctx)
	require.NoError(t, err)
	contrib, err := pRebuild.RebuildContributor(ctx)
	require.NoError(t, err)
	rebuildEngine := syncpkg.NewEngine(ctx, rebuiltDB, contrib.Config)
	rebuildStats := rebuildEngine.SyncAllForceParse(ctx, nil)
	require.Zero(t, rebuildStats.Failed)
	require.NoError(t, contrib.AfterSync(rebuildEngine, rebuiltDB))
	rebuildEngine.Close()
	require.NoError(t, pRebuild.Close())
	require.NoError(t, rebuiltDB.CopySessionMetadataFrom(ctx, staleDB.Path()))
	_, err = rebuiltDB.RestoreSessionProjectsFromIdentitySnapshots(ctx)
	require.NoError(t, err)

	pNext, err := (remotesync.RemoteSync{
		Host:    "devbox",
		Source:  source,
		DB:      rebuiltDB,
		DataDir: staleDataDir,
	}).Prepare(ctx)
	require.NoError(t, err)
	_, err = pNext.ImportActive(ctx)
	require.NoError(t, err)
	require.NoError(t, pNext.Close())

	sRebuilt, err := rebuiltDB.GetSession(ctx, "devbox~pi:sess-r1")
	require.NoError(t, err)
	assert.Equal(t, "gadgets", sRebuilt.Project)
	rebuiltSnaps, err := rebuiltDB.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"devbox~pi:sess-r1"})
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/acme/gadgets.git", rebuiltSnaps["devbox~pi:sess-r1"].GitRemote)
}

// A remote can start advertising a directory whose sessions its archive
// indexed long ago. Their identities are older than the collector's cursor, so
// an incremental request would never return them.
func TestRemoteSyncOriginMetadataResendsWhenRemoteAddsDirectory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	root := t.TempDir()
	sourceDataDir := filepath.Join(root, "source-data")
	collectorDataDir := filepath.Join(root, "collector-data")
	require.NoError(t, os.MkdirAll(sourceDataDir, 0o755))
	require.NoError(t, os.MkdirAll(collectorDataDir, 0o755))

	repoDir, wtDir := initTestGitRepoWithWorktree(
		t, filepath.Join(root, "repos"),
		"sprockets", "https://example.com/acme/sprockets.git",
		"sprockets-wt", "feat/dirs",
	)
	writeSession := func(piRoot, sessionID string) {
		t.Helper()
		writePiSession(t, piRoot, sessionID, wtDir, "work in "+sessionID)
	}
	firstRoot := filepath.Join(root, "source-pi-first")
	secondRoot := filepath.Join(root, "source-pi-second")
	writeSession(firstRoot, "sess-first")
	writeSession(secondRoot, "sess-second")

	// The remote's archive indexes both directories from the start.
	bothDirs := map[parser.AgentType][]string{parser.AgentPi: {firstRoot, secondRoot}}
	sourceDB := dbtest.OpenTestDBAt(t, filepath.Join(sourceDataDir, "sessions.db"))
	srcEngine := syncpkg.NewEngine(ctx, sourceDB, syncpkg.EngineConfig{
		AgentDirs: bothDirs,
		Machine:   "local",
	})
	require.Zero(t, srcEngine.SyncAll(ctx, nil).Failed)
	srcEngine.Close()
	seedOriginWorktree(t, sourceDB, "pi:sess-first", "sprockets", "local", repoDir, wtDir, "https://example.com/acme/sprockets.git")
	seedOriginWorktree(t, sourceDB, "pi:sess-second", "sprockets", "local", repoDir, wtDir, "https://example.com/acme/sprockets.git")

	serve := func(dirs map[parser.AgentType][]string) remotesync.HTTPSource {
		t.Helper()
		srv := server.New(config.Config{
			Host:        "127.0.0.1",
			Port:        0,
			DataDir:     sourceDataDir,
			DBPath:      filepath.Join(sourceDataDir, "sessions.db"),
			AuthToken:   "remote-token",
			RequireAuth: true,
			AgentDirs:   dirs,
		}, sourceDB, nil)
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		return remotesync.HTTPSource{URL: ts.URL, Token: "remote-token"}
	}
	collectorDB := dbtest.OpenTestDBAt(t, filepath.Join(collectorDataDir, "sessions.db"))
	runSync := func(source remotesync.HTTPSource) {
		t.Helper()
		prepared, err := (remotesync.RemoteSync{
			Host:    "devbox",
			Source:  source,
			DB:      collectorDB,
			DataDir: collectorDataDir,
		}).Prepare(ctx)
		require.NoError(t, err)
		_, err = prepared.ImportActive(ctx)
		require.NoError(t, err)
		require.NoError(t, prepared.Close())
	}

	// The remote serves only the first directory. The collector receives both
	// identities, has a transcript for one, and records them as received.
	runSync(serve(map[parser.AgentType][]string{parser.AgentPi: {firstRoot}}))
	first, err := collectorDB.GetSession(ctx, "devbox~pi:sess-first")
	require.NoError(t, err)
	require.Equal(t, "sprockets", first.Project)
	cursor, err := collectorDB.LoadRemoteOriginMetadataCursor(ctx, "devbox")
	require.NoError(t, err)
	require.Positive(t, cursor.Revision)

	// The remote now serves the second directory too. Nothing changed in its
	// archive, so the session's identity only arrives if the collector asks for
	// every identity again.
	runSync(serve(bothDirs))
	second, err := collectorDB.GetSession(ctx, "devbox~pi:sess-second")
	require.NoError(t, err)
	assert.Equal(t, "sprockets", second.Project)
	snaps, err := collectorDB.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"devbox~pi:sess-second"})
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/acme/sprockets.git", snaps["devbox~pi:sess-second"].GitRemote)
}
