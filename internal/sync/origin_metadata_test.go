package sync

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type stubOriginMetadataProvider struct {
	sessions map[string]db.RemoteOriginSessionIdentity
	paths    map[string]db.RemoteOriginPathIdentity
	touches  map[string][]export.ProjectReference
}

func (s stubOriginMetadataProvider) SessionIdentity(rawSessionID string) (db.RemoteOriginSessionIdentity, bool) {
	item, ok := s.sessions[rawSessionID]
	return item, ok
}

func (s stubOriginMetadataProvider) PathIdentity(remotePath string) (db.RemoteOriginPathIdentity, bool) {
	item, ok := s.paths[remotePath]
	return item, ok
}

func (s stubOriginMetadataProvider) ToolCallTouches(
	rawSessionID string,
	ordinal, callIndex int,
	toolUseID string,
) ([]export.ProjectReference, bool) {
	key := rawSessionID + ":" + toolUseID
	refs, ok := s.touches[key]
	return refs, ok
}

func TestResolveLocalPathIdentity(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	mainRepo := filepath.Join(root, "code", "demo-app")
	require.NoError(t, os.MkdirAll(filepath.Join(mainRepo, ".git", "worktrees", "feat-auth"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(mainRepo, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/example/demo-app.git\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(mainRepo, ".git", "HEAD"),
		[]byte("ref: refs/heads/main\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(mainRepo, ".git", "worktrees", "feat-auth", "commondir"),
		[]byte("../..\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(mainRepo, ".git", "worktrees", "feat-auth", "HEAD"),
		[]byte("ref: refs/heads/feat/auth\n"),
		0o644,
	))
	require.NoError(t, os.MkdirAll(filepath.Join(mainRepo, "pkg"), 0o755))
	nestedFile := filepath.Join(mainRepo, "pkg", "handler.go")
	require.NoError(t, os.WriteFile(nestedFile, []byte("package pkg\n"), 0o644))

	worktreeDir := filepath.Join(root, "worktrees", "feat-auth")
	require.NoError(t, os.MkdirAll(worktreeDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(worktreeDir, ".git"),
		[]byte("gitdir: "+filepath.Join(mainRepo, ".git", "worktrees", "feat-auth")+"\n"),
		0o644,
	))

	plainDir := filepath.Join(root, "notes")
	require.NoError(t, os.MkdirAll(plainDir, 0o755))

	t.Run("main checkout and file inside checkout", func(t *testing.T) {
		got, ok := ResolveLocalPathIdentity(nestedFile, true, nil)
		require.True(t, ok)
		assert.True(t, got.IsGitRepo)
		assert.Equal(t, mainRepo, got.RootPath)
		assert.Equal(t, mainRepo, got.RepositoryPath)
		assert.Equal(t, "https://github.com/example/demo-app.git", got.GitRemote)
		assert.Equal(t, "origin", got.GitRemoteName)
		assert.Equal(t, export.WorktreeMain, got.WorktreeRelationship)
		assert.Equal(t, export.CheckoutBranch, got.CheckoutState)
		assert.Equal(t, "main", got.GitBranch)
		assert.Equal(t, "demo_app", got.Project)
	})

	t.Run("linked worktree attributes to main repository", func(t *testing.T) {
		got, ok := ResolveLocalPathIdentity(worktreeDir, true, nil)
		require.True(t, ok)
		assert.True(t, got.IsGitRepo)
		assert.Equal(t, worktreeDir, got.RootPath)
		assert.Equal(t, mainRepo, got.RepositoryPath)
		assert.Equal(t, worktreeDir, got.WorktreeRootPath)
		assert.Equal(t, "feat-auth", got.WorktreeName)
		assert.Equal(t, export.WorktreeLinked, got.WorktreeRelationship)
		assert.Equal(t, export.CheckoutBranch, got.CheckoutState)
		assert.Equal(t, "feat/auth", got.GitBranch)
		assert.Equal(t, "https://github.com/example/demo-app.git", got.GitRemote)
		assert.Equal(t, "demo_app", got.Project)
	})

	t.Run("worktree rule overrides project name", func(t *testing.T) {
		mappings := []db.WorktreeProjectMapping{{
			Machine:    "local",
			PathPrefix: filepath.Join(root, "worktrees"),
			Layout:     "explicit",
			Project:    "custom_app",
			Enabled:    true,
		}}
		got, ok := ResolveLocalPathIdentity(worktreeDir, true, mappings)
		require.True(t, ok)
		assert.Equal(t, "custom_app", got.Project)
	})

	t.Run("plain directory returns non-git identity", func(t *testing.T) {
		got, ok := ResolveLocalPathIdentity(plainDir, true, nil)
		require.True(t, ok)
		assert.False(t, got.IsGitRepo)
		assert.Equal(t, plainDir, got.RootPath)
		assert.Equal(t, "notes", got.Project)
	})

	t.Run("deleted path outside git does not inherit parent directory", func(t *testing.T) {
		missing := filepath.Join(root, "worktrees", "deleted-wt")
		_, ok := ResolveLocalPathIdentity(missing, true, nil)
		assert.False(t, ok)
	})
}

func TestEngineAppliesOriginMetadataWithoutLocalFilesystemDiscovery(t *testing.T) {
	// Place a decoy local Git checkout at the exact same path as the remote
	// session cwd to verify DisableFilesystemProjectDiscovery + OriginMetadata
	// never probes the collector's local filesystem.
	decoyRoot := filepath.Join(t.TempDir(), "remote-wt")
	require.NoError(t, os.MkdirAll(filepath.Join(decoyRoot, ".git"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(decoyRoot, ".git", "config"),
		[]byte("[remote \"origin\"]\n\turl = https://github.com/example/wrong-local-decoy.git\n"),
		0o644,
	))

	const rawSessionID = "019eb791-cf7d-75c1-8439-9ed74c1229aa"
	const remoteRepoPath = "/home/dev/code/demo-app"
	const remoteLibFile = "/home/dev/code/demo-lib/lib.go"
	sourceRoot := filepath.Join(t.TempDir(), "claude-mirror")
	sessionPath := filepath.Join(sourceRoot, "project", rawSessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sessionPath), 0o755))
	content := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("update both repos", "2026-07-28T12:00:00Z", decoyRoot),
		testjsonl.ClaudeAssistantJSON([]map[string]any{
			{"type": "tool_use", "id": "call-1", "name": "Read", "input": map[string]any{"file_path": remoteLibFile}},
		}, "2026-07-28T12:01:00Z"),
	)
	require.NoError(t, os.WriteFile(sessionPath, []byte(content), 0o644))

	provider, ok := parser.NewProvider(parser.AgentClaude, parser.ProviderConfig{
		Roots:   []string{sourceRoot},
		Machine: "workbox",
	})
	require.True(t, ok)
	noFS := parser.WithoutFilesystemProjectDiscovery(t.Context())
	sources, err := provider.Discover(noFS)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	parsed, err := provider.Parse(noFS, parser.ParseRequest{Source: sources[0], Machine: "workbox"})
	require.NoError(t, err)
	require.Len(t, parsed.Results, 1)

	libRef := export.ProjectReference{
		ProjectKey:   "demo_lib",
		DisplayLabel: "demo_lib",
		Resolution:   export.ProjectResolutionResolved,
		Identity: &export.ProjectIdentity{
			Key:              "git_remote:github.com/example/demo-lib",
			Kind:             export.ProjectKindGitRemote,
			NormalizedRemote: "github.com/example/demo-lib",
			RepositoryKey:    "git_remote:github.com/example/demo-lib",
		},
	}
	origin := stubOriginMetadataProvider{
		sessions: map[string]db.RemoteOriginSessionIdentity{
			rawSessionID: {
				SessionID:            rawSessionID,
				Project:              "demo_app",
				Cwd:                  decoyRoot,
				RootPath:             decoyRoot,
				GitRemote:            "https://github.com/example/demo-app.git",
				GitRemoteName:        "origin",
				RepositoryPath:       remoteRepoPath,
				WorktreeName:         "remote-wt",
				WorktreeRootPath:     decoyRoot,
				WorktreeRelationship: export.WorktreeLinked,
				CheckoutState:        export.CheckoutBranch,
				GitBranch:            "feat/remote-origin",
				RemoteResolution:     export.ProjectResolutionResolved,
				RemoteCandidateCount: 1,
				ObservedAt:           "2026-07-28T12:01:00Z",
			},
		},
		touches: map[string][]export.ProjectReference{
			rawSessionID + ":call-1": {libRef},
		},
	}

	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:                           "workbox",
		IDPrefix:                          "workbox~",
		DisableFilesystemProjectDiscovery: true,
		OriginMetadata:                    origin,
	})
	t.Cleanup(engine.Close)

	result := parsed.Results[0].Result
	outcome := engine.writeBatchWithOutcome([]pendingWrite{{sess: result.Session, msgs: result.Messages}}, syncWriteDefault, true)
	require.Equal(t, 1, outcome.writtenSessions)
	require.Zero(t, outcome.failedSessions)

	storedID := "workbox~" + rawSessionID
	sess, err := database.GetSessionFull(t.Context(), storedID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "demo_app", sess.Project)
	assert.Equal(t, decoyRoot, sess.Cwd)

	var snapProject, snapRemote, snapRepoPath, snapWorktreeRel string
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), `
		SELECT project, git_remote, repository_path, worktree_relationship
		FROM session_project_identity_snapshots
		WHERE session_id = ?`, storedID).Scan(&snapProject, &snapRemote, &snapRepoPath, &snapWorktreeRel))
	assert.Equal(t, "demo_app", snapProject)
	assert.Equal(t, "https://github.com/example/demo-app.git", snapRemote)
	assert.Equal(t, remoteRepoPath, snapRepoPath)
	assert.Equal(t, string(export.WorktreeLinked), snapWorktreeRel)

	touches := storedRepositoryTouches(t, database, storedID)
	require.Len(t, touches, 1)
	var decoded []export.ProjectReference
	for _, raw := range touches {
		require.NoError(t, json.Unmarshal([]byte(raw), &decoded))
	}
	require.Len(t, decoded, 1)
	require.NotNil(t, decoded[0].Identity)
	assert.Equal(t, "github.com/example/demo-lib", decoded[0].Identity.NormalizedRemote)
}

