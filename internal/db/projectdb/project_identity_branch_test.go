package projectdb

import (
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

func TestSessionGitBranchResolutionFromCheckoutIdentity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)

	t.Run("batch write populates blank git_branch and preserves history across checkout drift", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		wt := "/worktrees/demo/t3-1"
		remote := "git@github.com:org/demo.git"

		obs := coretest.BranchTestObs("agy-1", wt, remote, export.CheckoutBranch, "feat/t3-worktree", now)
		obs.WorktreeRelationship = export.WorktreeLinked
		_, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{coretest.BranchBatchWrite("agy-1", "antigravity-cli", wt, "", obs)})
		require.NoError(t, err)

		got, err := d.GetSession(ctx, "agy-1")
		require.NoError(t, err)
		assert.Equal(t, "feat/t3-worktree", got.GitBranch)

		// Reparse after checkout switch, worktree deletion, and live remote rename.
		for i, next := range []export.ProjectIdentityObservation{
			coretest.BranchTestObs("agy-1", wt, remote, export.CheckoutBranch, "main", now.Add(time.Minute)),
			coretest.BranchTestObs("agy-1", wt, "", export.CheckoutUnknown, "", now.Add(2*time.Minute)),
			coretest.BranchTestObs("agy-1", wt, "git@github.com:org/demo-renamed.git", export.CheckoutBranch, "main", now.Add(3*time.Minute)),
		} {
			_, err = d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{coretest.BranchBatchWrite("agy-1", "antigravity-cli", wt, "", next)})
			require.NoError(t, err, "step %d", i)
			got, err = d.GetSession(ctx, "agy-1")
			require.NoError(t, err)
			assert.Equal(t, "feat/t3-worktree", got.GitBranch, "step %d", i)
		}
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"agy-1"})
		require.NoError(t, err)
		assert.Equal(t, "feat/t3-worktree", snaps["agy-1"].GitBranch)
		assert.Equal(t, export.CheckoutBranch, snaps["agy-1"].CheckoutState)
	})

	t.Run("parser-supplied branch wins and updates on reparse", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		obs := coretest.BranchTestObs("codex-1", "/repos/demo", "", export.CheckoutBranch, "checkout-branch", now)

		for _, branch := range []string{"parser-branch-1", "parser-branch-2"} {
			require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, db.Session{
				ID: "codex-1", Project: "demo", Machine: "local", Agent: "codex", Cwd: "/repos/demo", GitBranch: branch,
			}, obs, "demo"))
			got, err := d.GetSession(ctx, "codex-1")
			require.NoError(t, err)
			assert.Equal(t, branch, got.GitBranch)
		}
	})

	t.Run("detached checkout stays blank across branch switch and source-recorded repair", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		det := coretest.BranchTestObs("agy-det", "/repos/demo", "", export.CheckoutDetached, "", now)
		_, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{coretest.BranchBatchWrite("agy-det", "antigravity-cli", "/repos/demo", "", det)})
		require.NoError(t, err)

		later := coretest.BranchTestObs("agy-det", "/repos/demo", "git@github.com:org/demo.git", export.CheckoutBranch, "main", now.Add(time.Minute))
		later.SourceRecorded = true
		_, err = d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{coretest.BranchBatchWrite("agy-det", "antigravity-cli", "/repos/demo", "", later)})
		require.NoError(t, err)

		got, err := d.GetSession(ctx, "agy-det")
		require.NoError(t, err)
		assert.Empty(t, got.GitBranch)
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"agy-det"})
		require.NoError(t, err)
		assert.Equal(t, export.CheckoutDetached, snaps["agy-det"].CheckoutState)
		assert.Empty(t, snaps["agy-det"].GitBranch)
	})

	t.Run("resolved CheckoutUnknown snapshot adopts newly discovered branch and keeps it", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		remote := "git@github.com:org/demo.git"

		unknownHead := coretest.BranchTestObs("agy-late", "/repos/demo", remote, export.CheckoutUnknown, "", now)
		_, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{coretest.BranchBatchWrite("agy-late", "antigravity-cli", "/repos/demo", "", unknownHead)})
		require.NoError(t, err)

		discovered := coretest.BranchTestObs("agy-late", "/repos/demo", remote, export.CheckoutBranch, "feat/discovered", now.Add(time.Minute))
		_, err = d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{coretest.BranchBatchWrite("agy-late", "antigravity-cli", "/repos/demo", "", discovered)})
		require.NoError(t, err)

		switched := coretest.BranchTestObs("agy-late", "/repos/demo", remote, export.CheckoutBranch, "main", now.Add(2*time.Minute))
		_, err = d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{coretest.BranchBatchWrite("agy-late", "antigravity-cli", "/repos/demo", "", switched)})
		require.NoError(t, err)

		got, err := d.GetSession(ctx, "agy-late")
		require.NoError(t, err)
		assert.Equal(t, "feat/discovered", got.GitBranch)
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"agy-late"})
		require.NoError(t, err)
		assert.Equal(t, "feat/discovered", snaps["agy-late"].GitBranch)
	})

	t.Run("unverified writes preserve recovered branch and empty snapshot project skips unbacked write", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		wt := "/worktrees/demo/t3-1"
		obs := coretest.BranchTestObs("agy-unv", wt, "", export.CheckoutBranch, "feat/keep-me", now)
		_, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{coretest.BranchBatchWrite("agy-unv", "antigravity-cli", wt, "", obs)})
		require.NoError(t, err)

		_, err = d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{
			Session: db.Session{ID: "agy-unv", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: wt},
		}})
		require.NoError(t, err)
		got, err := d.GetSession(ctx, "agy-unv")
		require.NoError(t, err)
		assert.Equal(t, "feat/keep-me", got.GitBranch)

		_, err = d.UpsertSessionPendingContent(ctx, db.Session{
			ID: "agy-unv", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: wt,
		})
		require.NoError(t, err)
		got, err = d.GetSession(ctx, "agy-unv")
		require.NoError(t, err)
		assert.Equal(t, "feat/keep-me", got.GitBranch)

		emptySnap := ""
		write := coretest.BranchBatchWrite("agy-nosnap", "antigravity-cli", "/repos/demo", "",
			coretest.BranchTestObs("agy-nosnap", "/repos/demo", "", export.CheckoutBranch, "feat/unbacked", now))
		write.IdentitySnapshotProject = &emptySnap
		_, err = d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{write})
		require.NoError(t, err)
		nosnap, err := d.GetSession(ctx, "agy-nosnap")
		require.NoError(t, err)
		assert.Empty(t, nosnap.GitBranch)
	})

	t.Run("branch-emitting providers stay blank when parser omits git_branch inside a named checkout", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		for _, tc := range []struct {
			id    string
			agent string
		}{
			{id: "vibe-no-branch", agent: "vibe"},
			{id: "grok-no-branch", agent: "grok"},
			{id: "freebuff-no-branch", agent: "freebuff"},
		} {
			obs := coretest.BranchTestObs(tc.id, "/repos/demo", "", export.CheckoutBranch, "feat/live-checkout", now)
			_, err := d.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{coretest.BranchBatchWrite(tc.id, tc.agent, "/repos/demo", "", obs)})
			require.NoError(t, err)
			got, err := d.GetSession(ctx, tc.id)
			require.NoError(t, err)
			assert.Empty(t, got.GitBranch, tc.agent)
		}
	})

	t.Run("standalone snapshot upsert heals blank git_branch and advances local_modified_at", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		require.NoError(t, d.UpsertSession(ctx, db.Session{
			ID: "inc-1", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/worktrees/demo/t3-inc",
		}))
		require.NoError(t, d.UpsertProjectIdentityObservationWithSnapshotProject(ctx,
			coretest.BranchTestObs("inc-1", "/worktrees/demo/t3-inc", "", export.CheckoutBranch, "feat/incremental", now), "demo"))

		got, err := d.GetSession(ctx, "inc-1")
		require.NoError(t, err)
		assert.Equal(t, "feat/incremental", got.GitBranch)
		var modAt *string
		require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT local_modified_at FROM sessions WHERE id = 'inc-1'`).Scan(&modAt))
		require.NotNil(t, modAt)
		assert.NotEmpty(t, *modAt)
	})
}
