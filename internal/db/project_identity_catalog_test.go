package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/worktree"
)

func TestProjectIdentityCatalogDirectCheckoutRecoveryInMultiRepoProject(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	// Two different repositories share project label "app", making project-level
	// fallback ambiguous.
	for _, tc := range []struct{ id, repo, remote string }{
		{"repo-v1", "/work/app-v1", "https://example.com/acme/app-v1.git"},
		{"repo-v2", "/work/app-v2", "https://example.com/acme/app-v2.git"},
	} {
		insertSession(t, d, tc.id, "app", func(s *Session) { s.Machine, s.Cwd = "local", tc.repo })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: tc.id, Project: "app", Machine: "local",
			RootPath: tc.repo, RepositoryPath: tc.repo, WorktreeRelationship: export.WorktreeMain,
			GitRemote: tc.remote, GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
	}

	// One live session in wt-9 binds that exact checkout root to /work/app-v2.
	wt9 := "/work/app-v2/.claude/worktrees/wt-9"
	insertSession(t, d, "wt9-live", "app", func(s *Session) { s.Machine, s.Cwd = "local", wt9 })
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "wt9-live", Project: "app", Machine: "local",
		RootPath: wt9, RepositoryPath: "/work/app-v2", WorktreeRelationship: export.WorktreeLinked,
		GitRemote: "https://example.com/acme/app-v2.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))

	// A sibling session synced after wt-9 is deleted transitions wt-9 from git -> missing
	// while keeping the /work/app-v2 binding. An unrelated deleted worktree wt-other
	// has no binding and stays unknown because (app, local) has two repos.
	insertSession(t, d, "wt9-after", "app", func(s *Session) { s.Machine, s.Cwd = "local", wt9+"/pkg" })
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "wt9-after", Project: "app", Machine: "local",
		RootPath: wt9 + "/pkg", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(time.Minute),
	}))
	insertSession(t, d, "wt-other", "app", func(s *Session) {
		s.Machine, s.Cwd = "local", "/work/app-v2/.claude/worktrees/wt-other"
	})
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "wt-other", Project: "app", Machine: "local",
		RootPath: "/work/app-v2/.claude/worktrees/wt-other", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(time.Minute),
	}))

	state, found, err := d.GetProjectCheckoutState(ctx, "local", wt9)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, CheckoutStateMissing, state.State)
	assert.Equal(t, "/work/app-v2", state.RepositoryPath)

	exportByID := func() map[string]SessionSummaryRow {
		res, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 20})
		require.NoError(t, err)
		out := make(map[string]SessionSummaryRow, len(res.Rows))
		for _, row := range res.Rows {
			out[row.ID] = row
		}
		return out
	}

	rows := exportByID()
	require.NotNil(t, rows["wt9-after"].ProjectReference.Identity)
	assert.Equal(t, "example.com/acme/app-v2", rows["wt9-after"].ProjectReference.Identity.NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionUnknown, rows["wt-other"].ProjectReference.Resolution)

	// Renaming /work/app-v2's remote updates project_identity_repositories and
	// immediately reflects in wt9-after at export time.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "repo-v2", Project: "app", Machine: "local",
		RootPath: "/work/app-v2", RepositoryPath: "/work/app-v2", WorktreeRelationship: export.WorktreeMain,
		GitRemote: "https://example.com/acme/app-v2-renamed.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now.Add(2 * time.Minute),
	}))
	repos, err := d.ListProjectRepositories(ctx, "local")
	require.NoError(t, err)
	require.Len(t, repos, 2)
	assert.Equal(t, "example.com/acme/app-v2-renamed", repos[1].NormalizedRemote)

	rows = exportByID()
	require.NotNil(t, rows["wt9-after"].ProjectReference.Identity)
	assert.Equal(t, "example.com/acme/app-v2-renamed", rows["wt9-after"].ProjectReference.Identity.NormalizedRemote)

	// Observing wt-9 as a live non-Git directory clears its repo binding and blocks wt9-after.
	insertSession(t, d, "wt9-plain", "app", func(s *Session) { s.Machine, s.Cwd = "local", wt9 })
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "wt9-plain", Project: "app", Machine: "local",
		RootPath: wt9, RemoteResolution: export.ProjectResolutionUnknown,
		NonGitPresent: true, ObservedAt: now.Add(3 * time.Minute),
	}))
	state, found, err = d.GetProjectCheckoutState(ctx, "local", wt9)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, CheckoutStateNonGit, state.State)
	assert.Empty(t, state.RepositoryPath)
	assert.Equal(t, export.ProjectResolutionUnknown, exportByID()["wt9-after"].ProjectReference.Resolution)

	// Re-deleting the non-Git directory does not resurrect the old /work/app-v2 binding.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "wt9-plain", Project: "app", Machine: "local",
		RootPath: wt9, RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(4 * time.Minute),
	}))
	state, found, err = d.GetProjectCheckoutState(ctx, "local", wt9)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, CheckoutStateMissing, state.State)
	assert.Empty(t, state.RepositoryPath)
	assert.Equal(t, export.ProjectResolutionUnknown, exportByID()["wt9-after"].ProjectReference.Resolution)
}

