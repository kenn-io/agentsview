package antigravity

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestAntigravityWorkspacePathPreservesSpaces(t *testing.T) {
	const path = "/work/project "
	assert.Equal(t, path, normalizeAntigravityCLIWorkspace(path))
	assert.False(t, sameAntigravityWorkspace(path, "/work/project"))
	cachePath := filepath.Join(t.TempDir(), "cache.json")
	raw, err := json.Marshal(map[string]string{path: "session"})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachePath, raw, 0o600))
	assert.Equal(t, path, antigravityProjectMapFromLastConversations(cachePath)["session"])
	historyPath := filepath.Join(t.TempDir(), "history.jsonl")
	raw, err = json.Marshal(map[string]any{"display": antigravityCLINoToolCallNudge, "timestamp": 1, "workspace": path})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(historyPath, raw, 0o600))
	_, nudges := collectAntigravityHistoryMessages(historyPath, "session")
	require.Len(t, nudges, 1)
	assert.Equal(t, path, nudges[0].workspace)
	root := t.TempDir()
	writeAntigravityCLIProviderFixture(t, root, summaryTestCLIID)
	require.NoError(t, os.Remove(filepath.Join(root, "history.jsonl")))
	cache, err := json.Marshal(map[string]string{path: summaryTestCLIID})
	require.NoError(t, err)
	cachePath = filepath.Join(root, "cache", "last_conversations.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(cachePath), 0o755))
	require.NoError(t, os.WriteFile(cachePath, cache, 0o600))
	provider, ok := newTestProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}, Machine: "machine"})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	source := antigravitySourceAt(t, sources, filepath.Join(root, "conversations", summaryTestCLIID+".db"))
	source.CwdResolution, source.ProjectHint = parser.SourceCwdResolution{}, ""
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, path, outcome.Results[0].Result.Session.Cwd)
}

func TestAntigravityChangedPathRelevance(t *testing.T) {
	root := t.TempDir()
	cli := filepath.Join(root, "antigravity-cli")
	ide := filepath.Join(root, "antigravity")
	cliConv := filepath.Join(cli, "conversations")
	ideConv := filepath.Join(ide, "conversations")
	summaries := filepath.Join(ide, parser.AntigravitySummariesDBName)
	const (
		nonData = parser.ChangedPathNonData
		unknown = parser.ChangedPathUnclassified
	)
	for _, tc := range []struct {
		name  string
		agent parser.AgentType
		roots []string
		path  string
		want  parser.ChangedPathRelevance
	}{
		{
			"cli_shm", parser.AgentAntigravityCLI,
			[]string{cli},
			filepath.Join(cliConv, "session.db-shm"), nonData,
		},
		{
			"cli_db", parser.AgentAntigravityCLI,
			[]string{cli},
			filepath.Join(cliConv, "session.db"), unknown,
		},
		{
			"cli_wal", parser.AgentAntigravityCLI,
			[]string{cli},
			filepath.Join(cliConv, "session.db-wal"), unknown,
		},
		{
			"cli_outside", parser.AgentAntigravityCLI,
			[]string{cli},
			filepath.Join(root, "conversations", "session.db-shm"), unknown,
		},
		{
			"cli_unknown", parser.AgentAntigravityCLI,
			[]string{cli},
			filepath.Join(cliConv, "unknown.bin"), unknown,
		},
		{
			"ide_shm", parser.AgentAntigravity,
			[]string{ide},
			filepath.Join(ideConv, "session.db-shm"), nonData,
		},
		{
			"ide_db", parser.AgentAntigravity,
			[]string{ide},
			filepath.Join(ideConv, "session.db"), unknown,
		},
		{
			"ide_wal", parser.AgentAntigravity,
			[]string{ide},
			filepath.Join(ideConv, "session.db-wal"), unknown,
		},
		{"ide_titles_shm", parser.AgentAntigravity, []string{ide}, summaries + "-shm", nonData},
		{"ide_titles_db", parser.AgentAntigravity, []string{ide}, summaries, unknown},
		{"ide_titles_wal", parser.AgentAntigravity, []string{ide}, summaries + "-wal", unknown},
		{
			"ide_unknown", parser.AgentAntigravity,
			[]string{ide},
			filepath.Join(ideConv, "unknown.bin"), unknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, ok := newTestProvider(tc.agent, parser.ProviderConfig{Roots: tc.roots})
			require.True(t, ok)
			parsertest.CheckChangedPathRelevance(t, provider, tc.path, tc.want)
		})
	}
}
