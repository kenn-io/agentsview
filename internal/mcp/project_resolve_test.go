package mcp

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
)

func TestResolveProjectKeyScopesListSessions(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "widgets-session", "widgets")
	dbtest.SeedSession(t, d, "gadgets-session", "gadgets")
	// Outside a Git repository the directory name is the project.
	dir := filepath.Join(t.TempDir(), "widgets")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: service.NewDirectBackend(d, nil)}))
	t.Cleanup(func() {
		require.NoError(t, ct.Close())
		require.NoError(t, st.Wait())
	})

	res, err := ct.CallTool(t.Context(), callParams(ToolResolveProject, map[string]any{"cwd": dir}))
	require.NoError(t, err)
	resolution := decodeStructured[resolveProjectOut](t, res)
	assert.Equal(t, "widgets", resolution.Project)
	require.NotEmpty(t, resolution.ProjectKey)

	res, err = ct.CallTool(t.Context(), callParams(ToolListSessions, map[string]any{
		"project_key": resolution.ProjectKey, "include_one_shot": true,
	}))
	require.NoError(t, err)
	list := decodeStructured[listSessionsOut](t, res)
	require.Len(t, list.Sessions, 1)
	assert.Equal(t, "widgets-session", list.Sessions[0].SessionID)

	res, err = ct.CallTool(t.Context(), callParams(ToolListSessions, map[string]any{
		"project": "widgets", "project_key": resolution.ProjectKey,
	}))
	require.NoError(t, err)
	assert.True(t, res.IsError, "combining project and project_key must fail")
}

// A listener that requires a bearer token may serve callers on other
// machines, whose paths do not exist on this one.
func TestResolveProjectToolOnlyOnUnauthenticatedListeners(t *testing.T) {
	for _, tc := range []struct {
		token string
		want  bool
	}{{"", true}, {"secret", false}} {
		srv := newServer(ServeOptions{Service: service.NewDirectBackend(dbtest.OpenTestDB(t), nil), Token: tc.token})
		names := []string{}
		for _, tool := range listCatalog(t, srv).Tools {
			names = append(names, tool.Name)
		}
		assert.Equal(t, tc.want, slices.Contains(names, ToolResolveProject), "token %q", tc.token)
	}
}

// A key already selects the project, so a branch name alone scopes it to
// that project's branch, the question a hook asks after resolve_project.
func TestListSessionsCombinesProjectKeyAndBranch(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	onBranch := func(branch string) func(*db.Session) {
		return func(s *db.Session) { s.GitBranch = branch }
	}
	dbtest.SeedSession(t, d, "widgets-main", "widgets", onBranch("main"))
	dbtest.SeedSession(t, d, "widgets-feature", "widgets", onBranch("feature"))
	dbtest.SeedSession(t, d, "gadgets-main", "gadgets", onBranch("main"))
	catalog, err := d.BuildProjectIdentityMap(t.Context(), []string{"widgets"})
	require.NoError(t, err)
	key := catalog["widgets"].ProjectKey
	require.NotEmpty(t, key)
	st, ct := newInMemoryPair(t, newServer(ServeOptions{Service: service.NewDirectBackend(d, nil)}))
	t.Cleanup(func() {
		require.NoError(t, ct.Close())
		require.NoError(t, st.Wait())
	})

	res, err := ct.CallTool(t.Context(), callParams(ToolListSessions, map[string]any{
		"project_key": key, "git_branch": "main", "include_one_shot": true,
	}))
	require.NoError(t, err)
	list := decodeStructured[listSessionsOut](t, res)
	require.Len(t, list.Sessions, 1)
	assert.Equal(t, "widgets-main", list.Sessions[0].SessionID)

	// A blank key selects no project, so the branch alone must be refused
	// rather than matched in every project.
	res, err = ct.CallTool(t.Context(), callParams(ToolListSessions, map[string]any{
		"project_key": " ", "git_branch": "main", "include_one_shot": true,
	}))
	require.NoError(t, err)
	assert.True(t, res.IsError, "a blank project_key must not scope git_branch")
}
