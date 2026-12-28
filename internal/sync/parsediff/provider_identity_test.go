package parsediff

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestAiderPathRewriterSurvivesParseDiffRoute(t *testing.T) {
	t.Parallel()
	path := syncfixture.WriteAiderHistory(t)
	root := filepath.Dir(filepath.Dir(path))
	rewriter := func(candidate string) string {
		return strings.Replace(candidate, root, "/remote", 1)
	}

	var aiderFactory parser.ProviderFactory
	for _, candidate := range providers.Factories() {
		if candidate.Definition().Type == parser.AgentAider {
			aiderFactory = candidate
			break
		}
	}
	require.NotNil(t, aiderFactory)
	var configs []parser.ProviderConfig

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs:    map[parser.AgentType][]string{parser.AgentAider: {root}},
		Machine:      "remote-host",
		PathRewriter: rewriter,
		ProviderFactories: []parser.ProviderFactory{
			syncfixture.RecordingProviderFactory{
				Inner: aiderFactory, Configs: &configs,
			},
		},
	})
	t.Cleanup(engine.Close)

	configs = nil
	diffFiles, err := differOf(t, engine).parseDiffProviderSources(
		t.Context(), parser.AgentAider,
	)
	require.NoError(t, err)
	require.NotEmpty(t, diffFiles)
	require.NotEmpty(t, configs)
	assert.NotNil(t, configs[0].PathRewriter,
		"parse-diff provider must receive remote identity")
}

func TestClaudeSubagentIndexAttachedInParseDiffPass(t *testing.T) {
	t.Parallel()
	fixture := syncfixture.NewClaudeIndexFixture(t)
	engine := sync.NewDiffEngine(t.Context(), dbtest.OpenTestDB(t), sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {fixture.Root},
		},
		Machine:           "local",
		ProviderFactories: []parser.ProviderFactory{fixture.Factory},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	_, err := Run(t.Context(), engine, Options{
		Agents: []parser.AgentType{parser.AgentClaude},
	})
	require.NoError(t, err)
	fixture.AssertSharedIndex(t)
}
