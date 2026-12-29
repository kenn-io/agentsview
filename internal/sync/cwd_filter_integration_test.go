package sync_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/cursor"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func setupClaudeEnvWithCwdPrefixes(
	t *testing.T, prefixes []string,
) *syncenv.Env {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t), ClaudeDir: t.TempDir()}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {env.ClaudeDir},
		},
		Machine:            "local",
		IncludeCwdPrefixes: prefixes,
	})
	return env
}

func TestSyncEngineCwdPrefixFilter(t *testing.T) {
	t.Parallel()
	env := setupClaudeEnvWithCwdPrefixes(
		t, []string{"/Users/alice/work"},
	)

	inside := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Inside", "/Users/alice/work/my-app").
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	outside := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Outside", "/Users/alice/personal/blog").
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	sibling := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Sibling", "/Users/alice/workspace").
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()

	env.WriteClaudeSessionForProject(
		t, "/Users/alice/work/my-app",
		"inside-session.jsonl", inside,
	)
	env.WriteClaudeSessionForProject(
		t, "/Users/alice/personal/blog",
		"outside-session.jsonl", outside,
	)
	env.WriteClaudeSessionForProject(
		t, "/Users/alice/workspace",
		"sibling-session.jsonl", sibling,
	)

	env.Engine.SyncAll(t.Context(), nil)

	assertSessionProject(t, env.DB, "inside-session", "my_app")
	for _, id := range []string{"outside-session", "sibling-session"} {
		sess, err := env.DB.GetSession(t.Context(), id)
		require.NoError(t, err, "GetSession(%q)", id)
		assert.Nil(t, sess,
			"session %q outside the cwd allow-list must not be ingested", id)
	}
}

func TestSyncEngineCursorCwdPrefixFilterAndProjectIdentity(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	root := t.TempDir()
	workspaceRoot := syncenv.CursorWorkspaceTempDir(t)
	matchingWorkspace := filepath.Join(workspaceRoot, "app")
	boundaryWorkspace := filepath.Join(workspaceRoot, "app2")
	outsideWorkspace := filepath.Join(syncenv.CursorWorkspaceTempDir(t), "other")
	for _, workspace := range []string{matchingWorkspace, boundaryWorkspace, outsideWorkspace} {
		require.NoError(t, os.MkdirAll(workspace, 0o755))
	}
	matchingDir := syncenv.EncodeCursorProjectDir(matchingWorkspace)
	boundaryDir := syncenv.EncodeCursorProjectDir(boundaryWorkspace)
	outsideDir := syncenv.EncodeCursorProjectDir(outsideWorkspace)
	prefix := matchingWorkspace
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t)}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCursor: {root},
		},
		Machine:            "local",
		IncludeCwdPrefixes: []string{prefix},
	})
	t.Cleanup(func() { env.Engine.Close() })

	writeCursor := func(projectDir, sessionID string) {
		path := filepath.Join(root, projectDir, "agent-transcripts", sessionID+".jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		content := `{"role":"user","message":{"content":"cursor cwd"}}` + "\n"
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	writeCursor(matchingDir, "11111111-2222-4333-8444-555555555555")
	writeCursor(boundaryDir, "22222222-3333-4444-8555-666666666666")
	writeCursor(outsideDir, "33333333-4444-4555-8666-777777777777")

	env.Engine.SyncAll(t.Context(), nil)
	allowedID := "cursor:11111111-2222-4333-8444-555555555555"
	syncenv.AssertSessionState(t, env.DB, allowedID, func(sess *db.Session) {
		assert.Equal(t, matchingWorkspace, sess.Cwd)
		assert.Equal(t, cursor.DecodeCursorProjectDir(matchingDir), sess.Project)
	})
	for _, id := range []string{
		"cursor:22222222-3333-4444-8555-666666666666",
		"cursor:33333333-4444-4555-8666-777777777777",
	} {
		sess, err := env.DB.GetSession(t.Context(), id)
		require.NoError(t, err)
		assert.Nil(t, sess, "Cursor session %q must fail the Cwd boundary", id)
	}
}

func TestSyncEngineCursorIssue1418ShapeRetainsMatchingSession(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	root := t.TempDir()
	workspace := filepath.Join(syncenv.CursorWorkspaceTempDir(t), "work-area")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	prefix := filepath.Dir(workspace)
	const (
		pathOnlySessionID      = "55555555-6666-4777-8888-999999999999"
		authoritativeSessionID = "55555555-6666-4777-8888-999999999990"
	)
	transcriptsDir := filepath.Join(root, projectDir, "agent-transcripts")
	require.NoError(t, os.MkdirAll(transcriptsDir, 0o755))
	recordedCwdJSON, err := json.Marshal(filepath.Join(
		prefix, "work-area",
	))
	require.NoError(t, err)
	// The issue's exact role/message-only shape has no cwd authority.
	pathOnlyDir := filepath.Join(root, "Users-helix-Code-work-area-missing", "agent-transcripts")
	require.NoError(t, os.MkdirAll(pathOnlyDir, 0o755))
	pathOnly := filepath.Join(pathOnlyDir, pathOnlySessionID+".jsonl")
	require.NoError(t, os.WriteFile(pathOnly, []byte(
		`{"role":"user","message":{"content":"issue 1418"}}`+"\n",
	), 0o644))
	authoritative := filepath.Join(transcriptsDir, authoritativeSessionID+".jsonl")
	require.NoError(t, os.WriteFile(authoritative, []byte(
		`{"role":"user","message":{"content":"issue 1418"}}
{"role":"assistant","message":{"content":[{"type":"tool_use","input":{"working_directory":`+string(recordedCwdJSON)+`}}]}}`+"\n",
	), 0o644))
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t)}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCursor: {root},
		},
		Machine:            "local",
		IncludeCwdPrefixes: []string{prefix},
	})
	t.Cleanup(func() { env.Engine.Close() })

	env.Engine.SyncAll(t.Context(), nil)
	pathOnlySession, err := env.DB.GetSession(t.Context(), "cursor:"+pathOnlySessionID)
	require.NoError(t, err)
	assert.Nil(t, pathOnlySession,
		"the exact issue shape must not receive an invented cwd")
	syncenv.AssertSessionState(t, env.DB, "cursor:"+authoritativeSessionID, func(sess *db.Session) {
		assert.Equal(t, workspace, sess.Cwd)
		assert.Equal(t, cursor.DecodeCursorProjectDir(projectDir), sess.Project)
	})
}

