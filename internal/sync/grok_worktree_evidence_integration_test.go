//go:build !windows

package sync_test

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testutil"
)

type grokEvidenceCase struct {
	id, cwd, recorded, source string
	linked                    bool
}

type grokEvidenceFixture struct {
	root, repo, repo2, wt, wt2, sessions string
	cases                                []grokEvidenceCase
	database                             *db.DB
	engine                               *sync.Engine
}

func newGrokEvidenceFixture(t *testing.T) grokEvidenceFixture {
	t.Helper()
	testutil.IsolateGit(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	repo := filepath.Join(root, "repo")
	git("init", repo)
	git("-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	wt := filepath.Join(root, "wt")
	git("-C", repo, "worktree", "add", "-b", "test-wt", wt)
	return grokEvidenceFixture{root: root, repo: repo, wt: wt}
}

func newGrokEvidenceMatrix(t *testing.T) grokEvidenceFixture {
	t.Helper()
	f := newGrokEvidenceFixture(t)
	root, repo, wt := f.root, f.repo, f.wt
	git := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	repo2 := filepath.Join(root, "repo2")
	wt2 := filepath.Join(root, "wt2")
	cases := []grokEvidenceCase{{"linked", wt, wt, repo, true}}
	git("init", repo2)
	git("-C", repo2, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	git("-C", repo2, "worktree", "add", "-b", "test-wt2", wt2)
	require.NoError(t, os.Mkdir(filepath.Join(repo, "sub"), 0o755))
	alias := filepath.Join(root, "alias")
	require.NoError(t, os.Symlink(wt, alias))
	nestedParent := filepath.Join(root, "parent")
	require.NoError(t, os.Mkdir(nestedParent, 0o755))
	nested := filepath.Join(nestedParent, "nested")
	git("-C", repo, "worktree", "add", "-b", "nested", nested)
	deleted := filepath.Join(root, "deleted")
	git("-C", repo, "worktree", "add", "-b", "deleted", deleted)
	require.NoError(t, os.RemoveAll(deleted))
	clone := filepath.Join(root, "clone")
	git("clone", repo, clone)
	broken := filepath.Join(root, "broken")
	git("-C", repo, "worktree", "add", "-b", "broken", broken)
	require.NoError(t, os.Remove(filepath.Join(broken, ".git")))
	cases = append(cases,
		grokEvidenceCase{"main", repo, repo, "", false},
		grokEvidenceCase{"alias", alias, alias, repo, true},
		grokEvidenceCase{"nested", nested, nestedParent, repo, false},
		grokEvidenceCase{"broken", broken, broken, repo, false},
		grokEvidenceCase{"gone", filepath.Join(root, "gone"), filepath.Join(root, "gone"), filepath.Join(root, "missing"), false},
		grokEvidenceCase{"registered-deleted", deleted, deleted, repo, false},
		grokEvidenceCase{"subdir", wt, wt, filepath.Join(repo, "sub"), false},
		grokEvidenceCase{"clone", clone, clone, repo, false},
		grokEvidenceCase{"other", wt2, wt2, repo2, true},
	)
	f.repo2, f.wt2 = repo2, wt2
	return startGrokEvidence(t, f, cases)
}

func startGrokEvidence(t *testing.T, f grokEvidenceFixture, cases []grokEvidenceCase) grokEvidenceFixture {
	t.Helper()
	root := f.root

	sessions := filepath.Join(root, "sessions")
	for _, tc := range cases {
		dir := filepath.Join(sessions, tc.id, tc.id)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		extra := ""
		if tc.source != "" {
			extra = fmt.Sprintf(`,"session_kind":"worktree","source_workspace_dir":%q`, tc.source)
			if tc.recorded == "" {
				extra += `,"parent_session_id":"parent"`
			}
		}
		gitRoot := fmt.Sprintf("%q", tc.recorded)
		if tc.recorded == "" {
			gitRoot = "null"
		}
		summary := fmt.Sprintf(`{"info":{"id":%q,"cwd":%q},"git_root_dir":%s,"session_summary":"test","created_at":"2026-07-08T10:00:00Z","num_messages":1%s}`, tc.id, tc.cwd, gitRoot, extra)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "updates.jsonl"), []byte(`{"params":{"update":{"usage":{"inputTokens":100,"outputTokens":10,"modelUsage":{"grok-4.5-build":{"inputTokens":100,"outputTokens":10}}}}}}`+"\n"), 0o644))
	}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {sessions}}, Machine: "local"})
	require.Equal(t, len(cases), engine.SyncAll(t.Context(), nil).Synced)

	f.sessions, f.cases, f.database, f.engine = sessions, cases, database, engine
	return f
}

