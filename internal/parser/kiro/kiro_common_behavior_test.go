package kiro

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestKiroStreamsLargeArchives(t *testing.T) {
	const sessions = 130
	dbPath, db := newKiroSQLiteTestDB(t)
	for i := range sessions {
		seedKiroSQLiteSession(t, db, "/tmp/project", fmt.Sprintf("session-%03d", i),
			`{"conversation_id":"ignored"}`, 1, int64(i+1))
	}
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{filepath.Dir(dbPath)}})
	require.True(t, ok)
	parsertest.CheckStreamsLargeArchive(t, provider, sessions, 0)
}

func TestKiroLegacyProjectRootMemoRoute(t *testing.T) {
	root, cwd := parsertest.ProjectRootMemoProviderFixture(t)
	path := filepath.Join(root, "kiro-session.jsonl")
	testkit.WriteSourceFile(t, path, kiroProviderJSONLFixture("Question"))
	testkit.WriteSourceFile(t, filepath.Join(root, "kiro-session.json"), fmt.Sprintf(
		`{"session_id":"kiro-session","cwd":%q,"title":"kiro-session","created_at":"2026-06-01T10:00:00Z","updated_at":"2026-06-01T10:01:00Z"}`+"\n",
		cwd,
	))
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	parsertest.AssertProjectRootMemoProviderRoute(t, provider, parser.ParseRequest{Source: sources[0]})
}

func TestKiroCurrentProjectRootMemoRoute(t *testing.T) {
	root, cwd := parsertest.ProjectRootMemoProviderFixture(t)
	rawID := "sess_0123456789abcdef"
	path := filepath.Join(root, "workspace", rawID, "messages.jsonl")
	testkit.WriteSourceFile(t, path,
		`{"payload":{"type":"user","content":"Question"}}`+"\n"+
			`{"payload":{"type":"assistant","content":"Answer"}}`+"\n")
	testkit.WriteSourceFile(t, filepath.Join(filepath.Dir(path), "session.json"),
		fmt.Sprintf(`{"workspacePaths":[%q],"createdAt":"2026-06-01T10:00:00Z","lastModifiedAt":"2026-06-01T10:01:00Z"}`+"\n", cwd))
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	parsertest.AssertProjectRootMemoProviderRoute(t, provider, parser.ParseRequest{Source: sources[0]})
}

func TestKiroReadsHalfASurrogatePair(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "s1.jsonl"),
		[]byte(`{"version":"v1","kind":"Prompt","data":{"content":[{"kind":"text","data":"cut \ud83d"}]}}`+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "s1.json"), []byte(`{"title":"cut \ud83d"}`), 0o600))
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}, Machine: "m"})
	require.True(t, ok)
	parsertest.CheckReadsHalfSurrogatePair(t, provider)
}

func TestKiroCurrentLayoutReadsHalfASurrogatePair(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "project-a", "sess_0123456789abcdef")
	testkit.WriteSourceFile(t, filepath.Join(dir, "messages.jsonl"), `{"payload":{"type":"user","content":"cut \ud83d"}}`+"\n")
	testkit.WriteSourceFile(t, filepath.Join(dir, "session.json"), `{"title":"cut \ud83d"}`)
	provider, ok := newTestProvider(parser.AgentKiro, parser.ProviderConfig{Roots: []string{root}, Machine: "m"})
	require.True(t, ok)
	parsertest.CheckReadsHalfSurrogatePair(t, provider)
}