func TestEngineCollectorOverridesTakePrecedenceOverOriginMetadata(t *testing.T) {
	const rawSessionID = "019eb791-cf7d-75c1-8439-9ed74c1229bb"
	const remoteCwd = "/home/dev/worktrees/feature-one"
	database := openTestDB(t)

	_, err := database.CreateWorktreeProjectMapping(t.Context(), db.WorktreeProjectMapping{
		Machine:    "workbox",
		PathPrefix: "/home/dev/worktrees",
		Layout:     "explicit",
		Project:    "collector_rule_project",
		Enabled:    true,
	})
	require.NoError(t, err)

	origin := stubOriginMetadataProvider{
		sessions: map[string]db.RemoteOriginSessionIdentity{
			rawSessionID: {
				SessionID:            rawSessionID,
				Project:              "origin_project",
				Cwd:                  remoteCwd,
				RootPath:             remoteCwd,
				GitRemote:            "https://github.com/example/demo-app.git",
				GitRemoteName:        "origin",
				WorktreeRelationship: export.WorktreeLinked,
				RemoteResolution:     export.ProjectResolutionResolved,
				RemoteCandidateCount: 1,
			},
		},
	}

	engine := NewEngine(t.Context(), database, EngineConfig{
		Machine:                           "workbox",
		IDPrefix:                          "workbox~",
		DisableFilesystemProjectDiscovery: true,
		OriginMetadata:                    origin,
	})
	t.Cleanup(engine.Close)

	sess := parser.ParsedSession{
		ID:      rawSessionID,
		Agent:   parser.AgentClaude,
		Project: "feature_one",
		Cwd:     remoteCwd,
		Machine: "workbox",
	}
	outcome := engine.writeBatchWithOutcome([]pendingWrite{{
		sess: sess,
		msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "hello"}},
	}}, syncWriteDefault, true)
	require.Equal(t, 1, outcome.writtenSessions)

	storedID := "workbox~" + rawSessionID
	stored, err := database.GetSessionFull(t.Context(), storedID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "collector_rule_project", stored.Project)

	// A manual session assignment on the collector must also survive re-apply.
	_, err = database.AssignSessionProject(t.Context(), storedID, "manual_override")
	require.NoError(t, err)
	_, err = database.ApplyRemoteOriginMetadata(t.Context(), "workbox", db.RemoteOriginMetadataApply{
		Sessions: []db.RemoteOriginSessionIdentity{origin.sessions[rawSessionID]},
	})
	require.NoError(t, err)

	stored, err = database.GetSessionFull(t.Context(), storedID)
	require.NoError(t, err)
	assert.Equal(t, "manual_override", stored.Project)
}
