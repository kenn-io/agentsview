package parser

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCodexParentCacheKeepsCountTotalsOnly(t *testing.T) {
	root, childPath, parentID := writeCodexTurnContextFixture(t, 1, 0)
	parentPath := filepath.Join(filepath.Dir(childPath), "rollout-2026-11-01T00-00-00-"+parentID+".jsonl")
	parent, err := os.ReadFile(parentPath)
	require.NoError(t, err)
	parent = append(parent, []byte(`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":80,"output_tokens":20,"total_tokens":100},"last_token_usage":{"input_tokens":80,"output_tokens":20,"total_tokens":100}}}}`+"\n")...)
	require.NoError(t, os.WriteFile(parentPath, parent, 0o600))

	factory, ok := ProviderFactoryByType(AgentCodex)
	require.True(t, ok)
	p := factory.NewProvider(ProviderConfig{Roots: []string{root}}).(*codexProvider)
	childRef, found, err := p.FindSource(t.Context(), FindSourceRequest{StoredFilePath: childPath})
	require.NoError(t, err)
	require.True(t, found)
	out, err := p.Parse(t.Context(), ParseRequest{Source: childRef})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	require.Len(t, out.Results[0].Result.Messages, 2)

	info, err := os.Stat(parentPath)
	require.NoError(t, err)
	history, cached := p.parentTurnCache.Get([]codexParentTurnCacheKey{codexParentTurnCacheKeyFor(parentPath, info)})
	require.True(t, cached, "the fork parse must populate the real parent cache")
	require.Contains(t, history.turnIDs, "turn-0")
	require.Len(t, history.tokenCounts, 1)
	// Counts carry only the totals the semantic match pre-filters on; the
	// parent's lines are hashed only when a fork with a base needs them.
	assert.Equal(t, int64(100), history.tokenCounts[0].total)
	assert.Equal(t, int64(100), history.tokenCounts[0].last)
	assert.Equal(t, []string{parentPath}, history.paths)
}
