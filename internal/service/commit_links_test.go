package service_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func TestCommitLinksBothBackends(t *testing.T) {
	const fullSHA = "abc1234567890123456789012345678901234567"
	env := newHTTPBackendEnv(t)
	dbtest.SeedSession(t, env.DB, "claude:commit", "project-a")
	dbtest.SeedMessages(t, env.DB,
		db.Message{SessionID: "claude:commit", Ordinal: 0, Role: "user", Content: "Fix parser"},
		db.Message{SessionID: "claude:commit", Ordinal: 1, Role: "assistant", HasToolUse: true, ToolCalls: []db.ToolCall{{SessionID: "claude:commit", Category: "Bash", ToolName: "Bash", ToolUseID: "commit-call", InputJSON: `{"command":"git commit -m fix"}`, ResultContent: "[main " + fullSHA + "] Fix parser", ResultEvents: []db.ToolResultEvent{{Source: "tool_result", Content: "[main " + fullSHA + "] Fix parser"}}}}},
	)
	_, err := env.DB.StoreResolvedCommitLinks(t.Context(), []db.CommitLink{{
		SessionID: "claude:commit", SHA: fullSHA, Branch: "main", Subject: "Fix parser",
		Origin: "https://github.com/example/app.git", MessageOrdinal: 1, CallIndex: 0, ToolUseID: "commit-call",
	}})
	require.NoError(t, err)
	for name, svc := range map[string]service.SessionService{"direct": service.NewDirectBackend(env.DB, nil), "http": env.Backend("", false)} {
		t.Run(name, func(t *testing.T) {
			session, err := svc.SessionCommits(t.Context(), "claude:commit")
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