func TestGrokWorktreeRepositoryEvidenceSurvivesExport(t *testing.T) {
	f := newGrokEvidenceMatrix(t)
	repo, repo2, cases, database := f.repo, f.repo2, f.cases, f.database
	snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	snapshotByID := make(map[string]export.ProjectIdentityObservation)
	for _, snapshot := range snapshots {
		snapshotByID[snapshot.SessionID] = snapshot
	}
	for _, tc := range cases {
		snapshot, ok := snapshotByID["grok:"+tc.id]
		require.True(t, ok, tc.id)
		if tc.source == "" {
			continue
		}
		if tc.linked {
			want := repo
			if tc.id == "other" {
				want = repo2
			}
			assert.Equal(t, want, snapshot.RepositoryPath, tc.id)
		} else {
			assert.Equal(t, snapshot.RootPath, snapshot.RepositoryPath, tc.id)
		}
	}

	result, err := database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 100, Filter: db.SessionFilter{IncludeChildren: true, Flat: true}})
	require.NoError(t, err)
	refs := make(map[string]export.ProjectReference)
	for _, row := range result.Rows {
		refs[row.ID] = row.ProjectReference
	}
	require.Equal(t, refs["grok:main"].Identity.RepositoryKey, refs["grok:linked"].Identity.RepositoryKey)
	require.NotEqual(t, refs["grok:other"].Identity.RepositoryKey, refs["grok:linked"].Identity.RepositoryKey)
	for _, tc := range cases {
		if tc.source == "" {
			continue
		}
		ref := refs["grok:"+tc.id]
		if tc.linked {
			assert.Equal(t, export.WorktreeLinked, ref.Worktree.Relationship, tc.id)
			require.NotNil(t, ref.Identity)
			assert.NotEmpty(t, ref.Identity.RepositoryKey)
		} else {
			assert.Equal(t, export.WorktreeUnknown, ref.Worktree.Relationship, tc.id)
		}
	}
}

func TestGrokWorktreeRemoteConflict(t *testing.T) {
	f := newGrokEvidenceFixture(t)
	f = startGrokEvidence(t, f, []grokEvidenceCase{{"other", f.wt, f.wt, f.repo, true}})
	f.repo2, f.wt2 = f.repo, f.wt
	repo2, wt2, sessions, database := f.repo2, f.wt2, f.sessions, f.database
	git := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	var result db.SessionExportResult
	var err error

	// An older snapshot may predate discovery of the worktree relationship.
	// A different repository at the same paths cannot verify that relationship.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots
			SET repository_path = root_path, worktree_relationship = 'unknown', git_remote = 'https://github.com/example/old.git', normalized_remote = 'github.com/example/old', remote_resolution = 'resolved', key = 'github.com/example/old'
			WHERE session_id = 'grok:other'`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 225 WHERE id = 'grok:other'`)
		return err
	}))
	git("-C", repo2, "remote", "add", "origin", "https://github.com/example/new.git")
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {sessions}}, Machine: "local"})
	engine.SyncAll(t.Context(), nil)
	result, err = database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 100, Filter: db.SessionFilter{IncludeChildren: true, Flat: true}})
	require.NoError(t, err)
	foundOther := false
	for _, row := range result.Rows {
		if row.ID == "grok:other" {
			foundOther = true
			assert.Equal(t, export.WorktreeUnknown, row.ProjectReference.Worktree.Relationship)
			assert.Equal(t, "github.com/example/old", row.ProjectReference.Identity.NormalizedRemote)
		}
	}
	require.True(t, foundOther)
	snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	for _, snapshot := range snapshots {
		if snapshot.SessionID == "grok:other" {
			assert.Equal(t, wt2, snapshot.RepositoryPath)
		}
	}
}

