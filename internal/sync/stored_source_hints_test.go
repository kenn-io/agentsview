package sync

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/kiro"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/parser/zed"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

type hintRecordingFactory struct {
	agent parser.AgentType
	caps  parser.Capabilities
	seen  *[][]string
}

func (f hintRecordingFactory) Definition() parser.AgentDef {
	return parser.AgentDef{Type: f.agent, DisplayName: string(f.agent)}
}

func (f hintRecordingFactory) Capabilities() parser.Capabilities { return f.caps }

func (f hintRecordingFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return &hintRecordingProvider{
		Def: f.Definition(), Caps: f.caps, Config: cfg.Clone(), seen: f.seen,
	}
}

type hintRecordingProvider struct {
	parser.ProviderBase
	seen *[][]string
}

func (p *hintRecordingProvider) WatchPlan(context.Context) (parser.WatchPlan, error) {
	roots := make([]parser.WatchRoot, 0, len(p.Config.Roots))
	for _, root := range p.Config.Roots {
		roots = append(roots, parser.WatchRoot{Path: root})
	}
	return parser.WatchPlan{Roots: roots}, nil
}

func (p *hintRecordingProvider) SourcesForChangedPath(
	_ context.Context,
	req parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	*p.seen = append(*p.seen, append([]string(nil), req.StoredSourcePaths...))
	return []parser.SourceRef{{
		Provider: p.Definition().Type, Key: req.Path,
		DisplayPath: req.Path, FingerprintKey: req.Path,
	}}, nil
}

func (p *hintRecordingProvider) StoredSourceHintScopes(
	req parser.ChangedPathRequest,
) []parser.StoredSourceHintScope {
	return []parser.StoredSourceHintScope{{
		Path: req.Path, IncludeVirtualMembers: true,
	}}
}

func (p *hintRecordingProvider) Parse(context.Context, parser.ParseRequest) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, nil
}

func TestClassifyProviderChangedPathSchedulesStoredSourceHintsByCapability(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		caps parser.CapabilitySupport
		want bool
	}{
		{name: "supported", caps: parser.CapabilitySupported, want: true},
		{name: "unsupported", caps: parser.CapabilityUnsupported, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			changedPath := filepath.Join(root, "container.db")
			require.NoError(t, os.WriteFile(changedPath, []byte("fixture"), 0o600))
			persistedPath := changedPath + "#stored"
			database := dbtest.OpenTestDB(t)
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: "hint-agent:stored", Agent: "hint-agent", Project: "fixture",
				Machine: "local", FilePath: sessionwrite.StrPtr(persistedPath),
			}))

			var seen [][]string
			caps := parser.Capabilities{Source: parser.SourceCapabilities{
				ClassifyChangedPath: parser.CapabilitySupported,
				StoredSourceHints:   tc.caps,
			}}
			factory := hintRecordingFactory{agent: "hint-agent", caps: caps, seen: &seen}
			engine := withTestSources(bareEngine(&Engine{
				writer: &sessionwrite.Writer{
					DB:      database,
					Machine: "local",
				},
				files: sourcefile.Processor{
					ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
						"hint-agent": parser.ProviderMigrationProviderAuthoritative,
					},
				},
			}), &sessionwrite.SourceSet{
				AgentDirs:         map[parser.AgentType][]string{"hint-agent": {root}},
				ProviderFactories: map[parser.AgentType]parser.ProviderFactory{"hint-agent": factory},
			})

			files := requireClassifyProviderChangedPath(t, engine, changedPath)

			require.Len(t, files, 1)
			require.Len(t, seen, 1)
			if tc.want {
				assert.Equal(t, []string{persistedPath}, seen[0])
			} else {
				assert.Empty(t, seen[0])
			}
		})
	}
}

