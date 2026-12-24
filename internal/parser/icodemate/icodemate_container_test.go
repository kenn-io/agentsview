package icodemate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
)

func TestIcodemateCLIStaysOutsideWatermarkPredicate(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(project, "session.jsonl"), []byte("{}\n"), 0o600,
	))
	calls := 0
	provider, ok := newTestProvider(parser.AgentIcodemate, parser.ProviderConfig{
		Roots: []string{root},
		SQLiteContainerListsWatermarkOnly: func(string) bool {
			calls++
			return true
		},
	})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Zero(t, calls)
}

func TestIcodematePlanWidensItsOwnContainer(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "icodemate.db")
	provider, ok := newTestProvider(parser.AgentIcodemate, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	plan, err := provider.ResolveReconciliationScopes(
		t.Context(), parser.ReconciliationScopeRequest{
			Roots: []string{opencode.OpenCodeSQLiteVirtualPath(dbPath, "ses-1")},
		},
	)
	require.NoError(t, err)
	require.Len(t, plan.Scopes, 1)
	assert.Equal(t,
		[]parser.StoredSourceHintScope{{Path: dbPath, IncludeVirtualMembers: true}},
		plan.Scopes[0].PhysicalProofScopes)
}
