package pi

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

// TestOMPProviderParsesWithOMPIdentity verifies the OhMyPi agent is served by
// the parameterized Pi provider: it discovers the same JSONL layout but stamps
// the omp agent type and omp: session ID prefix.
func TestOMPProviderParsesWithOMPIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "encoded-cwd", "session-omp.jsonl")
	testkit.WriteSourceFile(t, sourcePath, piProviderFixture("session-omp"))

	provider, ok := newTestProvider(parser.AgentOMP, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	discovered, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, parser.AgentOMP, discovered[0].Provider)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: discovered[0],
	})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	sess := outcome.Results[0].Result.Session
	assert.Equal(t, "omp:session-omp", sess.ID)
	assert.Equal(t, parser.AgentOMP, sess.Agent)
}