func setupStoredHintWindsurfFixture(tb testing.TB, hintCount int) (*Engine, string) {
	tb.Helper()
	root := filepath.Join(tb.TempDir(), "Windsurf", "User")
	path := filepath.Join(root, "workspaceStorage", "changed", "state.vscdb")
	require.NoError(tb, os.MkdirAll(filepath.Dir(path), 0o755))
	writeSyncWindsurfStateDB(tb, path, windsurfSyncPayload("live", "reply"))
	database := dbtest.OpenTestDB(tb)
	for i := range hintCount {
		hint := fmt.Sprintf("%s-archive-%04d#archived", path, i)
		require.NoError(tb, database.UpsertSession(tb.Context(), db.Session{
			ID: fmt.Sprintf("windsurf:hint-%04d", i), Agent: string(parser.AgentWindsurf),
			Project: "archive", Machine: "local", FilePath: sessionwrite.StrPtr(hint),
		}))
	}
	engine := withTestSources(bareEngine(&Engine{
		writer: &sessionwrite.Writer{
			DB:      database,
			Machine: "local",
		},
		files: sourcefile.Processor{
			ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
				parser.AgentWindsurf: parser.ProviderMigrationProviderAuthoritative,
			},
		},
	}), &sessionwrite.SourceSet{
		AgentDirs:         map[parser.AgentType][]string{parser.AgentWindsurf: {root}},
		ProviderFactories: sessionwrite.ProviderFactoryMap(providers.Factories()),
	})
	return engine, path
}

func TestClassifyStoredHintProviderChangedPathIsolatesContainer(t *testing.T) {
	t.Parallel()
	engine, path := setupStoredHintWindsurfFixture(t, 10)
	got := requireClassifyProviderChangedPath(t, engine, path)
	require.Len(t, got, 1)
	assert.Equal(t, path+"#live", got[0].Path)
	assert.Equal(t, parser.AgentWindsurf, got[0].Agent)
}

func BenchmarkClassifyStoredHintProviderChangedPath(b *testing.B) {
	routeBenchLogs(b)
	for _, hintCount := range []int{10, 2000} {
		b.Run(fmt.Sprintf("hints_%d", hintCount), func(b *testing.B) {
			engine, path := setupStoredHintWindsurfFixture(b, hintCount)
			warm := requireClassifyProviderChangedPath(b, engine, path)
			require.Len(b, warm, 1)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, err := engine.classifyProviderChangedPath(b.Context(), path)
				require.NoError(b, err)
				require.Len(b, got, 1)
				require.Equal(b, path+"#live", got[0].Path)
			}
		})
	}
}

// writeWALWithFrames leaves a WAL sibling past the 32-byte header, as an open
// writer would; a frame-less WAL event never routes to its container.
func writeWALWithFrames(t *testing.T, dbPath string) {
	t.Helper()
	require.NoError(t, os.WriteFile(dbPath+"-wal", make([]byte, 4096), 0o644))
}

