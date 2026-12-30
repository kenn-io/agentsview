package sourcefile

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

// Thread-row updates without a new message, such as a standalone outcome
// change, reach the archive only through scheduled checks. A desktop-v2.db
// root must cover the <db>#<thread> sessions inside it.
func TestFreebuffDesktopDatabaseFileReconcileScopeCoversThreads(t *testing.T) {
	// A '#' in a parent folder name must not be read as a session separator.
	for _, slug := range []string{"proj-a", "team#1"} {
		t.Run(slug, func(t *testing.T) {
			dbPath := syncfixture.SeedFreebuffDesktopStore(t, t.TempDir(), slug, "thread-a", "/workspace/a")
			provider, ok := providers.New(parser.AgentFreebuffDesktop, parser.ProviderConfig{Roots: []string{dbPath}})
			require.True(t, ok)

			plan, err := provider.ResolveReconciliationScopes(t.Context(), parser.ReconciliationScopeRequest{Roots: []string{dbPath}})
			require.NoError(t, err)
			require.Len(t, plan.Scopes, 1)
			scope := plan.Scopes[0]
			assert.Equal(t, []string{dbPath}, scope.TraversalRoots)
			proofs := make([]db.StoredSourcePathHintScope, 0, len(scope.PhysicalProofScopes))
			for _, proof := range scope.PhysicalProofScopes {
				proofs = append(proofs, db.StoredSourcePathHintScope{
					Path: proof.Path, IncludeVirtualMembers: proof.IncludeVirtualMembers,
				})
			}
			assert.True(t, db.StoredSourcePathHintScopesContain(dbPath+"#thread-a", proofs))
		})
	}
}
