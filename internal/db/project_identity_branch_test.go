package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/export"
)

func TestSessionGitBranchResolutionFromCheckoutIdentity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("batch write populates blank git_branch and preserves history across checkout drift", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		now := time.Now().UTC().Truncate(time.Second)

		// Initial sync in a linked worktree on feat/t3-worktree: parser omitted GitBranch.
		obs := export.ProjectIdentityObservation{
			SessionID:            "agy-1",
			Project:              "demo",
			Machine:              "local",
			RootPath:             "/worktrees/demo/t3-1",
			RepositoryPath:       "/repos/demo",
			WorktreeRootPath:     "/worktrees/demo/t3-1",
			WorktreeName:         "t3-1",
			WorktreeRelationship: export.WorktreeLinked,
			GitRemoteName:        "origin",
			GitRemote:            "git@github.com:org/demo.git",
			RemoteResolution:     export.ProjectResolutionResolved,
			CheckoutState:        export.CheckoutBranch,
			GitBranch:            "feat/t3-worktree",
			ObservedAt:           now,
		}
		_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{
				ID:      "agy-1",
				Project: "demo",
				Machine: "local",
				Agent:   "antigravity-cli",
				Cwd:     "/worktrees/demo/t3-1",
			},
			IdentityObservation: obs,
		}})
		require.NoError(t, err)

		got, err := d.GetSession(ctx, "agy-1")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "feat/t3-worktree", got.GitBranch)

		// Reparse after checkout switched to main: historical branch must stay.
		switched := obs
		switched.GitBranch = "main"
		switched.ObservedAt = now.Add(time.Minute)
		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{
				ID:      "agy-1",
				Project: "demo",
				Machine: "local",
				Agent:   "antigravity-cli",
				Cwd:     "/worktrees/demo/t3-1",
			},
			IdentityObservation: switched,
		}})
		require.NoError(t, err)

		got, err = d.GetSession(ctx, "agy-1")
		require.NoError(t, err)
		assert.Equal(t, "feat/t3-worktree", got.GitBranch)

		// Reparse after worktree deletion: historical branch must still stay.
		deleted := export.ProjectIdentityObservation{
			SessionID:        "agy-1",
			Project:          "demo",
			Machine:          "local",
			RootPath:         "/worktrees/demo/t3-1",
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutState:    export.CheckoutUnknown,
			GitBranch:        "",
			ObservedAt:       now.Add(2 * time.Minute),
		}
		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{
				ID:      "agy-1",
				Project: "demo",
				Machine: "local",
				Agent:   "antigravity-cli",
				Cwd:     "/worktrees/demo/t3-1",
			},
			IdentityObservation: deleted,
		}})
		require.NoError(t, err)

		got, err = d.GetSession(ctx, "agy-1")
		require.NoError(t, err)
		assert.Equal(t, "feat/t3-worktree", got.GitBranch)

		// Reparse during a live remote rename while checkout sits on main:
		// both session and snapshot must keep the historical branch.
		renamed := obs
		renamed.GitRemote = "git@github.com:org/demo-renamed.git"
		renamed.GitBranch = "main"
		renamed.ObservedAt = now.Add(3 * time.Minute)
		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{
				ID:      "agy-1",
				Project: "demo",
				Machine: "local",
				Agent:   "antigravity-cli",
				Cwd:     "/worktrees/demo/t3-1",
			},
			IdentityObservation: renamed,
		}})
		require.NoError(t, err)

		got, err = d.GetSession(ctx, "agy-1")
		require.NoError(t, err)
		assert.Equal(t, "feat/t3-worktree", got.GitBranch)
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"agy-1"})
		require.NoError(t, err)
		assert.Equal(t, "feat/t3-worktree", snaps["agy-1"].GitBranch)
		assert.Equal(t, export.CheckoutBranch, snaps["agy-1"].CheckoutState)
	})

	t.Run("parser-supplied branch wins and updates on reparse", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		now := time.Now().UTC().Truncate(time.Second)

		obs := export.ProjectIdentityObservation{
			SessionID:        "codex-1",
			Project:          "demo",
			Machine:          "local",
			RootPath:         "/repos/demo",
			RemoteResolution: export.ProjectResolutionResolved,
			CheckoutState:    export.CheckoutBranch,
			GitBranch:        "checkout-branch",
			ObservedAt:       now,
		}
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID:        "codex-1",
			Project:   "demo",
			Machine:   "local",
			Agent:     "codex",
			Cwd:       "/repos/demo",
			GitBranch: "parser-branch-1",
		}, obs, "demo"))

		got, err := d.GetSession(ctx, "codex-1")
		require.NoError(t, err)
		assert.Equal(t, "parser-branch-1", got.GitBranch)

		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID:        "codex-1",
			Project:   "demo",
			Machine:   "local",
			Agent:     "codex",
			Cwd:       "/repos/demo",
			GitBranch: "parser-branch-2",
		}, obs, "demo"))

		got, err = d.GetSession(ctx, "codex-1")
		require.NoError(t, err)
		assert.Equal(t, "parser-branch-2", got.GitBranch)
	})

	t.Run("detached checkout stays blank when checkout later moves to a branch", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		now := time.Now().UTC().Truncate(time.Second)

		detached := export.ProjectIdentityObservation{
			SessionID:        "codex-detached",
			Project:          "demo",
			Machine:          "local",
			RootPath:         "/repos/demo",
			RepositoryPath:   "/repos/demo",
			WorktreeRootPath: "/repos/demo",
			GitRemoteName:    "origin",
			GitRemote:        "git@github.com:org/demo.git",
			RemoteResolution: export.ProjectResolutionResolved,
			CheckoutState:    export.CheckoutDetached,
			GitBranch:        "",
			ObservedAt:       now,
		}
		_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{
				ID:      "codex-detached",
				Project: "demo",
				Machine: "local",
				Agent:   "codex",
				Cwd:     "/repos/demo",
			},
			IdentityObservation: detached,
		}})
		require.NoError(t, err)

		got, err := d.GetSession(ctx, "codex-detached")
		require.NoError(t, err)
		assert.Equal(t, "", got.GitBranch)

		laterBranch := detached
		laterBranch.CheckoutState = export.CheckoutBranch
		laterBranch.GitBranch = "main"
		laterBranch.ObservedAt = now.Add(time.Minute)
		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{
				ID:      "codex-detached",
				Project: "demo",
				Machine: "local",
				Agent:   "codex",
				Cwd:     "/repos/demo",
			},
			IdentityObservation: laterBranch,
		}})
		require.NoError(t, err)

		got, err = d.GetSession(ctx, "codex-detached")
		require.NoError(t, err)
		assert.Equal(t, "", got.GitBranch)
	})

	t.Run("unknown initial checkout adopts later discovered branch", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		now := time.Now().UTC().Truncate(time.Second)

		require.NoError(t, d.UpsertSession(ctx, Session{
			ID:      "agy-late-cwd",
			Project: "demo",
			Machine: "local",
			Agent:   "antigravity-cli",
		}))

		obs := export.ProjectIdentityObservation{
			SessionID:        "agy-late-cwd",
			Project:          "demo",
			Machine:          "local",
			RootPath:         "/worktrees/demo/t3-late",
			RepositoryPath:   "/repos/demo",
			WorktreeRootPath: "/worktrees/demo/t3-late",
			RemoteResolution: export.ProjectResolutionResolved,
			CheckoutState:    export.CheckoutBranch,
			GitBranch:        "feat/late-cwd",
			ObservedAt:       now,
		}
		require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, Session{
			ID:      "agy-late-cwd",
			Project: "demo",
			Machine: "local",
			Agent:   "antigravity-cli",
			Cwd:     "/worktrees/demo/t3-late",
		}, obs, "demo"))

		got, err := d.GetSession(ctx, "agy-late-cwd")
		require.NoError(t, err)
		assert.Equal(t, "feat/late-cwd", got.GitBranch)
	})

	t.Run("standalone project identity upsert heals blank session git_branch and advances sync_marker", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		now := time.Now().UTC().Truncate(time.Second)

		require.NoError(t, d.UpsertSession(ctx, Session{
			ID:      "inc-1",
			Project: "demo",
			Machine: "local",
			Agent:   "antigravity-cli",
			Cwd:     "/worktrees/demo/t3-inc",
		}))
		var beforeMod *string
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT local_modified_at FROM sessions WHERE id = 'inc-1'`).Scan(&beforeMod))
		assert.Nil(t, beforeMod)

		require.NoError(t, d.UpsertProjectIdentityObservationWithSnapshotProject(ctx, export.ProjectIdentityObservation{
			SessionID:        "inc-1",
			Project:          "demo",
			Machine:          "local",
			RootPath:         "/worktrees/demo/t3-inc",
			RemoteResolution: export.ProjectResolutionResolved,
			CheckoutState:    export.CheckoutBranch,
			GitBranch:        "feat/incremental",
			ObservedAt:       now,
		}, "demo"))

		got, err := d.GetSession(ctx, "inc-1")
		require.NoError(t, err)
		assert.Equal(t, "feat/incremental", got.GitBranch)

		var afterMod *string
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT local_modified_at FROM sessions WHERE id = 'inc-1'`).Scan(&afterMod))
		require.NotNil(t, afterMod)
		assert.NotEmpty(t, *afterMod)
	})
}

