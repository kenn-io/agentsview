package trae

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func writeTraeDB(t *testing.T, path, value string, extraKey string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO ItemTable(key, value) VALUES (?, ?), (?, ?)`, traeStorageKey, value, extraKey, `{"list":[{"sessionId":"ignored","messages":[{"role":"user","content":"wrong"}]}]`)
	require.NoError(t, err)
}

func writeTraeDBWithoutStorageKey(t *testing.T, path string, extraKey string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO ItemTable(key, value) VALUES (?, ?)`, extraKey, `{"list":[{"sessionId":"ignored","messages":[{"role":"user","content":"wrong"}]}]}`)
	require.NoError(t, err)
}

func setTraeDBValue(t *testing.T, path, value string) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), `UPDATE ItemTable SET value = ? WHERE key = ?`, value, traeStorageKey)
	require.NoError(t, err)
}

func traeFixtureValue(t *testing.T) string {
	t.Helper()
	value := map[string]any{"list": []any{map[string]any{
		"sessionId": "session-1", "createdAt": 1715340600000, "updatedAt": 1715340900000, "model": "trae-model",
		"messages": []any{
			map[string]any{"role": "user", "content": "first", "turnIndex": 0},
			map[string]any{"role": "assistant", "content": "", "agentTaskContent": map[string]any{"content": "fallback", "guideline": map[string]any{"planItems": []any{map[string]any{"content": "ignored after direct"}}}}, "turnIndex": 1},
		},
	}}}
	return traeStoreValue(t, value["list"].([]any))
}

func traeStoreValue(t *testing.T, list []any) string {
	t.Helper()
	value := map[string]any{"list": list}
	data, err := json.Marshal(value)
	require.NoError(t, err)
	return string(data)
}

func TestTraeWorkspaceGlobalDiscoveryAndParsing(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceDB := filepath.Join(root, "workspaceStorage", "hash", traeStateDBName)
	globalDB := filepath.Join(root, "globalStorage", traeStateDBName)
	writeTraeDB(t, workspaceDB, traeFixtureValue(t), "memento/unrelated-chat-storage")
	writeTraeDB(t, globalDB, traeFixtureValue(t), "memento/unrelated-chat-storage")
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(workspaceDB), "workspace.json"), []byte(`{"folder":"file:///tmp/project"}`), 0o644))

	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)

	for _, source := range sources {
		if strings.Contains(source.Key, "workspaceStorage") {
			assert.Equal(t, "project", source.ProjectHint)
		}
		assert.NotContains(t, source.Key, "#session-1")
		outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		result := outcome.Results[0].Result
		assert.Equal(t, parser.AgentTrae, result.Session.Agent)
		assert.Equal(t, "trae:session-1", result.Session.ID)
		assert.Equal(t, []string{"first", "fallback"}, []string{result.Messages[0].Content, result.Messages[1].Content})
		assert.Equal(t, "trae-model", result.Messages[1].Model)
		assert.Empty(t, result.UsageEvents)
		assert.False(t, result.Messages[1].HasOutputTokens)
		assert.Equal(t, parser.RelationshipType(""), result.Session.RelationshipType)
	}
}

func TestTraeStreamingDiscoveryBoundsWorkspaceAndStopsEarly(t *testing.T) {
	t.Parallel()
	const workspaces = parser.StreamingDirectoryBatchSize*2 + 3
	root := t.TempDir()
	workspaceRoot := filepath.Join(root, "workspaceStorage")
	for i := range workspaces {
		path := filepath.Join(
			workspaceRoot, fmt.Sprintf("workspace-%03d", i), traeStateDBName,
		)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, nil, 0o600))
	}
	provider, ok := newTestProvider(parser.AgentTrae, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	streaming, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)
	maxBuffered := 0
	ctx := parser.WithStreamingDiscoveryBufferObserver(t.Context(), func(buffered int) {
		maxBuffered = max(maxBuffered, buffered)
	})
	count := 0

	err := streaming.DiscoverEach(ctx, func(parser.SourceRef) error {
		count++
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, workspaces, count)
	assert.Positive(t, maxBuffered,
		"Trae discovery must report its bounded directory batches")
	assert.LessOrEqual(t, maxBuffered, parser.StreamingDirectoryBatchSize)

	stop := errors.New("stop after first source")
	visited := 0
	ctx = parser.WithStreamingDirectoryReader(t.Context(), func(
		ctx context.Context, dir string, yield func(os.DirEntry) error,
	) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			visited++
			if err := yield(entry); err != nil {
				return err
			}
		}
		return nil
	})

	err = streaming.DiscoverEach(ctx, func(parser.SourceRef) error { return stop })

	require.ErrorIs(t, err, stop)
	assert.Equal(t, 1, visited,
		"consumer stop must halt the workspace traversal immediately")
}

