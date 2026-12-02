package parser

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrokExcludedCheckpoint(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "workspace", "session")
	path := filepath.Join(dir, "summary.json")
	writeSourceFile(t, path, `{}`)
	writeSourceFile(t, filepath.Join(dir, "updates.jsonl"), `{"params":{"update":{"sessionUpdate":"compaction_checkpoint","checkpoint_file":"compaction_checkpoints/saved.json"}}}`)
	checkpoint := filepath.Join(dir, "compaction_checkpoints", "saved.json")
	writeSourceFile(t, checkpoint, `{"compacted_history":[]}`)
	provider, ok := NewProvider(AgentGrok, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	require.NotNil(t, sources[0].ContentExcluded)
	excluded, err := sources[0].ContentExcluded(t.Context(), func(candidate string) bool { return candidate == checkpoint })
	require.NoError(t, err)
	assert.True(t, excluded)
	require.NoError(t, os.Remove(filepath.Join(dir, "updates.jsonl")))
	excluded, err = sources[0].ContentExcluded(t.Context(), func(candidate string) bool { return candidate == checkpoint })
	require.NoError(t, err)
	assert.False(t, excluded)
}
