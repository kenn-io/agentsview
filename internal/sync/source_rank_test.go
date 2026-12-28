package sync

import (
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

type sourceRankCountingFactory struct {
	parser.ProviderFactory
	lookups *int
}

func (f sourceRankCountingFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return &syncfixture.SourceRankCountingProvider{Provider: f.ProviderFactory.NewProvider(cfg), Lookups: f.lookups}
}

func TestOpenClawUnchangedSourcesSkipStoredRankLookup(t *testing.T) {
	t.Parallel()
	for _, count := range []int{1, 64} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for i := range count {
				path := syncfixture.WriteSourceRankOpenClawSession(t, root, fmt.Sprintf("session-%d", i), "saved question")
				require.NoError(t, os.Rename(path, path+".deleted.2026-09-22T10-00-00.000Z"))
			}
			database := openTestDB(t)
			factory, ok := providers.FactoryByType(parser.AgentOpenClaw)
			require.True(t, ok)
			lookups := 0
			cfg := EngineConfig{
				AgentDirs:         map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
				Machine:           "local",
				ProviderFactories: []parser.ProviderFactory{sourceRankCountingFactory{factory, &lookups}},
			}
			engine := NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, count, engine.SyncAll(t.Context(), nil).Synced)

			// Exercise both the warm engine and the persisted freshness gates.
			fresh := NewEngine(t.Context(), database, cfg)
			t.Cleanup(fresh.Close)
			provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
			sources, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, sources, count)
			for _, current := range []*Engine{engine, fresh} {
				lookups = 0
				for _, source := range sources {
					result, used := current.files.ProcessProviderFile(t.Context(), parser.DiscoveredFile{
						Agent: parser.AgentOpenClaw, Path: source.DisplayPath,
						ProviderSource: &source, ProviderProcess: true,
					})
					require.True(t, used)
					require.NoError(t, result.Err)
					assert.True(t, result.Skip)
				}
				assert.Zero(t, lookups, "unchanged sources must not resolve the stored source again")
			}
		})
	}
}

func TestReconciliationMissingMemberSkipsStoredRankLookup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stored := syncfixture.WriteSourceRankOpenClawSession(t, root, "missing", "saved question")
	provider, ok := providers.New(parser.AgentOpenClaw, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	require.NoError(t, os.Remove(stored))
	lookups := 0
	counting := &syncfixture.SourceRankCountingProvider{Provider: provider, Lookups: &lookups}
	engine := bareEngine(&Engine{})
	relocated, err := engine.reconciliationMemberRelocated(t.Context(), counting, "openclaw:main:missing", stored)
	require.NoError(t, err)
	assert.False(t, relocated)
	assert.Zero(t, lookups, "a missing candidate needs no stored-source rank")
}
