package parser

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProviderCapabilitiesS3DiscoveryMatchConsumers(t *testing.T) {
	t.Parallel()
	assert.Equal(t, CapabilityUnsupported, (SourceCapabilities{}).S3Discovery,
		"new providers must opt in explicitly")

	supported := map[AgentType]bool{
		AgentClaude:    true,
		AgentCodex:     true,
		AgentCursor:    true,
		AgentIcodemate: true,
	}
	for _, factory := range ProviderFactories() {
		agent := factory.Definition().Type
		got := factory.Capabilities().Source.S3Discovery
		if supported[agent] {
			assert.Equal(t, CapabilitySupported, got)
			provider := factory.NewProvider(ProviderConfig{
				Roots: []string{t.TempDir()},
			})
			assert.Implements(t, (*S3Provider)(nil), provider)
			continue
		}
		assert.Equalf(t, CapabilityUnsupported, got,
			"%s must not opt into S3 discovery", agent)
	}
}

func TestDirectAPIDoesNotAdvertiseRawCapture(t *testing.T) {
	t.Parallel()
	for _, factory := range ProviderFactories() {
		if factory.Definition().Type == AgentDirectAPI {
			assert.Equal(t, RawCaptureCapabilities{}, factory.Capabilities().RawCapture)
			return
		}
	}
	require.Fail(t, "Direct API provider not registered")
}

func TestProviderCapabilitiesAppOwnedStorePaths(t *testing.T) {
	t.Parallel()
	for _, agent := range []AgentType{AgentHermes, AgentAugureDesktop, AgentPi, AgentClaude, AgentType("unknown")} {
		for _, path := range []string{"state.db", "state.db#one", "profile#one/state.db#two", "sessions/one.jsonl", "session_one.json", ""} {
			want := (agent == AgentHermes || agent == AgentAugureDesktop) && (path == "state.db" || path == "state.db#one" || path == "profile#one/state.db#two")
			assert.Equalf(t, want, OwnsAppStore(agent, path), "%s: %s", agent, path)
		}
	}
}

func TestProviderCapabilitiesActivityHintsMatchConsumers(t *testing.T) {
	t.Parallel()
	assert.Equal(t, CapabilityUnsupported, (SourceCapabilities{}).ActivityHints,
		"new providers must opt in explicitly")

	for _, factory := range ProviderFactories() {
		agent := factory.Definition().Type
		got := factory.Capabilities().Source.ActivityHints
		// Codex forks inherit the Codex hint reader through the shared
		// provider. A fork that writes no history.jsonl (none has been
		// observed for Augure) simply yields no hints; the capability claim
		// itself must stay consistent with the shared factory.
		if IsCodexFormatAgent(agent) {
			assert.Equal(t, CapabilitySupported, got)
			provider := factory.NewProvider(ProviderConfig{
				Roots: []string{t.TempDir()},
			})
			assert.Implements(t, (*ActivityHintProvider)(nil), provider)
			continue
		}
		assert.Equalf(t, CapabilityUnsupported, got,
			"%s must not schedule activity hints", agent)
	}
}

func TestProviderCapabilitiesChangedPathRelevanceMatchConsumers(t *testing.T) {
	t.Parallel()
	assert.Equal(t, CapabilityUnsupported, (SourceCapabilities{}).ChangedPathRelevance,
		"new providers must opt in explicitly")

	for _, factory := range ProviderFactories() {
		agent := factory.Definition().Type
		got := factory.Capabilities().Source.ChangedPathRelevance
		if agent == AgentOpenCode || agent == AgentKilo ||
			agent == AgentMiMoCode || agent == AgentIcodemate || agent == AgentJunie ||
			agent == AgentCodebuff || agent == AgentVibe ||
			agent == AgentAntigravityCLI || agent == AgentAntigravity ||
			agent == AgentGemini || agent == AgentPi ||
			agent == AgentOMO || agent == AgentStepCode || agent == AgentCodex {
			assert.Equal(t, CapabilitySupported, got)
			provider := factory.NewProvider(ProviderConfig{
				Roots: []string{t.TempDir()},
			})
			assert.Implements(t, (*ChangedPathRelevanceProvider)(nil), provider)
			continue
		}
		assert.Equalf(t, CapabilityUnsupported, got,
			"%s must not classify watch path relevance", agent)
	}
}

