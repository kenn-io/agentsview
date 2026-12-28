package projectdb

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

func TestListArchiveWorktreeCandidatesFallsBackAndBoundsExamples(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	const raw = "branch-label"
	for i := range 12 {
		id := "aggregate-" + string(rune('a'+i))
		seedCandidateSession(t, d, id, raw, "host.example",
			"/srv/repository/subdir", "2025-06-02T10:00:00Z")
	}
	seedCandidateSession(t, d, "fallback", raw, "host.example",
		"/opt/exact", "2025-06-02T10:00:00Z")
	deleteCandidateSnapshot(t, d, "fallback")
	seedCandidateSession(t, d, "unavailable", raw, "host.example", "",
		"2025-06-02T10:00:00Z")
	deleteCandidateSnapshot(t, d, "unavailable")
	require.NoError(t, d.UpsertSession(ctx, db.Session{
		ID: "zero-message", Project: raw, Machine: "host.example",
		Agent: "codex",
	}), "seed zero-message candidate session")
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			Project: raw, Machine: "host.example", RootPath: "/srv/repository",
		}), "seed aggregate evidence")
	projects, err := d.BuildProjectIdentityMap(ctx, []string{raw})
	require.NoError(t, err)

	request := ArchiveWorktreeCandidateRequest{
		ProjectLabel: raw, ProjectKey: projects[raw].ProjectKey,
	}
	candidates, err := d.ListArchiveWorktreeCandidates(ctx, request)
	require.NoError(t, err)
	require.Len(t, candidates, 3)
	assert.Equal(t, "aggregate", candidates[0].EvidenceKind)
	assert.Equal(t, 12, candidates[0].ContributingSessions)
	assert.Len(t, candidates[0].Examples, 10)
	assert.Equal(t, "fallback", candidates[1].EvidenceKind)
	assert.Equal(t, "/opt/exact", candidates[1].SuggestedPrefix)
	assert.False(t, candidates[2].Available)
	assert.Empty(t, candidates[2].SuggestedPrefix)
	assert.Equal(t, "unavailable", candidates[2].EvidenceKind)
	assert.Equal(t, 2, candidates[2].ContributingSessions,
		"folder counts include the same zero-message sessions as inventory")
	again, err := d.ListArchiveWorktreeCandidates(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, candidates, again, "candidate order and IDs should be deterministic")
}

