package sync_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func seedOpenCodeContainerSessions(
	t *testing.T, oc *syncenv.OpenCodeTestDB, base int64, ids ...string,
) {
	t.Helper()
	oc.AddProject(t, "proj-1", "/home/user/code/myapp")
	for _, id := range ids {
		oc.AddSession(t, id, "proj-1", base, base+5000)
		oc.AddMessage(t, id+"-msg-u", id, "user", base)
		oc.AddMessage(t, id+"-msg-a", id, "assistant", base+1)
		oc.AddTextPart(t, id+"-part-u", id, id+"-msg-u",
			"original question "+id, base)
		oc.AddTextPart(t, id+"-part-a", id, id+"-msg-a",
			"original answer "+id, base+1)
	}
}

// TestReconcileProviderRootsOpenCodeContainerSyncsAndTombstonesMembers pins
// the exact-container request: a pass asked about opencode.db itself must
// prove the container's whole virtual membership, syncing a changed member
// and reclaiming a removed one, instead of resolving a proof no member row
// can match.
func TestReconcileProviderRootsOpenCodeContainerSyncsAndTombstonesMembers(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	base := int64(1704067200000)
	seedOpenCodeContainerSessions(
		t, oc, base, "oc-container-kept", "oc-container-removed",
	)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2, Synced: 2,
	})

	// One member changes and one disappears; the pass is asked about the
	// container path, not the configured root.
	oc.ReplaceTextContent(t, "oc-container-kept",
		"updated question", "updated answer", base)
	oc.UpdateSessionTime(t, "oc-container-kept", base+9000)
	oc.DeleteParts(t, "oc-container-removed")
	oc.DeleteMessages(t, "oc-container-removed")
	oc.MustExec(t, "delete session",
		"DELETE FROM session WHERE id = ?", "oc-container-removed")

	require.NoError(t, env.Engine.ReconcileProviderRoots(
		t.Context(), parser.AgentOpenCode, []string{oc.Path},
	))

	assertMessageContent(t, env.DB, "opencode:oc-container-kept",
		"updated question", "updated answer")
	removed, err := env.DB.GetSession(
		t.Context(), "opencode:oc-container-removed",
	)
	require.NoError(t, err)
	assert.NotNil(t, removed,
		"a container-scoped pass leaves a removed member browsable")
	archived, err := env.DB.GetSessionFull(
		t.Context(), "opencode:oc-container-removed",
	)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, archived)
}

// TestReconcileProviderRootsOpenCodeMemberPassCannotTrustPartialMembership
// pins the trust-promotion invariant end to end: a pass asked about one
// virtual member widens to the whole container, so completing it never
// promotes container-state trust over a sibling it did not verify. Without
// the widening, the member pass records one discovered and one completed
// member, trusts the already-changed container state, and the covering pass
// gate-skips the stale sibling for as long as the database stays unchanged.
func TestReconcileProviderRootsOpenCodeMemberPassCannotTrustPartialMembership(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	base := int64(1704067200000)
	seedOpenCodeContainerSessions(t, oc, base, "oc-member-a", "oc-member-b")
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2, Synced: 2,
	})

	// Both members change; the pass is asked about member A only.
	oc.ReplaceTextContent(t, "oc-member-a",
		"updated question a", "updated answer a", base)
	oc.UpdateSessionTime(t, "oc-member-a", base+9000)
	oc.ReplaceTextContent(t, "oc-member-b",
		"updated question b", "updated answer b", base)
	oc.UpdateSessionTime(t, "oc-member-b", base+9000)

	require.NoError(t, env.Engine.ReconcileProviderRoots(
		t.Context(), parser.AgentOpenCode,
		[]string{opencode.OpenCodeSQLiteVirtualPath(oc.Path, "oc-member-a")},
	))

	// The database does not change again between the passes, so any trust
	// the member pass promoted is exactly what the covering pass consults.
	require.NoError(t, env.Engine.ReconcileProviderRoots(
		t.Context(), parser.AgentOpenCode, []string{env.OpencodeDir},
	))

	assertMessageContent(t, env.DB, "opencode:oc-member-b",
		"updated question b", "updated answer b")
}