func TestProviderCapabilitiesStoredMemberFreshnessListingMatchConsumers(t *testing.T) {
	t.Parallel()
	assert.Equal(t, CapabilityUnsupported, (SourceCapabilities{}).StoredMemberFreshnessListing,
		"new providers must opt in explicitly")

	for _, factory := range ProviderFactories() {
		agent := factory.Definition().Type
		got := factory.Capabilities().Source.StoredMemberFreshnessListing
		root := t.TempDir()
		provider := factory.NewProvider(ProviderConfig{Roots: []string{root}})
		// Every SourceSetProvider forwards the resolver method, so the capability is the gate.
		if agent == AgentCursorIDE {
			assert.Equal(t, CapabilitySupported, got)
			dbPath := filepath.Join(root, CursorIDEDBRelPath)
			container, ok := ResolveStoredMemberFreshnessContainer(provider, dbPath)
			assert.True(t, ok)
			assert.Equal(t, dbPath, container)
			continue
		}
		if agent == AgentHermes || agent == AgentAugureDesktop {
			assert.Equal(t, CapabilitySupported, got)
			if agent == AgentAugureDesktop {
				createHermesStateDB(t, root)
				path := filepath.Join(root, "state.db")
				container, ok := ResolveStoredMemberFreshnessContainer(provider, path)
				assert.True(t, ok)
				assert.Equal(t, path, container)
			}
			continue
		}
		assert.Equalf(t, CapabilityUnsupported, got,
			"%s must not declare a stored member freshness listing", agent)
		_, ok := ResolveStoredMemberFreshnessContainer(
			provider, filepath.Join(root, "x.db"),
		)
		assert.Falsef(t, ok, "%s must not resolve a stored freshness container", agent)
	}
}

func TestWatchSourceProvidersDiscoverEachDirectly(t *testing.T) {
	t.Parallel()
	for _, factory := range ProviderFactories() {
		t.Run(string(factory.Definition().Type), func(t *testing.T) {
			caps := factory.Capabilities().Source
			if caps.WatchSources != CapabilitySupported ||
				caps.DiscoverSources != CapabilitySupported {
				t.Skip("provider does not participate in watched discovery")
			}
			assert.Equal(t, CapabilitySupported, caps.StreamingDiscovery)
			assert.Equal(t, CapabilitySupported, caps.WatchSources)
			assert.Equal(t, CapabilitySupported, caps.DiscoverSources)
			provider := factory.NewProvider(ProviderConfig{Roots: []string{t.TempDir()}})
			_, ok := provider.(StreamingDiscoverer)
			assert.True(t, ok)
			if caps.SharedContainerSource == CapabilitySupported {
				_, exact := provider.(ReconciliationSourceResolver)
				assert.True(t, exact,
					"every shared-container streaming provider must advertise exact rehydration")
			}
			if ok {
				require.NoError(t, provider.(StreamingDiscoverer).DiscoverEach(
					t.Context(), func(SourceRef) error { return nil },
				))
			}
		})
	}
}

