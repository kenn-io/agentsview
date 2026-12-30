package omnigent

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestParseEachKeepsOmnigentParseOverride(t *testing.T) {
	t.Parallel()
	path := writeOmnigentSingleWorkspaceCardinalityDB(t, 5)
	provider, ok := newTestProvider(parser.AgentOmnigent, parser.ProviderConfig{
		Roots: []string{filepath.Dir(path)}, Machine: "host",
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	req := parser.ParseRequest{Source: sources[0]}

	collected, err := provider.Parse(t.Context(), req)
	require.NoError(t, err)
	var want []string
	for _, r := range collected.Results {
		want = append(want, r.Result.Session.ID)
	}
	require.NotEmpty(t, want)

	_, got, err := collectParseEach(t, provider, req)
	require.NoError(t, err)
	var gotIDs []string
	for _, r := range got {
		gotIDs = append(gotIDs, r.Result.Session.ID)
	}
	assert.Equal(t, want, gotIDs)
}