func TestSyncEngineCursorCwdNegativeSpaceLeavesClaudeUnchanged(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	prefix := filepath.Join(t.TempDir(), "allowed")
	require.NoError(t, os.MkdirAll(prefix, 0o755))
	claudeCwd := filepath.Join(prefix, "claude-app")
	root := t.TempDir()
	claudeDir := t.TempDir()
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t), ClaudeDir: claudeDir}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCursor: {root},
			parser.AgentClaude: {claudeDir},
		},
		Machine:            "local",
		IncludeCwdPrefixes: []string{prefix},
	})
	t.Cleanup(func() { env.Engine.Close() })
	const cursorID = "88888888-9999-4000-1111-222222222222"
	missingWorkspace := filepath.Join(t.TempDir(), "missing")
	path := filepath.Join(
		root, syncenv.EncodeCursorProjectDir(missingWorkspace), "agent-transcripts",
		cursorID+".jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"ambiguous cursor"}}`+"\n",
	), 0o644))
	claude := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Claude", claudeCwd).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	env.WriteClaudeSessionForProject(t, claudeCwd, "claude.jsonl", claude)

	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionState(t, env.DB, "claude", func(sess *db.Session) {
		assert.Equal(t, claudeCwd, sess.Cwd)
	})
	sess, err := env.DB.GetSession(t.Context(), "cursor:"+cursorID)
	require.NoError(t, err)
	assert.Nil(t, sess, "ambiguous Cursor Cwd must fail the configured filter")
}

func TestSyncEngineCursorCwdEmptyFilterKeepsLowConfidenceSession(
	t *testing.T,
) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	root := t.TempDir()
	workspaceRoot := t.TempDir()
	workspace := filepath.Join(workspaceRoot, "code", "app")
	otherWorkspace := filepath.Join(workspaceRoot, "code-app")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	require.NoError(t, os.MkdirAll(otherWorkspace, 0o755))
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	require.Equal(t, projectDir, syncenv.EncodeCursorProjectDir(otherWorkspace))
	const sessionID = "99999999-0000-4111-8222-333333333333"
	path := filepath.Join(
		root, projectDir, "agent-transcripts", sessionID+".jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"low confidence"}}`+"\n",
	), 0o644))
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t)}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCursor: {root},
		},
		Machine: "local",
	})
	t.Cleanup(func() { env.Engine.Close() })

	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionState(t, env.DB, "cursor:"+sessionID, func(sess *db.Session) {
		assert.Empty(t, sess.Cwd,
			"an empty filter still admits an ambiguous Cursor session without inventing a workspace")
	})
}

func TestSyncEngineCursorCwdConsumerPaths(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	cwd := filepath.Join(syncenv.CursorWorkspaceTempDir(t), "cursorworkspace")
	require.NoError(t, os.MkdirAll(cwd, 0o755))
	projectDir := syncenv.EncodeCursorProjectDir(cwd)

	writeCursor := func(
		t *testing.T, root, sessionID string,
	) {
		t.Helper()
		path := filepath.Join(
			root, projectDir, "agent-transcripts", sessionID+".jsonl",
		)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(
			`{"role":"user","message":{"content":"cursor consumer"}}`+"\n",
		), 0o644))
	}

	t.Run("active mapping", func(t *testing.T) {
		root := t.TempDir()
		env := &syncenv.Env{DB: dbtest.OpenTestDB(t)}
		env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentCursor: {root},
			},
			Machine:            "local",
			IncludeCwdPrefixes: []string{cwd},
		})
		t.Cleanup(func() { env.Engine.Close() })
		_, err := env.DB.CreateWorktreeProjectMapping(t.Context(),
			db.WorktreeProjectMapping{
				Machine: "local", PathPrefix: cwd,
				Project: "canonical-cursor", Enabled: true,
			},
		)
		require.NoError(t, err)
		const sessionID = "66666666-7777-4888-9999-000000000000"
		writeCursor(t, root, sessionID)

		env.Engine.SyncAll(t.Context(), nil)
		syncenv.AssertSessionState(t, env.DB, "cursor:"+sessionID, func(sess *db.Session) {
			assert.Equal(t, cwd, sess.Cwd)
			assert.Equal(t, "canonical_cursor", sess.Project)
		})
	})

	t.Run("unavailable source preserves snapshot project", func(t *testing.T) {
		root := t.TempDir()
		env := &syncenv.Env{DB: dbtest.OpenTestDB(t)}
		env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentCursor: {root},
			},
			Machine: "local",
		})
		t.Cleanup(func() { env.Engine.Close() })
		const sessionID = "77777777-8888-4999-0000-111111111111"
		require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
			ID: "cursor:" + sessionID, Project: "resolved_cursor",
			Machine: "local", Agent: string(parser.AgentCursor), Cwd: cwd,
		}))
		require.NoError(t,
			env.DB.UpsertProjectIdentityObservationWithSnapshotProject(
				t.Context(), export.ProjectIdentityObservation{
					SessionID: "cursor:" + sessionID, Project: "resolved_cursor",
					Machine: "local", RootPath: filepath.Dir(cwd),
					GitRemote:        "https://example.com/cursor.git",
					RemoteResolution: export.ProjectResolutionResolved,
				}, "resolved_cursor",
			),
		)
		env.Engine.SyncAll(t.Context(), nil)
		assertSessionProject(t, env.DB, "cursor:"+sessionID, "resolved_cursor")
	})

	t.Run("snapshot candidate keeps Cursor cwd", func(t *testing.T) {
		project := cursor.DecodeCursorProjectDir(projectDir)
		candidates := projectdb.BuildWorktreeCandidates(
			[]projectdb.WorktreeCandidateSession{{
				ID: "cursor:snapshot", Project: project,
				Machine: "local", Cwd: cwd,
				HasSnapshot: true,
				Snapshot: export.ProjectIdentityObservation{
					Project: project, Machine: "local",
					WorktreeRootPath: filepath.Dir(cwd),
					KeySource:        export.ProjectIdentityKeySourceRootPath,
				},
			}}, nil,
		)
		require.Len(t, candidates, 1)
		assert.Equal(t, "snapshot", candidates[0].EvidenceKind)
		assert.Equal(t, filepath.ToSlash(cwd), candidates[0].SuggestedPrefix)
		assert.Equal(t, filepath.ToSlash(cwd), candidates[0].Examples[0].Cwd)
	})
}

