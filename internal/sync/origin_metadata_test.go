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
	sessions   map[string]db.RemoteOriginSessionIdentity
	byFilePath map[string]db.RemoteOriginSessionIdentity
	paths      map[string]db.RemoteOriginPathIdentity
	touches    map[string][]export.ProjectReference
}

func (s stubOriginMetadataProvider) SessionIdentity(rawSessionID string) (db.RemoteOriginSessionIdentity, bool) {
	item, ok := s.sessions[rawSessionID]
	return item, ok
}

func (s stubOriginMetadataProvider) SessionIdentityByFilePath(remoteFilePath string) (db.RemoteOriginSessionIdentity, bool) {
	item, ok := s.byFilePath[remoteFilePath]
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
		assert.Equal(t, normalizeOriginPath(mainRepo), got.RootPath)
		assert.Equal(t, normalizeOriginPath(mainRepo), got.RepositoryPath)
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
		assert.Equal(t, normalizeOriginPath(worktreeDir), got.RootPath)
		assert.Equal(t, normalizeOriginPath(mainRepo), got.RepositoryPath)
		assert.Equal(t, normalizeOriginPath(worktreeDir), got.WorktreeRootPath)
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

	t.Run("subfolder rule matches requested cwd while retaining repo root", func(t *testing.T) {
		pkgDir := filepath.Join(mainRepo, "pkg")
		mappings := []db.WorktreeProjectMapping{{
			Machine:    "local",
			PathPrefix: pkgDir,
			Layout:     "explicit",
			Project:    "pkg_service",
			Enabled:    true,
		}}
		gotPkg, ok := ResolveLocalPathIdentity(pkgDir, true, mappings)
		require.True(t, ok)
		assert.Equal(t, "pkg_service", gotPkg.Project)
		assert.Equal(t, normalizeOriginPath(mainRepo), gotPkg.RootPath)

		gotRoot, ok := ResolveLocalPathIdentity(mainRepo, true, mappings)
		require.True(t, ok)
		assert.Equal(t, "demo_app", gotRoot.Project)
	})

	t.Run("plain directory returns non-git identity", func(t *testing.T) {
		got, ok := ResolveLocalPathIdentity(plainDir, true, nil)
		require.True(t, ok)
		assert.False(t, got.IsGitRepo)
		assert.Equal(t, normalizeOriginPath(plainDir), got.RootPath)
		assert.Equal(t, "notes", got.Project)
	})

	t.Run("deleted path outside git does not inherit parent directory", func(t *testing.T) {
		missing := filepath.Join(root, "worktrees", "deleted-wt")
		_, ok := ResolveLocalPathIdentity(missing, true, nil)
		assert.False(t, ok)
	})

	t.Run("https remote strips credentials query and fragment", func(t *testing.T) {
		secretRepo := filepath.Join(root, "code", "secret-app")
		require.NoError(t, os.MkdirAll(filepath.Join(secretRepo, ".git"), 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(secretRepo, ".git", "config"),
			[]byte("[remote \"origin\"]\n\turl = https://alice:super-secret-token@github.com/example/secret-app.git?token=xyz#frag\n"),
			0o644,
		))
		require.NoError(t, os.WriteFile(
			filepath.Join(secretRepo, ".git", "HEAD"),
			[]byte("ref: refs/heads/main\n"),
			0o644,
		))
		got, ok := ResolveLocalPathIdentity(secretRepo, true, nil)
		require.True(t, ok)
		assert.True(t, got.IsGitRepo)
		assert.Equal(t, "https://github.com/example/secret-app.git", got.GitRemote)
		assert.NotContains(t, got.GitRemote, "alice")
		assert.NotContains(t, got.GitRemote, "super-secret-token")
		assert.NotContains(t, got.GitRemote, "token=xyz")
		assert.NotContains(t, got.GitRemote, "#frag")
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

	// A manual session assignment on the collector must also survive re-apply,
	// while session_project_identity_snapshots retains the unmapped source
	// project so removing collector overrides restores the source label.
	_, err = database.AssignSessionProject(t.Context(), storedID, "manual_override")
	require.NoError(t, err)
	_, err = database.ApplyRemoteOriginMetadata(t.Context(), "workbox", db.RemoteOriginMetadataApply{
		Sessions: []db.RemoteOriginSessionIdentity{origin.sessions[rawSessionID]},
	})
	require.NoError(t, err)

	stored, err = database.GetSessionFull(t.Context(), storedID)
	require.NoError(t, err)
	assert.Equal(t, "manual_override", stored.Project)

	var snapProject string
	require.NoError(t, database.Reader().QueryRowContext(t.Context(),
		`SELECT project FROM session_project_identity_snapshots WHERE session_id = ?`, storedID,
	).Scan(&snapProject))
	assert.Equal(t, "origin_project", snapProject)

	_, err = database.ClearSessionProjectAssignment(t.Context(), storedID)
	require.NoError(t, err)
	mappings, err := database.ListActiveWorktreeProjectMappings(t.Context(), "workbox")
	require.NoError(t, err)
	for _, m := range mappings {
		require.NoError(t, database.DeleteWorktreeProjectMapping(t.Context(), "workbox", m.ID))
	}
	_, err = database.RestoreSessionProjectsFromIdentitySnapshots(t.Context())
	require.NoError(t, err)
	stored, err = database.GetSessionFull(t.Context(), storedID)
	require.NoError(t, err)
	assert.Equal(t, "origin_project", stored.Project)
}

func TestMergeRemoteRepositoryTouchEvidence(t *testing.T) {
	scope := export.IdentityScope{ArchiveID: "arch-1", ArchiveSalt: "salt-1", MachineID: "workbox"}
	deletedObs := export.ProjectIdentityObservation{
		Project: "deleted_repo", Machine: "workbox", RootPath: "/remote/deleted",
		RepositoryPath: "/remote/deleted", WorktreeRelationship: export.WorktreeMain,
	}
	localObs := export.ProjectIdentityObservation{
		Project: "app", Machine: "workbox", RootPath: "/remote/app",
		RepositoryPath: "/remote/app", WorktreeRelationship: export.WorktreeMain,
	}
	gitObs := localObs
	gitObs.GitRemote = "https://github.com/example/app.git"
	gitObs.GitRemoteName = "origin"
	gitObs.RemoteResolution = export.ProjectResolutionResolved

	deletedRef, ok := repositoryTouchReferenceWithRoot(deletedObs, scope)
	require.True(t, ok)
	localRef, ok := repositoryTouchReferenceWithRoot(localObs, scope)
	require.True(t, ok)
	gitRef, ok := repositoryTouchReferenceWithRoot(gitObs, scope)
	require.True(t, ok)

	// Adding a Git remote upgrades the matching machine_root checkout in place
	// while keeping attribution order and previously saved deleted checkouts.
	merged := db.MergeRemoteRepositoryTouchEvidence(
		[]export.ProjectReference{deletedRef, localRef},
		[]export.ProjectReference{gitRef},
	)
	require.Len(t, merged, 2)
	assert.Equal(t, export.ProjectKindMachineRoot, merged[0].Identity.Kind)
	assert.Equal(t, deletedRef.Identity.Key, merged[0].Identity.Key)
	assert.Equal(t, export.ProjectKindGitRemote, merged[1].Identity.Kind)
	assert.Equal(t, "github.com/example/app", merged[1].Identity.NormalizedRemote)

	// A sanitized git_remote ref without RootKey must not be dropped when saved
	// evidence exists.
	sanitizedNew, ok := export.RepositoryTouchReference(export.ProjectIdentityObservation{
		Project: "extra", Machine: "workbox", RootPath: "/remote/extra",
		GitRemote: "https://github.com/example/extra.git", RemoteResolution: export.ProjectResolutionResolved,
	}, scope)
	require.True(t, ok)
	require.Empty(t, sanitizedNew.Identity.RootKey)

	merged2 := db.MergeRemoteRepositoryTouchEvidence(
		[]export.ProjectReference{deletedRef},
		[]export.ProjectReference{sanitizedNew},
	)
	require.Len(t, merged2, 2)
	assert.Equal(t, deletedRef.Identity.Key, merged2[0].Identity.Key)
	assert.Equal(t, "github.com/example/extra", merged2[1].Identity.NormalizedRemote)
}

func TestEngineAiderOriginMetadataCorrelatesByFilePath(t *testing.T) {
	remoteDir := filepath.Join(t.TempDir(), "remote-aider")
	repoDir := filepath.Join(remoteDir, "my-repo")
	require.NoError(t, os.MkdirAll(repoDir, 0o755))
	histPath := filepath.Join(repoDir, parser.AiderHistoryFileName())
	histContent := "# aider chat started at 2026-07-28 12:00:00\n" +
		"\n#### first prompt\nfirst reply\n" +
		"# aider chat started at 2026-07-28 13:00:00\n" +
		"\n#### second prompt\nsecond reply\n"
	require.NoError(t, os.WriteFile(histPath, []byte(histContent), 0o644))

	// Source archive indexes locally and assigns distinct projects to each run.
	sourceDB := openTestDB(t)
	sourceEngine := NewEngine(t.Context(), sourceDB, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {remoteDir}},
		Machine:   "local",
	})
	sourceStats := sourceEngine.SyncAll(t.Context(), nil)
	sourceEngine.Close()
	require.Equal(t, 2, sourceStats.Synced)

	sourceSnap, err := sourceDB.LoadLocalOriginMetadata(t.Context(), nil, db.LocalOriginMetadataCursor{})
	require.NoError(t, err)
	require.Len(t, sourceSnap.Sessions, 2)
	for _, s := range sourceSnap.Sessions {
		require.NotEmpty(t, s.FilePath)
		if filepath.Base(s.FilePath) == parser.AiderHistoryFileName()+"#0" {
			_, err = sourceDB.AssignSessionProject(t.Context(), s.SessionID, "source_run_zero")
			require.NoError(t, err)
		} else {
			_, err = sourceDB.AssignSessionProject(t.Context(), s.SessionID, "source_run_one")
			require.NoError(t, err)
		}
	}
	sourceSnap, err = sourceDB.LoadLocalOriginMetadata(t.Context(), nil, db.LocalOriginMetadataCursor{})
	require.NoError(t, err)

	origin := stubOriginMetadataProvider{
		sessions:   make(map[string]db.RemoteOriginSessionIdentity, len(sourceSnap.Sessions)),
		byFilePath: make(map[string]db.RemoteOriginSessionIdentity, len(sourceSnap.Sessions)),
	}
	for _, s := range sourceSnap.Sessions {
		origin.sessions[s.SessionID] = s
		origin.byFilePath[s.FilePath] = s
	}

	// Collector imports with a host-prefixed PathRewriter (changing Aider's
	// hashed session IDs) and must still apply both runs' distinct source projects.
	collectorDB := openTestDB(t)
	collectorEngine := NewEngine(t.Context(), collectorDB, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentAider: {remoteDir}},
		Machine:   "workbox",
		IDPrefix:  "workbox~",
		PathRewriter: func(p string) string {
			return "workbox:" + p
		},
		DisableFilesystemProjectDiscovery: true,
		OriginMetadata:                    origin,
	})
	collectorStats := collectorEngine.SyncAll(t.Context(), nil)
	collectorEngine.Close()
	require.Equal(t, 2, collectorStats.Synced)

	projectsByFile := map[string]string{}
	collectorIDsByFile := map[string]string{}
	rows, err := collectorDB.Reader().QueryContext(t.Context(),
		`SELECT id, project, COALESCE(file_path, '') FROM sessions WHERE machine = 'workbox'`)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var id, proj, fp string
		require.NoError(t, rows.Scan(&id, &proj, &fp))
		projectsByFile[fp] = proj
		collectorIDsByFile[fp] = id
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, "source_run_zero", projectsByFile["workbox:"+histPath+"#0"])
	assert.Equal(t, "source_run_one", projectsByFile["workbox:"+histPath+"#1"])

	// Subsequent catch-up updates via ApplyRemoteOriginMetadata must also match
	// by FilePath while keeping the collector's existing session IDs intact.
	updatedRunZero := origin.byFilePath[histPath+"#0"]
	updatedRunZero.Project = "source_run_zero_v2"
	n, err := collectorDB.ApplyRemoteOriginMetadata(t.Context(), "workbox", db.RemoteOriginMetadataApply{
		Sessions: []db.RemoteOriginSessionIdentity{updatedRunZero},
	})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, n, 1)

	gotSess, err := collectorDB.GetSessionFull(t.Context(), collectorIDsByFile["workbox:"+histPath+"#0"])
	require.NoError(t, err)
	require.NotNil(t, gotSess)
	assert.Equal(t, "source_run_zero_v2", gotSess.Project)
}

func TestRepositoryTouchLocationsCrossPlatform(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		cwd  string
		call db.ToolCall
		want []string
	}{
		{
			name: "windows cwd with relative posix sibling path",
			cwd:  `C:\dev\app`,
			call: db.ToolCall{FilePath: `../lib/file.go`},
			want: []string{`C:\dev\lib\file.go`},
		},
		{
			name: "windows cwd with relative backslash sibling path",
			cwd:  `C:\dev\app`,
			call: db.ToolCall{FilePath: `..\lib\file.go`},
			want: []string{`C:\dev\lib\file.go`},
		},
		{
			name: "windows cwd with workdir and relative file",
			cwd:  `D:\work\main`,
			call: db.ToolCall{InputJSON: `{"workdir":"..\\shared","file_path":"pkg/util.go"}`},
			want: []string{`D:\work\shared`, `D:\work\shared\pkg\util.go`},
		},
		{
			name: "posix cwd with relative sibling path",
			cwd:  `/home/dev/app`,
			call: db.ToolCall{FilePath: `../lib/file.go`},
			want: []string{`/home/dev/lib/file.go`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, RepositoryTouchLocations(tc.cwd, tc.call))
		})
	}
}
