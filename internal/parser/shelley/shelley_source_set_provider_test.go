package shelley

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestSourceSetProviderReconcilesWithoutDiscoveryState(t *testing.T) {
	fixture := shelleyProviderReadFixture(t)
	provider, ok := newTestProvider(parser.AgentShelley, parser.ProviderConfig{Roots: []string{fixture.Root}})
	require.True(t, ok)
	path := ShelleyVirtualPath(fixture.DBPath, "cMAIN1")
	source, found, err := provider.(parser.ReconciliationSourceStateResolver).
		SourceForReconciliationWithState(t.Context(), path, "", parser.ReconciliationSourceState{})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, path, source.DisplayPath)
	stateProvider := provider.(parser.ReconciliationSourceStateProvider)
	_, carried := stateProvider.ReconciliationSourceState(t.Context(), source)
	assert.False(t, carried)
	require.NoError(t, stateProvider.ApplyReconciliationSourceState(t.Context(), &source, parser.ReconciliationSourceState{}))
	var unsupported parser.UnsupportedProviderFeatureError
	require.ErrorAs(t, stateProvider.ApplyReconciliationSourceState(t.Context(), &source, parser.ReconciliationSourceState{Version: 1}), &unsupported)
	parsed, err := provider.Parse(t.Context(), parser.ParseRequest{Source: source})
	require.NoError(t, err)
	require.Len(t, parsed.Results, 1)
	assert.Equal(t, "shelley:cMAIN1", parsed.Results[0].Result.Session.ID)
}