func TestSyncEngineCursorCwdDataVersionRefresh(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	root := t.TempDir()
	workspace := filepath.Join(syncenv.CursorWorkspaceTempDir(t), "refresh")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	prefix := workspace
	sessionID := "44444444-5555-4666-8777-888888888888"
	path := filepath.Join(root, projectDir, "agent-transcripts", sessionID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		strings.Join([]string{
			`{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Thursday, Jul 2, 2026, 11:11 AM (UTC-4)</timestamp>\n<user_query>refresh cursor cwd</user_query>"}]}}`,
			`{"role":"assistant","message":{"content":[{"type":"text","text":"assistant reply"}]}}`,
		}, "\n")+"\n",
	), 0o644))
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t)}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCursor: {root},
		},
		Machine:            "local",
		IncludeCwdPrefixes: []string{prefix},
	})
	t.Cleanup(func() { env.Engine.Close() })
	env.Engine.SyncAll(t.Context(), nil)
	fullID := "cursor:" + sessionID
	expectedCwd := workspace
	syncenv.AssertSessionState(t, env.DB, fullID, func(sess *db.Session) {
		assert.Equal(t, expectedCwd, sess.Cwd)
	})

	oldCwd := filepath.Join(t.TempDir(), "old")
	require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET cwd = ? WHERE id = ?", oldCwd, fullID)
		return err
	}))
	changed, err := env.DB.UpdateSessionCwdByIdentity(t.Context(),
		fullID, path, string(parser.AgentCursor), expectedCwd,
	)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, db.CurrentDataVersion()-1, env.DB.GetSessionDataVersion(t.Context(), fullID),
		"cwd repair must mark the row stale by exactly one version")
	stats := env.Engine.SyncAllSince(
		t.Context(), time.Now().Add(time.Hour), nil,
	)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)
	syncenv.AssertSessionState(t, env.DB, fullID, func(sess *db.Session) {
		assert.Equal(t, expectedCwd, sess.Cwd,
			"stale Cursor rows must be reparsed through the cutoff")
	})
	assert.Equal(t, db.CurrentDataVersion(), env.DB.GetSessionDataVersion(t.Context(), fullID))

	refreshed, err := env.DB.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, refreshed)
	require.NotNil(t, refreshed.StartedAt)
	require.NotNil(t, refreshed.EndedAt)
	assert.Equal(t, expectedCwd, refreshed.Cwd)
	assert.Equal(t, "2026-07-02T15:11:00Z", *refreshed.StartedAt)
	assert.Equal(t, "2026-07-02T15:11:00Z", *refreshed.EndedAt)

	messages, err := env.DB.GetMessages(t.Context(), fullID, 0, 10, true)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "2026-07-02T15:11:00Z", messages[0].Timestamp)
	assert.Empty(t, messages[1].Timestamp)
}

// A session archived before the cwd allow-list was configured must not
// keep receiving appended messages through the incremental JSONL path,
// which bypasses the PrepareSessionWrite veto.
func TestSyncEngineCwdPrefixFilterBlocksIncrementalAppend(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	// Archive the outside-prefix session with no filter configured,
	// as if it was ingested before sync_include_cwd_prefixes was set.
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t), ClaudeDir: t.TempDir()}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {env.ClaudeDir},
		},
		Machine: "local",
	})

	initial := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Outside", "/Users/alice/personal/blog").
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	path := env.WriteClaudeSessionForProject(
		t, "/Users/alice/personal/blog",
		"outside-append.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "outside-append", 2)

	// Turn the filter on and append to the archived session's file.
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {env.ClaudeDir},
		},
		Machine:            "local",
		IncludeCwdPrefixes: []string{"/Users/alice/work"},
	})

	appended := testjsonl.ClaudeUserJSON("appended", syncenv.TsEarlyS1) + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	f.Close()
	require.NoError(t, err, "append")

	env.Engine.SyncPaths([]string{path})

	// Neither the incremental path nor the full-parse fallback may
	// store the appended message; the archived rows stay untouched.
	syncenv.AssertSessionMessageCount(t, env.DB, "outside-append", 2)
	assertMessageRoles(t, env.DB, "outside-append", "user", "assistant")
}

