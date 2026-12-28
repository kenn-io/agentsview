package server_test

import (
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
)

func TestCommitLinksRoutes(t *testing.T) {
	t.Parallel()
	te := setup(t)
	many := make([]string, 200)
	for i := range many {
		many[i] = "abc1234"
	}
	body, err := json.Marshal(map[string]any{"shas": many})
	require.NoError(t, err)
	w := te.post(t, "/api/v1/commits/sessions", string(body))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	commits := decode[annotationdb.CommitSessionList](t, w).Commits
	require.Len(t, commits, 200)
	for _, commit := range commits {
		assert.Equal(t, "abc1234", commit.SHA)
	}

	w = te.post(t, "/api/v1/commits/sessions", `{"shas":["bad"]}`)
	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	w = te.post(t, "/api/v1/commits/sessions", `{"shas":["abc1234"],"origin":"/local/path"}`)
	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	w = te.post(t, "/api/v1/commits/sessions", `{"shas":["abc1234"],"origin":"https://github.com/example/repo.git"}`)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	for _, shas := range [][]string{{}, strings.Split(strings.TrimSuffix(strings.Repeat("abc1234,", 201), ","), ",")} {
		body, err := json.Marshal(map[string]any{"shas": shas})
		require.NoError(t, err)
		w = te.post(t, "/api/v1/commits/sessions", string(body))
		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	}
}

func TestCommitLinksRoutesUnavailable(t *testing.T) {
	t.Parallel()
	te := setup(t)
	store := readOnlyTestStore{Store: te.db}
	backend := service.NewReadOnlyBackend(store)
	commits, err := backend.SessionCommits(t.Context(), "s1")
	require.ErrorIs(t, err, annotationdb.ErrCommitLinksUnavailable)
	assert.Nil(t, commits)
	matches, err := backend.CommitSessions(t.Context(), []string{"abc1234"}, "")
	require.ErrorIs(t, err, annotationdb.ErrCommitLinksUnavailable)
	assert.Nil(t, matches)
	cfg := config.Config{Host: "127.0.0.1"}
	te.handler = wrapTestHandler(cfg, server.New(cfg, store, nil).Handler())
	w := te.get(t, "/api/v1/sessions/s1/commits")
	assert.Equal(t, http.StatusNotImplemented, w.Code, w.Body.String())
	w = te.post(t, "/api/v1/commits/sessions", `{"shas":["abc1234"]}`)
	assert.Equal(t, http.StatusNotImplemented, w.Code, w.Body.String())
}
