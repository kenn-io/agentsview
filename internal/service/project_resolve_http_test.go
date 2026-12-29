package service_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func TestProjectKeyOverHTTP(t *testing.T) {
	_, worktree := initRepoWithLinkedWorktree(t)
	env := newHTTPBackendEnv(t)
	dbtest.SeedSessionWithMessages(t, env.DB, "widgets-session", "widgets",
		[]db.Message{dbtest.UserMsg("widgets-session", 0, "rotate the deploy keys")})
	dbtest.SeedSessionWithMessages(t, env.DB, "gadgets-session", "gadgets",
		[]db.Message{dbtest.UserMsg("gadgets-session", 0, "rotate the deploy keys")})
	svc := env.Backend("", false)

	resolution, err := service.ResolveProject(t.Context(), svc, worktree)
	require.NoError(t, err)
	assert.Equal(t, "widgets", resolution.Project)
	assert.True(t, resolution.HasSessions)
	key := resolution.ProjectKey

	list, err := svc.List(t.Context(), service.ListFilter{ProjectKey: key, IncludeOneShot: true})
	require.NoError(t, err)
	require.Len(t, list.Sessions, 1)
	assert.Equal(t, "widgets-session", list.Sessions[0].ID)

	found, err := svc.SearchContent(t.Context(), service.ContentSearchRequest{
		Pattern: "deploy", ProjectKey: key, IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, found.Matches, 1)
	assert.Equal(t, "widgets-session", found.Matches[0].SessionID)

	hits, err := svc.Search(t.Context(), service.SearchRequest{Query: "deploy", ProjectKey: key})
	require.NoError(t, err)
	require.Len(t, hits.Results, 1)
	assert.Equal(t, "widgets-session", hits.Results[0].SessionID)

	_, err = svc.List(t.Context(), service.ListFilter{Project: "widgets", ProjectKey: key})
	require.ErrorContains(t, err, "project and project_key cannot be combined")
	_, err = service.ResolveProject(t.Context(), svc, "widgets")
	require.ErrorContains(t, err, "cwd must be an absolute path")
}

func TestProjectKeyHTTPRefusesServersThatWouldIgnoreIt(t *testing.T) {
	env := newHTTPBackendEnv(t)
	old := servicehttp.NewHTTPBackendForServer(env.BaseURL, "",
		servicehttp.HTTPServerCapabilities{APIVersion: service.ProjectKeyAPIVersion - 1})

	_, err := old.List(t.Context(), service.ListFilter{ProjectKey: "pl1:sha256:any"})
	require.ErrorContains(t, err, "project_key filters")
	_, err = old.SearchContent(t.Context(), service.ContentSearchRequest{Pattern: "x", ProjectKey: "pl1:sha256:any"})
	require.ErrorContains(t, err, "project_key filters")
	_, err = old.Search(t.Context(), service.SearchRequest{Query: "x", ProjectKey: "pl1:sha256:any"})
	require.ErrorContains(t, err, "project_key filters")
	_, err = service.ResolveProject(t.Context(), old, t.TempDir())
	require.ErrorContains(t, err, "project resolution")
}

func TestProjectResolveOverHTTPNeedsSourceArchive(t *testing.T) {
	env := newHTTPBackendEnv(t, withHTTPStore(func(d *archivedb.DB) archivedb.Store {
		return readOnlyHTTPStore{d}
	}))
	_, err := service.ResolveProject(t.Context(), env.Backend("", true), t.TempDir())
	require.ErrorIs(t, err, service.ErrProjectResolveUnsupported)
}
