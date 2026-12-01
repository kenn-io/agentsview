package sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/modelalias"
	"go.kenn.io/agentsview/internal/parser"
)

// opaqueModelThread is the desktop fixture whose model the app
// records only as a gateway catalog key.
func opaqueModelThread(id string) syncFreebuffDesktopThread {
	return syncFreebuffDesktopThread{
		id: id, title: "Opaque", status: "closed",
		model:   "m-7e20df6765",
		branch:  "main",
		outcome: "completed",
		harnessState: `{"sessionState":{"mainAgentState":` +
			`{"agentType":"freebuff-desktop-thread-local-v3"},` +
			`"fileContext":{"agentTemplates":{` +
			`"freebuff-desktop-thread-local-v3":{"model":"m-7e20df6765"}}}}}`,
		messages: []syncFreebuffDesktopMessage{
			{
				role:  "user",
				parts: `[{"kind":"text","text":"hello"}]`,
				ts:    freebuffDesktopSyncTestTS,
			},
			syncFreebuffDesktopTurn(
				"ok", 10, 5, 3, false, freebuffDesktopSyncTestTS+1,
			),
		},
	}
}

// TestSyncRecordsUnmappedModelKeys writes the keys Freebuff Desktop
// records only as catalog keys into the operator's alias file after
// a successful sync.
func TestSyncRecordsUnmappedModelKeys(t *testing.T) {
	projectsRoot := t.TempDir()
	writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a", opaqueModelThread("thread-001"),
	)
	dataDir := t.TempDir()
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine:         "devbox",
		ModelAliasesDir: dataDir,
	})
	t.Cleanup(engine.Close)

	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	raw, err := os.ReadFile(modelalias.AliasesPath(dataDir))
	require.NoError(t, err,
		"a successful sync records the keys it met")
	assert.Contains(t, string(raw), `"version": 1`)
	assert.Contains(t, string(raw), `"m-7e20df6765": ""`,
		"an unmapped key is appended blank for the operator to name")
}

// TestDiffEngineResolvesModelAliases proves an aliased session is
// not reported changed: the diff engine's parse context carries the
// same table, so the fresh parse and the stored row agree.
func TestDiffEngineResolvesModelAliases(t *testing.T) {
	projectsRoot := t.TempDir()
	writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a", opaqueModelThread("thread-001"),
	)
	dataDir := t.TempDir()
	seed := modelalias.Load(dataDir)
	seed.Merge(map[string]string{
		"m-7e20df6765": "z-ai/glm-5.3-flash",
	})
	require.NoError(t, seed.Write(modelalias.AliasesPath(dataDir)))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine:         "devbox",
		ModelAliasesDir: dataDir,
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	session, err := database.GetSession(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.NotNil(t, session)

	diff := NewDiffEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine:         "devbox",
		ModelAliasesDir: dataDir,
	})
	t.Cleanup(diff.Close)
	report, err := diff.ParseDiff(t.Context(), ParseDiffOptions{
		Agents: []parser.AgentType{parser.AgentFreebuffDesktop},
	})
	require.NoError(t, err)
	assert.Zero(t, report.Totals.Changed,
		"an aliased session is not spuriously different from its stored row")
}

// TestSyncReloadsAliasesWrittenAfterStartup proves a long-lived engine picks
// up names the operator adds while it runs, as the freebuff-models helper does.
// Keeping the startup snapshot would replace the new name with the raw key on
// the next import.
func TestSyncReloadsAliasesWrittenAfterStartup(t *testing.T) {
	projectsRoot := t.TempDir()
	writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a", opaqueModelThread("thread-001"),
	)
	dataDir := t.TempDir()
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine:         "devbox",
		ModelAliasesDir: dataDir,
	})
	t.Cleanup(engine.Close)

	// The helper names the key after the daemon's engine already started.
	late := modelalias.Load(dataDir)
	late.Merge(map[string]string{"m-7e20df6765": "z-ai/glm-5.3-flash"})
	require.NoError(t, late.Write(modelalias.AliasesPath(dataDir)))

	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	events, err := database.GetUsageEvents(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, "z-ai/glm-5.3-flash", events[0].Model,
		"a name written after startup must reach the next import")
}

// TestSyncWithoutAliasDirWritesNoFile pins the guard: engines
// built without a data directory (remote, read-only, test paths)
// never create an alias file.
func TestSyncWithoutAliasDirWritesNoFile(t *testing.T) {
	projectsRoot := t.TempDir()
	writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a", opaqueModelThread("thread-001"),
	)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	found := []string{}
	require.NoError(t, filepath.WalkDir(projectsRoot,
		func(path string, d os.DirEntry, err error) error {
			if err == nil && d.Name() == modelalias.AliasesFileName {
				found = append(found, path)
			}
			return err
		}))
	assert.Empty(t, found,
		"no alias file appears anywhere without a configured directory")
}

// TestPollReloadsAndSavesModelAliases pins the scheduled polling pass, which
// reconciles instead of syncing changed paths for sources without filesystem
// watching. A long-lived daemon must reload names the operator added since
// startup before that pass parses anything, and must save the keys the pass
// discovers, exactly as a full sync does.
func TestPollReloadsAndSavesModelAliases(t *testing.T) {
	projectsRoot := t.TempDir()
	writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a", opaqueModelThread("thread-001"),
	)
	dataDir := t.TempDir()
	seed := modelalias.Load(dataDir)
	seed.Merge(map[string]string{"m-7e20df6765": "startup-name"})
	require.NoError(t, seed.Write(modelalias.AliasesPath(dataDir)))

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine:         "devbox",
		ModelAliasesDir: dataDir,
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	// While the daemon runs, a store with two new threads appears: one whose
	// key the operator named after startup, one the engine has never seen.
	late := modelalias.Load(dataDir)
	late.Merge(map[string]string{"m-11aa22bb33": "renamed-late"})
	require.NoError(t, late.Write(modelalias.AliasesPath(dataDir)))
	named := opaqueModelThread("thread-002")
	named.model = "m-11aa22bb33"
	named.harnessState = `{"sessionState":{"mainAgentState":` +
		`{"agentType":"freebuff-desktop-thread-local-v3"},` +
		`"fileContext":{"agentTemplates":{` +
		`"freebuff-desktop-thread-local-v3":{"model":"m-11aa22bb33"}}}}}`
	unnamed := opaqueModelThread("thread-003")
	unnamed.model = "m-22bb33cc44"
	unnamed.harnessState = `{"sessionState":{"mainAgentState":` +
		`{"agentType":"freebuff-desktop-thread-local-v3"},` +
		`"fileContext":{"agentTemplates":{` +
		`"freebuff-desktop-thread-local-v3":{"model":"m-22bb33cc44"}}}}}`
	writeSyncFreebuffDesktopStore(t, projectsRoot, "demo-b", named, unnamed)

	require.NoError(t, engine.PollProviderRootsGrouped(t.Context(),
		[]ProviderRootsGroup{{
			Agent: parser.AgentFreebuffDesktop,
			Roots: []string{projectsRoot},
		}}, false,
	))

	events, err := database.GetUsageEvents(
		t.Context(), "freebuff-desktop:thread-002",
	)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, "renamed-late", events[0].Model,
		"a name written after startup must reach the polling pass")

	raw, err := os.ReadFile(modelalias.AliasesPath(dataDir))
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"m-22bb33cc44": ""`,
		"a key the polling pass discovered is saved without waiting for a sync")
}
