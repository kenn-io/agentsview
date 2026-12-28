package main

import (
	"bytes"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
)

func TestSessionCompactions(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSessionsWithOpts(t, dataDir,
		clitest.SessionSeed{ID: "compacted", Project: "project", Mut: func(s *db.Session) { s.EndedAt = new("2024-06-16T00:00:00Z") }},
		clitest.SessionSeed{ID: "second", Project: "project", Mut: func(s *db.Session) { s.EndedAt = new("2024-06-15T00:00:00Z") }},
		clitest.SessionSeed{ID: "evener:session", Project: "project", Mut: func(s *db.Session) { s.Agent = "evener"; s.EndedAt = new("2024-06-14T00:00:00Z") }},
	)
	d, err := db.Open(t.Context(), filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, err)
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		{SessionID: "compacted", Ordinal: 1, Role: "assistant", IsSystem: true, IsCompactBoundary: true, Content: "summary"},
		{SessionID: "second", Role: "assistant", IsSystem: true, IsCompactBoundary: true, Content: "second summary"},
		{SessionID: "evener:session", Role: "system", IsSystem: true, IsCompactBoundary: true, SourceType: "entry", SourceSubtype: "SUMMARY", Content: "[SUMMARY]"},
	}))
	require.NoError(t, d.Close())
	t.Run("session JSON", func(t *testing.T) {
		out, err := clitest.ExecuteCommand(newRootCommand(), "session", "compactions", "compacted", "--json")
		require.NoError(t, err)
		got := decodeCLIJSON[service.CompactionSummariesResult](t, out)
		require.Len(t, got.Summaries, 1)
		assert.Equal(t, "summary", got.Summaries[0].Content)
		assert.NotContains(t, out, "truncated")
		assert.NotContains(t, out, "omitted_sessions")
	})
	t.Run("cursor", func(t *testing.T) {
		out, err := clitest.ExecuteCommand(newRootCommand(), "session", "compactions", "--active-since", "2024-06-01T00:00:00Z", "--limit", "1")
		require.NoError(t, err)
		_, cursor, found := strings.Cut(out, "More results: --cursor ")
		require.True(t, found)
		out, err = clitest.ExecuteCommand(newRootCommand(), "session", "compactions", "--active-since", "2024-06-01T00:00:00Z", "--limit", "1", "--cursor", strings.TrimSpace(cursor))
		require.NoError(t, err)
		assert.Contains(t, out, "second summary")
	})
	t.Run("ambiguous label", func(t *testing.T) {
		out, err := clitest.ExecuteCommand(newRootCommand(), "session", "compactions", "evener:session")
		require.NoError(t, err)
		assert.Contains(t, out, "Ambiguous compaction label: evener:session #0")
	})
	t.Run("usage error", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		err := executeCLIWithLegacyFlagCompat([]string{"session", "compactions", "compacted", "--limit", "-1"}, &stdout, &stderr)
		require.Error(t, err)
		assert.Equal(t, 64, cli.ReportError(err, &stderr))
		assert.Contains(t, stderr.String(), "fatal: --limit must be 0 or more\n")
	})
}

