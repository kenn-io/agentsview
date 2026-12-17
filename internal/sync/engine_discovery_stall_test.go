package sync

import (
	"context"
	"sync/atomic"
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
	calls   *atomic.Int32
}

func (f stalledDiscoveryProviderFactory) NewProvider(
	parser.ProviderConfig,
) parser.Provider {
	base, ok := f.s3ParseDiffProviderFactory.NewProvider(
		parser.ProviderConfig{},
	).(s3ParseDiffProvider)
	if !ok {
		panic("unexpected provider type")
	}
	return stalledDiscoveryProvider{
		s3ParseDiffProvider: base,
		release:             f.release,
		calls:               f.calls,
	}
}

type stalledDiscoveryProvider struct {
	s3ParseDiffProvider
	release chan struct{}
	calls   *atomic.Int32
}

func (p stalledDiscoveryProvider) Discover(
	ctx context.Context,
) ([]parser.SourceRef, error) {
	p.calls.Add(1)
	<-p.release
	return p.s3ParseDiffProvider.Discover(ctx)
}

func newStalledDiscoveryEngine(
	t *testing.T,
) (e *Engine, release chan struct{}, calls *atomic.Int32) {
	t.Helper()
	old := providerDiscoveryStallTimeout
	providerDiscoveryStallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { providerDiscoveryStallTimeout = old })

	release = make(chan struct{})
	calls = new(atomic.Int32)
	const root = "s3://bucket/remote-box/raw/claude"
	inner := s3ParseDiffProviderFactory{uri: root + "/proj/session.jsonl"}
	factory := stalledDiscoveryProviderFactory{inner, release, calls}
	e = NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine: "central",
		ProviderFactories: []parser.ProviderFactory{
			factory,
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(e.Close)
	return e, release, calls
}

type discoveryPass struct {
	files    []parser.DiscoveredFile
	failures []providerDiscoveryFailure
}

// runDiscoveryPass runs one discovery pass and fails the test if it does not
// return, which is what a pass blocked on a wedged volume looks like.
func runDiscoveryPass(t *testing.T, e *Engine) discoveryPass {
	t.Helper()
	done := make(chan discoveryPass, 1)
	go func() {
		files, failures, _ := e.discoverProviderSources(t.Context(), nil, nil)
		done <- discoveryPass{files, failures}
	}()
	select {
	case got := <-done:
		return got
	case <-time.After(10 * time.Second):
		require.FailNow(t, "discoverProviderSources did not return while "+
			"a provider's Discover was blocked in an uninterruptible call")
		return discoveryPass{}
	}
}

func TestDiscoverProviderSourcesBoundsStalledProvider(t *testing.T) {
	e, release, _ := newStalledDiscoveryEngine(t)
	t.Cleanup(func() { close(release) })

	got := runDiscoveryPass(t, e)
	assert.Empty(t, got.files)
	require.Len(t, got.failures, 1)
	assert.Equal(t, parser.AgentClaude, got.failures[0].agent)
	require.ErrorContains(t, got.failures[0].err, "blocked")
	assert.True(t, e.discovery.pending(parser.AgentClaude),
		"auxiliary source reads must be skipped while discovery is blocked")
}

func TestStalledDiscoveryIsNotRepeatedEveryPass(t *testing.T) {
	e, release, calls := newStalledDiscoveryEngine(t)
	t.Cleanup(func() { close(release) })

	for range 3 {
		got := runDiscoveryPass(t, e)
		require.Len(t, got.failures, 1)
	}
	assert.EqualValues(t, 1, calls.Load(),
		"a blocked volume must cost one in-flight Discover, not one per pass")
}

func TestSlowDiscoveryResultIsKeptForNextPass(t *testing.T) {
	e, release, calls := newStalledDiscoveryEngine(t)

	first := runDiscoveryPass(t, e)
	require.Len(t, first.failures, 1)

	// The volume answers: the slow call finishes, and the next pass uses its
	// result instead of discarding it and starting over.
	close(release)
	require.Eventually(t, func() bool {
		return !e.discovery.pending(parser.AgentClaude)
	}, 5*time.Second, 5*time.Millisecond)

	second := runDiscoveryPass(t, e)
	assert.Empty(t, second.failures)
	assert.Len(t, second.files, 1)
	assert.EqualValues(t, 1, calls.Load())
}