func TestGrokDeletedWorktreeKeepsLink(t *testing.T) {
	f := newGrokEvidenceFixture(t)
	f = startGrokEvidence(t, f, []grokEvidenceCase{{"linked", f.wt, f.wt, f.repo, true}})
	wt, sessions, database := f.wt, f.sessions, f.database
	result, err := database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 100, Filter: db.SessionFilter{IncludeChildren: true, Flat: true}})
	require.NoError(t, err)
	refs := make(map[string]export.ProjectReference)
	for _, row := range result.Rows {
		refs[row.ID] = row.ProjectReference
	}

	snapshotsBefore, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	var before export.ProjectIdentityObservation
	for _, snapshot := range snapshotsBefore {
		if snapshot.SessionID == "grok:linked" {
			before = snapshot
		}
	}
	require.Equal(t, export.WorktreeLinked, before.WorktreeRelationship)
	require.NoError(t, os.RemoveAll(wt))
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 225 WHERE id = 'grok:linked'`)
		return err
	}))
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {sessions}}, Machine: "local"})
	engine.SyncAll(t.Context(), nil)
	snapshotsAfter, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	found := false
	for _, snapshot := range snapshotsAfter {
		if snapshot.SessionID == "grok:linked" {
			found = true
			require.Equal(t, before.WorktreeRelationship, snapshot.WorktreeRelationship)
		}
	}
	require.True(t, found)
	result, err = database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 100, Filter: db.SessionFilter{IncludeChildren: true, Flat: true}})
	require.NoError(t, err)
	for _, row := range result.Rows {
		if row.ID == "grok:linked" {
			require.Equal(t, export.WorktreeLinked, row.ProjectReference.Worktree.Relationship)
			require.Equal(t, refs[row.ID].Identity.RepositoryKey, row.ProjectReference.Identity.RepositoryKey)
			return
		}
	}
	require.FailNow(t, "linked session missing after reparse")
}

func TestGrokWorktreeUpgradeFromNestedCwd(t *testing.T) {
	f := newGrokEvidenceFixture(t)
	cwd := filepath.Join(f.wt, "sub")
	require.NoError(t, os.Mkdir(cwd, 0o755))
	f = startGrokEvidence(t, f, []grokEvidenceCase{{"nested-cwd", cwd, f.wt, f.repo, true}})
	before, err := f.database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Equal(t, export.WorktreeLinked, before[0].WorktreeRelationship)
	require.NoError(t, f.database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots
			SET root_path = ?, repository_path = '', worktree_root_path = '', worktree_relationship = 'unknown', path_exact = 0
			WHERE session_id = 'grok:nested-cwd'`, cwd)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 225 WHERE id = 'grok:nested-cwd'`)
		return err
	}))
	engine := sync.NewEngine(t.Context(), f.database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {f.sessions}}, Machine: "local"})
	engine.SyncAll(t.Context(), nil)
	snapshots, err := f.database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, f.wt, snapshots[0].RootPath)
	assert.Equal(t, f.repo, snapshots[0].RepositoryPath)
	assert.Equal(t, export.WorktreeLinked, snapshots[0].WorktreeRelationship)
	result, err := f.database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	assert.Equal(t, export.WorktreeLinked, result.Rows[0].ProjectReference.Worktree.Relationship)
	require.NotNil(t, result.Rows[0].ProjectReference.Identity)
	assert.NotEmpty(t, result.Rows[0].ProjectReference.Identity.RepositoryKey)
}

func TestGrokWorktreeGroupsWithSymlinkedSourceCwd(t *testing.T) {
	f := newGrokEvidenceFixture(t)
	alias := filepath.Join(f.root, "repo-alias")
	require.NoError(t, os.Symlink(f.repo, alias))
	other := filepath.Join(f.root, "other")
	require.NoError(t, os.Mkdir(other, 0o755))
	moved := filepath.Join(f.root, "moved-alias")
	require.NoError(t, os.Symlink(other, moved))
	f = startGrokEvidence(t, f, []grokEvidenceCase{
		{"main-alias", alias, f.repo, "", false},
		{"linked-alias", f.wt, f.wt, alias, true},
		{"moved-alias", moved, f.repo, "", false},
	})
	result, err := f.database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 10, Filter: db.SessionFilter{IncludeChildren: true, Flat: true}})
	require.NoError(t, err)
	refs := make(map[string]export.ProjectReference)
	for _, row := range result.Rows {
		refs[row.ID] = row.ProjectReference
	}
	main := refs["grok:main-alias"]
	linked := refs["grok:linked-alias"]
	require.NotNil(t, main.Identity)
	require.NotNil(t, linked.Identity)
	assert.Equal(t, export.WorktreeLinked, linked.Worktree.Relationship)
	assert.Equal(t, main.Identity.RepositoryKey, linked.Identity.RepositoryKey)
	snapshots, err := f.database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	foundMoved := false
	for _, snapshot := range snapshots {
		if snapshot.SessionID == "grok:moved-alias" {
			foundMoved = true
			assert.False(t, snapshot.PathExact)
		}
	}
	assert.True(t, foundMoved)
}

func TestGrokSourceRootUpgradePreservesWhitespace(t *testing.T) {
	f := newGrokEvidenceFixture(t)
	plain := filepath.Join(f.root, "project")
	spaced := filepath.Join(f.root, "project ")
	f = startGrokEvidence(t, f, []grokEvidenceCase{
		{"plain-root", filepath.Join(plain, "sub"), plain, "", false},
		{"spaced-root", filepath.Join(spaced, "sub"), spaced, "", false},
		{"spaced-at-root", spaced, spaced, "", false},
	})
	require.NoError(t, f.database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots
			SET root_path = (SELECT cwd FROM sessions WHERE sessions.id = session_id), repository_path = '', worktree_root_path = '', worktree_relationship = 'unknown', path_exact = 0
			WHERE session_id IN ('grok:plain-root', 'grok:spaced-root', 'grok:spaced-at-root')`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(t.Context(), `UPDATE session_project_identity_snapshots SET root_path = ? WHERE session_id = 'grok:spaced-at-root'`, plain)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(t.Context(), `UPDATE sessions SET cwd = ? WHERE id = 'grok:spaced-at-root'`, plain)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 225 WHERE id IN ('grok:plain-root', 'grok:spaced-root', 'grok:spaced-at-root')`)
		return err
	}))
	engine := sync.NewEngine(t.Context(), f.database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {f.sessions}}, Machine: "local"})
	engine.SyncAll(t.Context(), nil)
	snapshots, err := f.database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	roots := make(map[string]string)
	for _, snapshot := range snapshots {
		assert.True(t, snapshot.PathExact, snapshot.SessionID)
		roots[snapshot.SessionID] = snapshot.RootPath
	}
	assert.Equal(t, plain, roots["grok:plain-root"])
	assert.Equal(t, spaced, roots["grok:spaced-root"])
	assert.Equal(t, spaced, roots["grok:spaced-at-root"])
	result, err := f.database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Rows, 3)
	keys := make(map[string]string)
	for _, row := range result.Rows {
		require.NotNil(t, row.ProjectReference.Identity)
		keys[row.ID] = row.ProjectReference.Identity.RepositoryKey
	}
	assert.NotEqual(t, keys["grok:plain-root"], keys["grok:spaced-root"])
	assert.Equal(t, keys["grok:spaced-at-root"], keys["grok:spaced-root"])
}

func TestGrokWorktreeKeepsDiscoveredReplacementRemote(t *testing.T) {
	f := newGrokEvidenceFixture(t)
	// Replace both the checkout and worktree after the recorded session.
	require.NoError(t, os.RemoveAll(f.wt))
	require.NoError(t, os.RemoveAll(f.repo))
	git := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	git("init", f.repo)
	git("-C", f.repo, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "replacement")
	git("-C", f.repo, "remote", "add", "origin", "https://example.com/replacement/repo.git")
	git("-C", f.repo, "worktree", "add", "-b", "replacement-wt", f.wt)
	f = startGrokEvidence(t, f, []grokEvidenceCase{{"historical", f.wt, f.wt, f.repo, true}})
	result, err := f.database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	require.NotNil(t, result.Rows[0].ProjectReference.Identity)
	assert.Equal(t, "example.com/replacement/repo", result.Rows[0].ProjectReference.Identity.NormalizedRemote)
}

func TestGrokMainAndWorktreeShareIdentityWithRemote(t *testing.T) {
	f := newGrokEvidenceFixture(t)
	out, err := exec.CommandContext(t.Context(), "git", "-C", f.repo, "remote", "add", "origin", "https://example.com/org/app.git").CombinedOutput()
	require.NoError(t, err, "%s", out)
	f = startGrokEvidence(t, f, []grokEvidenceCase{
		{"main-remote", f.repo, f.repo, "", false},
		{"linked-remote", f.wt, f.wt, f.repo, true},
	})
	result, err := f.database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	refs := make(map[string]export.ProjectReference)
	for _, row := range result.Rows {
		refs[row.ID] = row.ProjectReference
	}
	require.NotNil(t, refs["grok:main-remote"].Identity)
	require.NotNil(t, refs["grok:linked-remote"].Identity)
	assert.Equal(t, refs["grok:main-remote"].Identity.RepositoryKey, refs["grok:linked-remote"].Identity.RepositoryKey)
}

func TestGrokWorktreeForkWithoutRecordedGitRoot(t *testing.T) {
	f := newGrokEvidenceFixture(t)
	subdir := filepath.Join(f.wt, "sub")
	require.NoError(t, os.Mkdir(subdir, 0o755))
	f = startGrokEvidence(t, f, []grokEvidenceCase{
		{"fork", f.wt, "", f.repo, true},
		{"fork-subdir", subdir, "", f.repo, false},
	})
	result, err := f.database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 10, Filter: db.SessionFilter{IncludeChildren: true, Flat: true}})
	require.NoError(t, err)
	require.Len(t, result.Rows, 2)
	refs := make(map[string]export.ProjectReference)
	for _, row := range result.Rows {
		refs[row.ID] = row.ProjectReference
	}
	assert.Equal(t, export.WorktreeLinked, refs["grok:fork"].Worktree.Relationship)
	assert.Equal(t, export.WorktreeUnknown, refs["grok:fork-subdir"].Worktree.Relationship)
}

func TestGrokMainRecordedRootWithTrailingSeparator(t *testing.T) {
	f := newGrokEvidenceFixture(t)
	f = startGrokEvidence(t, f, []grokEvidenceCase{{"main-trailing", f.repo, f.repo + string(filepath.Separator), "", false}})
	result, err := f.database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	require.NotNil(t, result.Rows[0].ProjectReference.Identity)
	assert.NotEmpty(t, result.Rows[0].ProjectReference.Identity.RepositoryKey)
}
