package rebuilddb

import (
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"go.kenn.io/agentsview/internal/db/artifactdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

func TestCopySessionMetadataPreservesRecordedMachineAttribution(
	t *testing.T,
) {
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.db")
	source := coretest.OpenUnmanaged(t, sourcePath, "source")
	require.NoError(t, source.UpsertSession(t.Context(), db.Session{
		ID: "resynced-session", Project: "app",
		Machine: "oldbox", Agent: "claude",
	}))
	require.NoError(t, source.UpsertProjectIdentityObservation(
		t.Context(), export.ProjectIdentityObservation{
			SessionID: "resynced-session", Project: "app", Machine: "oldbox",
			RootPath: "/workspace/app", ObservedAt: time.Now().UTC(),
		},
	))
	require.NoError(t, source.Close())

	destinationPath := filepath.Join(dir, "destination.db")
	destination := New(coretest.OpenUnmanaged(t, destinationPath, "destination"))
	t.Cleanup(func() { _ = destination.Close() })
	require.NoError(t, destination.UpsertSession(t.Context(), db.Session{
		ID: "resynced-session", Project: "app",
		Machine: "newbox", Agent: "claude",
	}))
	require.NoError(t, destination.UpsertProjectIdentityObservation(
		t.Context(), export.ProjectIdentityObservation{
			SessionID: "resynced-session", Project: "app", Machine: "newbox",
			RootPath: "/workspace/app", ObservedAt: time.Now().UTC(),
		},
	))

	require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))

	session, err := destination.GetSessionFull(
		t.Context(), "resynced-session",
	)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "newbox", session.Machine)
	snapshots, err := projectdb.New(destination.DB).ListSessionProjectIdentitySnapshots(
		t.Context(),
	)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, "oldbox", snapshots[0].Machine)
	observations, err := destination.ListProjectIdentityObservations(
		t.Context(), []string{"app"},
	)
	require.NoError(t, err)
	require.Len(t, observations, 2)
	assert.ElementsMatch(t, []string{"newbox", "oldbox"}, []string{
		observations[0].Machine,
		observations[1].Machine,
	})
}

func TestResyncKeepsMappedProjectForTrashedSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	sourcePath := filepath.Join(dir, "source.db")
	source, err := db.Open(ctx, sourcePath)
	require.NoError(t, err)

	require.NoError(t, source.UpsertSession(ctx, db.Session{
		ID: "trashed-mapped", Project: "parser-source", Machine: "local",
		Agent: "codex", Cwd: "/workspace/repository/feature",
	}))
	require.NoError(t, source.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID: "trashed-mapped", Project: "parser-source",
			Machine: "local", RootPath: "/workspace/repository",
			GitRemote:        "https://example.com/team/repository.git",
			RemoteResolution: export.ProjectResolutionResolved,
			ObservedAt:       time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC),
		},
	))
	_, err = projectdb.New(source).CreateWorktreeProjectMapping(ctx, db.WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/workspace/repository",
		Layout: db.WorktreeMappingLayoutExplicit, Project: "mapped_project",
		OriginalProject: "parser-source", Enabled: true,
	})
	require.NoError(t, err)
	applied, err := projectdb.New(source).ApplyWorktreeProjectMappings(ctx, "local")
	require.NoError(t, err)
	require.Equal(t, 1, applied.UpdatedSessions)
	require.NoError(t, source.SoftDeleteSession(ctx, "trashed-mapped"))
	require.NoError(t, source.Close())

	destination := testDB(t)
	copied, err := destination.CopyTrashedDataFrom(t.Context(), sourcePath)
	require.NoError(t, err)
	require.Len(t, copied, 1)
	require.NoError(t, destination.CopySessionMetadataFrom(t.Context(), sourcePath))

	restoredProjects, err := projectdb.New(destination.DB).RestoreSessionProjectsFromIdentitySnapshots(ctx)
	require.NoError(t, err)
	assert.Zero(t, restoredProjects,
		"resync identity restore must leave trashed classifications untouched")
	applied, err = projectdb.New(destination.DB).ApplyWorktreeProjectMappings(ctx, "local")
	require.NoError(t, err)
	assert.Zero(t, applied.UpdatedSessions,
		"mapping application intentionally excludes trashed sessions")

	restored, err := destination.RestoreSession(ctx, "trashed-mapped")
	require.NoError(t, err)
	require.Equal(t, int64(1), restored)
	var project string
	require.NoError(t, destination.Reader().QueryRowContext(ctx,
		`SELECT project FROM sessions WHERE id = ?`, "trashed-mapped",
	).Scan(&project))
	assert.Equal(t, "mapped_project", project)
}

func TestCopySessionMetadataKeepsFreshIdentityOverEmptyPlaceholder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	oldPath := filepath.Join(dir, "old.db")
	oldDB, err := db.Open(ctx, oldPath)
	require.NoError(t, err)
	// The insert trigger leaves a keyless placeholder with no root.
	require.NoError(t, oldDB.UpsertSession(ctx, db.Session{
		ID: "session-a", Project: "app", Machine: "host", Agent: "antigravity",
	}))
	require.NoError(t, oldDB.Close())

	fresh := testDB(t)
	root := filepath.Join(dir, "workspace")
	require.NoError(t, fresh.UpsertSession(ctx, db.Session{
		ID: "session-a", Project: "app", Machine: "host", Agent: "antigravity", Cwd: root,
	}))
	require.NoError(t, fresh.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "session-a", Project: "app", Machine: "host", RootPath: root,
	}))

	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))
	publishable, err := projectdb.New(fresh.DB).ListPublishableSessionProjectIdentitySnapshots(ctx, []string{"session-a"}, nil, nil)
	require.NoError(t, err)
	require.Len(t, publishable, 1, "an evidence-free placeholder must not replace the fresh identity")
	assert.Equal(t, root, publishable[0].RootPath)
}