func TestProjectIdentityCatalogExactCheckoutDoesNotFallbackWhenBoundRepoIsRemoteLess(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	// Bound repo /work/local-only has no remote and its live session belongs to
	// a different project ("other"), so ("app", "local") itself has only one
	// remote donor (/work/remote-repo). The bound-repo guard must still block
	// wt-gone from borrowing /work/remote-repo's remote.
	insertSession(t, d, "remote-repo", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/remote-repo" })
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "remote-repo", Project: "app", Machine: "local",
		RootPath: "/work/remote-repo", RepositoryPath: "/work/remote-repo", WorktreeRelationship: export.WorktreeMain,
		GitRemote: "https://example.com/acme/remote.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))
	wtLocal := "/work/local-only/.claude/worktrees/wt-1"
	insertSession(t, d, "wt-live", "other", func(s *Session) { s.Machine, s.Cwd = "local", wtLocal })
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "wt-live", Project: "other", Machine: "local",
		RootPath: wtLocal, RepositoryPath: "/work/local-only", WorktreeRelationship: export.WorktreeLinked,
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))
	insertSession(t, d, "wt-gone", "app", func(s *Session) { s.Machine, s.Cwd = "local", wtLocal+"/sub" })
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "wt-gone", Project: "app", Machine: "local",
		RootPath: wtLocal + "/sub", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(time.Minute),
	}))

	res, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	for _, row := range res.Rows {
		if row.ID == "wt-gone" {
			assert.Equal(t, export.ProjectResolutionUnknown, row.ProjectReference.Resolution)
			assert.Nil(t, row.ProjectReference.Identity)
		}
	}
}

func TestProjectIdentityCatalogRebuildAndUpgradeSeeding(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	// Build an old archive with two repos under "app" and a live wt-9 bound to /work/app-v2.
	oldPath := filepath.Join(dir, "old.db")
	oldDB := testDBAtPath(t, oldPath, "old")
	wt9 := "/work/app-v2/.claude/worktrees/wt-9"
	for _, tc := range []struct {
		id, root, repo, remote string
		rel                    export.WorktreeRelationship
	}{
		{"v1", "/work/app-v1", "/work/app-v1", "https://example.com/acme/app-v1.git", export.WorktreeMain},
		{"v2", "/work/app-v2", "/work/app-v2", "https://example.com/acme/app-v2.git", export.WorktreeMain},
		{"wt9-live", wt9, "/work/app-v2", "https://example.com/acme/app-v2.git", export.WorktreeLinked},
	} {
		insertSession(t, oldDB, tc.id, "app", func(s *Session) { s.Machine, s.Cwd = "local", tc.root })
		require.NoError(t, oldDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: tc.id, Project: "app", Machine: "local",
			RootPath: tc.root, RepositoryPath: tc.repo, WorktreeRelationship: tc.rel,
			GitRemote: tc.remote, GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
	}
	require.NoError(t, oldDB.Close())

	// Rebuild observes wt-9 missing at T2 > T1 before copying metadata from old.db.
	rebuilt := testSessionExportDB(t)
	insertSession(t, rebuilt, "wt9-after", "app", func(s *Session) { s.Machine, s.Cwd = "local", wt9+"/pkg" })
	require.NoError(t, rebuilt.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "wt9-after", Project: "app", Machine: "local",
		RootPath: wt9 + "/pkg", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(time.Hour),
	}))
	require.NoError(t, rebuilt.CopySessionMetadataFrom(ctx, oldPath))

	state, found, err := rebuilt.GetProjectCheckoutState(ctx, "local", wt9)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, CheckoutStateMissing, state.State)
	assert.Equal(t, "/work/app-v2", state.RepositoryPath, "rebuild must keep historical repo link when fresh rebuild only saw missing")
	assert.Equal(t, now.Add(time.Hour), state.ObservedAt)

	exported, err := rebuilt.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	for _, row := range exported.Rows {
		if row.ID == "wt9-after" {
			require.NotNil(t, row.ProjectReference.Identity)
			assert.Equal(t, "example.com/acme/app-v2", row.ProjectReference.Identity.NormalizedRemote)
		}
	}

	// UpgradeExportSchemaInPlace creates and seeds missing catalog tables from live Git snapshots,
	// without guessing missing/non-Git presence for unverified unknown snapshots.
	legacyPath := filepath.Join(dir, "legacy.db")
	legacyDB := testDBAtPath(t, legacyPath, "legacy")
	insertSession(t, legacyDB, "s-git", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/app" })
	require.NoError(t, legacyDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "s-git", Project: "app", Machine: "local",
		RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
		GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))
	unverifiedWT := "/work/app/.claude/worktrees/unverified"
	insertSession(t, legacyDB, "s-unverified", "app", func(s *Session) { s.Machine, s.Cwd = "local", unverifiedWT })
	require.NoError(t, legacyDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "s-unverified", Project: "app", Machine: "local",
		RootPath: unverifiedWT, RemoteResolution: export.ProjectResolutionUnknown,
		ObservedAt: now.Add(time.Minute),
	}))
	_, err = legacyDB.getWriter().ExecContext(ctx, `
		DROP TABLE project_identity_repositories;
		DROP TABLE project_identity_checkout_states;`)
	require.NoError(t, err)
	require.NoError(t, legacyDB.Close())

	require.NoError(t, UpgradeExportSchemaInPlace(ctx, legacyPath, &SchemaUpgradeRequiredError{
		Table: "project_identity_repositories", Column: "repository_path",
	}))
	upgraded, err := OpenReadOnly(ctx, legacyPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })

	repos, err := upgraded.ListProjectRepositories(ctx, "local")
	require.NoError(t, err)
	require.Len(t, repos, 1)
	assert.Equal(t, "/work/app", repos[0].RepositoryPath)
	assert.Equal(t, "example.com/acme/app", repos[0].NormalizedRemote)

	gitState, found, err := upgraded.GetProjectCheckoutState(ctx, "local", "/work/app")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, CheckoutStateGit, gitState.State)
	assert.Equal(t, "/work/app", gitState.RepositoryPath)

	_, unverifiedFound, err := upgraded.GetProjectCheckoutState(ctx, "local", unverifiedWT)
	require.NoError(t, err)
	assert.False(t, unverifiedFound, "pre-upgrade unknown snapshots must not be guessed as missing or non-Git")
}

