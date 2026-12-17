package service_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

// initRepoWithLinkedWorktree creates a repository named widgets and a linked
// worktree beside it whose directory name differs from the repository's.
func initRepoWithLinkedWorktree(t *testing.T) (repo, worktree string) {
	t.Helper()
	base := t.TempDir()
	repo = filepath.Join(base, "widgets")
	worktree = filepath.Join(base, "feature-checkout")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Test User", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test User", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}
	git("init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644))
	git("add", "README.md")
	git("commit", "-m", "initial")
	git("worktree", "add", "-b", "feature", worktree)
	return repo, worktree
}

func TestResolveProjectFollowsLinkedWorktreeToItsRepository(t *testing.T) {
	_, worktree := initRepoWithLinkedWorktree(t)
	nested := filepath.Join(worktree, "internal", "sync")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSessionWithMessages(t, d, "widgets-session", "widgets",
		[]db.Message{dbtest.UserMsg("widgets-session", 0, "fix the deploy script")})
	dbtest.SeedSessionWithMessages(t, d, "gadgets-session", "gadgets",
		[]db.Message{dbtest.UserMsg("gadgets-session", 0, "fix the deploy script")})
	svc := service.NewDirectBackend(d, nil)

	resolution, err := service.ResolveProject(t.Context(), svc, nested)
	require.NoError(t, err)
	assert.Equal(t, "widgets", resolution.Project)
	assert.Equal(t, service.ProjectSourceInferred, resolution.Source)
	assert.Equal(t, nested, resolution.Cwd)
	assert.True(t, resolution.HasSessions)
	require.NotEmpty(t, resolution.ProjectKey)

	list, err := svc.List(t.Context(), service.ListFilter{
		ProjectKey: resolution.ProjectKey, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, list.Sessions, 1)
	assert.Equal(t, "widgets-session", list.Sessions[0].ID)

	found, err := svc.SearchContent(t.Context(), service.ContentSearchRequest{
		Pattern: "deploy", ProjectKey: resolution.ProjectKey, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, found.Matches, 1)
	assert.Equal(t, "widgets-session", found.Matches[0].SessionID)
}

func TestResolveProjectAppliesOnlyThisMachinesMappingRules(t *testing.T) {
	_, worktree := initRepoWithLinkedWorktree(t)
	d := dbtest.OpenTestDB(t)
	_, err := d.CreateWorktreeProjectMapping(t.Context(), db.WorktreeProjectMapping{
		Machine: "laptop", PathPrefix: worktree, Layout: db.WorktreeMappingLayoutExplicit,
		Project: "widgets_feature", Enabled: true,
	})
	require.NoError(t, err)

	tests := []struct {
		machine     string
		wantProject string
		wantSource  string
	}{
		{machine: "laptop", wantProject: "widgets_feature", wantSource: service.ProjectSourceMappingRule},
		{machine: "desktop", wantProject: "widgets", wantSource: service.ProjectSourceInferred},
	}
	for _, tt := range tests {
		t.Run(tt.machine, func(t *testing.T) {
			svc := service.NewDirectBackend(d, nil, service.WithLocalMachine(tt.machine))
			resolution, err := service.ResolveProject(t.Context(), svc, worktree)
			require.NoError(t, err)
			assert.Equal(t, tt.wantProject, resolution.Project)
			assert.Equal(t, tt.wantSource, resolution.Source)
		})
	}
}

func TestProjectKeyOfProjectWithoutSessionsIsRejectedByFilters(t *testing.T) {
	repo, _ := initRepoWithLinkedWorktree(t)
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "gadgets-session", "gadgets")
	svc := service.NewDirectBackend(d, nil)

	resolution, err := service.ResolveProject(t.Context(), svc, repo)
	require.NoError(t, err)
	assert.False(t, resolution.HasSessions)
	require.NotEmpty(t, resolution.ProjectKey)

	_, err = svc.List(t.Context(), service.ListFilter{ProjectKey: resolution.ProjectKey})
	var filterErr *service.ProjectFilterError
	require.ErrorAs(t, err, &filterErr)
	assert.Equal(t, "unknown project key", filterErr.Msg)
}

func TestProjectKeyFilterInputErrors(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "widgets-session", "widgets")
	svc := service.NewDirectBackend(d, nil)
	labels, err := d.GetActiveProjectLabels(t.Context())
	require.NoError(t, err)
	catalog, err := d.BuildProjectIdentityMap(t.Context(), labels)
	require.NoError(t, err)
	key := catalog["widgets"].ProjectKey
	require.NotEmpty(t, key)

	tests := []struct {
		name string
		call func() error
		want string
	}{
		{"project and key together", func() error {
			_, err := svc.List(t.Context(), service.ListFilter{Project: "widgets", ProjectKey: key})
			return err
		}, "project and project_key cannot be combined"},
		{"unknown key", func() error {
			_, err := svc.Search(t.Context(), service.SearchRequest{Query: "deploy", ProjectKey: "pl1:sha256:unknown"})
			return err
		}, "unknown project key"},
		{"relative directory", func() error {
			_, err := service.ResolveProject(t.Context(), svc, "widgets")
			return err
		}, "cwd must be an absolute path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			var filterErr *service.ProjectFilterError
			require.ErrorAs(t, err, &filterErr)
			assert.Equal(t, tt.want, filterErr.Msg)
		})
	}
}

func TestResolveProjectNeedsTheSourceArchive(t *testing.T) {
	svc := service.NewReadOnlyBackend(dbtest.OpenTestDB(t))
	_, err := service.ResolveProject(t.Context(), svc, t.TempDir())
	require.ErrorIs(t, err, service.ErrProjectResolveUnsupported)
}

// Sessions with no project share the empty label, which the catalog still
// keys. Filters treat an empty project as no filter, so that key must be
// refused rather than widen the selection to every project.
func TestProjectKeyForEmptyLabelIsRefused(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "unnamed-session", "")
	dbtest.SeedSession(t, d, "widgets-session", "widgets")
	svc := service.NewDirectBackend(d, nil)
	catalog, err := d.BuildProjectIdentityMap(t.Context(), []string{""})
	require.NoError(t, err)
	key := catalog[""].ProjectKey
	require.NotEmpty(t, key)

	_, err = svc.List(t.Context(), service.ListFilter{ProjectKey: key, IncludeOneShot: true})
	var filterErr *service.ProjectFilterError
	require.ErrorAs(t, err, &filterErr)
}

// A directory name ending in a space is not a portable path. Resolution
// refuses it rather than trimming it into a different directory.
func TestResolveProjectRefusesNonPortableDirectoryName(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "widgets ")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	svc := service.NewDirectBackend(dbtest.OpenTestDB(t), nil)

	_, err := service.ResolveProject(t.Context(), svc, dir)
	var filterErr *service.ProjectFilterError
	require.ErrorAs(t, err, &filterErr)
}