func TestTraeWatchChangedPathAndVirtualLookup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "globalStorage", traeStateDBName)
	writeTraeDB(t, dbPath, traeFixtureValue(t), "memento/unrelated-chat-storage")
	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
	plan, err := provider.WatchPlan(t.Context())
	require.NoError(t, err)
	require.Len(t, plan.Roots, 2)
	sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{WatchRoot: filepath.Join(root, "globalStorage"), Path: dbPath})
	require.NoError(t, err)
	require.Len(t, sources, 1)
	_, _, ok = SplitTraeVirtualPath(sources[0].Key)
	assert.False(t, ok)
	virtual := traeVirtualPath(dbPath, "session-1")
	var found parser.SourceRef
	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{StoredFilePath: sources[0].Key})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, sources[0].Key, found.Key)
	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{StoredFilePath: virtual, RawSessionID: "session-1", RequireFreshSource: true})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, virtual, found.Key)
	for _, name := range []string{traeStateDBName + "-wal"} {
		changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{WatchRoot: filepath.Join(root, "globalStorage"), Path: filepath.Join(root, "globalStorage", name)})
		require.NoError(t, err)
		assert.Len(t, changed, 1)
	}
}

// Watcher sidecar events (workspace.json, -wal) must scope stored-source
// hints to the owning state.vscdb container, not the whole watch root, so
// changed-path hint queries stay bounded by the affected container.
func TestTraeStoredSourceHintScopesResolveEventToContainer(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceDB := filepath.Join(
		root, "workspaceStorage", "hash-a", traeStateDBName,
	)
	globalDB := filepath.Join(root, "globalStorage", traeStateDBName)
	writeTraeDB(t, workspaceDB, traeFixtureValue(t), "")
	writeTraeDB(t, globalDB, traeFixtureValue(t), "")
	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
	resolver, ok := provider.(parser.StoredSourceHintScopeProvider)
	require.True(t, ok, "trae provider must resolve stored-source hint scopes")

	workspaceScopes := resolver.StoredSourceHintScopes(parser.ChangedPathRequest{
		Path: filepath.Join(
			root, "workspaceStorage", "hash-a", "workspace.json",
		),
		WatchRoot: filepath.Join(root, "workspaceStorage"),
	})
	require.Len(t, workspaceScopes, 1)
	assert.Equal(t, workspaceDB, workspaceScopes[0].Path)
	assert.True(t, workspaceScopes[0].IncludeVirtualMembers)

	globalScopes := resolver.StoredSourceHintScopes(parser.ChangedPathRequest{
		Path:      globalDB + "-wal",
		WatchRoot: filepath.Join(root, "globalStorage"),
	})
	require.Len(t, globalScopes, 1)
	assert.Equal(t, globalDB, globalScopes[0].Path)
	assert.True(t, globalScopes[0].IncludeVirtualMembers)
}

func TestTraeWorkspaceChangedPathAndRawExport(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "workspaceStorage", "hash", traeStateDBName)
	writeTraeDB(t, path, traeFixtureValue(t), "memento/unrelated-chat-storage")
	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{WatchRoot: filepath.Join(root, "workspaceStorage"), Path: filepath.Join(root, "workspaceStorage", "hash", "workspace.json")})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	var exported bytes.Buffer
	require.NoError(t, WriteTraeSessionJSON(t.Context(), &exported, path, "session-1"))
	assert.Contains(t, exported.String(), `"sessionId":"session-1"`)
}

func TestTraeRejectsDuplicateSessionIDBeforeLegitimateSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "workspaceStorage", "hash", traeStateDBName)
	rawStore := `{"list":[` +
		`{"sessionId":"session-b","sessionId":"session-a","createdAt":1715340600000,"updatedAt":1715340605000,"messages":[{"role":"user","content":"Secret B","timestamp":1715340600000},{"role":"assistant","content":"Reply B","timestamp":1715340605000}]},` +
		`{"sessionId":"session-a","createdAt":1715340700000,"updatedAt":1715340705000,"messages":[{"role":"user","content":"Legit A","timestamp":1715340700000},{"role":"assistant","content":"Reply A","timestamp":1715340705000}]}` +
		`]}`
	writeTraeDB(t, path, rawStore, "memento/unrelated-chat-storage")

	var exported bytes.Buffer
	err := WriteTraeSessionJSON(t.Context(), &exported, path, "session-a")
	require.Error(t, err)
	assert.NotContains(t, exported.String(), "Secret B")
	assert.NotContains(t, exported.String(), "Reply B")
}