func TestSourceSetProviderDiscoverEachDoesNotCallCollectingDiscover(t *testing.T) {
	t.Parallel()
	sources := &streamingSourceSetTestDouble{}
	provider := &SourceSetProvider{
		Def:     AgentDef{Type: "stream-test"},
		sources: sources,
	}

	var got []SourceRef
	err := provider.DiscoverEach(t.Context(), func(source SourceRef) error {
		got = append(got, source)
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, []SourceRef{{Provider: "stream-test", Key: "one"}}, got)
	assert.Zero(t, sources.discoverCalls)
}

func TestSourceSetFactoryDowngradesStreamingForCollectingSourceSet(t *testing.T) {
	t.Parallel()
	factory := NewSourceSetFactory(
		AgentDef{Type: "non-streaming-source-set"},
		Capabilities{},
		func(ProviderConfig) SourceSet { return nonStreamingSourceSetTestDouble{} },
	)

	assert.Equal(t, CapabilitySupported,
		factory.Capabilities().Source.StreamingDiscovery)
	assert.Equal(t, CapabilityUnsupported,
		factory.NewProvider(ProviderConfig{}).Capabilities().Source.StreamingDiscovery)
}

func TestProviderMigrationRejectsSourceSetWrapperWithoutUnderlyingStreaming(t *testing.T) {
	t.Parallel()
	factory := NewSourceSetFactory(
		AgentDef{Type: "invalid-source-set-streaming"},
		Capabilities{Source: SourceCapabilities{
			DiscoverSources: CapabilitySupported,
			FindSource:      CapabilitySupported,
		}},
		func(ProviderConfig) SourceSet { return nonStreamingSourceSetTestDouble{} },
	)

	err := ValidateProviderMigrationModes(
		[]ProviderFactory{factory},
		map[AgentType]ProviderMigrationMode{
			"invalid-source-set-streaming": ProviderMigrationProviderAuthoritative,
		},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "underlying source set")
}

func TestProviderMigrationRejectsStreamingCapabilityWithoutInterface(t *testing.T) {
	t.Parallel()
	factory := testProviderFactory{
		def: AgentDef{Type: "invalid-streaming-provider"},
		caps: Capabilities{Source: SourceCapabilities{
			DiscoverSources:    CapabilitySupported,
			FindSource:         CapabilitySupported,
			StreamingDiscovery: CapabilitySupported,
		}},
	}

	err := ValidateProviderMigrationModes(
		[]ProviderFactory{factory},
		map[AgentType]ProviderMigrationMode{
			"invalid-streaming-provider": ProviderMigrationProviderAuthoritative,
		},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "StreamingDiscoverer")
}

func TestProviderMigrationRejectsS3DiscoveryWithoutInterface(t *testing.T) {
	t.Parallel()
	factory := testProviderFactory{
		def: AgentDef{Type: "invalid-s3-provider"},
		caps: Capabilities{Source: SourceCapabilities{
			DiscoverSources: CapabilitySupported,
			FindSource:      CapabilitySupported,
			S3Discovery:     CapabilitySupported,
		}},
	}

	err := ValidateProviderMigrationModes(
		[]ProviderFactory{factory},
		map[AgentType]ProviderMigrationMode{
			"invalid-s3-provider": ProviderMigrationProviderAuthoritative,
		},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "S3Provider")
}

func TestProviderMigrationRejectsSharedContainerWithoutExactRehydration(t *testing.T) {
	t.Parallel()
	factory := streamingWithoutExactFactory{testProviderFactory{
		def: AgentDef{Type: "invalid-shared-container-provider"}, caps: Capabilities{Source: SourceCapabilities{
			DiscoverSources:       CapabilitySupported,
			FindSource:            CapabilitySupported,
			StreamingDiscovery:    CapabilitySupported,
			SharedContainerSource: CapabilitySupported,
		}},
	}}

	err := ValidateProviderMigrationModes(
		[]ProviderFactory{factory},
		map[AgentType]ProviderMigrationMode{
			"invalid-shared-container-provider": ProviderMigrationProviderAuthoritative,
		},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "exact reconciliation rehydration")
}

func TestSourceSetFactoryDowngradesAndRejectsMissingExactRehydration(t *testing.T) {
	t.Parallel()
	factory := NewSourceSetFactory(
		AgentDef{Type: "invalid-shared-source-set"},
		Capabilities{Source: SourceCapabilities{
			DiscoverSources:       CapabilitySupported,
			FindSource:            CapabilitySupported,
			SharedContainerSource: CapabilitySupported,
		}},
		func(ProviderConfig) SourceSet { return &streamingSourceSetTestDouble{} },
	)
	provider := factory.NewProvider(ProviderConfig{})

	assert.Equal(t, CapabilityUnsupported,
		provider.Capabilities().Source.SharedContainerSource)
	err := ValidateProviderMigrationModes(
		[]ProviderFactory{factory},
		map[AgentType]ProviderMigrationMode{
			"invalid-shared-source-set": ProviderMigrationProviderAuthoritative,
		},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "underlying source set")
	assert.Contains(t, err.Error(), "exact reconciliation rehydration")
}

func TestProviderCapabilitiesRequireWatchRootPlanner(t *testing.T) {
	t.Parallel()
	provider := &watchRootCapabilityTestProvider{
		Def: AgentDef{Type: "watch-root-test"},
		Caps: Capabilities{Source: SourceCapabilities{
			WatchRoots: CapabilitySupported,
		}},
		plan: WatchPlan{Roots: []WatchRoot{{Path: "/fallback"}}},
	}

	_, err := ResolveWatchRoots(t.Context(), provider)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrUnsupportedProviderFeature)
	assert.Zero(t, provider.watchPlanCalls,
		"a false capability advertisement must not silently take the legacy path")
}

