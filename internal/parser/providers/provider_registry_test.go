package providers

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/alma"
	"go.kenn.io/agentsview/internal/parser/cursor"
	"go.kenn.io/agentsview/internal/parser/octop"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parsertest/hermesfixture"
)

func TestProviderCapabilitiesS3DiscoveryMatchConsumers(t *testing.T) {
	t.Parallel()
	assert.Equal(t, parser.CapabilityUnsupported, (parser.SourceCapabilities{}).S3Discovery,
		"new providers must opt in explicitly")

	supported := map[parser.AgentType]bool{
		parser.AgentClaude:    true,
		parser.AgentCodex:     true,
		parser.AgentCursor:    true,
		parser.AgentIcodemate: true,
	}
	for _, factory := range Factories() {
		agent := factory.Definition().Type
		got := factory.Capabilities().Source.S3Discovery
		if supported[agent] {
			assert.Equal(t, parser.CapabilitySupported, got)
			provider := factory.NewProvider(parser.ProviderConfig{
				Roots: []string{t.TempDir()},
			})
			assert.Implements(t, (*parser.S3Provider)(nil), provider)
			continue
		}
		assert.Equalf(t, parser.CapabilityUnsupported, got,
			"%s must not opt into S3 discovery", agent)
	}
}

func TestDirectAPIDoesNotAdvertiseRawCapture(t *testing.T) {
	t.Parallel()
	for _, factory := range Factories() {
		if factory.Definition().Type == parser.AgentDirectAPI {
			assert.Equal(t, parser.RawCaptureCapabilities{}, factory.Capabilities().RawCapture)
			return
		}
	}
	require.Fail(t, "Direct API provider not registered")
}

func TestProviderCapabilitiesAppOwnedStorePaths(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop, parser.AgentPi, parser.AgentClaude, parser.AgentType("unknown")} {
		for _, path := range []string{"state.db", "state.db#one", "profile#one/state.db#two", "sessions/one.jsonl", "session_one.json", ""} {
			want := (agent == parser.AgentHermes || agent == parser.AgentAugureDesktop) && (path == "state.db" || path == "state.db#one" || path == "profile#one/state.db#two")
			assert.Equalf(t, want, OwnsAppStore(agent, path), "%s: %s", agent, path)
		}
	}
}

func TestProviderCapabilitiesActivityHintsMatchConsumers(t *testing.T) {
	t.Parallel()
	assert.Equal(t, parser.CapabilityUnsupported, (parser.SourceCapabilities{}).ActivityHints,
		"new providers must opt in explicitly")

	for _, factory := range Factories() {
		agent := factory.Definition().Type
		got := factory.Capabilities().Source.ActivityHints
		// Codex forks inherit the Codex hint reader through the shared
		// provider. A fork that writes no history.jsonl (none has been
		// observed for Augure) simply yields no hints; the capability claim
		// itself must stay consistent with the shared factory.
		if parser.IsCodexFormatAgent(agent) {
			assert.Equal(t, parser.CapabilitySupported, got)
			provider := factory.NewProvider(parser.ProviderConfig{
				Roots: []string{t.TempDir()},
			})
			assert.Implements(t, (*parser.ActivityHintProvider)(nil), provider)
			continue
		}
		assert.Equalf(t, parser.CapabilityUnsupported, got,
			"%s must not schedule activity hints", agent)
	}
}

func TestProviderCapabilitiesChangedPathRelevanceMatchConsumers(t *testing.T) {
	t.Parallel()
	assert.Equal(t, parser.CapabilityUnsupported, (parser.SourceCapabilities{}).ChangedPathRelevance,
		"new providers must opt in explicitly")

	for _, factory := range Factories() {
		agent := factory.Definition().Type
		got := factory.Capabilities().Source.ChangedPathRelevance
		if agent == parser.AgentOpenCode || agent == parser.AgentKilo ||
			agent == parser.AgentMiMoCode || agent == parser.AgentIcodemate || agent == parser.AgentJunie ||
			agent == parser.AgentCodebuff || agent == parser.AgentVibe ||
			agent == parser.AgentAntigravityCLI || agent == parser.AgentAntigravity ||
			agent == parser.AgentGemini || agent == parser.AgentPi ||
			agent == parser.AgentOMO || agent == parser.AgentStepCode || agent == parser.AgentCodex {
			assert.Equal(t, parser.CapabilitySupported, got)
			provider := factory.NewProvider(parser.ProviderConfig{
				Roots: []string{t.TempDir()},
			})
			assert.Implements(t, (*parser.ChangedPathRelevanceProvider)(nil), provider)
			continue
		}
		assert.Equalf(t, parser.CapabilityUnsupported, got,
			"%s must not classify watch path relevance", agent)
	}
}

