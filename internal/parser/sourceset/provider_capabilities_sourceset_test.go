package sourceset

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestSourceSetProviderDiscoverEachDoesNotCallCollectingDiscover(t *testing.T) {
	t.Parallel()
	sources := &streamingSourceSetTestDouble{}
	provider := &SourceSetProvider{
		Def:     parser.AgentDef{Type: "stream-test"},
		Sources: sources,
	}

	var got []parser.SourceRef
	err := provider.DiscoverEach(t.Context(), func(source parser.SourceRef) error {
		got = append(got, source)
		return nil
	})

	require.NoError(t, err)
	assert.Equal(t, []parser.SourceRef{{Provider: "stream-test", Key: "one"}}, got)
	assert.Zero(t, sources.discoverCalls)
}

func TestSourceSetFactoryDowngradesStreamingForCollectingSourceSet(t *testing.T) {
	t.Parallel()
	factory := NewSourceSetFactory(
		parser.AgentDef{Type: "non-streaming-source-set"},
		parser.Capabilities{},
		func(parser.ProviderConfig) SourceSet { return nonStreamingSourceSetTestDouble{} },
	)

	assert.Equal(t, parser.CapabilitySupported,
		factory.Capabilities().Source.StreamingDiscovery)
	assert.Equal(t, parser.CapabilityUnsupported,
		factory.NewProvider(parser.ProviderConfig{}).Capabilities().Source.StreamingDiscovery)
}

func TestProviderMigrationRejectsSourceSetWrapperWithoutUnderlyingStreaming(t *testing.T) {
	t.Parallel()
	factory := NewSourceSetFactory(
		parser.AgentDef{Type: "invalid-source-set-streaming"},
		parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources: parser.CapabilitySupported,
			FindSource:      parser.CapabilitySupported,
		}},
		func(parser.ProviderConfig) SourceSet { return nonStreamingSourceSetTestDouble{} },
	)

	err := ValidateProviderMigrationModes(
		[]parser.ProviderFactory{factory},
		map[parser.AgentType]parser.ProviderMigrationMode{
			"invalid-source-set-streaming": parser.ProviderMigrationProviderAuthoritative,
		},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "underlying source set")
}

func TestProviderMigrationRejectsStreamingCapabilityWithoutInterface(t *testing.T) {
	t.Parallel()
	factory := testProviderFactory{
		def: parser.AgentDef{Type: "invalid-streaming-provider"},
		caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:    parser.CapabilitySupported,
			FindSource:         parser.CapabilitySupported,
			StreamingDiscovery: parser.CapabilitySupported,
		}},
	}

	err := ValidateProviderMigrationModes(
		[]parser.ProviderFactory{factory},
		map[parser.AgentType]parser.ProviderMigrationMode{
			"invalid-streaming-provider": parser.ProviderMigrationProviderAuthoritative,
		},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "StreamingDiscoverer")
}

func TestProviderMigrationRejectsS3DiscoveryWithoutInterface(t *testing.T) {
	t.Parallel()
	factory := testProviderFactory{
		def: parser.AgentDef{Type: "invalid-s3-provider"},
		caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources: parser.CapabilitySupported,
			FindSource:      parser.CapabilitySupported,
			S3Discovery:     parser.CapabilitySupported,
		}},
	}

	err := ValidateProviderMigrationModes(
		[]parser.ProviderFactory{factory},
		map[parser.AgentType]parser.ProviderMigrationMode{
			"invalid-s3-provider": parser.ProviderMigrationProviderAuthoritative,
		},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "S3Provider")
}

func TestProviderMigrationRejectsSharedContainerWithoutExactRehydration(t *testing.T) {
	t.Parallel()
	factory := streamingWithoutExactFactory{testProviderFactory{
		def: parser.AgentDef{Type: "invalid-shared-container-provider"}, caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:       parser.CapabilitySupported,
			FindSource:            parser.CapabilitySupported,
			StreamingDiscovery:    parser.CapabilitySupported,
			SharedContainerSource: parser.CapabilitySupported,
		}},
	}}

	err := ValidateProviderMigrationModes(
		[]parser.ProviderFactory{factory},
		map[parser.AgentType]parser.ProviderMigrationMode{
			"invalid-shared-container-provider": parser.ProviderMigrationProviderAuthoritative,
		},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "exact reconciliation rehydration")
}