func TestProjectIdentityCatalogAdoptMachineIdentityMergesByNewestObservedAt(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	insertSession(t, d, "old-s", "app", func(s *Session) { s.Machine, s.Cwd = "old-host", "/work/app" })
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "old-s", Project: "app", Machine: "old-host",
		RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
		GitRemote: "https://example.com/acme/old-name.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))
	insertSession(t, d, "new-s", "app", func(s *Session) { s.Machine, s.Cwd = "inst-1", "/work/app" })
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "new-s", Project: "app", Machine: "inst-1",
		RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
		GitRemote: "https://example.com/acme/new-name.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now.Add(time.Hour),
	}))
	wtOld := "/work/app/.claude/worktrees/old-wt"
	insertSession(t, d, "old-wt", "app", func(s *Session) { s.Machine, s.Cwd = "old-host", wtOld })
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "old-wt", Project: "app", Machine: "old-host",
		RootPath: wtOld, RemoteResolution: export.ProjectResolutionUnknown,
		NonGitPresent: true, ObservedAt: now,
	}))

	require.NoError(t, d.AdoptMachineIdentity(ctx, "inst-1", []string{"old-host"}))

	repos, err := d.ListProjectRepositories(ctx, "inst-1")
	require.NoError(t, err)
	require.Len(t, repos, 1)
	assert.Equal(t, "example.com/acme/new-name", repos[0].NormalizedRemote)

	oldRepos, err := d.ListProjectRepositories(ctx, "old-host")
	require.NoError(t, err)
	assert.Empty(t, oldRepos)

	wtState, found, err := d.GetProjectCheckoutState(ctx, "inst-1", wtOld)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, CheckoutStateNonGit, wtState.State)
}