func TestBuildWorktreeCandidatesDoesNotSuggestFilesystemRoots(t *testing.T) {
	tests := []struct {
		name      string
		cwd       string
		wantPath  string
		available bool
	}{
		{name: "posix root", cwd: "/", wantPath: "/"},
		{name: "windows drive root", cwd: `C:\`, wantPath: "C:/"},
		{name: "unc share root", cwd: `\\server\share`, wantPath: "//server/share/"},
		{
			name: "repository directory", cwd: "/srv/repository",
			wantPath: "/srv/repository", available: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidates := BuildWorktreeCandidates(
				[]WorktreeCandidateSession{{
					ID: "session", Project: "unknown",
					Machine: "host.example", Cwd: tt.cwd,
				}},
				nil,
			)
			require.Len(t, candidates, 1)
			assert.Equal(t, tt.wantPath, candidates[0].SuggestedPrefix)
			assert.Equal(t, tt.available, candidates[0].Available)
		})
	}
}

func TestBuildWorktreeCandidatesCollapsesObservedPaths(t *testing.T) {
	t.Parallel()
	fixtures := []struct{ id, cwd string }{
		{"claude-a", "/srv/repo/.claude/worktrees/run-a/src"},
		{"claude-b", "/srv/repo/.claude/worktrees/run-b"},
		{"t3-a", "/srv/.t3/worktrees/repo/run-a"},
		{"t3-b", "/srv/.t3/worktrees/repo/run-b"},
		{"drive-d-a", `D:\Repos\repo-feature-a`},
		{"drive-d-b", `D:\Repos\repo-feature-b`},
		{"drive-d-c", `D:\Repos\repo-feature-b`},
		{"drive-c", `C:\Apps\repo`},
		{"other", "/opt/single-checkout"},
	}
	sessions := make([]WorktreeCandidateSession, 0, len(fixtures))
	for _, fixture := range fixtures {
		sessions = append(sessions, WorktreeCandidateSession{
			ID: fixture.id, Project: "selected", Machine: "host.example", Cwd: fixture.cwd,
		})
	}
	// An unrelated observation is not another folder to suggest.
	got := BuildWorktreeCandidates(sessions, []export.ProjectIdentityObservation{{
		Project: "selected", Machine: "host.example", RootPath: "/invented/sibling",
	}})
	require.Len(t, got, 5)
	assert.Equal(t, "D:/Repos", got[0].SuggestedPrefix,
		"the largest observed session group is first, not drive C")
	assert.Equal(t, 3, got[0].ContributingSessions)
	assert.Equal(t, 2, got[0].DistinctCwds)
	byPrefix := make(map[string]WorktreeReclassificationCandidate)
	for _, candidate := range got {
		byPrefix[candidate.SuggestedPrefix] = candidate
		for _, example := range candidate.Examples {
			assert.True(t, db.WorktreePathMatches(candidate.SuggestedPrefix, example.Cwd),
				"a suggested prefix must contain its actual recorded paths")
		}
	}
	assert.Equal(t, "worktree", byPrefix["/srv/repo/.claude/worktrees"].EvidenceKind)
	assert.Equal(t, 2, byPrefix["/srv/.t3/worktrees/repo"].ContributingSessions)
	assert.Equal(t, 1, byPrefix["C:/Apps/repo"].ContributingSessions)
	assert.Equal(t, 1, byPrefix["/opt/single-checkout"].ContributingSessions)
}

func TestListArchiveWorktreeCandidatesSelectsByProjectIdentity(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	const (
		clickedRaw = "/private/example/repository"
		otherRaw   = "/another/private/repository"
	)

	seedCandidateSession(t, d, "clicked", clickedRaw, "host-a.example",
		"/srv/worktrees/repository/feature/cmd", "2025-06-02T10:00:00Z")
	seedCandidateSession(t, d, "same-display-other-key", otherRaw, "host-a.example",
		"/srv/worktrees/other/main", "2025-06-02T10:00:00Z")
	setCandidateSnapshot(t, d, "clicked", clickedRaw, "host-a.example",
		"/srv/worktrees/repository", "/srv/worktrees/repository/feature")
	setCandidateSnapshot(t, d, "same-display-other-key", otherRaw, "host-a.example",
		"/srv/worktrees/other", "/srv/worktrees/other/main")

	projects, err := d.BuildProjectIdentityMap(ctx, []string{clickedRaw, otherRaw})
	require.NoError(t, err)
	require.NotEqual(t, projects[clickedRaw].ProjectKey, projects[otherRaw].ProjectKey)
	require.Equal(t, export.SafeProjectDisplayLabel(clickedRaw),
		export.SafeProjectDisplayLabel(otherRaw),
		"fixture must collide on display label so only the key disambiguates")

	candidates, err := d.ListArchiveWorktreeCandidates(ctx, ArchiveWorktreeCandidateRequest{
		ProjectLabel: export.SafeProjectDisplayLabel(clickedRaw),
		ProjectKey:   projects[clickedRaw].ProjectKey,
	})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	// A single-session snapshot group has no sibling cwd to intersect
	// against, so the longest-common-directory-prefix logic in
	// candidateFromGroup returns the session's own cwd unchanged rather than
	// the snapshot's resolved worktree root.
	assert.Equal(t, "/srv/worktrees/repository/feature/cmd", candidates[0].SuggestedPrefix)
	assert.Equal(t, 1, candidates[0].ContributingSessions)
	require.Len(t, candidates[0].Examples, 1)
	assert.Equal(t, "clicked", candidates[0].Examples[0].SessionID)
}

func TestListArchiveWorktreeCandidatesExcludesDifferentProjectKeys(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()
	const (
		primary = "current-project-name"
		alias   = "historical-project-name"
		machine = "host-a.example"
		remote  = "https://example.com/team/repository.git"
	)
	for _, fixture := range []struct {
		id, project, cwd string
	}{
		{"primary-session", primary, "/srv/worktrees/repo/feature/cmd"},
		{"alias-session", alias, "/srv/worktrees/repo/feature/frontend"},
	} {
		seedCandidateSession(
			t, d, fixture.id, fixture.project, machine, fixture.cwd,
			"2025-06-02T10:00:00Z",
		)
		require.NoError(t, d.UpsertProjectIdentityObservation(ctx,
			export.ProjectIdentityObservation{
				SessionID: fixture.id, Project: fixture.project, Machine: machine,
				RootPath:         "/srv/worktrees/repo",
				WorktreeRootPath: "/srv/worktrees/repo/feature",
				GitRemote:        remote,
				RemoteResolution: export.ProjectResolutionResolved,
				ObservedAt:       time.Date(2025, 6, 2, 10, 0, 0, 0, time.UTC),
			},
		))
	}

	projects, err := d.BuildProjectIdentityMap(
		ctx, []string{primary, alias},
	)
	require.NoError(t, err)
	require.NotNil(t, projects[primary].Identity)
	require.NotNil(t, projects[alias].Identity)
	require.Equal(t, projects[primary].Identity.Key, projects[alias].Identity.Key)
	require.NotEqual(t, projects[primary].ProjectKey, projects[alias].ProjectKey)
	require.NotEqual(t, export.SafeProjectDisplayLabel(primary),
		export.SafeProjectDisplayLabel(alias))

	candidates, err := d.ListArchiveWorktreeCandidates(
		ctx, ArchiveWorktreeCandidateRequest{
			ProjectLabel: export.SafeProjectDisplayLabel(primary),
			ProjectKey:   projects[primary].ProjectKey,
		},
	)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, 1, candidates[0].ContributingSessions)
	require.Len(t, candidates[0].Examples, 1)
	assert.Equal(t, "primary-session", candidates[0].Examples[0].SessionID)
	assert.Equal(t, "/srv/worktrees/repo/feature/cmd",
		candidates[0].SuggestedPrefix)
}

func TestListArchiveWorktreeCandidatesIgnoresDateRange(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	const raw = "date-spread-project"

	seedCandidateSession(t, d, "old-session", raw, "host-a.example",
		"/srv/worktrees/repository/feature/cmd", "2020-01-01T10:00:00Z")
	seedCandidateSession(t, d, "new-session", raw, "host-a.example",
		"/srv/worktrees/repository/feature/frontend", "2025-06-02T10:00:00Z")
	setCandidateSnapshot(t, d, "old-session", raw, "host-a.example",
		"/srv/worktrees/repository", "/srv/worktrees/repository/feature")
	setCandidateSnapshot(t, d, "new-session", raw, "host-a.example",
		"/srv/worktrees/repository", "/srv/worktrees/repository/feature")

	projects, err := d.BuildProjectIdentityMap(ctx, []string{raw})
	require.NoError(t, err)

	candidates, err := d.ListArchiveWorktreeCandidates(ctx, ArchiveWorktreeCandidateRequest{
		ProjectLabel: export.SafeProjectDisplayLabel(raw),
		ProjectKey:   projects[raw].ProjectKey,
	})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	assert.Equal(t, "snapshot", candidates[0].EvidenceKind)
	assert.Equal(t, "/srv/worktrees/repository/feature", candidates[0].SuggestedPrefix)
	assert.Equal(t, 2, candidates[0].ContributingSessions,
		"archive-wide selection must cover both the old and new session")
	assert.Equal(t, 2, candidates[0].DistinctCwds)
	assert.True(t, candidates[0].Available)
}

func TestListArchiveWorktreeCandidatesKeyMismatch(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	const raw = "mismatch-project"

	seedCandidateSession(t, d, "session-a", raw, "host-a.example",
		"/srv/worktrees/repository/feature", "2025-06-02T10:00:00Z")
	setCandidateSnapshot(t, d, "session-a", raw, "host-a.example",
		"/srv/worktrees/repository", "/srv/worktrees/repository/feature")

	candidates, err := d.ListArchiveWorktreeCandidates(ctx, ArchiveWorktreeCandidateRequest{
		ProjectLabel: export.SafeProjectDisplayLabel(raw),
		ProjectKey:   "wrong-key",
	})
	require.NoError(t, err)
	assert.Empty(t, candidates, "right label with wrong key must return no candidates, no error")

	_, err = d.ListArchiveWorktreeCandidates(ctx, ArchiveWorktreeCandidateRequest{
		ProjectLabel: export.SafeProjectDisplayLabel(raw),
		ProjectKey:   "",
	})
	require.Error(t, err, "empty project key must error")
}

func TestListArchiveWorktreeCandidatesManyDistinctProjectLabels(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	const raw = "clicked-project"

	seedCandidateSession(t, d, "clicked-a", raw, "host-a.example",
		"/srv/worktrees/repository/feature/cmd", "2025-06-02T10:00:00Z")
	seedCandidateSession(t, d, "clicked-b", raw, "host-a.example",
		"/srv/worktrees/repository/feature/frontend", "2025-06-02T10:00:00Z")
	setCandidateSnapshot(t, d, "clicked-a", raw, "host-a.example",
		"/srv/worktrees/repository", "/srv/worktrees/repository/feature")
	setCandidateSnapshot(t, d, "clicked-b", raw, "host-a.example",
		"/srv/worktrees/repository", "/srv/worktrees/repository/feature")
	// Exceed the forced bind-variable limit (999) with distinct visible
	// project labels: passing every label to BuildProjectIdentityMap would
	// expand one placeholder each and fail the whole request, so the
	// identity lookup must chunk.
	seedDistinctProjectSessions(t, d, 1200)
	coretest.ForceReaderVarLimit(t, d.DB, 999)

	projects, err := d.BuildProjectIdentityMap(ctx, []string{raw})
	require.NoError(t, err)

	candidates, err := d.ListArchiveWorktreeCandidates(ctx, ArchiveWorktreeCandidateRequest{
		ProjectLabel: export.SafeProjectDisplayLabel(raw),
		ProjectKey:   projects[raw].ProjectKey,
	})
	require.NoError(t, err,
		"archive-wide candidates must not expand one bind variable per distinct project")
	require.Len(t, candidates, 1)
	assert.Equal(t, 2, candidates[0].ContributingSessions)
}

func TestListArchiveWorktreeCandidatesManyCollidingRawLabels(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	const clickedRaw = "/bulk/clicked-project"

	seedCandidateSession(t, d, "clicked", clickedRaw, "host-a.example",
		"/srv/worktrees/repository/feature/cmd", "2025-06-02T10:00:00Z")
	setCandidateSnapshot(t, d, "clicked", clickedRaw, "host-a.example",
		"/srv/worktrees/repository", "/srv/worktrees/repository/feature")
	// Exceed the forced bind-variable limit (999) with distinct raw labels
	// that all sanitize to the SAME display label as clickedRaw (absolute
	// paths display as ""), so the identity lookup must chunk.
	seedBulkProjectSessions(t, d, 1200, "/bulk/project-%05d")
	coretest.ForceReaderVarLimit(t, d.DB, 999)
	require.Empty(t, export.SafeProjectDisplayLabel(clickedRaw),
		"fixture labels must collide on the empty display label")

	projects, err := d.BuildProjectIdentityMap(ctx, []string{clickedRaw})
	require.NoError(t, err)

	candidates, err := d.ListArchiveWorktreeCandidates(ctx, ArchiveWorktreeCandidateRequest{
		ProjectLabel: "", ProjectKey: projects[clickedRaw].ProjectKey,
	})
	require.NoError(t, err,
		"colliding raw labels must not exhaust SQLite bind variables")
	require.Len(t, candidates, 1)
	assert.Equal(t, 1, candidates[0].ContributingSessions)
	require.Len(t, candidates[0].Examples, 1)
	assert.Equal(t, "clicked", candidates[0].Examples[0].SessionID)
	assert.Equal(t, "/srv/worktrees/repository/feature/cmd",
		candidates[0].SuggestedPrefix)
}

// seedDistinctProjectSessions batch-inserts n visible sessions, each under
// its own distinct project label, bypassing UpsertSession so seeding past a
// forced variable limit stays cheap.
func seedDistinctProjectSessions(t *testing.T, d *Project, n int) {
	t.Helper()
	seedBulkProjectSessions(t, d, n, "bulk-project-%05d")
}

// seedBulkProjectSessions batch-inserts n visible sessions whose project
// labels follow projectFormat (one %05d verb), bypassing UpsertSession so
// seeding past a forced variable limit stays cheap.
func seedBulkProjectSessions(t *testing.T, d *Project, n int, projectFormat string) {
	t.Helper()
	const batch = 400
	for start := 0; start < n; start += batch {
		end := min(start+batch, n)
		var sb strings.Builder
		sb.WriteString("INSERT INTO sessions (id, project, message_count) VALUES ")
		args := make([]any, 0, (end-start)*2)
		for i := start; i < end; i++ {
			if i > start {
				sb.WriteString(",")
			}
			sb.WriteString("(?, ?, 1)")
			args = append(args,
				fmt.Sprintf("bulk-session-%05d", i),
				fmt.Sprintf(projectFormat, i))
		}
		_, err := d.Writer().Exec(t.Context(), sb.String(), args...)
		require.NoError(t, err, "seed bulk sessions %d-%d", start, end)
	}
}

func seedCandidateSession(
	t *testing.T, d *Project, id, project, machine, cwd, started string,
) {
	t.Helper()
	ended := started
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: id, Project: project, Machine: machine, Agent: "codex", Cwd: cwd,
		StartedAt: &started, EndedAt: &ended, MessageCount: 1,
	}), "seed candidate session %s", id)
}

func deleteCandidateSnapshot(t *testing.T, d *Project, id string) {
	t.Helper()
	_, err := d.Writer().Exec(t.Context(),
		`DELETE FROM session_project_identity_snapshots WHERE session_id = ?`, id)
	require.NoError(t, err)
}

func setCandidateSnapshot(
	t *testing.T, d *Project, id, project, machine, root, worktreeRoot string,
) {
	t.Helper()
	deleteCandidateSnapshot(t, d, id)
	_, err := d.Writer().Exec(t.Context(), `
		INSERT INTO session_project_identity_snapshots (
			session_id, project, machine, root_path, worktree_root_path, observed_at
		) VALUES (?, ?, ?, ?, ?, ?)`,
		id, project, machine, root, worktreeRoot, "2025-06-02T10:00:00Z")
	require.NoError(t, err)
}

func TestWorktreeCandidatesReloadPreservesSelection(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedCandidateSession(t, d, "moving", "alpha", "host.example", "/repo/alpha", "2025-06-02T10:00:00Z")
	seedCandidateSession(t, d, "retimed", "alpha", "host.example", "/repo/alpha", "2025-06-02T10:00:00Z")
	refs, err := d.archiveWorktreeCandidateSessions(t.Context(), ProjectDateFilter{DateFrom: "2025-06-01", DateTo: "2025-06-30"})
	require.NoError(t, err)
	require.Len(t, refs, 2)
	_, err = d.AssignSessionProject(t.Context(), "moving", "beta")
	require.NoError(t, err)
	seedCandidateSession(t, d, "retimed", "alpha", "host.example", "/repo/alpha", "2025-07-02T10:00:00Z")
	candidates, err := d.worktreeCandidatesFromSelection(t.Context(), []string{refs[0].id, refs[1].id}, map[string]struct{}{"alpha": {}}, ProjectDateFilter{DateFrom: "2025-06-01", DateTo: "2025-06-30"})
	require.NoError(t, err)
	assert.Empty(t, candidates)
}