func TestReconcileWatchRootsCwdFilteredSourceRevokesDeletionProof(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	env := &syncenv.Env{DB: dbtest.OpenTestDB(t), ClaudeDir: t.TempDir()}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {env.ClaudeDir},
		},
		Machine: "local",
	})
	t.Cleanup(func() { env.Engine.Close() })

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Outside", "/workspace/personal/blog").
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	path := env.WriteClaudeSessionForProject(
		t, "/workspace/personal/blog", "outside-reconcile.jsonl", content,
	)
	allowedContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Inside", "/workspace/work/project").
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	allowedPath := env.WriteClaudeSessionForProject(
		t, "/workspace/work/project", "inside-reconcile.jsonl", allowedContent,
	)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "outside-reconcile", 2)
	syncenv.AssertSessionMessageCount(t, env.DB, "inside-reconcile", 2)

	ownership, err := env.DB.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "local", string(parser.AgentClaude),
		[]db.StoredSourcePathHintScope{{Path: env.ClaudeDir}},
		db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	require.Len(t, ownership, 2,
		"initial successful sync must establish deletion proof")

	// Truncate the source so reconciliation must parse it and evaluate the
	// newly configured allow-list instead of taking the unchanged-source skip.
	filtered := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Outside", "/workspace/personal/blog").
		String()
	require.NoError(t, os.WriteFile(path, []byte(filtered), 0o644))

	env.Engine.Close()
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {env.ClaudeDir},
		},
		Machine:            "local",
		IncludeCwdPrefixes: []string{"/workspace/work"},
	})
	require.NoError(t, env.Engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), []string{env.ClaudeDir}, false,
	))

	ownership, err = env.DB.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "local", string(parser.AgentClaude),
		[]db.StoredSourcePathHintScope{{Path: env.ClaudeDir}},
		db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	require.Len(t, ownership, 1,
		"only the CWD-admitted source may retain deletion proof")
	assert.Equal(t, allowedPath, ownership[0].FilePath)
	syncenv.AssertSessionMessageCount(t, env.DB, "outside-reconcile", 2)
	syncenv.AssertSessionMessageCount(t, env.DB, "inside-reconcile", 2)

	require.NoError(t, os.Remove(path))
	require.NoError(t, env.Engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), []string{env.ClaudeDir}, false,
	))
	syncenv.AssertSessionMessageCount(t, env.DB, "outside-reconcile", 2)
	syncenv.AssertSessionMessageCount(t, env.DB, "inside-reconcile", 2)
}

func TestSyncAllCwdFilterChangeRevokesSkippedSourceDeletionProof(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	env := &syncenv.Env{DB: dbtest.OpenTestDB(t), ClaudeDir: t.TempDir()}
	newEngine := func(sourceMachine string, prefixes []string) *sync.Engine {
		return sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentClaude: {env.ClaudeDir},
			},
			SourceMachines: map[parser.AgentType]map[string]string{
				parser.AgentClaude: {env.ClaudeDir: sourceMachine},
			},
			Machine:            "local",
			IncludeCwdPrefixes: prefixes,
		})
	}

	env.Engine = newEngine("archivebox", nil)
	t.Cleanup(func() { env.Engine.Close() })
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Outside", "/workspace/personal/blog").
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	path := env.WriteClaudeSessionForProject(
		t, "/workspace/personal/blog", "outside-periodic.jsonl", content,
	)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "outside-periodic", 2)

	// Restart with a newly restrictive filter, leaving the source unchanged so
	// ordinary discovery takes its freshness-skip path. The skipped source must
	// lose the deletion proof established before the filter changed.
	env.Engine.Close()
	env.Engine = newEngine("renamedbox", []string{"/workspace/work"})
	env.Engine.SyncAll(t.Context(), nil)
	ownership, err := env.DB.ListActiveSessionSourceOwnershipScopesPage(
		t.Context(), "archivebox", string(parser.AgentClaude),
		[]db.StoredSourcePathHintScope{{Path: env.ClaudeDir}},
		db.SessionSourceCursor{},
	)
	require.NoError(t, err)
	assert.Empty(t, ownership,
		"an unchanged source rejected by the new CWD filter must lose deletion proof")

	require.NoError(t, os.Remove(path))
	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{env.ClaudeDir}, false,
	))
	syncenv.AssertSessionMessageCount(t, env.DB, "outside-periodic", 2)
}