func TestProjectIdentityCatalogRepublishesAndBlocksEdgeCases(t *testing.T) {
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	t.Run("change stream republishes dependent worktrees on remote rename and checkout non-git flip", func(t *testing.T) {
		d := testSessionExportDB(t)
		ctx := t.Context()

		insertSession(t, d, "main-1", "app", func(s *Session) {
			s.Machine, s.Cwd = "local", "/work/app"
			s.StartedAt = Ptr("2026-07-28T10:00:00Z")
			s.EndedAt = Ptr("2026-07-28T10:01:00Z")
		})
		seedMessage(t, d, "main-1", 0, "user", "2026-07-28T10:00:00Z", "")
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "main-1", Project: "app", Machine: "local",
			RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/app-a.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))

		wtPath := "/work/app/.claude/worktrees/gone"
		insertSession(t, d, "wt-gone", "app", func(s *Session) {
			s.Machine, s.Cwd = "local", wtPath
			s.StartedAt = Ptr("2026-07-28T10:02:00Z")
			s.EndedAt = Ptr("2026-07-28T10:03:00Z")
		})
		seedMessage(t, d, "wt-gone", 0, "user", "2026-07-28T10:02:00Z", "")
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "wt-gone", Project: "app", Machine: "local",
			RootPath: wtPath, RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))

		// Initialize active conversation export and read initial checkpoint.
		_, err := d.EnsureConversationExportInitialized(ctx)
		require.NoError(t, err)
		first, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Limit: 100})
		require.NoError(t, err)
		require.NotEmpty(t, first.Checkpoint)

		// Renaming main-1's remote republishes wt-gone with the new remote.
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "main-1", Project: "app", Machine: "local",
			RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/app-b.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now.Add(time.Minute),
		}))
		afterRename, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: first.Checkpoint, Limit: 100})
		require.NoError(t, err)
		var sawRenamedWT bool
		for _, ch := range afterRename.Changes {
			if ch.SessionID == "wt-gone" && ch.Type == "session" {
				require.NotNil(t, ch.Project.Identity)
				assert.Equal(t, "example.com/acme/app-b", ch.Project.Identity.NormalizedRemote)
				sawRenamedWT = true
			}
		}
		assert.True(t, sawRenamedWT, "remote rename must republish dependent deleted-worktree session")

		// Observing wtPath as a live non-Git folder republishes wt-gone as unknown.
		insertSession(t, d, "wt-plain", "app", func(s *Session) { s.Machine, s.Cwd = "local", wtPath })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "wt-plain", Project: "app", Machine: "local",
			RootPath: wtPath, RemoteResolution: export.ProjectResolutionUnknown,
			NonGitPresent: true, ObservedAt: now.Add(2 * time.Minute),
		}))
		afterNonGit, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: afterRename.Checkpoint, Limit: 100})
		require.NoError(t, err)
		var sawUnknownWT bool
		for _, ch := range afterNonGit.Changes {
			if ch.SessionID == "wt-gone" && ch.Type == "session" {
				assert.Equal(t, export.ProjectResolutionUnknown, ch.Project.Resolution)
				assert.Nil(t, ch.Project.Identity)
				sawUnknownWT = true
			}
		}
		assert.True(t, sawUnknownWT, "non-Git reappearance must republish dependent deleted-worktree session")
	})

	t.Run("removing last remote and ambiguous-resolved-ambiguous block borrowing", func(t *testing.T) {
		d := testSessionExportDB(t)
		ctx := t.Context()

		insertSession(t, d, "main-1", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/app" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "main-1", Project: "app", Machine: "local",
			RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		wtPath := "/work/app/.claude/worktrees/gone"
		insertSession(t, d, "wt-gone", "app", func(s *Session) { s.Machine, s.Cwd = "local", wtPath })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "wt-gone", Project: "app", Machine: "local",
			RootPath: wtPath, RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))

		// Refresh main-1 with no remote (remote removed on disk).
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "main-1", Project: "app", Machine: "local",
			RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now.Add(time.Minute),
		}))
		res, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
		require.NoError(t, err)
		for _, row := range res.Rows {
			if row.ID == "wt-gone" {
				assert.Equal(t, export.ProjectResolutionUnknown, row.ProjectReference.Resolution)
			}
		}

		// Ambiguous -> resolved -> ambiguous on another project blocks borrowing.
		insertSession(t, d, "amb-1", "beta", func(s *Session) { s.Machine, s.Cwd = "local", "/work/beta" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "amb-1", Project: "beta", Machine: "local",
			RootPath: "/work/beta", RepositoryPath: "/work/beta", WorktreeRelationship: export.WorktreeMain,
			RemoteResolution: export.ProjectResolutionAmbiguous, RemoteCandidateCount: 2, ObservedAt: now,
		}))
		insertSession(t, d, "amb-2", "beta", func(s *Session) { s.Machine, s.Cwd = "local", "/work/beta" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "amb-2", Project: "beta", Machine: "local",
			RootPath: "/work/beta", RepositoryPath: "/work/beta", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/beta.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now.Add(time.Minute),
		}))
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "amb-1", Project: "beta", Machine: "local",
			RootPath: "/work/beta", RepositoryPath: "/work/beta", WorktreeRelationship: export.WorktreeMain,
			RemoteResolution: export.ProjectResolutionAmbiguous, RemoteCandidateCount: 2, ObservedAt: now.Add(2 * time.Minute),
		}))
		insertSession(t, d, "beta-wt", "beta", func(s *Session) { s.Machine, s.Cwd = "local", "/work/beta/.claude/worktrees/gone" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "beta-wt", Project: "beta", Machine: "local",
			RootPath: "/work/beta/.claude/worktrees/gone", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now.Add(2 * time.Minute),
		}))
		res, err = d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 20})
		require.NoError(t, err)
		for _, row := range res.Rows {
			if row.ID == "beta-wt" {
				assert.Equal(t, export.ProjectResolutionUnknown, row.ProjectReference.Resolution)
			}
		}
	})

	t.Run("explicit prefix mapping checks exact cwd non-git state without blocking siblings", func(t *testing.T) {
		d := testSessionExportDB(t)
		ctx := t.Context()

		insertSession(t, d, "app-main", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/app" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "app-main", Project: "app", Machine: "local",
			RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		_, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
			Machine: "local", PathPrefix: "/custom-pool", Layout: WorktreeMappingLayoutExplicit, Project: "app", Enabled: true,
		})
		require.NoError(t, err)

		insertSession(t, d, "sub-a", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/custom-pool/a" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "sub-a", Project: "app", Machine: "local",
			RootPath: "/custom-pool/a", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))
		insertSession(t, d, "sub-b", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/custom-pool/b" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "sub-b", Project: "app", Machine: "local",
			RootPath: "/custom-pool/b", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))
		// /custom-pool/a reappears as a live non-Git directory; sub-a is blocked while sub-b still resolves.
		insertSession(t, d, "sub-a-plain", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/custom-pool/a" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "sub-a-plain", Project: "app", Machine: "local",
			RootPath: "/custom-pool/a", RemoteResolution: export.ProjectResolutionUnknown,
			NonGitPresent: true, ObservedAt: now.Add(time.Minute),
		}))

		res, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
		require.NoError(t, err)
		byID := make(map[string]SessionSummaryRow, len(res.Rows))
		for _, row := range res.Rows {
			byID[row.ID] = row
		}
		assert.Equal(t, export.ProjectResolutionUnknown, byID["sub-a"].ProjectReference.Resolution)
		assert.Equal(t, export.ProjectResolutionResolved, byID["sub-b"].ProjectReference.Resolution)
	})

	t.Run("manually assigned donor session does not lend remote to target project", func(t *testing.T) {
		d := testSessionExportDB(t)
		ctx := t.Context()

		insertSession(t, d, "alpha-main", "alpha", func(s *Session) { s.Machine, s.Cwd = "local", "/work/alpha" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "alpha-main", Project: "alpha", Machine: "local",
			RootPath: "/work/alpha", RepositoryPath: "/work/alpha", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/alpha.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		// Manually move alpha-main into beta.
		_, err := d.AssignSessionProject(ctx, "alpha-main", "beta")
		require.NoError(t, err)

		insertSession(t, d, "beta-wt", "beta", func(s *Session) { s.Machine, s.Cwd = "local", "/work/beta/.claude/worktrees/gone" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "beta-wt", Project: "beta", Machine: "local",
			RootPath: "/work/beta/.claude/worktrees/gone", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))

		res, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
		require.NoError(t, err)
		for _, row := range res.Rows {
			if row.ID == "beta-wt" {
				assert.Equal(t, export.ProjectResolutionUnknown, row.ProjectReference.Resolution)
				assert.Nil(t, row.ProjectReference.Identity)
			}
		}
	})

	t.Run("absence-nongit-absence updates timestamp and rejects delayed older nongit", func(t *testing.T) {
		d := testSessionExportDB(t)
		ctx := t.Context()

		insertSession(t, d, "app-main", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/app" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "app-main", Project: "app", Machine: "local",
			RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		wt := "/work/app/.claude/worktrees/wt1"
		insertSession(t, d, "s1", "app", func(s *Session) { s.Machine, s.Cwd = "local", wt })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s1", Project: "app", Machine: "local",
			RootPath: wt, RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))
		insertSession(t, d, "s2", "app", func(s *Session) { s.Machine, s.Cwd = "local", wt })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s2", Project: "app", Machine: "local",
			RootPath: wt, RemoteResolution: export.ProjectResolutionUnknown,
			NonGitPresent: true, ObservedAt: now.Add(time.Minute),
		}))
		// s1 sees absence again at T3 > T2, clearing non_git_present on the checkout.
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s1", Project: "app", Machine: "local",
			RootPath: wt, RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now.Add(3 * time.Minute),
		}))
		// Delayed older non-Git at T2.5 must not roll back T3 absence.
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s2", Project: "app", Machine: "local",
			RootPath: wt, RemoteResolution: export.ProjectResolutionUnknown,
			NonGitPresent: true, ObservedAt: now.Add(2 * time.Minute),
		}))

		state, found, err := d.GetProjectCheckoutState(ctx, "local", wt)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, CheckoutStateMissing, state.State)
		assert.Equal(t, now.Add(3*time.Minute), state.ObservedAt)

		res, err := d.ExportSessionSummaries(ctx, SessionExportOptions{Limit: 10})
		require.NoError(t, err)
		for _, row := range res.Rows {
			if row.ID == "s1" {
				assert.Equal(t, export.ProjectResolutionResolved, row.ProjectReference.Resolution)
			}
		}
	})
}

