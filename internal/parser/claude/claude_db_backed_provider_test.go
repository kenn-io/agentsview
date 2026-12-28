package claude

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestResolveRawSnapshotSessionsLeavesFileShapedProvidersAlone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "session.jsonl"), []byte("{}\n"), 0o600,
	))
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{dir}})
	require.True(t, ok)

	sessions, supported, err := parser.ResolveRawSnapshotSessions(t.Context(), provider, parser.SourceRef{
		Provider: parser.AgentClaude, Key: "session.jsonl",
	})

	require.NoError(t, err)
	assert.False(t, supported)
	assert.Empty(t, sessions)
}