func TestCwdFilterBaselinesOnlyAdmittedStaleClaudeForkAfterZeroResultParse(
	t *testing.T,
) {
	t.Parallel()
	for _, reconcile := range []bool{false, true} {
		name := "full sync"
		if reconcile {
			name = "watch reconciliation"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := setupClaudeEnvWithCwdPrefixes(
				t, []string{"/workspace/work"},
			)
			pureReplay := strings.Join([]string{
				`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"fork-2222","sessionKind":"bg","message":{"content":"first question"}}`,
				`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"fork-2222","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
			}, "\n") + "\n"
			path := env.WriteClaudeSession(
				t, "project", "fork-2222.jsonl", pureReplay,
			)
			info, err := os.Stat(path)
			require.NoError(t, err)
			fileSize := info.Size()
			fileMtime := info.ModTime().UnixNano()
			fileHash := fmt.Sprintf("%x", sha256.Sum256([]byte(pureReplay)))
			parentID := "fork-2222"
			allowedID := parentID + "-11111111-2222-4333-8444-555555555555"
			disallowedID := parentID + "-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
			for id, cwd := range map[string]string{
				allowedID:    "/workspace/work/project",
				disallowedID: "/workspace/personal/project",
			} {
				require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
					ID:               id,
					Project:          "project",
					Machine:          "local",
					Agent:            "claude",
					Cwd:              cwd,
					ParentSessionID:  &parentID,
					RelationshipType: "fork",
					FilePath:         &path,
					FileSize:         &fileSize,
					FileMtime:        &fileMtime,
					FileHash:         &fileHash,
				}))
				require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), id, 0))
			}
			syncSource := func() {
				if reconcile {
					require.NoError(t, env.Engine.ReconcileWatchRootsAfterLostEvents(
						t.Context(), []string{env.ClaudeDir}, false,
					))
					return
				}
				stats := env.Engine.SyncAll(t.Context(), nil)
				require.Zero(t, stats.Failed)
			}

			syncSource()
			for id, want := range map[string]int{
				allowedID: 1, disallowedID: 0,
			} {
				var got int
				require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
					SELECT count(*) FROM local_session_source_baselines
					WHERE session_id = ?`, id,
				).Scan(&got))
				assert.Equal(t, want, got,
					"only the CWD-admitted stale member may gain deletion proof")
			}

			syncSource()
			allowed, err := env.DB.GetSessionFull(t.Context(), allowedID)
			require.NoError(t, err)
			syncfixture.AssertSourceMissingState(t, allowed)
			disallowed, err := env.DB.GetSession(t.Context(), disallowedID)
			require.NoError(t, err)
			assert.NotNil(t, disallowed,
				"a stale fork outside the CWD allow-list must remain active")

			if !reconcile {
				env.Engine.Close()
				env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{
						parser.AgentClaude: {env.ClaudeDir},
					},
					Machine:            "local",
					IncludeCwdPrefixes: []string{"/workspace/work"},
				})
				steady := env.Engine.SyncAll(t.Context(), nil)
				require.Zero(t, steady.Failed)
				assert.Equal(t, 1, steady.Skipped,
					"a persisted current-version rowless marker must restore source freshness")

				env.Engine.Close()
				env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{
						parser.AgentClaude: {env.ClaudeDir},
					},
					Machine:            "local",
					IncludeCwdPrefixes: []string{"/workspace/personal"},
				})
				t.Cleanup(env.Engine.Close)
				broadened := env.Engine.SyncAll(t.Context(), nil)
				require.Zero(t, broadened.Failed)
				assert.Zero(t, broadened.Skipped,
					"a broader CWD filter must revoke the freshness exemption")
				require.Zero(t, env.Engine.SyncAll(t.Context(), nil).Failed)
				disallowed, err = env.DB.GetSessionFull(t.Context(), disallowedID)
				require.NoError(t, err)
				syncfixture.AssertSourceMissingState(t, disallowed)
			}
		})
	}
}

