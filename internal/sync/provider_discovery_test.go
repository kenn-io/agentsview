package sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestSyncAllDiscoversProviderSources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "provider-only-sync.jsonl")
	require.NoError(t, os.WriteFile(sourcePath, []byte("{}\n"), 0o644))
	info, err := os.Stat(sourcePath)
	require.NoError(t, err)

	provider := syncfixture.SingleSourceProvider{
		SourcePath: sourcePath,
		Mtime:      info.ModTime(),
		Size:       info.Size(),
	}
	database := dbtest.OpenTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine: "devbox",
		ProviderFactories: []parser.ProviderFactory{
			syncfixture.SingleSourceFactory{Provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})

	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)

	assert.Equal(t, 1, stats.TotalSessions)
	assert.Equal(t, 1, stats.Synced)
	session, err := database.GetSession(t.Context(), "provider-discovered")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, sourcePath, database.GetSessionFilePath(t.Context(), "provider-discovered"))
}