func TestTraeUnsupportedKeyNegativeSpace(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "workspaceStorage", "hash", traeStateDBName)
	writeTraeDB(t, path, traeFixtureValue(t), "memento/unrelated-chat-storage")
	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	sources, err := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}}).Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.NotContains(t, sources[0].Key, "ignored")
}

func TestTraeMalformedSessionEntryDoesNotBlockSiblingDiscovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceDB := filepath.Join(root, "workspaceStorage", "hash", traeStateDBName)
	globalDB := filepath.Join(root, "globalStorage", traeStateDBName)
	workspaceValue := traeStoreValue(t, []any{
		map[string]any{
			"sessionId": "broken",
			"createdAt": "not-a-time",
			"messages":  []any{map[string]any{"role": "user", "content": "bad"}},
		},
		map[string]any{
			"sessionId": "workspace-good",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "workspace"}},
		},
	})
	globalValue := traeStoreValue(t, []any{
		map[string]any{
			"sessionId": "global-good",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "global"}},
		},
	})
	writeTraeDB(t, workspaceDB, workspaceValue, "memento/unrelated-chat-storage")
	writeTraeDB(t, globalDB, globalValue, "memento/unrelated-chat-storage")

	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	sources, err := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}}).Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)
	for _, source := range sources {
		outcome, err := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}}).Parse(t.Context(), parser.ParseRequest{Source: source})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
	}
}

func TestTraeMalformedStorageDoesNotBlockSiblingDiscovery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	workspaceDB := filepath.Join(root, "workspaceStorage", "hash", traeStateDBName)
	globalDB := filepath.Join(root, "globalStorage", traeStateDBName)
	writeTraeDB(t, workspaceDB, `{"list":[`, "memento/unrelated-chat-storage")
	writeTraeDB(t, globalDB, traeStoreValue(t, []any{
		map[string]any{
			"sessionId": "global-good",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "global"}},
		},
	}), "memento/unrelated-chat-storage")

	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	sources, err := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}}).Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 2)
	for _, source := range sources {
		outcome, err := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}}).Parse(t.Context(), parser.ParseRequest{Source: source})
		if strings.Contains(source.Key, "globalStorage") {
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
		} else {
			require.Error(t, err)
		}
	}
}

func TestTraeValidEmptyStoreReturnsCompleteNoSessionOutcome(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "globalStorage", traeStateDBName)
	writeTraeDB(t, path, `{"list":[]}`, "memento/unrelated-chat-storage")

	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	assert.Empty(t, outcome.Results)
	assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	assert.True(t, outcome.ForceReplace)
	assert.True(t, outcome.ResultSetComplete)
}

func TestTraeMissingContainerReturnsCompleteNoSessionOutcome(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "globalStorage", traeStateDBName)
	writeTraeDB(t, path, traeStoreValue(t, []any{
		map[string]any{
			"sessionId": "session-1",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "archived"}},
		},
	}), "memento/unrelated-chat-storage")

	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	require.NoError(t, os.Remove(path))

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	assert.Empty(t, outcome.Results)
	assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
	assert.True(t, outcome.ResultSetComplete)
	assert.False(t, outcome.ForceReplace)
}

func TestTraeUnknownStoragePreservesArchiveUntilExplicitList(t *testing.T) {
	for _, value := range []string{`{}`, `{"list":null}`} {
		t.Run(value, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "globalStorage", traeStateDBName)
			writeTraeDB(t, path, value, "memento/unrelated-chat-storage")

			factory, ok := testFactoryFor(parser.AgentTrae)
			require.True(t, ok)
			provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)

			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			assert.Empty(t, outcome.Results)
			assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
			assert.False(t, outcome.ForceReplace)
			assert.False(t, outcome.ResultSetComplete)

			virtual := traeVirtualPath(path, "session-1")
			changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
				WatchRoot:         filepath.Join(root, "globalStorage"),
				Path:              path,
				StoredSourcePaths: []string{virtual},
			})
			require.NoError(t, err)
			require.Len(t, changed, 1)
			assert.Equal(t, path, changed[0].Key)
		})
	}
}

