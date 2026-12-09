package db

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/export"
)

func TestLoadLocalOriginMetadataFullDeltaAndSanitization(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)

	// Local session with Git remote (including embedded credentials to verify
	// sanitization on export), plus a synced session from another host that must
	// never be re-exported.
	localSess := Session{
		ID:       "sess-local-1",
		Project:  "alpha",
		Machine:  "local",
		Agent:    "claude",
		Cwd:      "/work/alpha-wt",
		FilePath: new("/home/dev/.claude/projects/alpha/sess-local-1.jsonl"),
	}
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, localSess, export.ProjectIdentityObservation{
		SessionID:            localSess.ID,
		Project:              "alpha",
		Machine:              "local",
		RootPath:             "/work/alpha-wt",
		RepositoryPath:       "/work/alpha",
		GitRemote:            "https://user:secret@example.com/acme/alpha.git?token=1#frag",
		GitRemoteName:        "origin",
		WorktreeName:         "alpha-wt",
		WorktreeRootPath:     "/work/alpha-wt",
		WorktreeRelationship: export.WorktreeLinked,
		CheckoutState:        export.CheckoutBranch,
		GitBranch:            "feat/a",
		RemoteResolution:     export.ProjectResolutionResolved,
		RemoteCandidateCount: 1,
		ObservedAt:           time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
	}, "alpha"))

	// Force raw credentials directly into SQLite to prove export sanitizes even
	// legacy dirty rows.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE session_project_identity_snapshots
			SET git_remote = 'https://user:secret@example.com/acme/alpha.git?token=1#frag'
			WHERE session_id = ?`, localSess.ID)
		return err
	}))

	// Synced session from a third host must be excluded.
	thirdHost := Session{
		ID:      "otherhost~sess-99",
		Project: "gamma",
		Machine: "otherhost",
		Agent:   "claude",
		Cwd:     "/work/gamma",
	}
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, thirdHost, export.ProjectIdentityObservation{
		SessionID:        thirdHost.ID,
		Project:          "gamma",
		Machine:          "otherhost",
		RootPath:         "/work/gamma",
		GitRemote:        "https://example.com/acme/gamma.git",
		RemoteResolution: export.ProjectResolutionResolved,
		ObservedAt:       time.Date(2026, 7, 1, 10, 1, 0, 0, time.UTC),
	}, "gamma"))

	// Full load (after zero cursor).
	fullSnap, err := d.LoadLocalOriginMetadata(ctx, RemoteOriginMetadataCursor{}, nil)
	require.NoError(t, err)
	assert.True(t, fullSnap.Available)
	assert.True(t, fullSnap.Full)
	assert.NotEmpty(t, fullSnap.DatabaseID)
	assert.Positive(t, fullSnap.Revision)
	require.Len(t, fullSnap.Sessions, 1)
	assert.Equal(t, "sess-local-1", fullSnap.Sessions[0].SessionID)
	assert.Equal(t, "https://example.com/acme/alpha.git", fullSnap.Sessions[0].GitRemote)
	assert.Equal(t, export.WorktreeLinked, fullSnap.Sessions[0].WorktreeRelationship)
	assert.Equal(t, "/work/alpha", fullSnap.Sessions[0].RepositoryPath)

	// Idle delta at current revision returns zero sessions.
	idleSnap, err := d.LoadLocalOriginMetadata(ctx, RemoteOriginMetadataCursor{
		DatabaseID: fullSnap.DatabaseID,
		Revision:   fullSnap.Revision,
	}, nil)
	require.NoError(t, err)
	assert.True(t, idleSnap.Available)
	assert.False(t, idleSnap.Full)
	assert.Equal(t, fullSnap.Revision, idleSnap.Revision)
	assert.Empty(t, idleSnap.Sessions)

	// New local session advances revision and appears in incremental delta only.
	localSess2 := Session{
		ID:      "sess-local-2",
		Project: "beta",
		Machine: "local",
		Agent:   "codex",
		Cwd:     "/work/beta",
	}
	require.NoError(t, d.UpsertSessionWithProjectIdentity(ctx, localSess2, export.ProjectIdentityObservation{
		SessionID:            localSess2.ID,
		Project:              "beta",
		Machine:              "local",
		RootPath:             "/work/beta",
		RepositoryPath:       "/work/beta",
		GitRemote:            "git@example.com:acme/beta.git",
		GitRemoteName:        "origin",
		WorktreeName:         "beta",
		WorktreeRootPath:     "/work/beta",
		WorktreeRelationship: export.WorktreeMain,
		CheckoutState:        export.CheckoutBranch,
		GitBranch:            "main",
		RemoteResolution:     export.ProjectResolutionResolved,
		RemoteCandidateCount: 1,
		ObservedAt:           time.Date(2026, 7, 1, 11, 0, 0, 0, time.UTC),
	}, "beta"))

	deltaSnap, err := d.LoadLocalOriginMetadata(ctx, RemoteOriginMetadataCursor{
		DatabaseID: fullSnap.DatabaseID,
		Revision:   fullSnap.Revision,
	}, nil)
	require.NoError(t, err)
	assert.True(t, deltaSnap.Available)
	assert.False(t, deltaSnap.Full)
	assert.Greater(t, deltaSnap.Revision, fullSnap.Revision)
	require.Len(t, deltaSnap.Sessions, 1)
	assert.Equal(t, "sess-local-2", deltaSnap.Sessions[0].SessionID)

	// Mismatched database ID or rolled-back revision triggers a full resend.
	mismatchSnap, err := d.LoadLocalOriginMetadata(ctx, RemoteOriginMetadataCursor{
		DatabaseID: "different-db-id",
		Revision:   deltaSnap.Revision,
	}, nil)
	require.NoError(t, err)
	assert.True(t, mismatchSnap.Full)
	assert.Len(t, mismatchSnap.Sessions, 2)

	rollbackSnap, err := d.LoadLocalOriginMetadata(ctx, RemoteOriginMetadataCursor{
		DatabaseID: deltaSnap.DatabaseID,
		Revision:   deltaSnap.Revision + 100,
	}, nil)
	require.NoError(t, err)
	assert.True(t, rollbackSnap.Full)
	assert.Len(t, rollbackSnap.Sessions, 2)
}

func TestLoadLocalOriginMetadataFromPathMissingAndLegacyArchive(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Missing archive returns Available=false without creating a file.
	missingPath := filepath.Join(t.TempDir(), "missing.db")
	snap, err := LoadLocalOriginMetadataFromPath(ctx, missingPath, RemoteOriginMetadataCursor{}, nil)
	require.NoError(t, err)
	assert.False(t, snap.Available)
	assert.NoFileExists(t, missingPath)

	// Older archive missing recorded_git_remote and snapshot_changes still loads
	// cleanly in read-only mode without mutating the database.
	legacyPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open(sqliteArchiveDriverName, legacyPath)
	require.NoError(t, err)
	_, err = rawDB.ExecContext(ctx, `
		CREATE TABLE archive_metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		INSERT INTO archive_metadata (key, value) VALUES ('database_id', 'legacy-db-1');
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			project TEXT NOT NULL,
			machine TEXT NOT NULL,
			file_path TEXT,
			deleted_at TEXT
		);
		CREATE TABLE session_project_identity_snapshots (
			session_id TEXT PRIMARY KEY,
			project TEXT NOT NULL,
			machine TEXT NOT NULL,
			root_path TEXT NOT NULL DEFAULT '',
			git_remote TEXT NOT NULL DEFAULT '',
			git_remote_name TEXT NOT NULL DEFAULT '',
			repository_path TEXT NOT NULL DEFAULT '',
			worktree_name TEXT NOT NULL DEFAULT '',
			worktree_root_path TEXT NOT NULL DEFAULT '',
			worktree_relationship TEXT NOT NULL DEFAULT 'unknown',
			checkout_state TEXT NOT NULL DEFAULT 'unknown',
			git_branch TEXT NOT NULL DEFAULT '',
			remote_resolution TEXT NOT NULL DEFAULT 'unknown',
			remote_candidate_count INTEGER NOT NULL DEFAULT 0,
			observed_at TEXT NOT NULL,
			normalized_remote TEXT NOT NULL DEFAULT '',
			key_source TEXT NOT NULL DEFAULT '',
			key TEXT NOT NULL DEFAULT ''
		);
		INSERT INTO sessions (id, project, machine, file_path)
		VALUES ('legacy-1', 'acme', 'local', '/work/acme/.aider.chat.history.md#0');
		INSERT INTO session_project_identity_snapshots (
			session_id, project, machine, root_path, git_remote, git_remote_name,
			repository_path, worktree_name, worktree_root_path, worktree_relationship,
			checkout_state, git_branch, remote_resolution, remote_candidate_count,
			observed_at, normalized_remote, key_source, key
		) VALUES (
			'legacy-1', 'acme', 'local', '/work/acme',
			'https://tok:sec@example.com/acme/repo.git', 'origin',
			'/work/acme', 'acme', '/work/acme', 'main',
			'branch', 'main', 'resolved', 1,
			'2026-07-01T12:00:00Z', 'example.com/acme/repo', 'git_remote', 'k1'
		);
	`)
	require.NoError(t, err)
	require.NoError(t, rawDB.Close())

	legacySnap, err := LoadLocalOriginMetadataFromPath(ctx, legacyPath, RemoteOriginMetadataCursor{}, nil)
	require.NoError(t, err)
	assert.True(t, legacySnap.Available)
	assert.True(t, legacySnap.Full)
	assert.Equal(t, "legacy-db-1", legacySnap.DatabaseID)
	require.Len(t, legacySnap.Sessions, 1)
	assert.Equal(t, "legacy-1", legacySnap.Sessions[0].SessionID)
	assert.Equal(t, "https://example.com/acme/repo.git", legacySnap.Sessions[0].GitRemote)
	assert.Equal(t, "/work/acme/.aider.chat.history.md#0", legacySnap.Sessions[0].FilePath)
}

func TestApplyRemoteOriginMetadataRespectsOverridesUpdatesSyncMarkerAndMatchesAider(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	collector := testDB(t)

	// 1. Ordinary synced worktree session initially imported with basename label.
	require.NoError(t, collector.UpsertSessionWithProjectIdentity(ctx, Session{
		ID:      "devbox~s1",
		Project: "repo-wt",
		Machine: "devbox",
		Agent:   "claude",
		Cwd:     "/work/repo-wt",
	}, export.ProjectIdentityObservation{
		SessionID:        "devbox~s1",
		Project:          "repo-wt",
		Machine:          "devbox",
		RootPath:         "/work/repo-wt",
		RemoteResolution: export.ProjectResolutionUnknown,
		ObservedAt:       time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
	}, "repo-wt"))

	// 2. Synced session with a collector-side manual project assignment.
	require.NoError(t, collector.UpsertSessionWithProjectIdentity(ctx, Session{
		ID:      "devbox~s2",
		Project: "repo-wt2",
		Machine: "devbox",
		Agent:   "claude",
		Cwd:     "/work/repo-wt2",
	}, export.ProjectIdentityObservation{
		SessionID:        "devbox~s2",
		Project:          "repo-wt2",
		Machine:          "devbox",
		RootPath:         "/work/repo-wt2",
		RemoteResolution: export.ProjectResolutionUnknown,
		ObservedAt:       time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
	}, "repo-wt2"))
	_, err := collector.AssignSessionProject(ctx, "devbox~s2", "manual-override")
	require.NoError(t, err)

	// 3. Synced Aider session whose ID on collector differs from source ID,
	// correlated via rewritten file_path.
	require.NoError(t, collector.UpsertSessionWithProjectIdentity(ctx, Session{
		ID:       "devbox~aider:collector-hash",
		Project:  "aider-dir",
		Machine:  "devbox",
		Agent:    "aider",
		FilePath: new("devbox:/work/aider-repo/.aider.chat.history.md#0"),
	}, export.ProjectIdentityObservation{
		SessionID:        "devbox~aider:collector-hash",
		Project:          "aider-dir",
		Machine:          "devbox",
		RemoteResolution: export.ProjectResolutionUnknown,
		ObservedAt:       time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
	}, "aider-dir"))

	var beforeMarker string
	require.NoError(t, collector.getReader().QueryRowContext(ctx,
		`SELECT sync_marker FROM sessions WHERE id = 'devbox~s1'`,
	).Scan(&beforeMarker))

	applied, err := collector.ApplyRemoteOriginMetadata(ctx, "devbox", RemoteOriginMetadataSnapshot{
		Available:  true,
		DatabaseID: "remote-db-1",
		Revision:   42,
		Full:       true,
		Sessions: []RemoteOriginSessionIdentity{
			{
				SessionID:            "s1",
				Project:              "main-repo",
				RootPath:             "/work/repo-wt",
				RepositoryPath:       "/work/main-repo",
				GitRemote:            "https://user:pass@example.com/acme/main-repo.git",
				GitRemoteName:        "origin",
				WorktreeName:         "repo-wt",
				WorktreeRootPath:     "/work/repo-wt",
				WorktreeRelationship: export.WorktreeLinked,
				CheckoutState:        export.CheckoutBranch,
				GitBranch:            "feat",
				RemoteResolution:     export.ProjectResolutionResolved,
				RemoteCandidateCount: 1,
				ObservedAt:           "2026-07-01T10:05:00Z",
			},
			{
				SessionID:            "s2",
				Project:              "main-repo",
				RootPath:             "/work/repo-wt2",
				RepositoryPath:       "/work/main-repo",
				GitRemote:            "https://example.com/acme/main-repo.git",
				GitRemoteName:        "origin",
				WorktreeName:         "repo-wt2",
				WorktreeRootPath:     "/work/repo-wt2",
				WorktreeRelationship: export.WorktreeLinked,
				RemoteResolution:     export.ProjectResolutionResolved,
				RemoteCandidateCount: 1,
				ObservedAt:           "2026-07-01T10:05:00Z",
			},
			{
				SessionID:            "aider:source-hash",
				FilePath:             "/work/aider-repo/.aider.chat.history.md#0",
				Project:              "aider-repo",
				RootPath:             "/work/aider-repo",
				RepositoryPath:       "/work/aider-repo",
				GitRemote:            "git@example.com:acme/aider-repo.git",
				GitRemoteName:        "origin",
				WorktreeName:         "aider-repo",
				WorktreeRootPath:     "/work/aider-repo",
				WorktreeRelationship: export.WorktreeMain,
				RemoteResolution:     export.ProjectResolutionResolved,
				RemoteCandidateCount: 1,
				ObservedAt:           "2026-07-01T10:05:00Z",
			},
		},
	}, true)
	require.NoError(t, err)
	assert.Equal(t, 3, applied)

	// Cursor persisted atomically.
	cursor, err := collector.LoadRemoteOriginMetadataCursor(ctx, "devbox")
	require.NoError(t, err)
	assert.Equal(t, RemoteOriginMetadataCursor{DatabaseID: "remote-db-1", Revision: 42}, cursor)

	// s1 updated session project, snapshot, sanitized remote, and sync_marker.
	s1, err := collector.GetSession(ctx, "devbox~s1")
	require.NoError(t, err)
	assert.Equal(t, "main-repo", s1.Project)
	var afterMarker string
	require.NoError(t, collector.getReader().QueryRowContext(ctx,
		`SELECT sync_marker FROM sessions WHERE id = 'devbox~s1'`,
	).Scan(&afterMarker))
	assert.NotEqual(t, beforeMarker, afterMarker)

	snaps, err := collector.ListSessionProjectIdentitySnapshotsByID(ctx, []string{
		"devbox~s1", "devbox~s2", "devbox~aider:collector-hash",
	})
	require.NoError(t, err)
	assert.Equal(t, "https://example.com/acme/main-repo.git", snaps["devbox~s1"].GitRemote)
	assert.Equal(t, export.WorktreeLinked, snaps["devbox~s1"].WorktreeRelationship)
	assert.Equal(t, "main-repo", snaps["devbox~s1"].Project)

	// s2 kept manual override on sessions.project while snapshot retained source project.
	s2, err := collector.GetSession(ctx, "devbox~s2")
	require.NoError(t, err)
	assert.Equal(t, "manual_override", s2.Project)
	assert.Equal(t, "main-repo", snaps["devbox~s2"].Project)
	assert.Equal(t, "https://example.com/acme/main-repo.git", snaps["devbox~s2"].GitRemote)

	// Aider session matched via file_path.
	aiderSess, err := collector.GetSession(ctx, "devbox~aider:collector-hash")
	require.NoError(t, err)
	assert.Equal(t, "aider-repo", aiderSess.Project)
	assert.Equal(t, "example.com:acme/aider-repo.git", snaps["devbox~aider:collector-hash"].GitRemote)

	// Re-applying identical metadata is a no-op.
	appliedAgain, err := collector.ApplyRemoteOriginMetadata(ctx, "devbox", RemoteOriginMetadataSnapshot{
		Available:  true,
		DatabaseID: "remote-db-1",
		Revision:   42,
		Sessions: []RemoteOriginSessionIdentity{
			{
				SessionID:            "s1",
				Project:              "main-repo",
				RootPath:             "/work/repo-wt",
				RepositoryPath:       "/work/main-repo",
				GitRemote:            "https://example.com/acme/main-repo.git",
				GitRemoteName:        "origin",
				WorktreeName:         "repo-wt",
				WorktreeRootPath:     "/work/repo-wt",
				WorktreeRelationship: export.WorktreeLinked,
				CheckoutState:        export.CheckoutBranch,
				GitBranch:            "feat",
				RemoteResolution:     export.ProjectResolutionResolved,
				RemoteCandidateCount: 1,
				ObservedAt:           "2026-07-01T10:05:00Z",
			},
		},
	}, true)
	require.NoError(t, err)
	assert.Equal(t, 0, appliedAgain)

	// GetRemoteSessionOriginSnapshotProject returns stored source project.
	storedProj, ok, err := collector.GetRemoteSessionOriginSnapshotProject(ctx, "devbox~s1")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "main-repo", storedProj)
}

func TestApplySourceOriginIdentitiesClearsRemoteInheritedFlag(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	wtPath := "/home/user/.roborev/ci-worktrees/my_app/run-1"

	// Supporting repo causes wt-1 to inherit example.com/org/my-app (remote_inherited=1).
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "devbox",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:            "main-1",
		Project:              "my_app",
		Machine:              "devbox",
		RootPath:             "/workspace/my-app",
		RepositoryPath:       "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-1", Project: "my_app", Machine: "devbox",
		Agent: "codex", Cwd: wtPath,
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID:        "wt-1",
		Project:          "my_app",
		Machine:          "devbox",
		RootPath:         wtPath,
		RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing:  true,
		ObservedAt:       now.Add(time.Minute),
	}))

	var inheritedBefore int
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT remote_inherited FROM session_project_identity_snapshots WHERE session_id = 'wt-1'`,
	).Scan(&inheritedBefore))
	require.Equal(t, 1, inheritedBefore)

	// Authoritative origin metadata supplies the same remote without a recorded URL
	// so the conflict phase below relies on remote_inherited being cleared.
	updated, err := d.ApplySourceOriginIdentities(ctx, "devbox", []RemoteOriginSessionIdentity{{
		SessionID:            "wt-1",
		Project:              "my_app",
		RootPath:             wtPath,
		GitRemote:            "https://example.com/org/my-app.git",
		WorktreeRelationship: export.WorktreeLinked,
		RemoteResolution:     export.ProjectResolutionResolved,
		RemoteCandidateCount: 1,
		ObservedAt:           now.Add(time.Minute).UTC().Format(time.RFC3339Nano),
	}})
	require.NoError(t, err)
	assert.Equal(t, 1, updated)

	var snapInherited, aggInherited int
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT remote_inherited FROM session_project_identity_snapshots WHERE session_id = 'wt-1'`,
	).Scan(&snapInherited))
	assert.Equal(t, 0, snapInherited)
	require.NoError(t, d.getReader().QueryRowContext(ctx, `
		SELECT remote_inherited FROM project_identity_observations
		WHERE project = 'my_app' AND machine = 'devbox' AND root_path = ?`, wtPath,
	).Scan(&aggInherited))
	assert.Equal(t, 0, aggInherited)

	// Conflicting repo arrives: origin-applied snapshot must not be retracted.
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		Project:              "my_app",
		Machine:              "devbox",
		RootPath:             "/workspace/other-my-app",
		RepositoryPath:       "/workspace/other-my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/other/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now.Add(time.Hour),
	}))

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-1"})
	require.NoError(t, err)
	assert.Equal(t, "example.com/org/my-app", snaps["wt-1"].NormalizedRemote)
	assert.Equal(t, export.ProjectResolutionResolved, snaps["wt-1"].RemoteResolution)
}

func TestApplySourceOriginIdentitiesUnknownClearsLocalCheckoutMissing(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	now := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	wtPath := "/home/user/.roborev/ci-worktrees/my_app/run-2"

	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "main-1", Project: "my_app", Machine: "devbox",
		Agent: "claude", Cwd: "/workspace/my-app",
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "main-1", Project: "my_app", Machine: "devbox",
		RootPath: "/workspace/my-app", RepositoryPath: "/workspace/my-app",
		WorktreeRelationship: export.WorktreeMain,
		GitRemote:            "https://example.com/org/my-app.git",
		GitRemoteName:        "origin",
		RemoteResolution:     export.ProjectResolutionResolved,
		ObservedAt:           now,
	}))
	require.NoError(t, d.UpsertSession(ctx, Session{
		ID: "wt-2", Project: "my_app", Machine: "devbox",
		Agent: "codex", Cwd: wtPath,
	}))
	require.NoError(t, d.UpsertProjectIdentityObservation(ctx, export.ProjectIdentityObservation{
		SessionID: "wt-2", Project: "my_app", Machine: "devbox",
		RootPath: wtPath, RemoteResolution: export.ProjectResolutionUnknown,
		CheckoutMissing: true, ObservedAt: now.Add(time.Minute),
	}))

	// Source machine authoritatively reports wt-2 as unknown (no remote).
	// Importing it must clear checkout_missing so reconciliation does not re-borrow.
	updated, err := d.ApplySourceOriginIdentities(ctx, "devbox", []RemoteOriginSessionIdentity{{
		SessionID:        "wt-2",
		Project:          "my_app",
		RootPath:         wtPath,
		WorktreeRootPath: wtPath,
		RemoteResolution: export.ProjectResolutionUnknown,
		ObservedAt:       now.Add(2 * time.Minute).UTC().Format(time.RFC3339Nano),
	}})
	require.NoError(t, err)
	assert.Equal(t, 1, updated)

	var checkoutMissing int
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT checkout_missing FROM session_project_identity_snapshots WHERE session_id = 'wt-2'`,
	).Scan(&checkoutMissing))
	assert.Zero(t, checkoutMissing)

	snaps, err := d.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"wt-2"})
	require.NoError(t, err)
	assert.Empty(t, snaps["wt-2"].NormalizedRemote, "imported authoritative unknown must not re-inherit remote")
	assert.Equal(t, export.ProjectResolutionUnknown, snaps["wt-2"].RemoteResolution)
}
