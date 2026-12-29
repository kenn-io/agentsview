package parsediff

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestParseDiffLargeCodexDoesNotStagePlaceholders(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122c12"
	root := syncfixture.WriteCodexParityRoot(t, uuid)
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine:                  "local",
		StagedCodexParseMinBytes: 1,
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	diff := sync.NewDiffEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {root},
		},
		Machine:                  "local",
		StagedCodexParseMinBytes: 1,
	})
	t.Cleanup(diff.Close)
	report, err := Run(t.Context(), diff, Options{
		Agents: []parser.AgentType{parser.AgentCodex},
	})
	require.NoError(t, err)
	assert.Equal(t, Totals{Examined: 1, Identical: 1}, report.Totals,
		"parse-diff must compare real content, not staged placeholders")
}