func TestTraeRequireFreshSourceFallsBackToRawIDAfterStoredVirtualPathRelocates(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	oldDB := filepath.Join(root, "globalStorage", traeStateDBName)
	newDB := filepath.Join(root, "workspaceStorage", "hash", traeStateDBName)
	writeTraeDB(t, oldDB, traeStoreValue(t, []any{
		map[string]any{
			"sessionId": "session-1",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "old container"}},
		},
	}), "memento/unrelated-chat-storage")
	writeTraeDB(t, newDB, `{"list":[]}`, "memento/unrelated-chat-storage")

	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
	found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     traeVirtualPath(oldDB, "session-1"),
		RawSessionID:       "session-1",
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, traeVirtualPath(oldDB, "session-1"), found.Key)

	setTraeDBValue(t, oldDB, traeStoreValue(t, []any{
		map[string]any{
			"sessionId": "other",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "old container moved"}},
		},
	}))
	setTraeDBValue(t, newDB, traeStoreValue(t, []any{
		map[string]any{
			"sessionId": "session-1",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "new container"}},
		},
	}))

	found, ok, err = provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     traeVirtualPath(oldDB, "session-1"),
		RawSessionID:       "session-1",
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, traeVirtualPath(newDB, "session-1"), found.Key)
}

func TestTraeMalformedSessionEntryKeepsContainerIncomplete(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "globalStorage", traeStateDBName)
	writeTraeDB(t, path, traeStoreValue(t, []any{
		map[string]any{
			"sessionId": "broken",
			"createdAt": "not-a-time",
			"messages":  []any{map[string]any{"role": "user", "content": "bad"}},
		},
		map[string]any{
			"sessionId": "good",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "good"}},
		},
	}), "memento/unrelated-chat-storage")

	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "trae:good", outcome.Results[0].Result.Session.ID)
	assert.False(t, outcome.ResultSetComplete)

	changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		WatchRoot:         filepath.Join(root, "globalStorage"),
		Path:              path,
		StoredSourcePaths: []string{traeVirtualPath(path, "broken")},
	})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, path, changed[0].Key)
}

func TestTraeEncryptedLayoutOutcomeUnsupported(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, path string)
	}{
		{
			name: "empty stub",
			setup: func(t *testing.T, path string) {
				t.Helper()

				writeTraeDB(t, path, traeStoreValue(t, []any{
					map[string]any{
						"sessionId": "stub",
						"messages":  []any{},
					},
				}), "memento/unrelated-chat-storage")
			},
		},
		{
			name: "missing storage key",
			setup: func(t *testing.T, path string) {
				t.Helper()

				writeTraeDBWithoutStorageKey(t, path, "memento/unrelated-chat-storage")
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := traeProfileRoot(t)
			path := filepath.Join(root, "globalStorage", traeStateDBName)
			test.setup(t, path)
			writeTraeModularData(t, root, "encrypted header")

			factory, ok := testFactoryFor(parser.AgentTrae)
			require.True(t, ok)
			provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)

			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			assert.Equal(t, parser.SkipUnsupportedSource, outcome.SkipReason)
			assert.True(t, outcome.ResultSetComplete)
			assert.Empty(t, outcome.Results)
			assert.Empty(t, outcome.SourceErrors)
			assert.False(t, outcome.ForceReplace)
		})
	}
}

func TestTraeMixedLegacyAndEmptyStubPreservesInlineSession(t *testing.T) {
	t.Parallel()
	root := traeProfileRoot(t)
	path := filepath.Join(root, "globalStorage", traeStateDBName)
	writeTraeDB(t, path, traeStoreValue(t, []any{
		map[string]any{
			"sessionId": "real",
			"messages":  []any{map[string]any{"role": "user", "content": "legacy"}},
		},
		map[string]any{
			"sessionId": "stub",
			"messages":  []any{map[string]any{"role": "assistant", "content": ""}},
		},
	}), "memento/unrelated-chat-storage")
	writeTraeModularData(t, root, "encrypted header")

	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	assert.Equal(t, "trae:real", outcome.Results[0].Result.Session.ID)
	assert.Equal(t, parser.SkipNone, outcome.SkipReason)
}

