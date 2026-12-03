package sshremote

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestServeOriginMetadataOverSSH(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	mainRepo := filepath.Join(root, "code", "demo-app")
	require.NoError(t, os.MkdirAll(filepath.Join(mainRepo, ".git", "worktrees", "feat-ssh"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(mainRepo, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/example/demo-app.git\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(filepath.Join(mainRepo, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(mainRepo, ".git", "worktrees", "feat-ssh", "commondir"), []byte("../..\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(mainRepo, ".git", "worktrees", "feat-ssh", "HEAD"), []byte("ref: refs/heads/feat/ssh\n"), 0o644))

	worktreeDir := filepath.Join(root, "worktrees", "feat-ssh")
	require.NoError(t, os.MkdirAll(worktreeDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(worktreeDir, ".git"),
		[]byte("gitdir: "+filepath.Join(mainRepo, ".git", "worktrees", "feat-ssh")+"\n"),
		0o644,
	))

	claudeDir := filepath.Join(root, "claude-projects")
	const sessionID = "019eb791-cf7d-75c1-8439-9ed74c1229cc"
	sessionPath := filepath.Join(claudeDir, "wt", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
	require.NoError(t, os.WriteFile(sessionPath, []byte(testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("ssh test", "2026-07-28T12:00:00Z", worktreeDir),
	)), 0o644))

	t.Run("targets advertise origin metadata capability", func(t *testing.T) {
		cfg := config.Config{
			DataDir:   root,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		}
		var out bytes.Buffer
		err := Serve(t.Context(), OpTargets, cfg, encodeServeRequest(t, serveRequest{
			ProtocolVersion: remotesync.ProtocolVersion,
		}), &out)
		require.NoError(t, err)
		var targets remotesync.TargetSet
		require.NoError(t, json.Unmarshal(decodeServeResponse(t, &out), &targets))
		assert.True(t, targets.OriginMetadata)
	})

	t.Run("without remote DB probes live paths and never creates DB", func(t *testing.T) {
		missingDB := filepath.Join(root, "never-created.db")
		cfg := config.Config{
			DataDir:   root,
			DBPath:    missingDB,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		}
		var out bytes.Buffer
		err := Serve(t.Context(), OpOriginMetadata, cfg, encodeServeRequest(t, serveRequest{
			ProtocolVersion: remotesync.ProtocolVersion,
			OriginMetadata:  &remotesync.OriginMetadataRequest{Paths: []string{worktreeDir}},
		}), &out)
		require.NoError(t, err)
		var resp remotesync.OriginMetadataResponse
		require.NoError(t, json.Unmarshal(decodeServeResponse(t, &out), &resp))
		assert.False(t, resp.HasDB)
		require.Len(t, resp.PathIdentities, 1)
		assert.Equal(t, "demo_app", resp.PathIdentities[0].Project)
		assert.Equal(t, "https://github.com/example/demo-app.git", resp.PathIdentities[0].GitRemote)
		assert.Equal(t, export.WorktreeLinked, resp.PathIdentities[0].WorktreeRelationship)
		assert.Equal(t, mainRepo, resp.PathIdentities[0].RepositoryPath)

		_, statErr := os.Stat(missingDB)
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("with remote DB serves local origin sessions read-only", func(t *testing.T) {
		dbPath := filepath.Join(root, "remote-ssh.db")
		remoteDB := dbtest.OpenTestDBAt(t, dbPath)
		engine := syncpkg.NewEngine(t.Context(), remoteDB, syncpkg.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
			Machine:   "local",
		})
		stats := engine.SyncAll(t.Context(), nil)
		engine.Close()
		require.Equal(t, 1, stats.Synced)

		cfg := config.Config{
			DataDir:   root,
			DBPath:    dbPath,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		}
		var out bytes.Buffer
		err := Serve(t.Context(), OpOriginMetadata, cfg, encodeServeRequest(t, serveRequest{
			ProtocolVersion: remotesync.ProtocolVersion,
			OriginMetadata:  &remotesync.OriginMetadataRequest{},
		}), &out)
		require.NoError(t, err)
		var resp remotesync.OriginMetadataResponse
		require.NoError(t, json.Unmarshal(decodeServeResponse(t, &out), &resp))
		assert.True(t, resp.HasDB)
		assert.True(t, resp.Full)
		require.Len(t, resp.Sessions, 1)
		assert.Equal(t, sessionID, resp.Sessions[0].SessionID)
		assert.Equal(t, "demo_app", resp.Sessions[0].Project)
		assert.Equal(t, "https://github.com/example/demo-app.git", resp.Sessions[0].GitRemote)
		assert.Equal(t, export.WorktreeLinked, resp.Sessions[0].WorktreeRelationship)
	})
}
