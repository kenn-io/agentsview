package parsediff

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestParseDiffPiebaldFailureBypassesMemo(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath, fingerprint := syncfixture.WriteProviderSource(t, root, "app.db")
	virtualPath := dbPath + "#42"
	fingerprint.Key = virtualPath
	source := syncfixture.PiebaldSource(virtualPath)
	provider := syncfixture.NewPiebaldProcessFixtureProvider(
		source, fingerprint, parser.ParseOutcome{},
	)
	provider.Discovered = []parser.SourceRef{source}
	provider.ParseErr = errors.New("report-only Piebald parse failure")
	database := dbtest.OpenTestDB(t)
	engine := sync.NewDiffEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPiebald: {root},
		},
		ProviderFactories: []parser.ProviderFactory{
			syncfixture.FixtureFactory{Provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentPiebald: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)
	files := differOf(t, engine).files
	key, _, ok := sourcefile.PiebaldFailureSourcePaths(source)
	require.True(t, ok)
	identity, err := files.CapturePiebaldFailureIdentity(dbPath)
	require.NoError(t, err)
	files.PiebaldFailureMemo[key] = sourcefile.PiebaldFailureMemoEntry{
		Identity: identity,
		Err:      errors.New("warm failure"),
	}

	report, err := Run(t.Context(), engine, Options{
		Agents: []parser.AgentType{parser.AgentPiebald},
	})
	require.NoError(t, err)
	require.NotNil(t, report)
	assert.Equal(t, 1, report.Totals.ParseErrors)
	assert.Len(t, files.PiebaldFailureMemo, 1)
	require.Len(t, provider.ParseRequests, 1)
	warm := files.PiebaldFailureMemo[key]
	provider.ParseErr = nil
	provider.Outcome = parser.ParseOutcome{ResultSetComplete: true}
	report, err = Run(t.Context(), engine, Options{
		Agents: []parser.AgentType{parser.AgentPiebald},
	})
	require.NoError(t, err)
	assert.Zero(t, report.Totals.ParseErrors)
	assert.Equal(t, warm, files.PiebaldFailureMemo[key])
	require.Len(t, provider.ParseRequests, 2)
}
