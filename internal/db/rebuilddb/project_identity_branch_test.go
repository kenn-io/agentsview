package rebuilddb

import (
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
)

func TestCopySessionMetadataFromReconcilesRebuiltGitBranches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	remote := "git@github.com:org/demo.git"

	oldPath := filepath.Join(t.TempDir(), "old.db")
	oldDB, err := db.Open(ctx, oldPath)
	require.NoError(t, err)
	_, err = oldDB.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{
		coretest.BranchBatchWrite("agy-deleted", "antigravity-cli", "/wt/del", "", coretest.BranchTestObs("agy-deleted", "/wt/del", remote, export.CheckoutBranch, "feat/deleted", now)),
		coretest.BranchBatchWrite("agy-switched", "antigravity-cli", "/repos/demo", "", coretest.BranchTestObs("agy-switched", "/repos/demo", remote, export.CheckoutBranch, "feat/original", now)),
		coretest.BranchBatchWrite("agy-detached", "antigravity-cli", "/repos/demo", "", coretest.BranchTestObs("agy-detached", "/repos/demo", remote, export.CheckoutDetached, "", now)),
		coretest.BranchBatchWrite("agy-unknown-to-branch", "antigravity-cli", "/repos/demo", "", coretest.BranchTestObs("agy-unknown-to-branch", "/repos/demo", remote, export.CheckoutUnknown, "", now)),
		coretest.BranchBatchWrite("agy-renamed", "antigravity-cli", "/repos/demo", "", coretest.BranchTestObs("agy-renamed", "/repos/demo", "git@github.com:org/demo-old.git", export.CheckoutBranch, "feat/before-rename", now)),
		coretest.BranchBatchWrite("codex-detached", "codex", "/repos/demo", "", coretest.BranchTestObs("codex-detached", "/repos/demo", remote, export.CheckoutDetached, "", now)),
		coretest.BranchBatchWrite("codex-resumed", "codex", "/repos/demo", "", coretest.BranchTestObs("codex-resumed", "/repos/demo", remote, export.CheckoutDetached, "", now)),
		coretest.BranchBatchWrite("claude-upgraded", "claude", "/repos/demo", "feat/old-parse", coretest.BranchTestObs("claude-upgraded", "/repos/demo", remote, export.CheckoutBranch, "feat/old-parse", now)),
		coretest.BranchBatchWrite("grok-upgraded", "grok", "/repos/demo", "feat/grok-old", coretest.BranchTestObs("grok-upgraded", "/repos/demo", remote, export.CheckoutBranch, "feat/grok-old", now)),
		coretest.BranchBatchWrite("freebuff-upgraded", "freebuff", "/repos/demo", "feat/freebuff-old", coretest.BranchTestObs("freebuff-upgraded", "/repos/demo", remote, export.CheckoutBranch, "feat/freebuff-old", now)),
	})
	require.NoError(t, err)
	require.NoError(t, oldDB.Close())

	newDB := testDB(t)
	later := now.Add(time.Hour)
	_, err = newDB.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{
		coretest.BranchBatchWrite("agy-deleted", "antigravity-cli", "/wt/del", "", coretest.BranchTestObs("agy-deleted", "/wt/del", "", export.CheckoutUnknown, "", later)),
		coretest.BranchBatchWrite("agy-switched", "antigravity-cli", "/repos/demo", "", coretest.BranchTestObs("agy-switched", "/repos/demo", remote, export.CheckoutBranch, "main", later)),
		coretest.BranchBatchWrite("agy-detached", "antigravity-cli", "/repos/demo", "", coretest.BranchTestObs("agy-detached", "/repos/demo", remote, export.CheckoutBranch, "main", later)),
		coretest.BranchBatchWrite("agy-unknown-to-branch", "antigravity-cli", "/repos/demo", "", coretest.BranchTestObs("agy-unknown-to-branch", "/repos/demo", remote, export.CheckoutBranch, "feat/newly-found", later)),
		coretest.BranchBatchWrite("agy-renamed", "antigravity-cli", "/repos/demo", "", coretest.BranchTestObs("agy-renamed", "/repos/demo", "git@github.com:org/demo-new.git", export.CheckoutBranch, "main", later)),
		coretest.BranchBatchWrite("codex-detached", "codex", "/repos/demo", "", coretest.BranchTestObs("codex-detached", "/repos/demo", remote, export.CheckoutBranch, "main", later)),
		coretest.BranchBatchWrite("codex-resumed", "codex", "/repos/demo", "feat/resumed", coretest.BranchTestObs("codex-resumed", "/repos/demo", remote, export.CheckoutBranch, "feat/resumed", later)),
		coretest.BranchBatchWrite("claude-upgraded", "claude", "/repos/demo", "feat/new-parse", coretest.BranchTestObs("claude-upgraded", "/repos/demo", remote, export.CheckoutBranch, "feat/new-parse", later)),
		coretest.BranchBatchWrite("grok-upgraded", "grok", "/repos/demo", "feat/grok-new", coretest.BranchTestObs("grok-upgraded", "/repos/demo", remote, export.CheckoutBranch, "feat/grok-new", later)),
		coretest.BranchBatchWrite("freebuff-upgraded", "freebuff", "/repos/demo", "feat/freebuff-new", coretest.BranchTestObs("freebuff-upgraded", "/repos/demo", remote, export.CheckoutBranch, "feat/freebuff-new", later)),
	})
	require.NoError(t, err)
	require.NoError(t, newDB.CopySessionMetadataFrom(ctx, oldPath))

	for id, want := range map[string]string{
		"agy-deleted":           "feat/deleted",
		"agy-switched":          "feat/original",
		"agy-detached":          "",
		"agy-unknown-to-branch": "feat/newly-found",
		"agy-renamed":           "feat/before-rename",
		"codex-detached":        "",
		"codex-resumed":         "feat/resumed",
		"claude-upgraded":       "feat/new-parse",
		"grok-upgraded":         "feat/grok-new",
		"freebuff-upgraded":     "feat/freebuff-new",
	} {
		got, err := newDB.GetSession(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, want, got.GitBranch, id)
	}
	snaps, err := projectdb.New(newDB.DB).ListSessionProjectIdentitySnapshotsByID(ctx, []string{
		"agy-detached", "agy-unknown-to-branch", "agy-renamed",
		"codex-detached", "codex-resumed", "claude-upgraded",
	})
	require.NoError(t, err)
	assert.Equal(t, export.CheckoutDetached, snaps["agy-detached"].CheckoutState)
	assert.Empty(t, snaps["agy-detached"].GitBranch)
	assert.Equal(t, export.CheckoutBranch, snaps["agy-unknown-to-branch"].CheckoutState)
	assert.Equal(t, "feat/newly-found", snaps["agy-unknown-to-branch"].GitBranch)
	assert.Equal(t, "github.com:org/demo-new.git", snaps["agy-renamed"].GitRemote)
	assert.Equal(t, "feat/before-rename", snaps["agy-renamed"].GitBranch)
	assert.Equal(t, export.CheckoutDetached, snaps["codex-detached"].CheckoutState)
	assert.Empty(t, snaps["codex-detached"].GitBranch)
	assert.Equal(t, export.CheckoutBranch, snaps["codex-resumed"].CheckoutState)
	assert.Equal(t, "feat/resumed", snaps["codex-resumed"].GitBranch)
	assert.Equal(t, export.CheckoutBranch, snaps["claude-upgraded"].CheckoutState)
	assert.Equal(t, "feat/new-parse", snaps["claude-upgraded"].GitBranch)
}

