package rovo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

const rovoMinimalSession = `{"id":"s","timestamp":1796115600,"prompts":["hi"],"workspace_path":"/home/dev/app",
	"message_history":[{"kind":"request","parts":[{"part_kind":"user-prompt","content":"hi","timestamp":"2026-12-01T09:00:00Z"}]}]}`

func TestRovoProviderDefinitionAndLifecycle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fixture, err := os.ReadFile(filepath.Join("..", "testdata", "rovo", rovoFixtureID, rovoSessionFile))
	require.NoError(t, err)
	session := filepath.Join(root, rovoFixtureID, rovoSessionFile)
	testkit.WriteSourceFile(t, session, string(fixture))
	// Rovo keeps per-session metadata, subagent histories and end-of-session
	// transcripts next to the history; none of them is a session.
	testkit.WriteSourceFile(t, filepath.Join(root, rovoFixtureID, "metadata.json"), `{"title":"Fetch retry limit"}`)
	testkit.WriteSourceFile(t, filepath.Join(root, rovoFixtureID, "subagents",
		"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", rovoSessionFile), rovoMinimalSession)
	testkit.WriteSourceFile(t, filepath.Join(root, rovoFixtureID, "session_end_transcripts", "transcript.json"), `{}`)
	testkit.WriteSourceFile(t, filepath.Join(root, rovoSessionFile), rovoMinimalSession)

	provider, ok := parsertest.NewProvider(NewProviderFactory, parser.AgentRovo, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	def := provider.Definition()
	assert.Equal(t, parser.AgentRovo, def.Type)
	assert.Equal(t, "Rovo CLI", def.DisplayName)
	assert.Equal(t, "ROVO_SESSIONS_DIR", def.EnvVar)
	assert.Equal(t, "rovo_dirs", def.ConfigKey)
	assert.Equal(t, []string{".rovo/sessions", ".rovodev/sessions"}, def.DefaultDirs)
	assert.Equal(t, "rovo:", def.IDPrefix)
	assert.True(t, def.FileBased)

	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{session}, parsertest.SourceDisplayPaths(sources))

	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 1)
	assert.Equal(t, root, plan.Roots[0].Path)
	assert.Equal(t, []string{"*.json"}, plan.Roots[0].IncludeGlobs)

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: rovoFixtureID})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, session, found.DisplayPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: found, Machine: "laptop"})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0].Result
	assert.Equal(t, "rovo:"+rovoFixtureID, result.Session.ID)
	assert.Len(t, result.Messages, 14)
}

// Rovo CLI copies Rovo Dev sessions into ~/.rovo/sessions under the same id
// and leaves the originals in ~/.rovodev/sessions, so both default roots can
// hold one session.
func TestRovoProviderEarlierRootHidesCopies(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	cli := filepath.Join(base, ".rovo", "sessions")
	legacy := filepath.Join(base, ".rovodev", "sessions")
	const shared = "11111111-2222-4333-8444-555555555555"
	const legacyOnly = "66666666-7777-4888-9999-000000000000"
	cliCopy := filepath.Join(cli, shared, rovoSessionFile)
	legacyCopy := filepath.Join(legacy, shared, rovoSessionFile)
	legacySession := filepath.Join(legacy, legacyOnly, rovoSessionFile)
	for _, path := range []string{cliCopy, legacyCopy, legacySession} {
		testkit.WriteSourceFile(t, path, rovoMinimalSession)
	}

	provider, ok := parsertest.NewProvider(NewProviderFactory, parser.AgentRovo, parser.ProviderConfig{Roots: []string{cli, legacy}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{cliCopy, legacySession}, parsertest.SourceDisplayPaths(sources))

	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{RawSessionID: shared})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, cliCopy, found.DisplayPath)

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path: legacyCopy, EventKind: "write", WatchRoot: legacy,
	})
	require.NoError(t, err)
	assert.Empty(t, changed, "a write to the hidden copy must not import it")

	require.NoError(t, os.Remove(cliCopy))
	sources, err = provider.Discover(t.Context())
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{legacyCopy, legacySession}, parsertest.SourceDisplayPaths(sources))
}