func TestSessionCompactionsFilters(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	daemontest.SeedSessionsWithOpts(t, dataDir,
		clitest.SessionSeed{ID: "bot", Project: "project", Mut: func(s *db.Session) {
			s.EndedAt, s.IsAutomated, s.SessionKind = new("2024-06-20T00:00:00Z"), true, "roborev"
		}},
		clitest.SessionSeed{ID: "one", Project: "project", Mut: func(s *db.Session) { s.EndedAt, s.UserMessageCount = new("2024-06-19T00:00:00Z"), 1 }},
		clitest.SessionSeed{ID: "child", Project: "project", Mut: func(s *db.Session) {
			s.EndedAt, s.RelationshipType, s.ParentSessionID = new("2024-06-18T00:00:00Z"), "subagent", new("keep")
		}},
		clitest.SessionSeed{ID: "a", Project: "project", Mut: func(s *db.Session) { s.EndedAt = new("2024-06-17T00:00:00Z") }},
		clitest.SessionSeed{ID: "b", Project: "project", Mut: func(s *db.Session) { s.EndedAt = new("2024-06-16T00:00:00Z") }},
		clitest.SessionSeed{ID: "keep", Project: "project", Mut: func(s *db.Session) { s.EndedAt = new("2024-06-15T00:00:00Z") }},
		clitest.SessionSeed{ID: "omit", Project: "project", Mut: func(s *db.Session) { s.EndedAt = new("2024-06-14T00:00:00Z") }},
	)
	d, err := db.Open(t.Context(), clitest.SessionsDBPath(dataDir))
	require.NoError(t, err)
	for id, label := range map[string]string{"a": "day,night", "b": "weekly", "keep": "day"} {
		_, err = d.SetSessionLabels(t.Context(), id, []string{label})
		require.NoError(t, err)
	}
	for _, id := range []string{"bot", "one", "child", "a", "b", "keep", "omit"} {
		require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
			{SessionID: id, Role: "assistant", IsCompactBoundary: true, Content: "old"},
			{SessionID: id, Ordinal: 1, Role: "assistant", IsCompactBoundary: true, Content: "latest " + id},
		}))
	}
	require.NoError(t, d.Close())
	args := []string{
		"session", "compactions", "--active-since", "2024-06-01T00:00:00Z",
		"--include-automated=false", "--include-one-shot=false", "--include-children=false",
		"--exclude-label", "day,night", "--exclude-label", "weekly", "--latest-only", "--max-bytes", "1",
	}
	out, err := clitest.ExecuteCommand(newRootCommand(), append(args, "--json")...)
	require.NoError(t, err)
	got := decodeCLIJSON[service.CompactionSummariesResult](t, out)
	require.Len(t, got.Summaries, 1)
	assert.Equal(t, "latest keep", got.Summaries[0].Content)
	assert.True(t, got.Truncated)
	assert.Equal(t, []string{"omit"}, got.OmittedSessions)
	out, err = clitest.ExecuteCommand(newRootCommand(), args...)
	require.NoError(t, err)
	assert.Contains(t, out, "latest keep")
	assert.Contains(t, out, "Truncated:")
	assert.Contains(t, out, "Omitted session: omit")
	assert.NotContains(t, out, "latest omit")
}

func TestSessionCompactionsInvalidFlags(t *testing.T) {
	t.Parallel()
	for _, flag := range []string{"--include-automated=true", "--include-one-shot=false", "--include-children=true", "--exclude-label=", "--latest-only=false", "--max-bytes=0"} {
		_, err := clitest.ExecuteCommand(newRootCommand(), "session", "compactions", "missing", flag)
		name, _, _ := strings.Cut(flag, "=")
		require.ErrorContains(t, err, name+" requires --active-since")
	}
	_, err := clitest.ExecuteCommand(newRootCommand(), "session", "compactions", "--active-since", "2024-06-01T00:00:00Z", "--max-bytes=-1")
	require.ErrorContains(t, err, "--max-bytes must be 0 or more")
}

func TestCompactionLabelsRequireDaemonSupport(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	daemontest.ForbidStartBackgroundServeForTransport(t, "use the running daemon")
	host, port, _ := newMCPCacheDaemon(t, map[string]http.HandlerFunc{
		"/api/v1/version": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"api_version":%d}`, service.SessionAnnotationsAPIVersion-1)
		},
	})
	runtimetest.WriteDaemonRuntime(t, dir, host, port, "test", false)
	svc := newMCPDaemonService(config.Config{DataDir: dir})
	_, err := service.CompactionSummaries(t.Context(), svc, service.CompactionSummariesRequest{
		ActiveSince: "2024-06-01T00:00:00Z", ExcludeLabels: []string{"skip"},
	})
	require.ErrorContains(t, err, "does not support session labels")
}
