package sync_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type stubOriginMetadataProvider struct {
	sessions   map[string]db.RemoteOriginSessionIdentity
	byFilePath map[string]db.RemoteOriginSessionIdentity
}

func (s stubOriginMetadataProvider) SessionIdentity(rawSessionID string) (db.RemoteOriginSessionIdentity, bool) {
	item, ok := s.sessions[rawSessionID]
	return item, ok
}

func (s stubOriginMetadataProvider) SessionIdentityByFilePath(remoteFilePath string) (db.RemoteOriginSessionIdentity, bool) {
	item, ok := s.byFilePath[remoteFilePath]
	return item, ok
}

func TestRemoteEnginePreservesOriginIdentityAcrossTranscriptUpdates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "collector.db"))
	claudeRoot := filepath.Join(dir, "claude")
	projDir := filepath.Join(claudeRoot, "-work-repo-wt")
	require.NoError(t, os.MkdirAll(projDir, 0o755))

	transcriptPath := filepath.Join(projDir, "sess-1.jsonl")
	initial := testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-07-02T10:00:00Z", "hello from linked worktree", "/work/repo-wt").
		AddClaudeAssistant("2026-07-02T10:00:05Z", "working on it").
		String()
	require.NoError(t, os.WriteFile(transcriptPath, []byte(initial), 0o644))

	provider := stubOriginMetadataProvider{
		sessions: map[string]db.RemoteOriginSessionIdentity{
			"sess-1": {
				SessionID:            "sess-1",
				Project:              "acme-app",
				RootPath:             "/work/repo-wt",
				RepositoryPath:       "/work/acme-app",
				GitRemote:            "https://user:secret@example.com/acme/acme-app.git",
				GitRemoteName:        "origin",
				WorktreeName:         "repo-wt",
				WorktreeRootPath:     "/work/repo-wt",
				WorktreeRelationship: export.WorktreeLinked,
				CheckoutState:        export.CheckoutBranch,
				GitBranch:            "feat/worktree",
				RemoteResolution:     export.ProjectResolutionResolved,
				RemoteCandidateCount: 1,
				ObservedAt:           "2026-07-02T10:00:10Z",
			},
		},
	}

	engine1 := syncpkg.NewEngine(ctx, database, syncpkg.EngineConfig{
		AgentDirs:                         map[parser.AgentType][]string{parser.AgentClaude: {claudeRoot}},
		Machine:                           "devbox",
		IDPrefix:                          "devbox~",
		DisableFilesystemProjectDiscovery: true,
		OriginMetadata:                    provider,
	})
	stats1 := engine1.SyncAll(ctx, nil)
	engine1.Close()
	require.Zero(t, stats1.Failed)

	sess, err := database.GetSession(ctx, "devbox~sess-1")
	require.NoError(t, err)
	assert.Equal(t, "acme-app", sess.Project)

	snaps, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"devbox~sess-1"})
	require.NoError(t, err)
	require.Contains(t, snaps, "devbox~sess-1")
	assert.Equal(t, "acme-app", snaps["devbox~sess-1"].Project)
	assert.Equal(t, "https://example.com/acme/acme-app.git", snaps["devbox~sess-1"].GitRemote)
	assert.Equal(t, export.WorktreeLinked, snaps["devbox~sess-1"].WorktreeRelationship)

	// Simulate a subsequent sync where the transcript grew on the remote,
	// while the remote snapshot did not change (so no OriginMetadata is sent
	// for sess-1). Force-parsing the updated transcript must preserve the
	// resolved repository project rather than regressing to the worktree
	// directory basename ("repo-wt").
	updated := initial + testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-07-02T10:05:00Z", "follow up", "/work/repo-wt").
		AddClaudeAssistant("2026-07-02T10:05:05Z", "done").
		String()
	require.NoError(t, os.WriteFile(transcriptPath, []byte(updated), 0o644))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(transcriptPath, future, future))

	engine2 := syncpkg.NewEngine(ctx, database, syncpkg.EngineConfig{
		AgentDirs:                         map[parser.AgentType][]string{parser.AgentClaude: {claudeRoot}},
		Machine:                           "devbox",
		IDPrefix:                          "devbox~",
		DisableFilesystemProjectDiscovery: true,
	})
	stats2 := engine2.SyncAllForceParse(ctx, nil)
	engine2.Close()
	require.Zero(t, stats2.Failed)

	sessAfter, err := database.GetSession(ctx, "devbox~sess-1")
	require.NoError(t, err)
	assert.Equal(t, "acme-app", sessAfter.Project)

	snapsAfter, err := database.ListSessionProjectIdentitySnapshotsByID(ctx, []string{"devbox~sess-1"})
	require.NoError(t, err)
	assert.Equal(t, "acme-app", snapsAfter["devbox~sess-1"].Project)
	assert.Equal(t, "https://example.com/acme/acme-app.git", snapsAfter["devbox~sess-1"].GitRemote)
}
