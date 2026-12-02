package ingest_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestConvertSessionStartFolder(t *testing.T) {
	const folder = "/work/project"
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			session, err := ingest.ConvertSessionContext(t.Context(), parser.ParsedSession{Agent: agent, StartCwd: folder}, nil)
			require.NoError(t, err)
			assert.Equal(t, folder, session.StartCwd)
		})
	}

	t.Run("traex rollout", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "2026", "08", "01", "rollout-2026-08-01T18-07-03-019fbcca-9fd4-7d20-83dc-0762b2f839b3.jsonl")
		content := testjsonl.NewSessionBuilder().AddCodexMeta("2026-08-01T18:07:03Z", "019fbcca-9fd4-7d20-83dc-0762b2f839b3", folder, "codex").AddCodexMessage("2026-08-01T18:07:04Z", "user", "Hello").String()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		provider, ok := parser.NewProvider(parser.AgentTraeX, parser.ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 1)
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		parsed := outcome.Results[0].Result
		require.Equal(t, parser.AgentTraeX, parsed.Session.Agent)
		require.Equal(t, folder, parsed.Session.StartCwd)
		session, err := ingest.ConvertSessionContext(t.Context(), parsed.Session, parsed.Messages)
		require.NoError(t, err)
		assert.Empty(t, session.StartCwd)
	})
}