func TestProviderCapabilitiesStoredMemberFreshnessListingMatchConsumers(t *testing.T) {
	t.Parallel()
	assert.Equal(t, parser.CapabilityUnsupported, (parser.SourceCapabilities{}).StoredMemberFreshnessListing,
		"new providers must opt in explicitly")

	for _, factory := range Factories() {
		agent := factory.Definition().Type
		got := factory.Capabilities().Source.StoredMemberFreshnessListing
		root := t.TempDir()
		provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})
		// Every SourceSetProvider forwards the resolver method, so the capability is the gate.
		if agent == parser.AgentCursorIDE || agent == parser.AgentAlma {
			assert.Equal(t, parser.CapabilitySupported, got)
			dbPath := filepath.Join(root, cursor.CursorIDEDBRelPath)
			if agent == parser.AgentAlma {
				dbPath = filepath.Join(root, alma.DBName)
			}
			container, ok := parser.ResolveStoredMemberFreshnessContainer(provider, dbPath)
			assert.True(t, ok)
			assert.Equal(t, dbPath, container)
			continue
		}
		if agent == parser.AgentOctop {
			assert.Equal(t, parser.CapabilitySupported, got)
			dbPath := filepath.Join(root, octop.DBName)
			container, ok := parser.ResolveStoredMemberFreshnessContainer(provider, dbPath)
			assert.True(t, ok)
			assert.Equal(t, dbPath, container)
			continue
		}
		if agent == parser.AgentHermes || agent == parser.AgentAugureDesktop {
			assert.Equal(t, parser.CapabilitySupported, got)
			if agent == parser.AgentAugureDesktop {
				require.NoError(t, hermesfixture.OpenState(t, root).Close())
				path := filepath.Join(root, "state.db")
				container, ok := parser.ResolveStoredMemberFreshnessContainer(provider, path)
				assert.True(t, ok)
				assert.Equal(t, path, container)
			}
			continue
		}
		assert.Equalf(t, parser.CapabilityUnsupported, got,
			"%s must not declare a stored member freshness listing", agent)
		_, ok := parser.ResolveStoredMemberFreshnessContainer(
			provider, filepath.Join(root, "x.db"),
		)
		assert.Falsef(t, ok, "%s must not resolve a stored freshness container", agent)
	}
}

func TestWatchSourceProvidersDiscoverEachDirectly(t *testing.T) {
	for _, factory := range Factories() {
		t.Run(string(factory.Definition().Type), func(t *testing.T) {
			caps := factory.Capabilities().Source
			if caps.WatchSources != parser.CapabilitySupported ||
				caps.DiscoverSources != parser.CapabilitySupported {
				t.Skip("provider does not participate in watched discovery")
			}
			assert.Equal(t, parser.CapabilitySupported, caps.StreamingDiscovery)
			assert.Equal(t, parser.CapabilitySupported, caps.WatchSources)
			assert.Equal(t, parser.CapabilitySupported, caps.DiscoverSources)
			provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{t.TempDir()}})
			_, ok := provider.(parser.StreamingDiscoverer)
			assert.True(t, ok)
			if caps.SharedContainerSource == parser.CapabilitySupported {
				_, exact := provider.(parser.ReconciliationSourceResolver)
				assert.True(t, exact,
					"every shared-container streaming provider must advertise exact rehydration")
			}
			if ok {
				require.NoError(t, provider.(parser.StreamingDiscoverer).DiscoverEach(
					t.Context(), func(parser.SourceRef) error { return nil },
				))
			}
		})
	}
}

