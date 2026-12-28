package service_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	gitlog "go.kenn.io/agentsview/internal/db/git"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func TestCommitLinksUnavailable(t *testing.T) {
	env := newHTTPBackendEnv(t, withHTTPStore(func(d *archivedb.DB) archivedb.Store {
		return struct{ archivedb.Store }{d} // No optional CommitLinkReader.
	}))
	for name, svc := range map[string]service.SessionService{
		"direct": service.NewReadOnlyBackend(struct{ archivedb.Store }{env.DB}), "http": env.Backend("", true),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := svc.SessionCommits(t.Context(), "session")
			require.ErrorIs(t, err, annotationdb.ErrCommitLinksUnavailable)
			_, err = svc.CommitSessions(t.Context(), []string{"abc1234"}, "")
			require.ErrorIs(t, err, annotationdb.ErrCommitLinksUnavailable)
		})
	}
}

func TestCommitLinksBothBackends(t *testing.T) {
	const fullSHA = "abc1234567890123456789012345678901234567"
	env := newHTTPBackendEnv(t)
	dbtest.SeedSession(t, env.DB, "commit-session", "project-a")
	dbtest.SeedMessages(t, env.DB,
		db.Message{SessionID: "commit-session", Ordinal: 0, Role: "user", Content: "Fix parser", Timestamp: "2026-10-30T10:00:00Z"},
	)
	_, err := env.DB.StoreTrailerCommitLinks(t.Context(), "/work/app", "https://github.com/example/app.git", []gitlog.TrailerCommit{{
		SHA: fullSHA, Branch: "main", Subject: "Fix parser", CommittedAt: "2026-10-30T10:01:00Z", Sessions: []string{"claude:commit-session"},
	}})
	require.NoError(t, err)
	for name, svc := range map[string]service.SessionService{"direct": service.NewDirectBackend(env.DB, nil), "http": env.Backend("", false)} {
		t.Run(name, func(t *testing.T) {
			session, err := svc.SessionCommits(t.Context(), "commit-session")
			require.NoError(t, err)
			require.Len(t, session.Commits, 1)
			assert.Equal(t, fullSHA, session.Commits[0].SHA)
			assert.Equal(t, "github.com/example/app", session.Commits[0].Origin)

			lookup, err := svc.CommitSessions(t.Context(), []string{fullSHA}, "git@github.com:example/app.git")
			require.NoError(t, err)
			require.Len(t, lookup.Commits, 1)
			require.Len(t, lookup.Commits[0].Links, 1)
			assert.Equal(t, fullSHA, lookup.Commits[0].Links[0].SHA)

			wrongOrigin, err := svc.CommitSessions(t.Context(), []string{fullSHA}, "github.com/example/other")
			require.NoError(t, err)
			require.Len(t, wrongOrigin.Commits, 1)
			assert.Empty(t, wrongOrigin.Commits[0].Links)
		})
	}
	t.Run("http older api rejects origin filter", func(t *testing.T) {
		old := servicehttp.NewHTTPBackendForServer(env.BaseURL, "", servicehttp.HTTPServerCapabilities{APIVersion: service.CommitOriginAPIVersion - 1})
		_, err := old.CommitSessions(t.Context(), []string{fullSHA}, "github.com/example/app")
		require.ErrorContains(t, err, "commit origin filtering")
	})
}