func TestClassifyProviderChangedPathPreservesHintDependentTombstones(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		agent parser.AgentType
		setup func(t *testing.T) (root, changedPath, deletedPath string)
	}{
		{
			name: "Forge dbBackedSourceSet", agent: parser.AgentForge,
			setup: func(t *testing.T) (string, string, string) {
				t.Helper()

				root := t.TempDir()
				path := syncfixture.WriteForgeDB(t, root)
				conn, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `DELETE FROM conversations WHERE conversation_id = 'conv-001'`)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
				return root, path + "-wal", path + "#conv-001"
			},
		},
		{
			name: "Zed multiSessionContainerSourceSet", agent: parser.AgentZed,
			setup: func(t *testing.T) (string, string, string) {
				t.Helper()

				root := t.TempDir()
				path := filepath.Join(root, "threads", "threads.db")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				store, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				_, err = store.ExecContext(t.Context(), `CREATE TABLE threads (
					id TEXT PRIMARY KEY, summary TEXT NOT NULL, updated_at TEXT NOT NULL,
					data_type TEXT NOT NULL, data BLOB NOT NULL, parent_id TEXT,
					folder_paths TEXT, folder_paths_order TEXT, created_at TEXT)`)
				require.NoError(t, err)
				require.NoError(t, store.Close())
				writeWALWithFrames(t, path)
				return root, path + "-wal", zed.ZedSQLiteVirtualPath(path, "deleted")
			},
		},
		{
			name: "Devin direct DB reader", agent: parser.AgentDevin,
			setup: func(t *testing.T) (string, string, string) {
				t.Helper()

				root := t.TempDir()
				path, _ := syncfixture.WriteDevinFixture(
					t, root, "deleted", "reply", 1710000000, 1710000005,
				)
				conn, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), `DELETE FROM sessions WHERE id = 'deleted'`)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
				return root, path + "-wal", path + "#deleted"
			},
		},
		{
			name: "Kiro SQLite helper", agent: parser.AgentKiro,
			setup: func(t *testing.T) (string, string, string) {
				t.Helper()

				root := t.TempDir()
				path := filepath.Join(root, "data.sqlite3")
				store, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				_, err = store.ExecContext(t.Context(), `CREATE TABLE conversations_v2 (
					key TEXT NOT NULL, conversation_id TEXT NOT NULL, value TEXT NOT NULL,
					created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
					PRIMARY KEY (key, conversation_id))`)
				require.NoError(t, err)
				payload, err := os.ReadFile(filepath.Join(
					"..", "parser", "testdata", "kiro_sqlite", "standard_payload.json",
				))
				require.NoError(t, err)
				_, err = store.ExecContext(t.Context(), `INSERT INTO conversations_v2
					(key, conversation_id, value, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
					"/workspace/agentsview", "deleted", string(payload),
					1710000000000, 1710000005000)
				require.NoError(t, err)
				_, err = store.ExecContext(t.Context(), `DELETE FROM conversations_v2 WHERE conversation_id = 'deleted'`)
				require.NoError(t, err)
				require.NoError(t, store.Close())
				writeWALWithFrames(t, path)
				return root, path + "-wal", kiro.KiroSQLiteVirtualPath(path, "deleted")
			},
		},
		{
			name: "Windsurf direct state DB reader", agent: parser.AgentWindsurf,
			setup: func(t *testing.T) (string, string, string) {
				t.Helper()

				root := filepath.Join(t.TempDir(), "Windsurf", "User")
				path := filepath.Join(root, "workspaceStorage", "fixture", "state.vscdb")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				writeSyncWindsurfStateDB(t, path, windsurfSyncPayload("deleted", "reply"))
				updateSyncWindsurfStateDB(t, path, `{}`)
				manifestPath := filepath.Join(filepath.Dir(path), "workspace.json")
				require.NoError(t, os.WriteFile(manifestPath, []byte(`{"folder":"fixture"}`), 0o600))
				return root, manifestPath, path + "#deleted"
			},
		},
		{
			name: "Trae multi-session container", agent: parser.AgentTrae,
			setup: func(t *testing.T) (string, string, string) {
				t.Helper()

				root := t.TempDir()
				path := filepath.Join(root, "globalStorage", "state.vscdb")
				syncfixture.WriteTraeDB(t, path, "reply")
				store, err := sql.Open("sqlite3", path)
				require.NoError(t, err)
				_, err = store.ExecContext(t.Context(), `UPDATE ItemTable SET value = ? WHERE key = ?`, `{"list":[]}`, "memento/icube-ai-agent-storage")
				require.NoError(t, err)
				require.NoError(t, store.Close())
				return root, path, path + "#rewrite"
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, changedPath, deletedPath := tc.setup(t)
			database := dbtest.OpenTestDB(t)
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: string(tc.agent) + ":deleted", Agent: string(tc.agent),
				Project: "fixture", Machine: "local", FilePath: sessionwrite.StrPtr(deletedPath),
			}))
			engine := withTestSources(bareEngine(&Engine{
				writer: &sessionwrite.Writer{
					DB:        database,
					Machine:   "local",
					SkipCache: make(map[string]int64),
				},
				files: sourcefile.Processor{
					ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
						tc.agent: parser.ProviderMigrationProviderAuthoritative,
					},
				},
			}), &sessionwrite.SourceSet{
				AgentDirs:         map[parser.AgentType][]string{tc.agent: {root}},
				ProviderFactories: sessionwrite.ProviderFactoryMap(providers.Factories()),
			})

			files := requireClassifyProviderChangedPath(t, engine, changedPath)
			var tombstone parser.DiscoveredFile
			for _, file := range files {
				if file.Path == deletedPath {
					tombstone = file
				}
			}
			require.Equal(t, deletedPath, tombstone.Path)
			assert.Equal(t, tc.agent, tombstone.Agent)

			result := engine.files.Process(t.Context(), tombstone)
			require.NoError(t, result.Err)
			assert.True(t, result.ForceReplace)
			assert.Empty(t, result.Results)
		})
	}
}