func TestProviderCapabilitiesFallbackWatchPlanRetainsOnlyRootMetadata(t *testing.T) {
	t.Parallel()
	provider := &watchRootCapabilityTestProvider{
		Def: AgentDef{Type: "legacy-watch-root-test"},
		plan: WatchPlan{Roots: []WatchRoot{{
			Path:         "/sessions",
			Recursive:    true,
			IncludeGlobs: []string{"*.jsonl"},
			ExcludeGlobs: []string{"*.tmp"},
			DebounceKey:  "legacy:sessions",
		}}},
	}

	roots, err := ResolveWatchRoots(t.Context(), provider)
	require.NoError(t, err)
	assert.Equal(t, []WatchRoot{{
		Path:        "/sessions",
		Recursive:   true,
		DebounceKey: "legacy:sessions",
	}}, roots)
	assert.Equal(t, 1, provider.watchPlanCalls)
}

func TestProviderCapabilitiesSourceSetAdapterImplementsWatchRootPlanner(t *testing.T) {
	t.Parallel()
	root := filepath.Clean("/sessions")
	factory := NewSourceSetFactory(
		AgentDef{Type: "source-set-watch-root-test"},
		Capabilities{},
		func(cfg ProviderConfig) SourceSet {
			return NewJSONLSourceSet("source-set-watch-root-test", cfg.Roots)
		},
	)
	provider := factory.NewProvider(ProviderConfig{Roots: []string{root}})

	assert.Equal(t, CapabilitySupported, provider.Capabilities().Source.WatchRoots)
	planner, ok := provider.(WatchRootPlanner)
	require.True(t, ok)
	roots, err := planner.WatchRoots(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []WatchRoot{{
		Path:        root,
		DebounceKey: "source-set-watch-root-test:jsonl:" + root,
	}}, roots)
}

type watchRootCapabilityTestProvider struct {
	ProviderBase
	plan           WatchPlan
	watchPlanCalls int
}

type streamingSourceSetTestDouble struct {
	discoverCalls int
}

type streamingWithoutExactFactory struct{ testProviderFactory }

func (factory streamingWithoutExactFactory) NewProvider(cfg ProviderConfig) Provider {
	return &streamingWithoutExactProvider{
		Def: factory.def, Caps: factory.caps, Config: cfg.Clone(),
	}
}

type streamingWithoutExactProvider struct{ testProvider }

func (*streamingWithoutExactProvider) DiscoverEach(
	context.Context, func(SourceRef) error,
) error {
	return nil
}

type nonStreamingSourceSetTestDouble struct{}

func (nonStreamingSourceSetTestDouble) Discover(context.Context) ([]SourceRef, error) {
	return nil, nil
}

