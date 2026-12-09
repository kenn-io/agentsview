package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/export"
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

	// Bound repo /work/local-only has no remote, while another repo in project "app" has one.
	insertSession(t, d, "remote-repo", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/remote-repo" })
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "remote-repo", Project: "app", Machine: "local",
		RootPath: "/work/remote-repo", RepositoryPath: "/work/remote-repo", WorktreeRelationship: export.WorktreeMain,
		GitRemote: "https://example.com/acme/remote.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))
	wtLocal := "/work/local-only/.claude/worktrees/wt-1"
	insertSession(t, d, "wt-live", "app", func(s *Session) { s.Machine, s.Cwd = "local", wtLocal })
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "wt-live", Project: "app", Machine: "local",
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