func TestBackfillSessionGitBranchFromSnapshotsOnOpenAndDeferredMaintenance(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	seedLegacyArchive := func(t *testing.T) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "sessions.db")
		d, err := Open(ctx, path)
		require.NoError(t, err)

		require.NoError(t, d.UpsertSession(ctx, Session{
			ID:      "agy-legacy",
			Project: "demo",
			Machine: "local",
			Agent:   "antigravity-cli",
			Cwd:     "/worktrees/demo/t3-legacy",
		}))
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID:        "claude-explicit",
			Project:   "demo",
			Machine:   "local",
			Agent:     "claude",
			Cwd:       "/repos/demo",
			GitBranch: "feat/claude",
		}))
		require.NoError(t, d.UpsertSession(ctx, Session{
			ID:      "codex-detached",
			Project: "demo",
			Machine: "local",
			Agent:   "codex",
			Cwd:     "/repos/demo",
		}))

		// Simulate pre-fix state: snapshot has the checkout branch while
		// sessions.git_branch is still blank and the backfill marker is absent.
		_, err = d.getWriter().ExecContext(ctx, `
			UPDATE session_project_identity_snapshots
			SET checkout_state = 'branch', git_branch = 'feat/recovered-from-snapshot',
			    remote_resolution = 'resolved'
			WHERE session_id = 'agy-legacy';
			UPDATE session_project_identity_snapshots
			SET checkout_state = 'detached', git_branch = '',
			    remote_resolution = 'resolved'
			WHERE session_id = 'codex-detached';
			UPDATE sessions
			SET git_branch = '', local_modified_at = NULL
			WHERE id IN ('agy-legacy', 'codex-detached');
			DELETE FROM stats WHERE key = ?`, sessionGitBranchBackfillStatsKey)
		require.NoError(t, err)
		require.NoError(t, d.Close())
		return path
	}

	t.Run("eager Open backfills blank git_branch and marks done", func(t *testing.T) {
		t.Parallel()
		path := seedLegacyArchive(t)

		d, err := Open(ctx, path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = d.Close() })

		agy, err := d.GetSession(ctx, "agy-legacy")
		require.NoError(t, err)
		assert.Equal(t, "feat/recovered-from-snapshot", agy.GitBranch)

		claude, err := d.GetSession(ctx, "claude-explicit")
		require.NoError(t, err)
		assert.Equal(t, "feat/claude", claude.GitBranch)

		detached, err := d.GetSession(ctx, "codex-detached")
		require.NoError(t, err)
		assert.Equal(t, "", detached.GitBranch)

		var modAt *string
		var syncMarker string
		var usageRev int64
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT local_modified_at, COALESCE(sync_marker, '') FROM sessions WHERE id = 'agy-legacy'`).Scan(&modAt, &syncMarker))
		require.NotNil(t, modAt)
		assert.NotEmpty(t, *modAt)
		assert.NotEmpty(t, syncMarker)
		require.NoError(t, d.getReader().QueryRowContext(ctx,
			`SELECT revision FROM usage_session_changes WHERE session_id = 'agy-legacy'`).Scan(&usageRev))
		assert.Positive(t, usageRev)
	})

	t.Run("daemon open queues and drains backfill in RunDeferredMaintenance", func(t *testing.T) {
		t.Parallel()
		path := seedLegacyArchive(t)

		daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = daemon.Close() })

		assert.True(t, daemon.DeferredMaintenancePending())
		require.NoError(t, daemon.RunDeferredMaintenance(ctx))
		assert.False(t, daemon.DeferredMaintenancePending())

		agy, err := daemon.GetSession(ctx, "agy-legacy")
		require.NoError(t, err)
		assert.Equal(t, "feat/recovered-from-snapshot", agy.GitBranch)

		needed, err := daemon.deferredMaintenanceNeededLocked(ctx, daemon.getWriter())
		require.NoError(t, err)
		assert.False(t, needed)
	})
}

func TestCopySessionMetadataFromRestoresSnapshotGitBranch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	oldPath := filepath.Join(t.TempDir(), "old.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)

	_, err = oldDB.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session: Session{
			ID:      "agy-rebuilt",
			Project: "demo",
			Machine: "local",
			Agent:   "antigravity-cli",
			Cwd:     "/worktrees/demo/deleted-worktree",
		},
		IdentityObservation: export.ProjectIdentityObservation{
			SessionID:            "agy-rebuilt",
			Project:              "demo",
			Machine:              "local",
			RootPath:             "/worktrees/demo/deleted-worktree",
			RepositoryPath:       "/repos/demo",
			WorktreeRootPath:     "/worktrees/demo/deleted-worktree",
			WorktreeRelationship: export.WorktreeLinked,
			RemoteResolution:     export.ProjectResolutionResolved,
			CheckoutState:        export.CheckoutBranch,
			GitBranch:            "feat/deleted-before-rebuild",
			ObservedAt:           now,
		},
	}})
	require.NoError(t, err)
	require.NoError(t, oldDB.Close())

	// Simulate a fresh rebuild where the worktree is gone so fresh parse wrote git_branch=''.
	newDB := testDB(t)
	_, err = newDB.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
		Session: Session{
			ID:      "agy-rebuilt",
			Project: "demo",
			Machine: "local",
			Agent:   "antigravity-cli",
			Cwd:     "/worktrees/demo/deleted-worktree",
		},
		IdentityObservation: export.ProjectIdentityObservation{
			SessionID:        "agy-rebuilt",
			Project:          "demo",
			Machine:          "local",
			RootPath:         "/worktrees/demo/deleted-worktree",
			RemoteResolution: export.ProjectResolutionUnknown,
			CheckoutState:    export.CheckoutUnknown,
			GitBranch:        "",
			ObservedAt:       now.Add(time.Hour),
		},
	}})
	require.NoError(t, err)

	require.NoError(t, newDB.CopySessionMetadataFrom(ctx, oldPath))

	got, err := newDB.GetSession(ctx, "agy-rebuilt")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "feat/deleted-before-rebuild", got.GitBranch)
}

func TestCopySessionMetadataFromReconcilesSwitchedDetachedRenamedAndParserBranches(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	oldPath := filepath.Join(t.TempDir(), "old.db")
	oldDB, err := Open(ctx, oldPath)
	require.NoError(t, err)
	now := time.Now().UTC().Truncate(time.Second)

	_, err = oldDB.WriteSessionBatchContext(ctx, []SessionBatchWrite{
		{
			Session: Session{ID: "agy-switched", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/repos/demo"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "agy-switched", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				GitRemoteName: "origin", GitRemote: "git@github.com:org/demo.git",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutBranch, GitBranch: "feat/original", ObservedAt: now,
			},
		},
		{
			Session: Session{ID: "codex-detached", Project: "demo", Machine: "local", Agent: "codex", Cwd: "/repos/demo"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "codex-detached", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				GitRemoteName: "origin", GitRemote: "git@github.com:org/demo.git",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutDetached, GitBranch: "", ObservedAt: now,
			},
		},
		{
			Session: Session{ID: "agy-renamed", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/repos/demo"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "agy-renamed", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				GitRemoteName: "origin", GitRemote: "git@github.com:org/demo-old.git",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutBranch, GitBranch: "feat/before-rename", ObservedAt: now,
			},
		},
		{
			Session: Session{ID: "claude-upgraded", Project: "demo", Machine: "local", Agent: "claude", Cwd: "/repos/demo", GitBranch: "feat/old-parse"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "claude-upgraded", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				GitRemoteName: "origin", GitRemote: "git@github.com:org/demo.git",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutBranch, GitBranch: "feat/old-parse", ObservedAt: now,
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, oldDB.Close())

	// Fresh rebuild sees checkout moved to main and remote renamed for agy-renamed,
	// while claude's parser emits a newly upgraded branch.
	newDB := testDB(t)
	_, err = newDB.WriteSessionBatchContext(ctx, []SessionBatchWrite{
		{
			Session: Session{ID: "agy-switched", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/repos/demo"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "agy-switched", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				GitRemoteName: "origin", GitRemote: "git@github.com:org/demo.git",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutBranch, GitBranch: "main", ObservedAt: now.Add(time.Hour),
			},
		},
		{
			Session: Session{ID: "codex-detached", Project: "demo", Machine: "local", Agent: "codex", Cwd: "/repos/demo"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "codex-detached", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				GitRemoteName: "origin", GitRemote: "git@github.com:org/demo.git",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutBranch, GitBranch: "main", ObservedAt: now.Add(time.Hour),
			},
		},
		{
			Session: Session{ID: "agy-renamed", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/repos/demo"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "agy-renamed", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				GitRemoteName: "origin", GitRemote: "git@github.com:org/demo-new.git",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutBranch, GitBranch: "main", ObservedAt: now.Add(time.Hour),
			},
		},
		{
			Session: Session{ID: "claude-upgraded", Project: "demo", Machine: "local", Agent: "claude", Cwd: "/repos/demo", GitBranch: "feat/new-parse"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "claude-upgraded", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				GitRemoteName: "origin", GitRemote: "git@github.com:org/demo.git",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutBranch, GitBranch: "feat/new-parse", ObservedAt: now.Add(time.Hour),
			},
		},
	})
	require.NoError(t, err)

	require.NoError(t, newDB.CopySessionMetadataFrom(ctx, oldPath))

	switched, err := newDB.GetSession(ctx, "agy-switched")
	require.NoError(t, err)
	assert.Equal(t, "feat/original", switched.GitBranch)

	detached, err := newDB.GetSession(ctx, "codex-detached")
	require.NoError(t, err)
	assert.Equal(t, "", detached.GitBranch)

	renamed, err := newDB.GetSession(ctx, "agy-renamed")
	require.NoError(t, err)
	assert.Equal(t, "feat/before-rename", renamed.GitBranch)
	snaps, err := newDB.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"agy-renamed"})
	require.NoError(t, err)
	assert.Equal(t, "github.com:org/demo-new.git", snaps["agy-renamed"].GitRemote)
	assert.Equal(t, "feat/before-rename", snaps["agy-renamed"].GitBranch)

	upgraded, err := newDB.GetSession(ctx, "claude-upgraded")
	require.NoError(t, err)
	assert.Equal(t, "feat/new-parse", upgraded.GitBranch)
}

func TestApplyRemoteOriginMetadataPopulatesBlankSessionGitBranch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	collector := testDB(t)

	// Remote branchless session imported before its origin identity arrived.
	require.NoError(t, collector.UpsertSessionWithProjectIdentity(ctx, Session{
		ID:      "devbox~agy-remote-1",
		Project: "demo",
		Machine: "devbox",
		Agent:   "antigravity-cli",
		Cwd:     "/home/dev/.t3code/worktrees/demo/t3-remote",
	}, export.ProjectIdentityObservation{
		SessionID:        "devbox~agy-remote-1",
		Project:          "demo",
		Machine:          "devbox",
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutState:    export.CheckoutUnknown,
		ObservedAt:       time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
	}, "demo"))

	var beforeMarker string
	var beforeUsageRev int64
	require.NoError(t, collector.getReader().QueryRowContext(ctx,
		`SELECT COALESCE(sync_marker, '') FROM sessions WHERE id = 'devbox~agy-remote-1'`).Scan(&beforeMarker))
	require.NoError(t, collector.getReader().QueryRowContext(ctx,
		`SELECT COALESCE((SELECT revision FROM usage_session_changes WHERE session_id = 'devbox~agy-remote-1'), 0)`).Scan(&beforeUsageRev))

	// Apply origin metadata with an unchanged project label so only branch/identity arrives.
	applied, err := collector.ApplyRemoteOriginMetadata(ctx, "devbox", RemoteOriginMetadataSnapshot{
		Available:  true,
		DatabaseID: "remote-db-1",
		Revision:   7,
		Full:       true,
		Sessions: []RemoteOriginSessionIdentity{{
			SessionID:            "agy-remote-1",
			Project:              "demo",
			RootPath:             "/home/dev/.t3code/worktrees/demo/t3-remote",
			RepositoryPath:       "/home/dev/src/demo",
			GitRemote:            "git@github.com:org/demo.git",
			GitRemoteName:        "origin",
			WorktreeName:         "t3-remote",
			WorktreeRootPath:     "/home/dev/.t3code/worktrees/demo/t3-remote",
			WorktreeRelationship: export.WorktreeLinked,
			CheckoutState:        export.CheckoutBranch,
			GitBranch:            "feat/remote-origin-branch",
			RemoteResolution:     export.ProjectResolutionResolved,
			RemoteCandidateCount: 1,
			ObservedAt:           "2026-07-01T10:05:00Z",
		}},
	}, true)
	require.NoError(t, err)
	assert.Equal(t, 1, applied)

	got, err := collector.GetSession(ctx, "devbox~agy-remote-1")
	require.NoError(t, err)
	assert.Equal(t, "feat/remote-origin-branch", got.GitBranch)

	var afterMarker string
	var afterUsageRev int64
	require.NoError(t, collector.getReader().QueryRowContext(ctx,
		`SELECT COALESCE(sync_marker, '') FROM sessions WHERE id = 'devbox~agy-remote-1'`).Scan(&afterMarker))
	require.NoError(t, collector.getReader().QueryRowContext(ctx,
		`SELECT revision FROM usage_session_changes WHERE session_id = 'devbox~agy-remote-1'`).Scan(&afterUsageRev))
	assert.Greater(t, afterMarker, beforeMarker)
	assert.Greater(t, afterUsageRev, beforeUsageRev)
}

func TestSessionGitBranchPreservedAcrossUnverifiedWritesAndSnapshotTransitions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("writes without IdentityObservation preserve recovered branch", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		now := time.Now().UTC().Truncate(time.Second)

		_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{ID: "agy-unverified", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/worktrees/demo/t3-1"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "agy-unverified", Project: "demo", Machine: "local",
				RootPath: "/worktrees/demo/t3-1", RepositoryPath: "/repos/demo", WorktreeRootPath: "/worktrees/demo/t3-1",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutBranch, GitBranch: "feat/keep-me", ObservedAt: now,
			},
		}})
		require.NoError(t, err)

		// Batch write with zero IdentityObservation (e.g. sourceIdentityUnverified).
		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{ID: "agy-unverified", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/worktrees/demo/t3-1"},
		}})
		require.NoError(t, err)
		got, err := d.GetSession(ctx, "agy-unverified")
		require.NoError(t, err)
		assert.Equal(t, "feat/keep-me", got.GitBranch)

		// UpsertSessionPendingContent without IdentityObservation.
		_, err = d.UpsertSessionPendingContent(ctx, Session{
			ID: "agy-unverified", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/worktrees/demo/t3-1",
		})
		require.NoError(t, err)
		got, err = d.GetSession(ctx, "agy-unverified")
		require.NoError(t, err)
		assert.Equal(t, "feat/keep-me", got.GitBranch)
	})

	t.Run("resolved snapshot with CheckoutUnknown records newly discovered branch and keeps it", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		now := time.Now().UTC().Truncate(time.Second)

		// First write: resolved remote but HEAD was unreadable (CheckoutUnknown).
		_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{ID: "agy-late-head", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/repos/demo"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "agy-late-head", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				GitRemoteName: "origin", GitRemote: "git@github.com:org/demo.git",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutUnknown, GitBranch: "", ObservedAt: now,
			},
		}})
		require.NoError(t, err)

		// Second write: HEAD becomes readable on feat/discovered.
		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{ID: "agy-late-head", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/repos/demo"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "agy-late-head", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				GitRemoteName: "origin", GitRemote: "git@github.com:org/demo.git",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutBranch, GitBranch: "feat/discovered", ObservedAt: now.Add(time.Minute),
			},
		}})
		require.NoError(t, err)

		got, err := d.GetSession(ctx, "agy-late-head")
		require.NoError(t, err)
		assert.Equal(t, "feat/discovered", got.GitBranch)
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"agy-late-head"})
		require.NoError(t, err)
		assert.Equal(t, export.CheckoutBranch, snaps["agy-late-head"].CheckoutState)
		assert.Equal(t, "feat/discovered", snaps["agy-late-head"].GitBranch)

		// Third write after checkout switches to main: both session and snapshot stay feat/discovered.
		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{ID: "agy-late-head", Project: "demo", Machine: "local", Agent: "antigravity-cli", Cwd: "/repos/demo"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "agy-late-head", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				GitRemoteName: "origin", GitRemote: "git@github.com:org/demo.git",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutBranch, GitBranch: "main", ObservedAt: now.Add(2 * time.Minute),
			},
		}})
		require.NoError(t, err)

		got, err = d.GetSession(ctx, "agy-late-head")
		require.NoError(t, err)
		assert.Equal(t, "feat/discovered", got.GitBranch)
		snaps, err = d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"agy-late-head"})
		require.NoError(t, err)
		assert.Equal(t, "feat/discovered", snaps["agy-late-head"].GitBranch)
	})

	t.Run("source-recorded remote repair preserves historical detached checkout state", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		now := time.Now().UTC().Truncate(time.Second)

		_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{ID: "codex-det-repair", Project: "demo", Machine: "local", Agent: "codex", Cwd: "/repos/demo"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "codex-det-repair", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutDetached, GitBranch: "", ObservedAt: now,
			},
		}})
		require.NoError(t, err)

		// Source-recorded remote repair arrives while live checkout sits on main.
		_, err = d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{ID: "codex-det-repair", Project: "demo", Machine: "local", Agent: "codex", Cwd: "/repos/demo"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "codex-det-repair", Project: "demo", Machine: "local",
				RootPath: "/repos/demo", RepositoryPath: "/repos/demo", WorktreeRootPath: "/repos/demo",
				GitRemote: "git@github.com:org/demo.git", SourceRecorded: true,
				RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState:    export.CheckoutBranch, GitBranch: "main", ObservedAt: now.Add(time.Minute),
			},
		}})
		require.NoError(t, err)

		got, err := d.GetSession(ctx, "codex-det-repair")
		require.NoError(t, err)
		assert.Equal(t, "", got.GitBranch)
		snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"codex-det-repair"})
		require.NoError(t, err)
		assert.Equal(t, export.CheckoutDetached, snaps["codex-det-repair"].CheckoutState)
		assert.Equal(t, "", snaps["codex-det-repair"].GitBranch)
	})

	t.Run("empty IdentitySnapshotProject does not write unbacked git_branch", func(t *testing.T) {
		t.Parallel()
		d := testDB(t)
		now := time.Now().UTC().Truncate(time.Second)
		emptySnapProject := ""

		_, err := d.WriteSessionBatchContext(ctx, []SessionBatchWrite{{
			Session: Session{ID: "agy-no-snap", Project: "mapped", Machine: "local", Agent: "antigravity-cli", Cwd: "/repos/demo"},
			IdentityObservation: export.ProjectIdentityObservation{
				SessionID: "agy-no-snap", Project: "mapped", Machine: "local",
				RootPath: "/repos/demo", RemoteResolution: export.ProjectResolutionResolved,
				CheckoutState: export.CheckoutBranch, GitBranch: "feat/unbacked", ObservedAt: now,
			},
			IdentitySnapshotProject: &emptySnapProject,
		}})
		require.NoError(t, err)

		got, err := d.GetSession(ctx, "agy-no-snap")
		require.NoError(t, err)
		assert.Equal(t, "", got.GitBranch)
	})
}