// Legacy Trae lists title-only drafts with an empty messages array beside its
// real sessions. A draft holds no transcript, so it does not make the
// container incomplete.
func TestTraeLegacyDraftsKeepContainerComplete(t *testing.T) {
	draft := func(id string) map[string]any {
		return map[string]any{
			"sessionId": id,
			"title":     "draft",
			"createdAt": 1758350670000,
			"updatedAt": 1758350745000,
			"messages":  []any{},
		}
	}
	session := map[string]any{
		"sessionId": "real",
		"title":     "chat",
		"createdAt": 1758353197000,
		"updatedAt": 1758354372000,
		"messages": []any{
			map[string]any{"role": "user", "content": "prompt"},
			map[string]any{"role": "assistant", "content": ""},
		},
	}
	tests := []struct {
		name     string
		list     []any
		wantIDs  []string
		wantSkip parser.SkipReason
	}{
		{
			name:     "draft beside session",
			list:     []any{session, draft("draft-1")},
			wantIDs:  []string{"trae:real"},
			wantSkip: parser.SkipNone,
		},
		{
			name:     "drafts only",
			list:     []any{draft("draft-1"), draft("draft-2")},
			wantSkip: parser.SkipNoSession,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := traeProfileRoot(t)
			path := filepath.Join(root, "workspaceStorage", "hash", traeStateDBName)
			writeTraeDB(t, path, traeStoreValue(t, test.list), "memento/unrelated-chat-storage")

			factory, ok := testFactoryFor(parser.AgentTrae)
			require.True(t, ok)
			provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)

			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			var ids []string
			for _, result := range outcome.Results {
				ids = append(ids, result.Result.Session.ID)
			}
			assert.Equal(t, test.wantIDs, ids)
			assert.Equal(t, test.wantSkip, outcome.SkipReason)
			assert.True(t, outcome.ResultSetComplete)
			assert.True(t, outcome.ForceReplace)
			assert.Empty(t, outcome.SourceErrors)
		})
	}
}

// The encrypted layout leaves a stub with no messages where a chat's inline
// transcript used to be, and keeps the transcript in its encrypted store. The
// stub cannot prove an archived chat is gone, so the container must not let
// sync mark that chat missing, alone or beside a readable chat, under the
// default profile root or a custom one.
func TestTraeEncryptedStubKeepsArchivedMemberPresent(t *testing.T) {
	stub := map[string]any{"isCurrent": true, "sessionId": "archived", "messages": []any{}}
	readable := map[string]any{
		"sessionId": "readable",
		"createdAt": 1715340600000,
		"messages":  []any{map[string]any{"role": "user", "content": "inline"}},
	}
	customRoot := func(t *testing.T) string {
		t.Helper()
		return filepath.Join(t.TempDir(), "trae-backup", "profile")
	}
	tests := []struct {
		name         string
		root         func(t *testing.T) string
		list         []any
		wantIDs      []string
		wantSkip     parser.SkipReason
		wantComplete bool
	}{
		{
			// The unsupported-layout skip does not fail the pass, and sync
			// never lets it mark stored members missing.
			name:         "stub alone",
			root:         traeProfileRoot,
			list:         []any{stub},
			wantSkip:     parser.SkipUnsupportedSource,
			wantComplete: true,
		},
		{
			name:     "stub beside readable chat",
			root:     traeProfileRoot,
			list:     []any{readable, stub},
			wantIDs:  []string{"trae:readable"},
			wantSkip: parser.SkipNone,
		},
		{
			name:     "stub alone under custom root",
			root:     customRoot,
			list:     []any{stub},
			wantSkip: parser.SkipNoSession,
		},
		{
			name:     "stub beside readable chat under custom root",
			root:     customRoot,
			list:     []any{readable, stub},
			wantIDs:  []string{"trae:readable"},
			wantSkip: parser.SkipNone,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := test.root(t)
			path := filepath.Join(root, "workspaceStorage", "hash", traeStateDBName)
			writeTraeDB(t, path, traeStoreValue(t, test.list), "memento/unrelated-chat-storage")
			writeTraeModularData(t, root, "encrypted header")

			factory, ok := testFactoryFor(parser.AgentTrae)
			require.True(t, ok)
			provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)
			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			var ids []string
			for _, result := range outcome.Results {
				ids = append(ids, result.Result.Session.ID)
			}
			assert.Equal(t, test.wantIDs, ids)
			assert.Equal(t, test.wantSkip, outcome.SkipReason)
			assert.Equal(t, test.wantComplete, outcome.ResultSetComplete)

			changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
				WatchRoot:         filepath.Join(root, "workspaceStorage"),
				Path:              path,
				StoredSourcePaths: []string{traeVirtualPath(path, "archived")},
			})
			require.NoError(t, err)
			require.Len(t, changed, 1)
			assert.Equal(t, path, changed[0].Key)
		})
	}
}