func (nonStreamingSourceSetTestDouble) WatchPlan(context.Context) (WatchPlan, error) {
	return WatchPlan{}, nil
}

func (nonStreamingSourceSetTestDouble) SourcesForChangedPath(
	context.Context, ChangedPathRequest,
) ([]SourceRef, error) {
	return nil, nil
}

func (nonStreamingSourceSetTestDouble) FindSource(
	context.Context, FindSourceRequest,
) (SourceRef, bool, error) {
	return SourceRef{}, false, nil
}

func (nonStreamingSourceSetTestDouble) Fingerprint(
	context.Context, SourceRef,
) (SourceFingerprint, error) {
	return SourceFingerprint{}, nil
}

func (nonStreamingSourceSetTestDouble) Parse(
	context.Context, ParseRequest,
) (ParseOutcome, error) {
	return ParseOutcome{}, nil
}

func (s *streamingSourceSetTestDouble) Discover(context.Context) ([]SourceRef, error) {
	s.discoverCalls++
	return nil, errors.New("collecting discovery must not be called")
}

func (s *streamingSourceSetTestDouble) DiscoverEach(
	_ context.Context, yield func(SourceRef) error,
) error {
	return yield(SourceRef{Provider: "stream-test", Key: "one"})
}

func (*streamingSourceSetTestDouble) WatchPlan(context.Context) (WatchPlan, error) {
	return WatchPlan{}, nil
}

func (*streamingSourceSetTestDouble) SourcesForChangedPath(
	context.Context, ChangedPathRequest,
) ([]SourceRef, error) {
	return nil, nil
}

func (*streamingSourceSetTestDouble) FindSource(
	context.Context, FindSourceRequest,
) (SourceRef, bool, error) {
	return SourceRef{}, false, nil
}

func (*streamingSourceSetTestDouble) Fingerprint(
	context.Context, SourceRef,
) (SourceFingerprint, error) {
	return SourceFingerprint{}, nil
}

func (*streamingSourceSetTestDouble) Parse(
	context.Context, ParseRequest,
) (ParseOutcome, error) {
	return ParseOutcome{}, nil
}

func (p *watchRootCapabilityTestProvider) WatchPlan(context.Context) (WatchPlan, error) {
	p.watchPlanCalls++
	return p.plan, nil
}

func (p *watchRootCapabilityTestProvider) Parse(
	context.Context,
	ParseRequest,
) (ParseOutcome, error) {
	return ParseOutcome{}, nil
}

func TestProviderSupportsGitBranch(t *testing.T) {
	t.Parallel()

	for _, agent := range []AgentType{
		AgentClaude,
		AgentCodex,
		AgentVibe,
		AgentGrok,
		AgentCodebuff,
		AgentFreebuff,
		AgentFreebuffDesktop,
		AgentPiebald,
	} {
		assert.True(t, ProviderSupportsGitBranch(agent), "expected %s to support GitBranch", agent)
	}

	for _, agent := range []AgentType{
		AgentAntigravityCLI,
		AgentOpenCode,
		AgentPi,
		AgentGemini,
		AgentType("unknown-agent"),
	} {
		assert.False(t, ProviderSupportsGitBranch(agent), "expected %s not to support GitBranch", agent)
	}

	supportedSet := make(map[AgentType]bool)
	for _, agent := range GitBranchSupportingAgents() {
		supportedSet[agent] = true
		assert.True(t, ProviderSupportsGitBranch(agent), "listed agent %s should support GitBranch", agent)
	}
	assert.True(t, supportedSet[AgentGrok])
	assert.True(t, supportedSet[AgentCodebuff])
	assert.True(t, supportedSet[AgentFreebuff])
	for _, factory := range ProviderFactories() {
		agent := factory.Definition().Type
		assert.Equal(t, ProviderSupportsGitBranch(agent), supportedSet[agent], "mismatch for %s", agent)
	}
}