func TestSyncSingleSessionBaselinesOnlyAdmittedStaleClaudeFork(t *testing.T) {
	t.Parallel()
	env := setupClaudeEnvWithCwdPrefixes(
		t, []string{"/workspace/work"},
	)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hello", "/workspace/work/project").
		String()
	path := env.WriteClaudeSession(
		t, "project", "single-cwd.jsonl", content,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	parentID := "single-cwd"
	allowedID := parentID + "-11111111-2222-4333-8444-555555555555"
	disallowedID := parentID + "-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for id, cwd := range map[string]string{
		allowedID:    "/workspace/work/project",
		disallowedID: "/workspace/personal/project",
	} {
		require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
			ID:               id,
			Project:          "project",
			Machine:          "local",
			Agent:            "claude",
			Cwd:              cwd,
			ParentSessionID:  &parentID,
			RelationshipType: "fork",
			FilePath:         &path,
		}))
		require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), id, 0))
	}
	require.NoError(t, env.DB.ReplaceActiveSessionSourceBaselines(
		t.Context(), "local",
		[]db.SessionSourcePath{{Agent: "claude", FilePath: path}}, nil,
	))

	require.NoError(t, env.Engine.SyncSingleSession(parentID))
	for id, want := range map[string]int{allowedID: 1, disallowedID: 0} {
		var got int
		require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
			SELECT count(*) FROM local_session_source_baselines
			WHERE session_id = ?`, id,
		).Scan(&got))
		assert.Equal(t, want, got,
			"single-session sync must baseline only CWD-admitted stale forks")
	}

	require.NoError(t, env.Engine.SyncSingleSession(parentID))
	allowed, err := env.DB.GetSessionFull(t.Context(), allowedID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, allowed)
	disallowed, err := env.DB.GetSession(t.Context(), disallowedID)
	require.NoError(t, err)
	assert.NotNil(t, disallowed,
		"single-session sync must preserve a filtered stale fork")
}

func TestSyncSingleSessionEmitsSessionsForStaleClaudeForkTombstone(
	t *testing.T,
) {
	t.Parallel()
	emitter := &syncfixture.Emitter{}
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t), ClaudeDir: t.TempDir()}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {env.ClaudeDir},
		},
		Machine: "local",
		Emitter: emitter,
	})
	t.Cleanup(env.Engine.Close)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hello", "/workspace/work/project").
		String()
	path := env.WriteClaudeSession(
		t, "project", "single-notify.jsonl", content,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	emitter.Reset()

	parentID := "single-notify"
	staleID := parentID + "-11111111-2222-4333-8444-555555555555"
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID:               staleID,
		Project:          "project",
		Machine:          "local",
		Agent:            "claude",
		ParentSessionID:  &parentID,
		RelationshipType: "fork",
		FilePath:         &path,
	}))
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), staleID, 0))
	require.NoError(t, env.DB.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID: staleID, Machine: "local", Agent: "claude", FilePath: path,
		}},
	))

	require.NoError(t, env.Engine.SyncSingleSession(parentID))
	assert.Equal(t, []string{"messages", "sessions"}, emitter.Scopes(),
		"single-session fork cleanup must refresh messages and the session index")
	stale, err := env.DB.GetSessionFull(t.Context(), staleID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, stale)
}

func TestSyncSingleSessionFreshnessSkipReconcilesNarrowedCwdBaselines(
	t *testing.T,
) {
	t.Parallel()
	env := setupClaudeEnvWithCwdPrefixes(t, nil)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hello", "/workspace/work/project").
		String()
	path := env.WriteClaudeSession(
		t, "project", "single-fresh-cwd.jsonl", content,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	parentID := "single-fresh-cwd"
	rejectedID := parentID + "-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID:               rejectedID,
		Project:          "project",
		Machine:          "local",
		Agent:            "claude",
		Cwd:              "/workspace/personal/project",
		ParentSessionID:  &parentID,
		RelationshipType: "fork",
		FilePath:         &path,
	}))
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), rejectedID, 0))
	require.NoError(t, env.DB.BaselineActiveSessionSourcePaths(
		t.Context(), "local",
		[]db.SessionSourcePath{{Agent: "claude", FilePath: path}},
	))

	env.Engine.Close()
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {env.ClaudeDir},
		},
		Machine:            "local",
		IncludeCwdPrefixes: []string{"/workspace/work"},
	})
	t.Cleanup(env.Engine.Close)

	require.NoError(t, env.Engine.SyncSingleSession(parentID))
	require.NoError(t, os.Remove(path))
	require.NoError(t, env.Engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), []string{env.ClaudeDir}, false,
	))

	primary, err := env.DB.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, primary)
	rejected, err := env.DB.GetSession(t.Context(), rejectedID)
	require.NoError(t, err)
	assert.NotNil(t, rejected,
		"a fresh single-session skip must revoke the rejected fork's old proof")
}

func TestSyncAllCwdRejectedStaleClaudeForkReturnsToFreshnessSkip(
	t *testing.T,
) {
	t.Parallel()
	env := setupClaudeEnvWithCwdPrefixes(
		t, []string{"/workspace/work"},
	)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hello", "/workspace/work/project").
		String()
	path := env.WriteClaudeSession(
		t, "project", "freshness-cwd.jsonl", content,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	parentID := "freshness-cwd"
	allowedID := parentID + "-11111111-2222-4333-8444-555555555555"
	disallowedID := parentID + "-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for id, cwd := range map[string]string{
		allowedID:    "/workspace/work/project",
		disallowedID: "/workspace/personal/project",
	} {
		require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
			ID:               id,
			Project:          "project",
			Machine:          "local",
			Agent:            "claude",
			Cwd:              cwd,
			ParentSessionID:  &parentID,
			RelationshipType: "fork",
			FilePath:         &path,
		}))
		require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), id, 0))
	}

	first := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, first.Failed)
	second := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, second.Failed)
	allowed, err := env.DB.GetSessionFull(t.Context(), allowedID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, allowed)
	disallowed, err := env.DB.GetSession(t.Context(), disallowedID)
	require.NoError(t, err)
	require.NotNil(t, disallowed,
		"the CWD-rejected stale fork must remain active")

	third := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, third.Failed)
	assert.Zero(t, third.Synced,
		"a rejected stale fork must not force an unchanged source to reparse")
	assert.Equal(t, 1, third.Skipped,
		"the unchanged source must return to the Claude freshness path")

	require.NoError(t, os.Remove(path))
	require.NoError(t, env.Engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), []string{env.ClaudeDir}, false,
	))
	primary, err := env.DB.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, primary)
	disallowed, err = env.DB.GetSession(t.Context(), disallowedID)
	require.NoError(t, err)
	assert.NotNil(t, disallowed,
		"the mixed-CWD skip must not grant proof to the rejected fork")
}

func TestSyncAllParsesPrimaryBeforeTrustingPreservedClaudeForkFreshness(
	t *testing.T,
) {
	t.Parallel()
	env := setupClaudeEnvWithCwdPrefixes(
		t, []string{"/workspace/work"},
	)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "new primary", "/workspace/work/project").
		String()
	path := env.WriteClaudeSession(
		t, "project", "upgrade-primary.jsonl", content,
	)
	info, err := os.Stat(path)
	require.NoError(t, err)
	fileSize := info.Size()
	fileMtime := info.ModTime().UnixNano()
	fileHash := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	parentID := "upgrade-primary"
	staleID := parentID + "-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID:               staleID,
		Project:          "project",
		Machine:          "local",
		Agent:            "claude",
		Cwd:              "/workspace/personal/project",
		ParentSessionID:  &parentID,
		RelationshipType: "fork",
		FilePath:         &path,
		FileSize:         &fileSize,
		FileMtime:        &fileMtime,
		FileHash:         &fileHash,
	}))
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), staleID, 0))

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Synced,
		"legacy fork metadata must not suppress the current parser's first pass")
	primary, err := env.DB.GetSession(t.Context(), parentID)
	require.NoError(t, err)
	assert.NotNil(t, primary,
		"the newly parseable primary session must be archived")
	stale, err := env.DB.GetSession(t.Context(), staleID)
	require.NoError(t, err)
	assert.NotNil(t, stale,
		"the CWD-rejected legacy fork must remain preserved")
}

func TestReconcileWatchRootsReportsSourceMissingClaudeForkTombstone(
	t *testing.T,
) {
	t.Parallel()
	emitter := &syncfixture.Emitter{}
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t), ClaudeDir: t.TempDir()}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {env.ClaudeDir},
		},
		Machine: "local",
		Emitter: emitter,
	})
	t.Cleanup(env.Engine.Close)
	original := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"audit-original","message":{"content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"audit-original","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
	}, "\n") + "\n"
	pureReplay := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"audit-replay","sessionKind":"bg","message":{"content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"audit-replay","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
	}, "\n") + "\n"
	env.WriteClaudeSession(
		t, "project", "audit-original.jsonl", original,
	)
	path := env.WriteClaudeSession(
		t, "project", "audit-replay.jsonl", pureReplay,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced,
		"the original transcript should seed without writing the replay")
	emitter.Reset()
	parentID := "audit-replay"
	staleID := parentID + "-11111111-2222-4333-8444-555555555555"
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID:               staleID,
		Project:          "project",
		Machine:          "local",
		Agent:            "claude",
		Cwd:              "/workspace/work/project",
		ParentSessionID:  &parentID,
		RelationshipType: "fork",
		FilePath:         &path,
	}))
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), staleID, 0))
	require.NoError(t, env.DB.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID: staleID, Machine: "local", Agent: "claude", FilePath: path,
		}},
	))

	stats, tombstoned, err := env.Engine.ReconcileWatchRootsWithStats(
		t.Context(), []string{env.ClaudeDir}, false, nil,
	)
	require.NoError(t, err)
	assert.Zero(t, stats.Synced,
		"a zero-result replay should not report an ordinary session write")
	assert.Equal(t, 1, tombstoned,
		"the audit-facing reconciliation result must report the member tombstone")
	assert.Equal(t, []string{"sessions"}, emitter.Scopes(),
		"member-only reconciliation changes must emit a sessions event")
	stale, err := env.DB.GetSessionFull(t.Context(), staleID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, stale)
}

func TestWatchReconcilePreservesCwdRejectedForkAfterMixedSourceDeleted(
	t *testing.T,
) {
	t.Parallel()
	env := setupClaudeEnvWithCwdPrefixes(
		t, []string{"/workspace/work"},
	)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hello", "/workspace/work/project").
		String()
	path := env.WriteClaudeSession(
		t, "project", "deleted-mixed-cwd.jsonl", content,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	parentID := "deleted-mixed-cwd"
	disallowedID := parentID + "-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID:               disallowedID,
		Project:          "project",
		Machine:          "local",
		Agent:            "claude",
		Cwd:              "/workspace/personal/project",
		ParentSessionID:  &parentID,
		RelationshipType: "fork",
		FilePath:         &path,
	}))
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), disallowedID, 0))

	changed := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hello", "/workspace/work/project").
		AddClaudeAssistant(syncenv.TsEarlyS5, "changed").
		String()
	require.NoError(t, os.WriteFile(path, []byte(changed), 0o644))
	parsed := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, parsed.Failed)
	require.Equal(t, 1, parsed.Synced,
		"the changed mixed-CWD source must take the full write path")

	require.NoError(t, os.Remove(path))
	require.NoError(t, env.Engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), []string{env.ClaudeDir}, false,
	))
	primary, err := env.DB.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, primary)
	disallowed, err := env.DB.GetSession(t.Context(), disallowedID)
	require.NoError(t, err)
	assert.NotNil(t, disallowed,
		"source-wide admission must not authorize deleting the rejected fork")
}

// A full resync where the cwd allow-list vetoes every discovered
// session is an intentional result, not a broken rebuild: the swap
// must proceed and the orphan copy must restore the archived rows
// (the filter gates ingestion only). Without a distinct filtered
// counter the abort guard reads such a run as an unsafe empty
// rebuild and leaves NeedsResync true forever.
func TestResyncAllProceedsWhenAllSessionsCwdFiltered(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	// Archive two sessions with no filter configured.
	env := &syncenv.Env{DB: dbtest.OpenTestDB(t), ClaudeDir: t.TempDir()}
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {env.ClaudeDir},
		},
		Machine: "local",
	})

	first := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "First", "/Users/alice/personal/blog").
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	second := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Second", "/Users/alice/personal/notes").
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	env.WriteClaudeSessionForProject(
		t, "/Users/alice/personal/blog",
		"filtered-one.jsonl", first,
	)
	env.WriteClaudeSessionForProject(
		t, "/Users/alice/personal/notes",
		"filtered-two.jsonl", second,
	)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "filtered-one", 2)
	syncenv.AssertSessionMessageCount(t, env.DB, "filtered-two", 2)

	// Resync with an allow-list that excludes every session.
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {env.ClaudeDir},
		},
		Machine:            "local",
		IncludeCwdPrefixes: []string{"/Users/alice/work"},
	})
	stats := env.Engine.ResyncAll(t.Context(), nil)

	require.False(t, stats.Aborted,
		"all-filtered resync must not abort: %+v", stats.Warnings)
	assert.Equal(t, 0, stats.Synced, "synced")
	assert.Equal(t, 0, stats.Failed, "failed")
	assert.Equal(t, 2, stats.OrphanedCopied, "orphaned copied")

	// The archived sessions survive the swap via the orphan copy.
	syncenv.AssertSessionMessageCount(t, env.DB, "filtered-one", 2)
	syncenv.AssertSessionMessageCount(t, env.DB, "filtered-two", 2)
	assert.False(t, env.DB.NeedsResync(),
		"completed resync must clear the needs-resync marker")
}

func TestSyncAllSourceMissingPrimaryWithRejectedForkReturnsToFreshnessSkip(
	t *testing.T,
) {
	t.Parallel()
	env := setupClaudeEnvWithCwdPrefixes(
		t, []string{"/workspace/work"},
	)
	pureReplay := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"missing-primary","sessionKind":"bg","message":{"content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"missing-primary","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
	}, "\n") + "\n"
	path := env.WriteClaudeSession(
		t, "project", "missing-primary.jsonl", pureReplay,
	)

	parentID := "missing-primary"
	rejectedID := parentID + "-aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID:       parentID,
		Project:  "project",
		Machine:  "local",
		Agent:    "claude",
		Cwd:      "/workspace/work/project",
		FilePath: &path,
	}))
	require.NoError(t, env.DB.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID: parentID, Machine: "local", Agent: "claude", FilePath: path,
		}},
	))
	tombstoned, err := env.DB.MarkSessionSourceMissing(
		t.Context(), "local", "claude", parentID, path,
	)
	require.NoError(t, err)
	require.True(t, tombstoned, "seed a source-missing canonical primary")
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID:               rejectedID,
		Project:          "project",
		Machine:          "local",
		Agent:            "claude",
		Cwd:              "/workspace/personal/project",
		ParentSessionID:  &parentID,
		RelationshipType: "fork",
		FilePath:         &path,
	}))
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), rejectedID, 0))

	first := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, first.Failed)
	second := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, second.Failed)
	assert.Zero(t, second.Synced)
	assert.Equal(t, 1, second.Skipped,
		"a source-missing primary must not defeat the rowless freshness skip")

	primary, err := env.DB.GetSessionFull(t.Context(), parentID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, primary)
	rejected, err := env.DB.GetSession(t.Context(), rejectedID)
	require.NoError(t, err)
	assert.NotNil(t, rejected,
		"the CWD-rejected stale fork must remain active")
}

func TestSyncEngineCursorCwdFilterRelaxationRefreshesStaleRows(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	root := t.TempDir()
	workspaceRoot := syncenv.CursorWorkspaceTempDir(t)
	workspace := filepath.Join(workspaceRoot, "Code", "relaxed")
	require.NoError(t, os.MkdirAll(workspace, 0o755))
	otherRoot := t.TempDir()
	projectDir := syncenv.EncodeCursorProjectDir(workspace)
	sessionID := "55555555-6666-4777-8888-999999999999"
	path := filepath.Join(
		root, projectDir, "agent-transcripts", sessionID+".jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"role":"user","message":{"content":"relax cursor cwd filter"}}`+"\n",
	), 0o644))
	agentDirs := map[parser.AgentType][]string{parser.AgentCursor: {root}}
	d := dbtest.OpenTestDB(t)

	open := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: agentDirs, Machine: "local",
	})
	open.SyncAll(t.Context(), nil)
	open.Close()
	fullID := "cursor:" + sessionID
	syncenv.AssertSessionState(t, d, fullID, func(sess *db.Session) {
		assert.Equal(t, workspace, sess.Cwd)
	})
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET cwd = '' WHERE id = ?", fullID,
		)
		return err
	}))

	vetoing := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: agentDirs, Machine: "local",
		IncludeCwdPrefixes: []string{otherRoot},
	})
	vetoing.SyncAll(t.Context(), nil)
	syncenv.AssertSessionState(t, d, fullID, func(sess *db.Session) {
		assert.Equal(t, workspace, sess.Cwd,
			"the vetoed parse must still reconcile the source-owned cwd")
	})
	require.Less(t, d.GetSessionDataVersion(t.Context(), fullID), db.CurrentDataVersion())

	stats := vetoing.SyncAllSince(t.Context(), time.Now().Add(time.Hour), nil)
	vetoing.Close()
	assert.Zero(t, stats.Failed)
	assert.Less(t, d.GetSessionDataVersion(t.Context(), fullID), db.CurrentDataVersion(),
		"staleness must survive vetoed quick syncs until a parse is admitted")

	relaxed := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: agentDirs, Machine: "local",
		IncludeCwdPrefixes: []string{workspaceRoot},
	})
	t.Cleanup(func() { relaxed.Close() })
	stats = relaxed.SyncAllSince(t.Context(), time.Now().Add(time.Hour), nil)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)
	syncenv.AssertSessionState(t, d, fullID, func(sess *db.Session) {
		assert.Equal(t, workspace, sess.Cwd)
	})
	assert.Equal(t, db.CurrentDataVersion(), d.GetSessionDataVersion(t.Context(), fullID),
		"a relaxed filter must reparse the stale row through the cutoff")
}