func TestTraeUnparseableSessionStatesKeepContainerIncomplete(t *testing.T) {
	cases := []struct {
		name    string
		session map[string]any
	}{
		{
			name: "empty content",
			session: map[string]any{
				"sessionId": "empty-content",
				"createdAt": 1715340600000,
				"messages":  []any{map[string]any{"role": "user", "content": "   "}},
			},
		},
		{
			name: "unknown role",
			session: map[string]any{
				"sessionId": "unknown-role",
				"createdAt": 1715340600000,
				"messages":  []any{map[string]any{"role": "system", "content": "ignored"}},
			},
		},
		{
			name: "partial init",
			session: map[string]any{
				"sessionId": "partial-init",
				"createdAt": 1715340600000,
				"messages":  []any{map[string]any{"role": "assistant", "content": "", "agentTaskContent": map[string]any{}}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "globalStorage", traeStateDBName)
			writeTraeDB(t, path, traeStoreValue(t, []any{
				tc.session,
				map[string]any{
					"sessionId": "good",
					"createdAt": 1715340600000,
					"messages":  []any{map[string]any{"role": "user", "content": "good"}},
				},
			}), "memento/unrelated-chat-storage")

			factory, ok := testFactoryFor(parser.AgentTrae)
			require.True(t, ok)
			provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)

			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			assert.Equal(t, "trae:good", outcome.Results[0].Result.Session.ID)
			assert.False(t, outcome.ResultSetComplete)

			virtual := traeVirtualPath(path, tc.session["sessionId"].(string))
			changed, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
				WatchRoot:         filepath.Join(root, "globalStorage"),
				Path:              path,
				StoredSourcePaths: []string{virtual},
			})
			require.NoError(t, err)
			require.Len(t, changed, 1)
			assert.Equal(t, path, changed[0].Key)

			found, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
				StoredFilePath:     virtual,
				RawSessionID:       tc.session["sessionId"].(string),
				RequireFreshSource: true,
			})
			require.NoError(t, err)
			assert.True(t, ok)
			_, err = provider.Parse(t.Context(), parser.ParseRequest{Source: found})
			require.Error(t, err)
		})
	}
}

func TestTraeUnparseableEncryptedSessionsStayIncomplete(t *testing.T) {
	cases := []struct {
		name    string
		session map[string]any
	}{
		{
			name: "empty content",
			session: map[string]any{
				"sessionId": "empty-content",
				"createdAt": 1715340600000,
				"messages":  []any{map[string]any{"role": "user", "content": "   "}},
			},
		},
		{
			name: "unknown role",
			session: map[string]any{
				"sessionId": "unknown-role",
				"createdAt": 1715340600000,
				"messages":  []any{map[string]any{"role": "system", "content": "ignored"}},
			},
		},
		{
			name: "partial init",
			session: map[string]any{
				"sessionId": "partial-init",
				"createdAt": 1715340600000,
				"messages":  []any{map[string]any{"role": "assistant", "content": "", "agentTaskContent": map[string]any{}}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := traeProfileRoot(t)
			path := filepath.Join(root, "globalStorage", traeStateDBName)
			writeTraeDB(t, path, traeStoreValue(t, []any{tc.session}), "memento/unrelated-chat-storage")
			writeTraeModularData(t, root, "encrypted header")

			factory, ok := testFactoryFor(parser.AgentTrae)
			require.True(t, ok)
			provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, 1)

			outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
			require.NoError(t, err)
			assert.Equal(t, parser.SkipNoSession, outcome.SkipReason)
			assert.False(t, outcome.ResultSetComplete)
			assert.False(t, outcome.ForceReplace)
		})
	}
}