func TestApplyRemoteOriginMetadataPopulatesBlankSessionGitBranch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	collector := testDB(t)

	require.NoError(t, projectdb.New(collector.DB).UpsertSessionWithProjectIdentity(ctx, db.Session{
		ID: "devbox~agy-remote-1", Project: "demo", Machine: "devbox", Agent: "antigravity-cli", Cwd: "/worktrees/demo/t3-remote",
	}, export.ProjectIdentityObservation{
		SessionID: "devbox~agy-remote-1", Project: "demo", Machine: "devbox",
		RemoteResolution: export.ProjectResolutionUnknown, CheckoutState: export.CheckoutUnknown,
		ObservedAt: time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
	}, "demo"))

	var beforeMarker string
	var beforeUsageRev int64
	require.NoError(t, collector.Reader().QueryRowContext(ctx, `SELECT COALESCE(sync_marker, '') FROM sessions WHERE id = 'devbox~agy-remote-1'`).Scan(&beforeMarker))
	require.NoError(t, collector.Reader().QueryRowContext(ctx, `SELECT COALESCE((SELECT revision FROM usage_session_changes WHERE session_id = 'devbox~agy-remote-1'), 0)`).Scan(&beforeUsageRev))

	applied, err := collector.ApplyRemoteOriginMetadata(ctx, "devbox", RemoteOriginMetadataSnapshot{
		Available: true, DatabaseID: "remote-db-1", Revision: 7, Full: true,
		Sessions: []db.RemoteOriginSessionIdentity{{
			SessionID: "agy-remote-1", Project: "demo", RootPath: "/worktrees/demo/t3-remote", RepositoryPath: "/repos/demo",
			GitRemote: "git@github.com:org/demo.git", GitRemoteName: "origin", WorktreeName: "t3-remote", WorktreeRootPath: "/worktrees/demo/t3-remote",
			WorktreeRelationship: export.WorktreeLinked, CheckoutState: export.CheckoutBranch, GitBranch: "feat/remote-origin-branch",
			RemoteResolution: export.ProjectResolutionResolved, RemoteCandidateCount: 1, ObservedAt: "2026-07-01T10:05:00Z",
		}},
	}, true)
	require.NoError(t, err)
	assert.Equal(t, 1, applied)

	got, err := collector.GetSession(ctx, "devbox~agy-remote-1")
	require.NoError(t, err)
	assert.Equal(t, "feat/remote-origin-branch", got.GitBranch)

	var afterMarker string
	var afterUsageRev int64
	require.NoError(t, collector.Reader().QueryRowContext(ctx, `SELECT COALESCE(sync_marker, '') FROM sessions WHERE id = 'devbox~agy-remote-1'`).Scan(&afterMarker))
	require.NoError(t, collector.Reader().QueryRowContext(ctx, `SELECT revision FROM usage_session_changes WHERE session_id = 'devbox~agy-remote-1'`).Scan(&afterUsageRev))
	assert.Greater(t, afterMarker, beforeMarker)
	assert.Greater(t, afterUsageRev, beforeUsageRev)
}