func TestSourceSetFactoryDowngradesAndRejectsMissingExactRehydration(t *testing.T) {
	t.Parallel()
	factory := NewSourceSetFactory(
		parser.AgentDef{Type: "invalid-shared-source-set"},
		parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:       parser.CapabilitySupported,
			FindSource:            parser.CapabilitySupported,
			SharedContainerSource: parser.CapabilitySupported,
		}},
		func(parser.ProviderConfig) SourceSet { return &streamingSourceSetTestDouble{} },
	)
	provider := factory.NewProvider(parser.ProviderConfig{})

	assert.Equal(t, parser.CapabilityUnsupported,
		provider.Capabilities().Source.SharedContainerSource)
	err := ValidateProviderMigrationModes(
		[]parser.ProviderFactory{factory},
		map[parser.AgentType]parser.ProviderMigrationMode{
			"invalid-shared-source-set": parser.ProviderMigrationProviderAuthoritative,
		},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "underlying source set")
	assert.Contains(t, err.Error(), "exact reconciliation rehydration")
}

func TestProviderCapabilitiesSourceSetAdapterImplementsWatchRootPlanner(t *testing.T) {
	t.Parallel()
	root := filepath.Clean("/sessions")
	factory := NewSourceSetFactory(
		parser.AgentDef{Type: "source-set-watch-root-test"},
		parser.Capabilities{},
		func(cfg parser.ProviderConfig) SourceSet {
			return NewJSONLSourceSet("source-set-watch-root-test", cfg.Roots)
		},
	)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}})

	assert.Equal(t, parser.CapabilitySupported, provider.Capabilities().Source.WatchRoots)
	planner, ok := provider.(parser.WatchRootPlanner)
	require.True(t, ok)
	roots, err := planner.WatchRoots(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []parser.WatchRoot{{
		Path:        root,
		DebounceKey: "source-set-watch-root-test:jsonl:" + root,
	}}, roots)
}

type streamingSourceSetTestDouble struct {
	discoverCalls int
}

type streamingWithoutExactFactory struct{ testProviderFactory }

func (factory streamingWithoutExactFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	return &streamingWithoutExactProvider{
		Def: factory.def, Caps: factory.caps, Config: cfg.Clone(),
	}
}

type streamingWithoutExactProvider struct{ testProvider }

func (*streamingWithoutExactProvider) DiscoverEach(
	context.Context, func(parser.SourceRef) error,
) error {
	return nil
}

type nonStreamingSourceSetTestDouble struct{}

func (nonStreamingSourceSetTestDouble) Discover(context.Context) ([]parser.SourceRef, error) {
	return nil, nil
}

func (nonStreamingSourceSetTestDouble) WatchPlan(context.Context) (parser.WatchPlan, error) {
	return parser.WatchPlan{}, nil
}

func (nonStreamingSourceSetTestDouble) SourcesForChangedPath(
	context.Context, parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return nil, nil
}

func (nonStreamingSourceSetTestDouble) FindSource(
	context.Context, parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	return parser.SourceRef{}, false, nil
}

func (nonStreamingSourceSetTestDouble) Fingerprint(
	context.Context, parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return parser.SourceFingerprint{}, nil
}

func (nonStreamingSourceSetTestDouble) Parse(
	context.Context, parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, nil
}

func (s *streamingSourceSetTestDouble) Discover(context.Context) ([]parser.SourceRef, error) {
	s.discoverCalls++
	return nil, errors.New("collecting discovery must not be called")
}

func (s *streamingSourceSetTestDouble) DiscoverEach(
	_ context.Context, yield func(parser.SourceRef) error,
) error {
	return yield(parser.SourceRef{Provider: "stream-test", Key: "one"})
}

func (*streamingSourceSetTestDouble) WatchPlan(context.Context) (parser.WatchPlan, error) {
	return parser.WatchPlan{}, nil
}

func (*streamingSourceSetTestDouble) SourcesForChangedPath(
	context.Context, parser.ChangedPathRequest,
) ([]parser.SourceRef, error) {
	return nil, nil
}

func (*streamingSourceSetTestDouble) FindSource(
	context.Context, parser.FindSourceRequest,
) (parser.SourceRef, bool, error) {
	return parser.SourceRef{}, false, nil
}

func (*streamingSourceSetTestDouble) Fingerprint(
	context.Context, parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return parser.SourceFingerprint{}, nil
}

func (*streamingSourceSetTestDouble) Parse(
	context.Context, parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{}, nil
}