func TestCopySessionMetadataKeepsRenamedCheckoutRemoteAndLeavesSavedTouches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	oldPath := filepath.Join(dir, "old.db")
	oldDB, err := db.Open(ctx, oldPath)
	require.NoError(t, err)
	require.NoError(t, artifactdb.New(oldDB).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
	oldLiveObs := export.ProjectIdentityObservation{
		SessionID: "s-live", Project: "repo", Machine: "local",
		RootPath: "/workspace/repo", RepositoryPath: "/workspace/repo",
		WorktreeRelationship: export.WorktreeMain, GitRemote: "https://example.com/org/old-name.git",
		GitRemoteName: "origin", RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}
	coretest.SeedTouchSession(t, oldDB, "s-live", "claude", "repo", "/workspace/repo", oldLiveObs, [][]export.ProjectReference{
		coretest.RepositoryTouchRefsWithRoot(t, oldDB, oldLiveObs),
	})
	oldPrunedObs := oldLiveObs
	oldPrunedObs.SessionID = "s-pruned"
	coretest.SeedTouchSession(t, oldDB, "s-pruned", "claude", "repo", "/workspace/repo", oldPrunedObs, [][]export.ProjectReference{
		coretest.RepositoryTouchRefsWithRoot(t, oldDB, oldPrunedObs),
	})
	// Checkout that initially had no remote (machine_root) and gains one before rebuild.
	coretest.SeedLiveCheckoutSession(t, oldDB, "m-live", "local-repo", "/workspace/local-repo", "/workspace/local-repo", "", false, now)
	coretest.SeedLiveCheckoutSession(t, oldDB, "m-pruned", "local-repo", "/workspace/local-repo", "/workspace/local-repo", "", false, now)
	// Nested child directory that gains its own .git before rebuild.
	coretest.SeedLiveCheckoutSession(t, oldDB, "p-keep", "parent", "/workspace/parent", "/workspace/parent", "https://example.com/org/parent.git", false, now)
	coretest.SeedLiveCheckoutSession(t, oldDB, "c-nested", "parent", "/workspace/parent/child", "/workspace/parent", "https://example.com/org/parent.git", false, now)
	require.NoError(t, oldDB.Close())

	// Fresh DB re-parsed live sessions with updated/new remotes; pruned siblings are restored from old.db.
	fresh := testDB(t)
	require.NoError(t, artifactdb.New(fresh.DB).ConfigureArtifactLocalMachine(ctx, coretest.TestLocalInstallation))
	newLiveObs := oldLiveObs
	newLiveObs.GitRemote = "https://example.com/org/new-name.git"
	newLiveObs.ObservedAt = now.Add(time.Hour)
	coretest.SeedTouchSession(t, fresh.DB, "s-live", "claude", "repo", "/workspace/repo", newLiveObs, [][]export.ProjectReference{nil})
	// Give s-live a tool_call matching old.db's tool_use_id without touches so rebuild recovers old touches.
	_, err = fresh.Writer().ExecContext(ctx,
		`INSERT INTO tool_calls (message_id, session_id, tool_name, category, tool_use_id, input_json)
		 SELECT id, session_id, 'Read', 'Read', 't0', '{}' FROM messages WHERE session_id = 's-live' AND ordinal = 1`,
	)
	require.NoError(t, err)
	coretest.SeedLiveCheckoutSession(t, fresh.DB, "m-live", "local-repo", "/workspace/local-repo", "/workspace/local-repo", "https://example.com/org/first-remote.git", false, now.Add(time.Hour))
	coretest.SeedLiveCheckoutSession(t, fresh.DB, "c-nested", "child", "/workspace/parent/child", "/workspace/parent/child", "https://example.com/org/child.git", false, now.Add(time.Hour))
	_, err = fresh.CopyOrphanedDataFrom(ctx, oldPath)
	require.NoError(t, err)
	require.NoError(t, fresh.CopySessionMetadataFrom(ctx, oldPath))

	snaps, err := projectdb.New(fresh.DB).ListSessionProjectIdentitySnapshotsByID(ctx, []string{"s-live", "s-pruned", "m-live", "m-pruned", "p-keep", "c-nested"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/new-name", snaps["s-live"].NormalizedRemote)
	assert.Equal(t, "example.com/org/new-name", snaps["s-pruned"].NormalizedRemote)
	assert.Equal(t, "example.com/org/first-remote", snaps["m-live"].NormalizedRemote)
	assert.Equal(t, "example.com/org/first-remote", snaps["m-pruned"].NormalizedRemote)
	assert.Equal(t, "example.com/org/parent", snaps["p-keep"].NormalizedRemote)
	assert.Equal(t, "example.com/org/child", snaps["c-nested"].NormalizedRemote)

	obs, err := fresh.ListProjectIdentityObservations(ctx, []string{"repo"})
	require.NoError(t, err)
	require.Len(t, obs, 1)
	assert.Equal(t, "example.com/org/new-name", obs[0].NormalizedRemote)
	for _, id := range []string{"s-live", "s-pruned"} {
		var raw string
		require.NoError(t, fresh.Reader().QueryRowContext(ctx, `SELECT repository_touches FROM tool_calls WHERE session_id = ?`, id).Scan(&raw))
		refs, err := db.DecodeRepositoryTouches(raw)
		require.NoError(t, err)
		require.Len(t, refs, 1)
		assert.Equal(t, "example.com/org/old-name", refs[0].Identity.NormalizedRemote, id)
	}
}