func TestProviderSupportsGitBranch(t *testing.T) {
	t.Parallel()

	for _, agent := range []parser.AgentType{
		parser.AgentClaude,
		parser.AgentCodex,
		parser.AgentVibe,
		parser.AgentGrok,
		parser.AgentCodebuff,
		parser.AgentFreebuff,
		parser.AgentFreebuffDesktop,
		parser.AgentPiebald,
	} {
		assert.True(t, parser.ProviderSupportsGitBranch(agent), "expected %s to support GitBranch", agent)
	}

	for _, agent := range []parser.AgentType{
		parser.AgentAntigravityCLI,
		parser.AgentOpenCode,
		parser.AgentPi,
		parser.AgentGemini,
		parser.AgentType("unknown-agent"),
	} {
		assert.False(t, parser.ProviderSupportsGitBranch(agent), "expected %s not to support GitBranch", agent)
	}

	supportedSet := make(map[parser.AgentType]bool)
	for _, agent := range parser.GitBranchSupportingAgents() {
		supportedSet[agent] = true
		assert.True(t, parser.ProviderSupportsGitBranch(agent), "listed agent %s should support GitBranch", agent)
	}
	assert.True(t, supportedSet[parser.AgentGrok])
	assert.True(t, supportedSet[parser.AgentCodebuff])
	assert.True(t, supportedSet[parser.AgentFreebuff])
	for _, factory := range Factories() {
		agent := factory.Definition().Type
		assert.Equal(t, parser.ProviderSupportsGitBranch(agent), supportedSet[agent], "mismatch for %s", agent)
	}
}

func TestProviderRegistryMirrorsAgentRegistry(t *testing.T) {
	t.Parallel()
	factories := Factories()
	require.Len(t, factories, len(parser.Registry))

	seen := make(map[parser.AgentType]bool, len(factories))
	for _, factory := range factories {
		def := factory.Definition()
		require.Falsef(t, seen[def.Type], "duplicate provider factory for %s", def.Type)
		seen[def.Type] = true

		registryDef, ok := parser.AgentByType(def.Type)
		require.Truef(t, ok, "provider factory for unknown agent %s", def.Type)
		assertAgentDefMetadataEqual(t, registryDef, def)

		provider := factory.NewProvider(parser.ProviderConfig{
			Roots:   []string{"/tmp/root"},
			Machine: "devbox",
		})
		require.NotNil(t, provider)
		assertAgentDefMetadataEqual(t, def, provider.Definition())
	}

	for _, def := range parser.Registry {
		assert.Truef(t, seen[def.Type], "missing provider factory for %s", def.Type)
	}
}

func TestStoredSourceHintCapabilitiesMatchConsumers(t *testing.T) {
	t.Parallel()
	wantSupported := map[parser.AgentType]bool{
		parser.AgentOpenClaw:  true,
		parser.AgentAlma:      true,
		parser.AgentCursorIDE: true,
		parser.AgentDevin:     true,
		parser.AgentForge:     true,
		parser.AgentKiro:      true,
		parser.AgentOctop:     true,
		parser.AgentPiebald:   true,
		parser.AgentShelley:   true,
		parser.AgentTrae:      true,
		parser.AgentVSCopilot: true,
		parser.AgentWarp:      true,
		parser.AgentWindsurf:  true,
		parser.AgentZCode:     true,
		parser.AgentZed:       true,
		parser.AgentCline:     true,
	}

	for _, factory := range Factories() {
		agent := factory.Definition().Type
		got := factory.Capabilities().Source.StoredSourceHints
		if wantSupported[agent] {
			assert.Equalf(t, parser.CapabilitySupported, got, "%s consumes stored path hints", agent)
			provider := factory.NewProvider(parser.ProviderConfig{})
			assert.Equalf(t, parser.CapabilitySupported,
				provider.Capabilities().Source.StoredSourceHints,
				"%s configured provider consumes stored path hints", agent)
			assert.Implementsf(t, (*parser.StoredSourceHintScopeProvider)(nil), provider,
				"%s must scope stored hints before the engine queries them", agent)
		} else {
			assert.Equalf(t, parser.CapabilityUnsupported, got, "%s must not schedule stored path hints", agent)
		}
	}
}

