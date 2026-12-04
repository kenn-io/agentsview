package sshremote

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/remotesync"
)

func TestServeOriginMetadataOverSSH(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("missing archive returns unavailable without creating files", func(t *testing.T) {
		t.Parallel()
		dataDir := t.TempDir()
		dbPath := filepath.Join(dataDir, "sessions.db")
		cfg := config.Config{DataDir: dataDir, DBPath: dbPath}
		req := serveRequest{
			ProtocolVersion: remotesync.ProtocolVersion,
			OriginMetadata:  &remotesync.OriginMetadataRequest{},
		}
		var out bytes.Buffer
		require.NoError(t, Serve(ctx, OpOriginMetadata, cfg, encodeServeRequest(t, req), &out))

		var resp remotesync.OriginMetadataResponse
		require.NoError(t, json.Unmarshal(decodeServeResponse(t, &out), &resp))
		assert.False(t, resp.Available)
		assert.Empty(t, resp.Sessions)
		assert.NoFileExists(t, dbPath)
	})

	t.Run("populated archive returns full then incremental snapshots", func(t *testing.T) {
		t.Parallel()
		dataDir := t.TempDir()
		dbPath := filepath.Join(dataDir, "sessions.db")
		database := dbtest.OpenTestDBAt(t, dbPath)
		require.NoError(t, database.UpsertSessionWithProjectIdentity(ctx, db.Session{
			ID:      "ssh-sess-1",
			Project: "widgets",
			Machine: "local",
			Agent:   "claude",
			Cwd:     "/work/widgets-wt",
		}, export.ProjectIdentityObservation{
			SessionID:            "ssh-sess-1",
			Project:              "widgets",
			Machine:              "local",
			RootPath:             "/work/widgets-wt",
			RepositoryPath:       "/work/widgets",
			GitRemote:            "git@example.com:acme/widgets.git",
			GitRemoteName:        "origin",
			WorktreeName:         "widgets-wt",
			WorktreeRootPath:     "/work/widgets-wt",
			WorktreeRelationship: export.WorktreeLinked,
			CheckoutState:        export.CheckoutBranch,
			GitBranch:            "main",
			RemoteResolution:     export.ProjectResolutionResolved,
			RemoteCandidateCount: 1,
			ObservedAt:           time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
		}, "widgets"))
		require.NoError(t, database.Close())

		cfg := config.Config{DataDir: dataDir, DBPath: dbPath}
		var out bytes.Buffer
		require.NoError(t, Serve(ctx, OpOriginMetadata, cfg, encodeServeRequest(t, serveRequest{
			ProtocolVersion: remotesync.ProtocolVersion,
			OriginMetadata:  &remotesync.OriginMetadataRequest{},
		}), &out))

		var resp remotesync.OriginMetadataResponse
		require.NoError(t, json.Unmarshal(decodeServeResponse(t, &out), &resp))
		assert.True(t, resp.Available)
		assert.True(t, resp.Full)
		require.Len(t, resp.Sessions, 1)
		assert.Equal(t, "ssh-sess-1", resp.Sessions[0].SessionID)
		assert.Equal(t, "example.com:acme/widgets.git", resp.Sessions[0].GitRemote)
		assert.Equal(t, export.WorktreeLinked, resp.Sessions[0].WorktreeRelationship)

		// Incremental request at current revision returns empty delta.
		var deltaOut bytes.Buffer
		require.NoError(t, Serve(ctx, OpOriginMetadata, cfg, encodeServeRequest(t, serveRequest{
			ProtocolVersion: remotesync.ProtocolVersion,
			OriginMetadata: &remotesync.OriginMetadataRequest{
				DatabaseID:    resp.DatabaseID,
				AfterRevision: resp.Revision,
			},
		}), &deltaOut))

		var deltaResp remotesync.OriginMetadataResponse
		require.NoError(t, json.Unmarshal(decodeServeResponse(t, &deltaOut), &deltaResp))
		assert.True(t, deltaResp.Available)
		assert.False(t, deltaResp.Full)
		assert.Empty(t, deltaResp.Sessions)
	})

	t.Run("unmigrated archive without newer columns still serves saved snapshots", func(t *testing.T) {
		t.Parallel()
		dataDir := t.TempDir()
		dbPath := filepath.Join(dataDir, "sessions.db")
		rawDB, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		_, err = rawDB.ExecContext(ctx, `
			CREATE TABLE archive_metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL);
			INSERT INTO archive_metadata (key, value) VALUES ('database_id', 'unmigrated-db');
			CREATE TABLE sessions (id TEXT PRIMARY KEY, project TEXT NOT NULL, machine TEXT NOT NULL);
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
			INSERT INTO sessions (id, project, machine) VALUES ('old-1', 'legacy-repo', 'local');
			INSERT INTO session_project_identity_snapshots (
				session_id, project, machine, root_path, git_remote, git_remote_name,
				repository_path, worktree_name, worktree_root_path, worktree_relationship,
				checkout_state, git_branch, remote_resolution, remote_candidate_count,
				observed_at, normalized_remote, key_source, key
			) VALUES (
				'old-1', 'legacy-repo', 'local', '/work/legacy-repo',
				'https://example.com/acme/legacy-repo.git', 'origin',
				'/work/legacy-repo', 'legacy-repo', '/work/legacy-repo', 'main',
				'branch', 'main', 'resolved', 1,
				'2026-07-03T09:00:00Z', 'example.com/acme/legacy-repo', 'git_remote', 'k1'
			);
		`)
		require.NoError(t, err)
		require.NoError(t, rawDB.Close())

		cfg := config.Config{DataDir: dataDir, DBPath: dbPath}
		var out bytes.Buffer
		require.NoError(t, Serve(ctx, OpOriginMetadata, cfg, encodeServeRequest(t, serveRequest{
			ProtocolVersion: remotesync.ProtocolVersion,
			OriginMetadata:  &remotesync.OriginMetadataRequest{},
		}), &out))

		var resp remotesync.OriginMetadataResponse
		require.NoError(t, json.Unmarshal(decodeServeResponse(t, &out), &resp))
		assert.True(t, resp.Available)
		assert.True(t, resp.Full)
		require.Len(t, resp.Sessions, 1)
		assert.Equal(t, "old-1", resp.Sessions[0].SessionID)
		assert.Equal(t, "https://example.com/acme/legacy-repo.git", resp.Sessions[0].GitRemote)
	})
}
