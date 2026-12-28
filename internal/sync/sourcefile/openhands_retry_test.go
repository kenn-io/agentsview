package sourcefile

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/openhands"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func TestProcessFileOpenHandsUsesSnapshotMtimeForRetryCache(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionDir := filepath.Join(
		root, "086c7ecf6cb746b69fbcb900358d1247",
	)
	eventsDir := filepath.Join(sessionDir, "events")
	require.NoError(t, os.MkdirAll(eventsDir, 0o755))

	baseStatePath := filepath.Join(sessionDir, "base_state.json")
	eventPath := filepath.Join(eventsDir, "event-00000-user.json")
	dbtest.WriteTestFile(t, baseStatePath, []byte(`{
		"id":"086c7ecf-6cb7-46b6-9fbc-b900358d1247",
		"agent":{"llm":{"model":"openhands-test-model"}}
	}`))
	dbtest.WriteTestFile(t, eventPath, []byte(`{
		"id":"e0",
		"timestamp":"2026-04-02T15:25:40.706887",
		"source":"user",
		"llm_message":{"role":"user","content":[{"type":"text","text":"First version"}]},
		"kind":"MessageEvent"
	}`))

	dirInfo, err := os.Stat(sessionDir)
	require.NoError(t, err)
	oldDirMtime := dirInfo.ModTime()

	processor := withProcessorSources(&Processor{
		Writer: &sessionwrite.Writer{
			DB:        dbtest.OpenTestDB(t),
			Machine:   "local",
			SkipCache: map[string]int64{sessionDir: oldDirMtime.UnixNano()},
		},

		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentOpenHands: parser.ProviderMigrationProviderAuthoritative,
		},
	}, &sessionwrite.SourceSet{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenHands: {root},
		},
		ProviderFactories: sessionwrite.ProviderFactoryMap(providers.Factories()),
	})

	dbtest.WriteTestFile(t, eventPath, []byte(`{
		"id":"e0",
		"timestamp":"2026-04-02T15:25:41.706887",
		"source":"user",
		"llm_message":{"role":"user","content":[{"type":"text","text":"Updated version"}]},
		"kind":"MessageEvent"
	}`))
	// The event file is newer than the session directory, whose mtime stays
	// at the cached value.
	eventMtime := oldDirMtime.Add(time.Second)
	require.NoError(t, os.Chtimes(eventPath, eventMtime, eventMtime))
	require.NoError(t, os.Chtimes(sessionDir, oldDirMtime, oldDirMtime))

	snapshot, err := openhands.OpenHandsSnapshot(sessionDir)
	require.NoError(t, err)
	require.NotEqual(t, oldDirMtime.UnixNano(), snapshot.Mtime)

	res := processor.Process(t.Context(), parser.DiscoveredFile{
		Path:  sessionDir,
		Agent: parser.AgentOpenHands,
	})
	require.False(t, res.Skip)
	require.NoError(t, res.Err)
	require.Len(t, res.Results, 1)
	require.Equal(t, snapshot.Mtime, res.Mtime)
}
