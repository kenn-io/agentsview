package sourcefile

import (
	"database/sql"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func rewriteTraeSyncDB(t *testing.T, path, reply string, mtime time.Time) {
	t.Helper()

	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	value, err := json.Marshal(map[string]any{"list": []any{syncfixture.TraeSession("rewrite", reply)}}, json.Deterministic(true))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE ItemTable SET value = ? WHERE key = ?`, value, "memento/icube-ai-agent-storage")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, os.Chtimes(path, mtime, mtime))
}

func TestProcessFileProviderTraeSameSizeSameMtimeRewriteReparses(t *testing.T) {
	t.Parallel()
	for _, seedCache := range []bool{true, false} {
		t.Run(map[bool]string{true: "skip cache", false: "fresh engine"}[seedCache], func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			path := filepath.Join(root, "globalStorage", "state.vscdb")
			syncfixture.WriteTraeDB(t, path, "initial reply")
			database := dbtest.OpenTestDB(t)
			processor := newTestProcessor(t, database, testConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}}, Machine: "devbox"})
			first := processor.Process(t.Context(), parser.DiscoveredFile{Path: path, Agent: parser.AgentTrae})
			require.NoError(t, first.Err)
			require.Len(t, first.Results, 1)
			initialHash := first.Results[0].Session.File.Hash
			written, _, failed, _ := processor.Writer.WriteBatch([]sessionwrite.PendingWrite{{Sess: first.Results[0].Session, Msgs: first.Results[0].Messages, ForceReplace: first.ForceReplace}}, sessionwrite.ModeDefault, false)
			require.Equal(t, 1, written)
			require.Equal(t, 0, failed)
			info, err := os.Stat(path)
			require.NoError(t, err)
			rewriteTraeSyncDB(t, path, "changed reply", info.ModTime())
			if seedCache {
				processor.Writer.CacheSkip(first.CacheKey, first.Results[0].Session.File.Mtime)
			} else {
				processor = newTestProcessor(t, database, testConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}}, Machine: "devbox"})
			}
			second := processor.Process(t.Context(), parser.DiscoveredFile{Path: path, Agent: parser.AgentTrae})
			require.NoError(t, second.Err)
			assert.False(t, second.Skip)
			require.Len(t, second.Results, 1)
			assert.Equal(t, "changed reply", second.Results[0].Messages[1].Content)
			assert.NotEqual(t, initialHash, second.Results[0].Session.File.Hash)
		})
	}
}

func TestProcessFileProviderTraeUnchangedSecondSyncDropsStoredVirtualResults(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "globalStorage", "state.vscdb")
	syncfixture.WriteTraeDB(t, path, "steady reply")
	database := dbtest.OpenTestDB(t)
	processor := newTestProcessor(t, database, testConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
		Machine:   "devbox",
	})

	first := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  path,
		Agent: parser.AgentTrae,
	})
	require.NoError(t, first.Err)
	require.Len(t, first.Results, 1)

	written, _, failed, _ := processor.Writer.WriteBatch([]sessionwrite.PendingWrite{{
		Sess:         first.Results[0].Session,
		Msgs:         first.Results[0].Messages,
		ForceReplace: first.ForceReplace,
	}}, sessionwrite.ModeDefault, false)
	require.Equal(t, 1, written)
	require.Equal(t, 0, failed)

	second := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  path,
		Agent: parser.AgentTrae,
	})
	require.NoError(t, second.Err)
	assert.False(t, second.Skip)
	assert.Empty(t, second.Results)
}

func TestProcessFileProviderTraeChangedContainerDropsUnchangedSibling(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "globalStorage", "state.vscdb")
	syncfixture.WriteTraeDB(t, path, "alpha reply")
	info, err := os.Stat(path)
	require.NoError(t, err)
	syncfixture.SetTraeSessions(t, path, []any{
		syncfixture.TraeSession("rewrite", "alpha reply"),
		syncfixture.TraeSession("steady", "steady reply"),
	}, info.ModTime())

	database := dbtest.OpenTestDB(t)
	processor := newTestProcessor(t, database, testConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentTrae: {root}},
		Machine:   "devbox",
	})
	first := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  path,
		Agent: parser.AgentTrae,
	})
	require.NoError(t, first.Err)
	require.Len(t, first.Results, 2)

	writes := make([]sessionwrite.PendingWrite, 0, len(first.Results))
	for _, result := range first.Results {
		writes = append(writes, sessionwrite.PendingWrite{
			Sess:         result.Session,
			Msgs:         result.Messages,
			ForceReplace: first.ForceReplace,
		})
	}
	written, _, failed, _ := processor.Writer.WriteBatch(writes, sessionwrite.ModeDefault, false)
	require.Equal(t, 2, written)
	require.Equal(t, 0, failed)

	info, err = os.Stat(path)
	require.NoError(t, err)
	syncfixture.SetTraeSessions(t, path, []any{
		syncfixture.TraeSession("rewrite", "bravo reply"),
		syncfixture.TraeSession("steady", "steady reply"),
	}, info.ModTime())

	second := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  path,
		Agent: parser.AgentTrae,
	})
	require.NoError(t, second.Err)
	require.Len(t, second.Results, 1)
	assert.Equal(t, "trae:rewrite", second.Results[0].Session.ID)
	assert.Equal(t, "bravo reply", second.Results[0].Messages[1].Content)
}
