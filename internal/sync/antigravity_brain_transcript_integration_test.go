package sync_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync"
)

func TestAntigravityBrainReadFailurePreservesArchive(t *testing.T) {
	t.Parallel()
	for _, withDatabase := range []bool{false, true} {
		name := "standalone"
		if withDatabase {
			name = "database companion"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			const id = dbtest.AntigravityTitleID
			path := dbtest.WriteAntigravityTitleTranscript(t, root, "keep this archived message")
			if withDatabase {
				dbPath := filepath.Join(root, "conversations", id+".db")
				require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
				copyAntigravityCLITestSchemaTemplate(t, dbPath)
			}
			provider, ok := providers.New(parser.AgentAntigravity, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			parsed, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, parsed.Results, 1)
			sessionID := parsed.Results[0].Result.Session.ID
			archive := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), archive, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravity: {root}}, Machine: "host-a",
			})
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
			before, err := archive.GetMessages(t.Context(), sessionID, 0, 10, true)
			require.NoError(t, err)
			require.Len(t, before, 1)
			require.Equal(t, "keep this archived message", before[0].Content)

			// A folder opens like a file, and then fails to read.
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Mkdir(path, 0o755))
			_, err = provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.Error(t, err, "an unreadable transcript must fail the parse")
			_ = engine.SyncPathsContext(t.Context(), []string{path})
			after, err := archive.GetMessages(t.Context(), sessionID, 0, 10, true)
			require.NoError(t, err)
			require.Len(t, after, 1, "failed reads must retain the archived message")
			assert.Equal(t, "keep this archived message", after[0].Content)
		})
	}
}

func TestAntigravityBrainDatabaseTransitionsKeepOneSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const id = dbtest.AntigravityTitleID
	const sessionID = "antigravity:" + id
	path := dbtest.WriteAntigravityTitleTranscript(t, root, "one conversation")
	archive := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), archive, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravity: {root}}, Machine: "host-a",
	})
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
	before, err := archive.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, before, "transcripts use the existing conversation ID")

	dbPath := filepath.Join(root, "conversations", id+".db")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	copyAntigravityCLITestSchemaTemplate(t, dbPath)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{dbPath}))
	oldIDs, err := archive.ListSessionIDsByFilePath(t.Context(), path, "antigravity")
	require.NoError(t, err)
	assert.Empty(t, oldIDs, "database arrival must move the existing session")
	dbIDs, err := archive.ListSessionIDsByFilePath(t.Context(), dbPath, "antigravity")
	require.NoError(t, err)
	assert.Equal(t, []string{sessionID}, dbIDs)

	require.NoError(t, os.Remove(dbPath))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{dbPath}))
	after, err := archive.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, after, "database removal must retain the surviving transcript")
	assert.Nil(t, after.SourceMissingAt)
	require.NotNil(t, after.FilePath)
	assert.Equal(t, path, *after.FilePath)
	assert.Equal(t, 1, after.MessageCount)
}
