package sync

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

// stalledDiscoveryProviderFactory builds providers whose Discover blocks in a
// way context cancellation cannot interrupt, like os.ReadDir on a wedged
// volume, until the test releases it.
type stalledDiscoveryProviderFactory struct {
	s3ParseDiffProviderFactory
	release chan struct{}
}

func (f stalledDiscoveryProviderFactory) NewProvider(
	parser.ProviderConfig,
) parser.Provider {
	return stalledDiscoveryProvider{
		s3ParseDiffProvider: f.s3ParseDiffProviderFactory.NewProvider(
			parser.ProviderConfig{},
		).(s3ParseDiffProvider),
		release: f.release,
	}
}

type stalledDiscoveryProvider struct {
	s3ParseDiffProvider
	release chan struct{}
}

func (p stalledDiscoveryProvider) Discover(
	context.Context,
) ([]parser.SourceRef, error) {
	<-p.release
	return nil, nil
}

func TestDiscoverProviderSourcesBoundsStalledProvider(t *testing.T) {
	old := providerDiscoveryStallTimeout
	providerDiscoveryStallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { providerDiscoveryStallTimeout = old })

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	const root = "s3://bucket/remote-box/raw/claude"
	e := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine: "central",
		ProviderFactories: []parser.ProviderFactory{
			stalledDiscoveryProviderFactory{
				s3ParseDiffProviderFactory: s3ParseDiffProviderFactory{
					uri: root + "/proj/session.jsonl",
				},
				release: release,
			},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(e.Close)

	type out struct {
		files    []parser.DiscoveredFile
		failures []providerDiscoveryFailure
	}
	done := make(chan out, 1)
	go func() {
		files, failures, _ := e.discoverProviderSources(t.Context(), nil, nil)
		done <- out{files, failures}
	}()

	select {
	case got := <-done:
		assert.Empty(t, got.files)
		require.Len(t, got.failures, 1)
		assert.Equal(t, parser.AgentClaude, got.failures[0].agent)
		assert.ErrorContains(t, got.failures[0].err, "no progress")
	case <-time.After(10 * time.Second):
		t.Fatal("discoverProviderSources did not return while a provider's " +
			"Discover was blocked in an uninterruptible call")
	}
}