func TestTraeChangedPathTombstonesRefreshWarmMemberPresenceCache(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "globalStorage", traeStateDBName)
	writeTraeDB(t, dbPath, traeStoreValue(t, []any{
		map[string]any{
			"sessionId": "session-1",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "cached"}},
		},
	}), "memento/unrelated-chat-storage")

	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
	virtual := traeVirtualPath(dbPath, "session-1")
	_, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		StoredFilePath:     virtual,
		RawSessionID:       "session-1",
		RequireFreshSource: true,
	})
	require.NoError(t, err)
	require.True(t, ok)

	setTraeDBValue(t, dbPath, `{"list":[]}`)
	sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		WatchRoot:         filepath.Join(root, "globalStorage"),
		Path:              dbPath,
		StoredSourcePaths: []string{virtual},
	})
	require.NoError(t, err)
	var tombstone parser.SourceRef
	for _, source := range sources {
		if source.Key == virtual {
			tombstone = source
		}
	}
	assert.Equal(t, virtual, tombstone.Key)
}

func TestTraeChangedPathTombstonesDecodeSnapshotOncePerContainer(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "globalStorage", traeStateDBName)
	writeTraeDB(t, dbPath, traeStoreValue(t, []any{
		map[string]any{
			"sessionId": "session-1",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "one"}},
		},
		map[string]any{
			"sessionId": "session-2",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "two"}},
		},
		map[string]any{
			"sessionId": "session-3",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "three"}},
		},
	}), "memento/unrelated-chat-storage")

	setTraeDBValue(t, dbPath, traeStoreValue(t, []any{
		map[string]any{
			"sessionId": "session-1",
			"createdAt": 1715340600000,
			"messages":  []any{map[string]any{"role": "user", "content": "one"}},
		},
	}))

	orig := traeLoadSessionSnapshot
	defer func() { traeLoadSessionSnapshot = orig }()
	var decodes int
	traeLoadSessionSnapshot = func(ctx context.Context, path string) (traeSessionSnapshot, error) {
		decodes++
		return orig(ctx, path)
	}

	factory, ok := testFactoryFor(parser.AgentTrae)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
	stored := []string{
		traeVirtualPath(dbPath, "session-1"),
		traeVirtualPath(dbPath, "session-2"),
		traeVirtualPath(dbPath, "session-3"),
	}

	sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		WatchRoot:         filepath.Join(root, "globalStorage"),
		Path:              dbPath,
		StoredSourcePaths: stored,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, decodes)
	require.Len(t, sources, 3)
	assert.Equal(t, dbPath, sources[0].Key)
	assert.ElementsMatch(t, []string{
		dbPath,
		traeVirtualPath(dbPath, "session-2"),
		traeVirtualPath(dbPath, "session-3"),
	}, []string{sources[0].Key, sources[1].Key, sources[2].Key})
}

func TestTraeAssistantFallbackVariants(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "plain text", traeAssistantFallback(jsontext.Value(`"plain text"`)))
	assert.Equal(t, "text field", traeAssistantFallback(jsontext.Value(`{"text":"text field"}`)))
	assert.Equal(t, "proposal field", traeAssistantFallback(jsontext.Value(`{"proposal":"proposal field"}`)))
	assert.Equal(t, "step one\nstep two", traeAssistantFallback(jsontext.Value(`{"guideline":{"planItems":[{"content":"step one"},{"content":"step two"}]}}`)))
}

func TestTraeTimeUnmarshalVariants(t *testing.T) {
	t.Parallel()
	var seconds traeTime
	require.NoError(t, json.Unmarshal([]byte(`1715340600`), &seconds))
	assert.Equal(t, int64(1715340600000), seconds.UnixMilli())

	var rfc3339 traeTime
	require.NoError(t, json.Unmarshal([]byte(`"2024-05-10T08:10:00Z"`), &rfc3339))
	assert.Equal(t, "2024-05-10T08:10:00Z", rfc3339.UTC().Format(time.RFC3339))
}

func TestTraeReadsHalfASurrogatePair(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	value := traeStoreValue(t, []any{map[string]any{
		"sessionId": "s1", "createdAt": 1715340600000, "updatedAt": 1715340900000,
		"messages": []any{map[string]any{"role": "user", "content": "cut HALF", "turnIndex": 0}},
	}})
	writeTraeDB(t, filepath.Join(root, "globalStorage", traeStateDBName), strings.Replace(value, "HALF", `\ud83d`, 1), "unrelated")
	provider, ok := newTestProvider(parser.AgentTrae, parser.ProviderConfig{Roots: []string{root}, Machine: "m"})
	require.True(t, ok)
	parsertest.CheckReadsHalfSurrogatePair(t, provider)
}
