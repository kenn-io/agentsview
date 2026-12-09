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

	// UpgradeExportSchemaInPlace creates and seeds missing catalog tables from snapshots.
	legacyPath := filepath.Join(dir, "legacy.db")
	legacyDB := testDBAtPath(t, legacyPath, "legacy")
	insertSession(t, legacyDB, "s-git", "app", func(s *Session) { s.Machine, s.Cwd = "local", "/work/app" })
	require.NoError(t, legacyDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "s-git", Project: "app", Machine: "local",
		RootPath: "/work/app", RepositoryPath: "/work/app", WorktreeRelationship: export.WorktreeMain,
		GitRemote: "https://example.com/acme/app.git", GitRemoteName: "origin",
		RemoteResolution: export.ProjectResolutionResolved, ObservedAt: now,
	}))
	plainWT := "/work/app/.claude/worktrees/plain"
	insertSession(t, legacyDB, "s-plain", "app", func(s *Session) { s.Machine, s.Cwd = "local", plainWT })
	require.NoError(t, legacyDB.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "s-plain", Project: "app", Machine: "local",
		RootPath: plainWT, RemoteResolution: export.ProjectResolutionUnknown,
		NonGitPresent: true, ObservedAt: now.Add(time.Minute),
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

	plainState, found, err := upgraded.GetProjectCheckoutState(ctx, "local", plainWT)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, CheckoutStateNonGit, plainState.State)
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