func TestProjectIdentityCatalogClearHostSourcesAndDeferredSeed(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	t.Run("ClearHostSources removes catalog rows and configured rules snapshot", func(t *testing.T) {
		d := testDB(t)
		require.NoError(t, d.SetSyncState(ctx, artifactLocalInstallationStateKey, "local"))
		insertSession(t, d, "s1", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/app" })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s1", Project: "app", Machine: "local",
			RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		require.NoError(t, d.BindConfiguredWorktreeMappings(ctx, []worktree.Rule{
			{PathPrefix: "/pool", Layout: worktree.LayoutPattern, Pattern: "{repo}/*"},
		}))

		require.NoError(t, d.ClearHostSources(ctx))

		repos, err := d.ListProjectRepositories(ctx, "")
		require.NoError(t, err)
		assert.Empty(t, repos)

		_, found, err := d.GetProjectCheckoutState(ctx, "local", "/work/app")
		require.NoError(t, err)
		assert.False(t, found)

		var hasConfigSnap bool
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE key = ?)`,
			configuredWorktreeMappingsSnapshotKey,
		).Scan(&hasConfigSnap))
		assert.False(t, hasConfigSnap)
	})

	t.Run("RunDeferredMaintenance seeds catalog even after new ingestion writes a row", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "daemon.db")
		seedDB := testDBAtPath(t, path, "seed")
		insertSession(t, seedDB, "legacy-git", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/legacy" })
		require.NoError(t, seedDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "legacy-git", Project: "app", Machine: "local",
			RootPath: "/work/legacy", RepositoryPath: "/work/legacy", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/legacy.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		// Simulate an archive upgraded before catalog seeding ran.
		_, err := seedDB.getWriter().ExecContext(ctx, `
			DELETE FROM project_identity_repositories;
			DELETE FROM project_identity_checkout_states;
			DELETE FROM archive_metadata WHERE key = ?`, projectIdentityCatalogSeededKey)
		require.NoError(t, err)
		require.NoError(t, seedDB.Close())

		daemonDB, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = daemonDB.Close() })
		assert.True(t, daemonDB.DeferredMaintenancePending())

		// Ingesting a brand-new session before deferred maintenance runs writes one
		// catalog row, which must not suppress seeding legacy rows during maintenance.
		insertSession(t, daemonDB, "new-git", "newapp", func(s *Session) { s.Machine, s.Cwd = "local", "/work/newapp" })
		require.NoError(t, daemonDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "new-git", Project: "newapp", Machine: "local",
			RootPath: "/work/newapp", RepositoryPath: "/work/newapp", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/newapp.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now.Add(time.Minute),
		}))

		require.NoError(t, daemonDB.RunDeferredMaintenance(ctx))
		assert.False(t, daemonDB.DeferredMaintenancePending())

		repos, err := daemonDB.ListProjectRepositories(ctx, "local")
		require.NoError(t, err)
		require.Len(t, repos, 2)
		assert.Equal(t, "/work/legacy", repos[0].RepositoryPath)
		assert.Equal(t, "/work/newapp", repos[1].RepositoryPath)
	})
}

func TestProjectIdentityCatalogAllExportMatchesPaginatedExport(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	insertSession(t, d, "main-1", "app", func(s *Session) {
		s.Machine, s.Cwd = "local", "/work/app"
		s.StartedAt = Ptr("2026-07-28T10:00:00Z")
		s.EndedAt = Ptr("2026-07-28T10:01:00Z")
	})
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "main-1", Project: "app", Machine: "local",
		RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
		GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))
	insertSession(t, d, "wt-gone", "app", func(s *Session) {
		s.Machine, s.Cwd = "local", "/users/dev/.codex/worktrees/a1b2/app"
		s.StartedAt = Ptr("2026-07-28T10:02:00Z")
		s.EndedAt = Ptr("2026-07-28T10:03:00Z")
	})
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "wt-gone", Project: "app", Machine: "local",
		RootPath: "/users/dev/.codex/worktrees/a1b2/app", RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now,
	}))
	insertSession(t, d, "mapped-live", "slot-live", func(s *Session) {
		s.Machine, s.Cwd = "local", "/pool/app/slot-live"
		s.StartedAt = Ptr("2026-07-28T10:04:00Z")
		s.EndedAt = Ptr("2026-07-28T10:05:00Z")
	})
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "mapped-live", Project: "slot-live", Machine: "local",
		RootPath: "/pool/app/slot-live", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeLinked,
		GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))
	_, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
		Machine: "local", PathPrefix: "/pool", Layout: WorktreeMappingLayoutPattern, Pattern: "{repo}/*", Enabled: true,
	})
	require.NoError(t, err)
	_, err = d.ApplyWorktreeProjectMappings(ctx, "local")
	require.NoError(t, err)

	pages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Limit: 100})
	require.NoError(t, err)
	byID := make(map[string]SessionSummaryRow)
	for _, page := range pages {
		for _, row := range page.Rows {
			byID[row.ID] = row
		}
	}
	appKey := byID["main-1"].ProjectReference.ProjectKey
	require.NotEmpty(t, appKey)
	require.NotNil(t, byID["wt-gone"].ProjectReference.Identity)
	assert.Equal(t, "example.com/acme/app", byID["wt-gone"].ProjectReference.Identity.NormalizedRemote)
	assert.Equal(t, appKey, byID["mapped-live"].ProjectReference.ProjectKey)
}

func TestProjectIdentityCatalogNestedRepoAndNonGitInvalidation(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	t.Run("independent nested repository does not bind enclosing worktree root", func(t *testing.T) {
		d := testSessionExportDB(t)
		outerWT := "/work/app/.claude/worktrees/wt1"
		nestedRepo := outerWT + "/vendor/nested-lib"
		insertSession(t, d, "nested", "nested-lib", func(s *Session) { s.Machine, s.Cwd = "local", nestedRepo })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "nested", Project: "nested-lib", Machine: "local",
			RootPath: nestedRepo, RepositoryPath: nestedRepo, WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/nested-lib.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))

		_, outerFound, err := d.GetProjectCheckoutState(ctx, "local", outerWT)
		require.NoError(t, err)
		assert.False(t, outerFound, "enclosing worktree must not inherit nested repo binding")

		nestedState, nestedFound, err := d.GetProjectCheckoutState(ctx, "local", nestedRepo)
		require.NoError(t, err)
		require.True(t, nestedFound)
		assert.Equal(t, nestedRepo, nestedState.RepositoryPath)
	})

	t.Run("delayed older git observation does not restore link cleared by non-git invalidation", func(t *testing.T) {
		d := testSessionExportDB(t)
		for _, tc := range []struct{ id, repo, remote string }{
			{"v1", "/work/app-v1", "https://example.com/acme/app-v1.git"},
			{"v2", "/work/app-v2", "https://example.com/acme/app-v2.git"},
		} {
			insertSession(t, d, tc.id, "app", func(s *Session) { s.Machine, s.Cwd = "local", tc.repo })
			require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
				SessionID: tc.id, Project: "app", Machine: "local",
				RootPath: tc.repo, RepositoryPath: tc.repo, WorktreeRelationship: export.WorktreeMain,
				GitRemote: tc.remote, GitRemoteName: "origin",
				RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
			}))
		}
		wt9 := "/work/app-v2/.claude/worktrees/wt-9"
		// T1: git -> T2: non_git (invalidates link) -> T3: missing -> delayed T1.5 git must NOT restore link.
		insertSession(t, d, "s-git-t1", "app", func(s *Session) { s.Machine, s.Cwd = "local", wt9 })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s-git-t1", Project: "app", Machine: "local",
			RootPath: wt9, RepositoryPath: "/work/app-v2", WorktreeRelationship: export.WorktreeLinked,
			GitRemote: "https://example.com/acme/app-v2.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		insertSession(t, d, "s-nongit-t2", "app", func(s *Session) { s.Machine, s.Cwd = "local", wt9 })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s-nongit-t2", Project: "app", Machine: "local",
			RootPath: wt9, RemoteResolution: export.ProjectResolutionUnknown,
			NonGitPresent: true, ObservedAt: now.Add(2 * time.Minute),
		}))
		insertSession(t, d, "s-missing-t3", "app", func(s *Session) { s.Machine, s.Cwd = "local", wt9 })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s-missing-t3", Project: "app", Machine: "local",
			RootPath: wt9, RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now.Add(3 * time.Minute),
		}))
		insertSession(t, d, "s-delayed-git", "app", func(s *Session) { s.Machine, s.Cwd = "local", wt9 })
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "s-delayed-git", Project: "app", Machine: "local",
			RootPath: wt9, RepositoryPath: "/work/app-v2", WorktreeRelationship: export.WorktreeLinked,
			GitRemote: "https://example.com/acme/app-v2.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now.Add(time.Minute),
		}))

		state, found, err := d.GetProjectCheckoutState(ctx, "local", wt9)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, CheckoutStateMissing, state.State)
		assert.Empty(t, state.RepositoryPath, "older git observation must not cross T2 non-Git invalidation")
	})
}

func TestProjectIdentityCatalogChangeStreamRepublishesAssignmentsAndMappings(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

	t.Run("same-project assignment, donor move, and pattern boundary edit republish unknown sessions", func(t *testing.T) {
		d := testSessionExportDB(t)
		insertSession(t, d, "app-main", "app", func(s *Session) {
			s.Machine, s.Cwd = "local", "/work/app"
			s.StartedAt = Ptr("2026-07-28T10:00:00Z")
			s.EndedAt = Ptr("2026-07-28T10:01:00Z")
		})
		seedMessage(t, d, "app-main", 0, "user", "2026-07-28T10:00:00Z", "")
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "app-main", Project: "app", Machine: "local",
			RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		insertSession(t, d, "pool-gone", "slot-gone", func(s *Session) {
			s.Machine, s.Cwd = "local", "/pool/app/slot-gone"
			s.StartedAt = Ptr("2026-07-28T10:02:00Z")
			s.EndedAt = Ptr("2026-07-28T10:03:00Z")
		})
		seedMessage(t, d, "pool-gone", 0, "user", "2026-07-28T10:02:00Z", "")
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "pool-gone", Project: "slot-gone", Machine: "local",
			RootPath: "/pool/app/slot-gone", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))
		mapping, err := d.CreateWorktreeProjectMapping(ctx, WorktreeProjectMapping{
			Machine: "local", PathPrefix: "/pool", Layout: WorktreeMappingLayoutPattern, Pattern: "{repo}/*", Enabled: true,
		})
		require.NoError(t, err)
		_, err = d.ApplyWorktreeProjectMappings(ctx, "local")
		require.NoError(t, err)

		_, err = d.EnsureConversationExportInitialized(ctx)
		require.NoError(t, err)
		page0, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Limit: 100})
		require.NoError(t, err)

		// Assigning pool-gone to its current project ("app") drops mapped eligibility -> must republish unknown.
		_, err = d.AssignSessionProject(ctx, "pool-gone", "app")
		require.NoError(t, err)
		page1, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: page0.Checkpoint, Limit: 100})
		require.NoError(t, err)
		var sawUnassigned bool
		for _, ch := range page1.Changes {
			if ch.SessionID == "pool-gone" && ch.Type == "session" {
				assert.Equal(t, export.ProjectResolutionUnknown, ch.Project.Resolution)
				sawUnassigned = true
			}
		}
		assert.True(t, sawUnassigned, "same-project manual assignment on unknown mapped session must republish")

		// Clearing assignment restores mapped eligibility -> must republish resolved.
		_, err = d.ClearSessionProjectAssignment(ctx, "pool-gone")
		require.NoError(t, err)
		page2, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: page1.Checkpoint, Limit: 100})
		require.NoError(t, err)
		var sawRestored bool
		for _, ch := range page2.Changes {
			if ch.SessionID == "pool-gone" && ch.Type == "session" {
				assert.Equal(t, export.ProjectResolutionResolved, ch.Project.Resolution)
				sawRestored = true
			}
		}
		assert.True(t, sawRestored, "clearing manual assignment on unknown mapped session must republish")

		// Editing mapping from dynamic pattern to explicit prefix keeps label "app" while
		// changing the checkout lookup boundary -> must republish pool-gone.
		_, err = d.UpdateWorktreeProjectMapping(ctx, "local", mapping.ID, WorktreeProjectMapping{
			PathPrefix: "/pool", Layout: WorktreeMappingLayoutExplicit, Project: "app", Enabled: true,
		})
		require.NoError(t, err)
		page3, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: page2.Checkpoint, Limit: 100})
		require.NoError(t, err)
		var sawBoundaryChange bool
		for _, ch := range page3.Changes {
			if ch.SessionID == "pool-gone" && ch.Type == "session" {
				sawBoundaryChange = true
			}
		}
		assert.True(t, sawBoundaryChange, "mapping boundary edit with unchanged label must republish unknown session")

		// Moving app-main (sole remote donor for app) to another project must republish dependent unknown sessions.
		insertSession(t, d, "wt-codex", "app", func(s *Session) {
			s.Machine, s.Cwd = "local", "/users/dev/.codex/worktrees/a1b2/app"
			s.StartedAt = Ptr("2026-07-28T10:04:00Z")
			s.EndedAt = Ptr("2026-07-28T10:05:00Z")
		})
		seedMessage(t, d, "wt-codex", 0, "user", "2026-07-28T10:04:00Z", "")
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "wt-codex", Project: "app", Machine: "local",
			RootPath: "/users/dev/.codex/worktrees/a1b2/app", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))
		page4, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: page3.Checkpoint, Limit: 100})
		require.NoError(t, err)

		_, err = d.AssignSessionProject(ctx, "app-main", "other")
		require.NoError(t, err)
		page5, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: page4.Checkpoint, Limit: 100})
		require.NoError(t, err)
		var sawDonorLost bool
		for _, ch := range page5.Changes {
			if ch.SessionID == "wt-codex" && ch.Type == "session" {
				assert.Equal(t, export.ProjectResolutionUnknown, ch.Project.Resolution)
				sawDonorLost = true
			}
		}
		assert.True(t, sawDonorLost, "moving sole remote donor out of app must republish dependent unknown sessions")
	})

	t.Run("configured worktree rule removal republishes sessions on writable bind and skips writes on read-only bind", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config-bind.db")
		d := testDBAtPath(t, path, "config-bind")
		require.NoError(t, d.SetSyncState(ctx, artifactLocalInstallationStateKey, "local"))

		insertSession(t, d, "app-main", "app", func(s *Session) {
			s.Machine, s.Cwd = "local", "/work/app"
			s.StartedAt = Ptr("2026-07-28T10:00:00Z")
			s.EndedAt = Ptr("2026-07-28T10:01:00Z")
		})
		seedMessage(t, d, "app-main", 0, "user", "2026-07-28T10:00:00Z", "")
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "app-main", Project: "app", Machine: "local",
			RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
			GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
			RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
		}))
		insertSession(t, d, "cfg-gone", "app", func(s *Session) {
			s.Machine, s.Cwd = "local", "/cfgpool/app/slot-1"
			s.StartedAt = Ptr("2026-07-28T10:02:00Z")
			s.EndedAt = Ptr("2026-07-28T10:03:00Z")
		})
		seedMessage(t, d, "cfg-gone", 0, "user", "2026-07-28T10:02:00Z", "")
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
			SessionID: "cfg-gone", Project: "app", Machine: "local",
			RootPath: "/cfgpool/app/slot-1", RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutMissing: true, ObservedAt: now,
		}))

		rules := []worktree.Rule{{PathPrefix: "/cfgpool", Layout: worktree.LayoutPattern, Pattern: "{repo}/*"}}
		require.NoError(t, d.BindConfiguredWorktreeMappings(ctx, rules))
		_, err := d.EnsureConversationExportInitialized(ctx)
		require.NoError(t, err)
		page0, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Limit: 100})
		require.NoError(t, err)

		// Removing the last configured rule republishes cfg-gone as unknown.
		require.NoError(t, d.BindConfiguredWorktreeMappings(ctx, nil))
		page1, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: page0.Checkpoint, Limit: 100})
		require.NoError(t, err)
		var sawRemovedRule bool
		for _, ch := range page1.Changes {
			if ch.SessionID == "cfg-gone" && ch.Type == "session" {
				assert.Equal(t, export.ProjectResolutionUnknown, ch.Project.Resolution)
				sawRemovedRule = true
			}
		}
		assert.True(t, sawRemovedRule, "removing last configured rule must republish affected sessions")
		require.NoError(t, d.Close())

		// Read-only binding must succeed without attempting writes.
		ro, err := OpenReadOnly(ctx, path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = ro.Close() })
		require.NoError(t, ro.BindConfiguredWorktreeMappings(ctx, rules))
	})
}
