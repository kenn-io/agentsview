package opencode

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
)

func TestSourceSetProviderPreservesSQLiteEventRelevance(t *testing.T) {
	root := t.TempDir()
	provider, ok := newTestProvider(parser.AgentOpenCode, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	for _, tc := range []struct {
		path string
		want parser.ChangedPathRelevance
	}{
		{"opencode.db-shm", parser.ChangedPathNonData},
		{"opencode.db-wal", parser.ChangedPathNonData},
		{"opencode.db", parser.ChangedPathDataBearing},
		{"opencode.db-backup", parser.ChangedPathUnclassified},
	} {
		t.Run(tc.path, func(t *testing.T) {
			relevance, err := parser.ResolveChangedPathRelevance(t.Context(), provider, parser.ChangedPathRequest{
				Path: filepath.Join(root, tc.path), WatchRoot: root,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.want, relevance)
		})
	}
}

func TestSourceSetProviderPreservesSQLiteDiscoveryState(t *testing.T) {
	root := t.TempDir()
	dbPath, seeder, database := opencodefixture.NewDBAt(t, filepath.Join(root, "opencode.db"))
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	seeder.AddProject("project", "/workspace/project")
	seeder.AddSession("session", "project", "", "SQLite session", 1700000000000, 1700000010000)
	seeder.AddMessage("message", "session", 1700000000000, 1700000000000, `{"role":"user"}`)
	seeder.AddPart("part", "message", "session", 1700000000000, 1700000000000,
		`{"type":"text","text":"SQLite message"}`)
	provider, ok := newTestProvider(parser.AgentOpenCode, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	listed, err := provider.Fingerprint(t.Context(), sources[0])
	require.NoError(t, err)
	require.NotEmpty(t, listed.Hash)
	stateProvider, ok := provider.(parser.ReconciliationSourceStateProvider)
	require.True(t, ok, "the shared provider must preserve discovery state across the spool")
	state, ok := stateProvider.ReconciliationSourceState(t.Context(), sources[0])
	require.True(t, ok)
	resolver, ok := provider.(parser.ReconciliationSourceStateResolver)
	require.True(t, ok)
	before := OpenCodeSessionChildLookups()
	source, found, err := resolver.SourceForReconciliationWithState(t.Context(), dbPath+"#session", "", state)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, stateProvider.ApplyReconciliationSourceState(t.Context(), &source, state))
	fingerprint, err := provider.Fingerprint(t.Context(), source)
	require.NoError(t, err)
	assert.Equal(t, listed, fingerprint)
	assert.Equal(t, before, OpenCodeSessionChildLookups(), "rehydration must not reread the child tables")

	// A JSON session appearing after discovery becomes canonical. SQLite
	// metadata from the spool must not be attached to that replacement.
	storagePath := opencodefixture.WriteStorageSession(t, root, "session", "session", "project", "JSON session")
	source, found, err = resolver.SourceForReconciliationWithState(t.Context(), dbPath+"#session", "", state)
	require.NoError(t, err)
	require.True(t, found)
	require.NoError(t, stateProvider.ApplyReconciliationSourceState(t.Context(), &source, state))
	assert.Equal(t, storagePath, source.DisplayPath)
	_, carried := stateProvider.ReconciliationSourceState(t.Context(), source)
	assert.False(t, carried, "SQLite discovery state must not survive selection of a JSON source")
	parsed, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, parsed.Results, 1)
	assert.Equal(t, storagePath, parsed.Results[0].Result.Session.File.Path)
	require.Len(t, parsed.Results[0].Result.Messages, 1)
	assert.Equal(t, "Hello from storage", parsed.Results[0].Result.Messages[0].Content)
	assert.False(t, parsed.ForceReplace)
}