func TestProviderFactoryLookupRejectsMissingAgent(t *testing.T) {
	t.Parallel()
	require.NotEmpty(t, parser.Registry)
	agent := parser.Registry[0].Type

	factory, ok := FactoryByType(agent)
	require.True(t, ok)
	assert.Equal(t, agent, factory.Definition().Type)

	provider, ok := New(agent, parser.ProviderConfig{
		Roots:   []string{"/tmp/one", "/tmp/two"},
		Machine: "devbox",
	})
	require.True(t, ok)
	require.NotNil(t, provider)

	_, ok = FactoryByType("missing")
	assert.False(t, ok)
	_, ok = New("missing", parser.ProviderConfig{})
	assert.False(t, ok)
}

func TestProviderMigrationModesCoverRegistry(t *testing.T) {
	t.Parallel()
	err := sourceset.ValidateProviderMigrationModes(
		Factories(),
		parser.ProviderMigrationModes(),
	)
	require.NoError(t, err)
}

func assertAgentDefMetadataEqual(t *testing.T, want, got parser.AgentDef) {
	t.Helper()

	assert.Equal(t, want.Type, got.Type)
	assert.Equal(t, want.DisplayName, got.DisplayName)
	assert.Equal(t, want.EnvVar, got.EnvVar)
	assert.Equal(t, want.ConfigKey, got.ConfigKey)
	assert.Equal(t, want.DefaultDirs, got.DefaultDirs)
	assert.Equal(t, want.IDPrefix, got.IDPrefix)
	assert.Equal(t, want.WatchSubdirs, got.WatchSubdirs)
	assert.Equal(t, want.ShallowWatch, got.ShallowWatch)
	assert.Equal(t, want.FileBased, got.FileBased)
	assert.Equal(t, want.WatchRootsFunc == nil, got.WatchRootsFunc == nil)
	assert.Equal(t, want.ShallowWatchRootsFunc == nil, got.ShallowWatchRootsFunc == nil)
}

func TestAgentSupportsS3Discovery(t *testing.T) {
	t.Parallel()
	assert.True(t, AgentSupportsS3Discovery(parser.AgentClaude))
	assert.True(t, AgentSupportsS3Discovery(parser.AgentCodex))
	assert.True(t, AgentSupportsS3Discovery(parser.AgentCursor))
	assert.False(t, AgentSupportsS3Discovery(parser.AgentTraeX))
	assert.False(t, AgentSupportsS3Discovery(parser.AgentGrok))
	assert.False(t, AgentSupportsS3Discovery(parser.AgentType("not-an-agent")))
}

func TestS3ProviderForRequiresS3DiscoveryCapability(t *testing.T) {
	t.Parallel()
	provider, ok := S3ProviderFor(parser.AgentTraeX)
	assert.False(t, ok)
	assert.Nil(t, provider)

	provider, ok = S3ProviderFor(parser.AgentCursor)
	require.True(t, ok)
	assert.NotNil(t, provider)
}

func BenchmarkS3ProviderForCachedLookup(b *testing.B) {
	provider, ok := S3ProviderFor(parser.AgentCursor)
	require.True(b, ok)
	require.NotNil(b, provider)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cached, found := S3ProviderFor(parser.AgentCursor)
		require.True(b, found)
		require.NotNil(b, cached)
	}
}

// Storage and configuration read these facts from the registry, because they do
// not import the providers.
func TestRegistryFactsMatchProviderCapabilities(t *testing.T) {
	t.Parallel()
	modes := parser.ProviderMigrationModes()
	for _, factory := range Factories() {
		agent := factory.Definition().Type
		caps := factory.Capabilities()
		assert.Equal(t, caps.Content.GitBranch == parser.CapabilitySupported,
			parser.ProviderSupportsGitBranch(agent), "git branch of %s", agent)
		assert.Equal(t, caps.Source.DiscoverSources != parser.CapabilitySupported,
			modes[agent] == parser.ProviderMigrationImportOnly, "discovery of %s", agent)
	}
}

func TestS3ProviderForSkipsCodexForks(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentAugureCode, parser.AgentInterpreter} {
		provider, ok := S3ProviderFor(agent)
		assert.False(t, ok)
		assert.Nil(t, provider)
		assert.False(t, AgentSupportsS3Discovery(agent))
	}
}
