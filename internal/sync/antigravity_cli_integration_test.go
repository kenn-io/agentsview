package sync_test

import (
	"database/sql"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/testjsonl"
)

const antigravityCLITestSchema = `
	CREATE TABLE steps (
		idx integer,
		step_type integer NOT NULL DEFAULT 0,
		step_payload blob,
		PRIMARY KEY (idx))
`

// agyCLIUnknownSchemaAnomaly is the anomaly a run produces when it writes n
// antigravity-cli sessions from the minimal test schema above. That schema is
// not the recognized agy baseline, so its fingerprint maps to an "agy-schema:"
// source_version and the decode-confidence rule flags it as low confidence.
func agyCLIUnknownSchemaAnomaly(n int) sessionwrite.AnomalyStats {
	return sessionwrite.AnomalyStats{
		UnknownSchemaSessionsByAgent: map[string]int{"antigravity-cli": n},
		UnknownSchemaSessionsTotal:   n,
	}
}

func TestSyncEngineAntigravityCLI_HappyPath(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	uuid := "33333333-4444-5555-6666-777777777777"

	// Create subdirectories
	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))

	// Write history.jsonl to map the project
	historyLine := `{"conversationId": "` + uuid + `", "workspace": "/home/user/my-cli-project", "timestamp": 1716244800000, "display": "Initial Prompt"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(env.AntigravityCLIDir, "history.jsonl"), []byte(historyLine), 0o644))

	// Write .pb file
	pbPath := filepath.Join(convDir, uuid+".pb")
	require.NoError(t, os.WriteFile(pbPath, []byte("dummy-pb"), 0o644))

	// Write .trajectory.json
	trajectoryJSON := `{
		"trajectoryId": "` + uuid + `",
		"steps": [
			{
				"type": "CORTEX_STEP_TYPE_USER_INPUT",
				"status": "STATUS_COMPLETED",
				"metadata": {
					"createdAt": "2026-05-20T22:40:00Z"
				},
				"userInput": {
					"userResponse": "Check workspace status"
				}
			},
			{
				"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
				"status": "STATUS_COMPLETED",
				"metadata": {
					"createdAt": "2026-05-20T22:41:00Z"
				},
				"plannerResponse": {
					"thinking": "I should list files",
					"response": "listing files now",
					"toolCalls": [
						{
							"id": "tc-123",
							"name": "run_command",
							"argumentsJson": "{\"CommandLine\":\"ls\"}"
						}
					]
				}
			},
			{
				"type": "CORTEX_STEP_TYPE_RUN_COMMAND",
				"status": "STATUS_COMPLETED",
				"metadata": {
					"createdAt": "2026-05-20T22:42:00Z",
					"executionId": "tc-123"
				},
				"runCommand": {
					"commandLine": "ls",
					"combinedOutput": "\"fileA.go\""
				}
			}
		]
	}`
	trajPath := filepath.Join(convDir, uuid+".trajectory.json")
	require.NoError(t, os.WriteFile(trajPath, []byte(trajectoryJSON), 0o644))

	// First Sync: should ingest 1 session
	stats := syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})
	assert.Equal(t, 1, stats.Synced)

	// Verify database ingestion. The stored project is normalized through
	// the shared cwd/worktree resolver, so the raw workspace path collapses
	// to its basename with dashes folded to underscores.
	assertSessionProjectAndCwd(
		t, env.DB, "antigravity-cli:"+uuid,
		"my_cli_project", "/home/user/my-cli-project",
	)
	// Expected messages:
	// 1. User: "Check workspace status"
	// 2. Assistant: "listing files now" (with tool calls and thoughts)
	// (Note: synthetic empty-content User message with tool results is paired and filtered out by the engine)
	syncenv.AssertSessionMessageCount(t, env.DB, "antigravity-cli:"+uuid, 2)

	msgs := syncenv.FetchMessages(t, env.DB, "antigravity-cli:"+uuid)
	require.Len(t, msgs, 2)

	assert.Equal(t, "user", msgs[0].Role)
	assert.Equal(t, "Check workspace status", msgs[0].Content)

	assert.Equal(t, "assistant", msgs[1].Role)
	assert.Equal(t, "listing files now", msgs[1].Content)
}

// TestSyncEngineAntigravityCLI_StaleDataVersionRenormalizesProject covers
// archives written before data version 92: their rows store the raw
// workspace path as the project, and the source files are unchanged, so no
// fingerprint movement can trigger a reparse. The stale per-session data
// version alone must defeat the unchanged-source skip so an ordinary
// incremental sync replaces the raw path with the normalized project name.
func TestSyncEngineAntigravityCLI_StaleDataVersionRenormalizesProject(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	uuid := "aaaaaaaa-1111-4222-8333-bbbbbbbbbbbb"
	sessionID := "antigravity-cli:" + uuid

	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	historyLine := `{"conversationId": "` + uuid +
		`", "workspace": "/home/user/my-cli-project"}` + "\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(env.AntigravityCLIDir, "history.jsonl"),
		[]byte(historyLine), 0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(convDir, uuid+".pb"), []byte("pb-stub"), 0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(convDir, uuid+".trajectory.json"),
		[]byte(antigravityCLISingleUserTrajectory(uuid, "hello")), 0o644,
	))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1})
	assertSessionProject(t, env.DB, sessionID, "my_cli_project")

	// Simulate the archive an older binary left behind: the raw workspace
	// path stored as the project, stamped with data version 91 -- the last
	// version whose parser stored workspace paths unnormalized. The current
	// version must stay above 91 for these rows to reparse.
	require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET project = ?, data_version = 91 WHERE id = ?",
			"/home/user/my-cli-project", sessionID,
		)
		return err
	}))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1})
	assertSessionProject(t, env.DB, sessionID, "my_cli_project")
	assert.Equal(t, db.CurrentDataVersion(), env.DB.GetSessionDataVersion(t.Context(), sessionID),
		"reparse must restamp the session at the current data version")
}

// TestSyncEngineAntigravityCLI_DisabledProjectDiscoveryHonoredBySyncAll pins
// the DisableFilesystemProjectDiscovery contract on the full-sync path:
// every sync entry point, not just SyncPaths, must put the policy on the
// context that reaches provider parsing. The fixture workspace is a real git
// worktree whose repository name differs from the worktree's directory
// basename, so a full sync that probes the filesystem stores the repository
// name instead of the lexical basename and fails this test.
func TestSyncEngineAntigravityCLI_DisabledProjectDiscoveryHonoredBySyncAll(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available in PATH")
	}
	gitRun := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}
	gitRoot := t.TempDir()
	mainRepo := filepath.Join(gitRoot, "grouping-repo")
	require.NoError(t, os.MkdirAll(mainRepo, 0o755))
	gitRun(mainRepo, "init", "-q", "-b", "main")
	gitRun(mainRepo,
		"-c", "user.email=test@example.com",
		"-c", "user.name=Test User",
		"-c", "commit.gpgsign=false",
		"commit", "--allow-empty", "-q", "-m", "seed",
	)
	worktree := filepath.Join(gitRoot, "feature-checkout")
	gitRun(mainRepo, "worktree", "add", "-q", "-b", "feature", worktree)

	cliDir := t.TempDir()
	convDir := filepath.Join(cliDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	uuid := "bbbbbbbb-2222-4333-8444-cccccccccccc"
	historyLine, err := json.Marshal(map[string]string{
		"conversationId": uuid,
		"workspace":      worktree,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(
		filepath.Join(cliDir, "history.jsonl"),
		append(historyLine, '\n'), 0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(convDir, uuid+".pb"), []byte("pb-stub"), 0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(convDir, uuid+".trajectory.json"),
		[]byte(antigravityCLISingleUserTrajectory(uuid, "hello")), 0o644,
	))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravityCLI: {cliDir},
		},
		Machine:                           "local",
		DisableFilesystemProjectDiscovery: true,
	})
	defer engine.Close()

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	assertSessionProject(t, database, "antigravity-cli:"+uuid, "feature_checkout")
}

func TestSyncEngineAntigravityCLI_ParentLinkArrivalOrder(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		firstChild bool
	}{
		{name: "child before parent", firstChild: true},
		{name: "parent before child", firstChild: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
			const (
				parentID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
				childID  = "11111111-2222-4333-8444-555555555555"
			)
			convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
			require.NoError(t, os.MkdirAll(convDir, 0o755))

			writeSession := func(id, parent, prompt string) {
				t.Helper()
				require.NoError(t, os.WriteFile(
					filepath.Join(convDir, id+".pb"), []byte("pb-stub"), 0o644,
				))
				trajectory := antigravityCLISingleUserTrajectory(id, prompt)
				if parent != "" {
					trajectory = antigravityCLIParentedTrajectory(id, parent, prompt)
				}
				require.NoError(t, os.WriteFile(
					filepath.Join(convDir, id+".trajectory.json"),
					[]byte(trajectory), 0o644,
				))
			}
			assertChildLink := func() {
				t.Helper()
				syncenv.AssertSessionState(t, env.DB, "antigravity-cli:"+childID, func(sess *db.Session) {
					require.NotNil(t, sess.ParentSessionID)
					assert.Equal(t, "antigravity-cli:"+parentID, *sess.ParentSessionID)
					assert.Equal(t, "subagent", sess.RelationshipType)
				})
			}

			if tc.firstChild {
				writeSession(childID, parentID, "child prompt")
			} else {
				writeSession(parentID, "", "parent prompt")
			}
			syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
				TotalSessions: 1,
				Synced:        1,
			})
			if tc.firstChild {
				assertChildLink()
				writeSession(parentID, "", "parent prompt")
			} else {
				writeSession(childID, parentID, "child prompt")
			}
			syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
				TotalSessions: 2,
				Synced:        1,
				Skipped:       1,
			})
			assertChildLink()
		})
	}
}

func TestSyncEngineAntigravityCLI_SidecarUpdates(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	syncUUID := "44444444-5555-6666-7777-888888888888"
	sinceUUID := "77777777-8888-9999-0000-111111111111"

	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))

	history := `{"conversationId": "` + syncUUID + `", "workspace": "/home/user/workspace-abc", "timestamp": 1716244800000, "display": "History Prompt"}` + "\n" +
		`{"conversationId": "` + sinceUUID + `", "workspace": "/home/user/workspace-since", "timestamp": 1716244800000, "display": "History Prompt Since"}` + "\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(env.AntigravityCLIDir, "history.jsonl"),
		[]byte(history), 0o644,
	))

	syncPBPath := filepath.Join(convDir, syncUUID+".pb")
	require.NoError(t, os.WriteFile(syncPBPath, []byte("dummy-pb"), 0o644))
	sincePBPath := filepath.Join(convDir, sinceUUID+".pb")
	require.NoError(t, os.WriteFile(sincePBPath, []byte("dummy-pb"), 0o644))
	oldTime := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(sincePBPath, oldTime, oldTime))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2,
		Synced:        2,
		Skipped:       0,
	})

	syncenv.AssertSessionMessageCount(t, env.DB, "antigravity-cli:"+syncUUID, 1)
	msgs := syncenv.FetchMessages(t, env.DB, "antigravity-cli:"+syncUUID)
	require.Len(t, msgs, 1)
	assert.Equal(t, "History Prompt", msgs[0].Content)
	syncenv.AssertSessionMessageCount(t, env.DB, "antigravity-cli:"+sinceUUID, 1)
	msgs = syncenv.FetchMessages(t, env.DB, "antigravity-cli:"+sinceUUID)
	require.Len(t, msgs, 1)
	assert.Equal(t, "History Prompt Since", msgs[0].Content)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2,
		Synced:        0,
		Skipped:       2,
	})

	trajPath := filepath.Join(convDir, syncUUID+".trajectory.json")
	trajectoryJSON := antigravityCLISingleUserTrajectory(
		syncUUID, "New Prompt from Trajectory",
	)
	require.NoError(t, os.WriteFile(trajPath, []byte(trajectoryJSON), 0o644))
	trajectoryTime := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(trajPath, trajectoryTime, trajectoryTime))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2,
		Synced:        1,
		Skipped:       1,
	})

	syncenv.AssertSessionMessageCount(t, env.DB, "antigravity-cli:"+syncUUID, 1)
	msgs = syncenv.FetchMessages(t, env.DB, "antigravity-cli:"+syncUUID)
	require.Len(t, msgs, 1)
	assert.Equal(t, "New Prompt from Trajectory", msgs[0].Content)

	cutoff := time.Now()

	sinceTrajPath := filepath.Join(convDir, sinceUUID+".trajectory.json")
	sinceTrajectoryJSON := antigravityCLISingleUserTrajectory(
		sinceUUID, "Prompt from SyncAllSince Trajectory",
	)
	require.NoError(t, os.WriteFile(
		sinceTrajPath, []byte(sinceTrajectoryJSON), 0o644,
	))
	sinceTrajectoryTime := cutoff.Add(time.Minute)
	require.NoError(t, os.Chtimes(
		sinceTrajPath, sinceTrajectoryTime, sinceTrajectoryTime,
	))

	stats := env.Engine.SyncAllSince(t.Context(), cutoff, nil)
	require.Equal(t, 1, stats.Synced, "synced = %d, want 1", stats.Synced)

	msgs = syncenv.FetchMessages(t, env.DB, "antigravity-cli:"+sinceUUID)
	require.Len(t, msgs, 1)
	assert.Equal(t, "Prompt from SyncAllSince Trajectory", msgs[0].Content)
}

func TestSyncEngineAntigravityCLI_SyncAllSinceReSyncsDBWalUpdate(t *testing.T) {
	logs := testkit.CaptureLog(t)
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	uuid := "22222222-3333-4444-5555-777777777777"
	sessionID := "antigravity-cli:" + uuid

	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))

	historyLine := `{"conversationId": "` + uuid + `", "workspace": "/home/user/workspace-db-wal", "timestamp": 1716244800000, "display": "Initial database prompt text"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(env.AntigravityCLIDir, "history.jsonl"), []byte(historyLine), 0o644))

	dbPath := filepath.Join(convDir, uuid+".db")
	createAntigravityCLIDisplayStepDB(t, dbPath, "Initial database prompt text")

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
		Anomalies:     agyCLIUnknownSchemaAnomaly(1),
	})

	baseInfo, err := os.Stat(dbPath)
	require.NoError(t, err)
	baseMtime := baseInfo.ModTime()

	// A changed SQLite page can require a fresh read of the steps, but an
	// append must leave the archived prompt and its search index untouched.
	for _, op := range []string{"UPDATE", "DELETE"} {
		_, err := env.DB.Writer().Exec(t.Context(), "CREATE TRIGGER guard_"+op+" BEFORE "+op+` ON messages
			WHEN OLD.ordinal = 0 BEGIN SELECT RAISE(ABORT, 'rewrote original prompt'); END`)
		require.NoError(t, err)
	}

	writer := openAntigravityCLITestWALDB(t, dbPath)
	defer writer.Close()
	insertAntigravityCLIStep(t, writer, 1, 15, "Assistant response from WAL text")
	walTime := baseMtime.Add(time.Minute)
	require.NoError(t, os.Chtimes(dbPath+"-wal", walTime, walTime))

	walInfo, err := os.Stat(dbPath + "-wal")
	require.NoError(t, err, "expected WAL sidecar after uncheckpointed write")
	require.Greater(t, walInfo.ModTime().UnixNano(), baseMtime.UnixNano())

	require.NoError(t, os.Chtimes(dbPath, baseMtime, baseMtime))
	baseAfter, err := os.Stat(dbPath)
	require.NoError(t, err)
	require.Equal(t, baseInfo.Size(), baseAfter.Size(), "base DB size changed")
	require.Equal(t, baseMtime.UnixNano(), baseAfter.ModTime().UnixNano(),
		"base DB mtime should not reveal WAL-only update")

	stats := env.Engine.SyncAllSince(t.Context(), baseMtime.Add(time.Nanosecond), nil)
	assert.Equal(t, 1, stats.TotalSessions)
	assert.Equal(t, 1, stats.Synced)
	assert.Equal(t, 0, stats.Skipped)

	syncenv.AssertSessionMessageCount(t, env.DB, sessionID, 2)
	msgs := syncenv.FetchMessages(t, env.DB, sessionID)
	require.Len(t, msgs, 2)
	assert.Equal(t, "Initial database prompt text", msgs[0].Content)
	assert.Equal(t, "Assistant response from WAL text", msgs[1].Content)
	testkit.AssertLogContains(t, logs, "full parse antigravity-cli", "new conversation", "conversation source changed")
}

func TestSyncEngineAntigravityCLI_MalformedSidecarFallback(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	uuid := "55555555-6666-7777-8888-999999999999"

	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))

	historyLine := `{"conversationId": "` + uuid + `", "workspace": "/home/user/workspace-xyz", "timestamp": 1716244800000, "display": "History Prompt"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(env.AntigravityCLIDir, "history.jsonl"), []byte(historyLine), 0o644))

	pbPath := filepath.Join(convDir, uuid+".pb")
	require.NoError(t, os.WriteFile(pbPath, []byte("dummy-pb"), 0o644))

	// Malformed sidecar
	trajPath := filepath.Join(convDir, uuid+".trajectory.json")
	require.NoError(t, os.WriteFile(trajPath, []byte("invalid-json{"), 0o644))

	// Ingest: Should fall back to reading history.jsonl safely
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	syncenv.AssertSessionMessageCount(t, env.DB, "antigravity-cli:"+uuid, 1)
	msgs := syncenv.FetchMessages(t, env.DB, "antigravity-cli:"+uuid)
	require.Len(t, msgs, 1)
	assert.Equal(t, "History Prompt", msgs[0].Content)
}

func TestSyncEngineAntigravityCLI_DBFallbackRetries(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	malformedUUID := "77777777-8888-9999-aaaa-bbbbbbbbbbbb"
	filteredUUID := "88888888-9999-aaaa-bbbb-cccccccccccc"
	malformedSessionID := "antigravity-cli:" + malformedUUID
	filteredSessionID := "antigravity-cli:" + filteredUUID

	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))

	history := `{"conversationId": "` + malformedUUID + `", "workspace": "/home/user/workspace-db", "timestamp": 1716244800000, "display": "History Prompt"}` + "\n" +
		`{"conversationId": "` + filteredUUID + `", "workspace": "/home/user/workspace-db-filtered", "timestamp": 1716244800000, "display": "Filtered History Prompt"}` + "\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(env.AntigravityCLIDir, "history.jsonl"),
		[]byte(history), 0o644,
	))

	malformedDBPath := filepath.Join(convDir, malformedUUID+".db")
	require.NoError(t, os.WriteFile(malformedDBPath, []byte("not a sqlite database"), 0o644))
	filteredDBPath := filepath.Join(convDir, filteredUUID+".db")
	createAntigravityCLIUndisplayableStepDB(t, filteredDBPath)

	// An unreadable DB fails instead of storing history prompts as its
	// transcript. A readable DB whose steps do not display still stores
	// the history fallback and stays stale.
	wantStats := sync.SyncStats{
		TotalSessions: 2,
		Synced:        1,
		Skipped:       0,
		Failed:        2,
		Anomalies:     agyCLIUnknownSchemaAnomaly(1),
	}
	syncenv.RunSyncAndAssert(t, env.Engine, wantStats)

	sess, err := env.DB.GetSession(t.Context(), malformedSessionID)
	require.NoError(t, err)
	assert.Nil(t, sess, "an unreadable DB must not create a history-only session")
	syncenv.AssertSessionMessageCount(t, env.DB, filteredSessionID, 1)
	msgs := syncenv.FetchMessages(t, env.DB, filteredSessionID)
	require.Len(t, msgs, 1)
	assert.Equal(t, "Filtered History Prompt", msgs[0].Content)
	assert.Less(t, env.DB.GetSessionDataVersion(t.Context(), filteredSessionID), db.CurrentDataVersion(),
		"DB fallback after dropping all raw steps should stay stale so unchanged syncs retry")

	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), filteredSessionID, db.CurrentDataVersion()))
	touched := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(filteredDBPath, touched, touched), "force fallback rewrite")
	wantPreserved := sync.SyncStats{TotalSessions: 2, Failed: 2}
	syncenv.RunSyncAndAssert(t, env.Engine, wantPreserved)
	assert.Less(t, env.DB.GetSessionDataVersion(t.Context(), filteredSessionID), db.CurrentDataVersion(),
		"DB fallback after dropping all raw steps should demote previously current rows")

	syncenv.RunSyncAndAssert(t, env.Engine, wantPreserved)
	assert.Less(t, env.DB.GetSessionDataVersion(t.Context(), filteredSessionID), db.CurrentDataVersion(),
		"unchanged DB fallback after dropping all raw steps should keep retrying")
}

func TestSyncEngineAntigravityCLI_UnreadableDBKeepsArchivedMessages(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	uuid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	sessionID := "antigravity-cli:" + uuid

	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))

	historyLine := `{"conversationId": "` + uuid + `", "workspace": "/home/user/workspace-db-retry", "timestamp": 1716244800000, "display": "Initial database prompt text"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(env.AntigravityCLIDir, "history.jsonl"), []byte(historyLine), 0o644))

	dbPath := filepath.Join(convDir, uuid+".db")
	createAntigravityCLIDisplayStepDB(t, dbPath, "Initial database prompt text")
	conn := openAntigravityCLITestDB(t, dbPath)
	insertAntigravityCLIStep(t, conn, 1, 15, "Initial assistant response text")
	require.NoError(t, conn.Close())

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
		Anomalies:     agyCLIUnknownSchemaAnomaly(1),
	})
	syncenv.AssertSessionMessageCount(t, env.DB, sessionID, 2)
	archived := antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, sessionID))
	require.Contains(t, archived, "Initial assistant response text")

	require.NoError(t, os.WriteFile(dbPath, []byte("not a sqlite database"), 0o644))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        0,
		Skipped:       0,
		Failed:        1,
	})

	assert.Equal(t, archived, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, sessionID)),
		"an unreadable DB must not replace the archived reply with history prompts")
}

func TestSyncEngineAntigravityCLI_InterruptedWrite(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	const uuid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	const sessionID = "antigravity-cli:" + uuid
	dir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, uuid+".db")
	createAntigravityCLIDisplayStepDB(t, path, "Initial database prompt text")
	conn := openAntigravityCLITestDB(t, path)
	insertAntigravityCLIStep(t, conn, 1, 15, "Initial assistant response text")
	require.NoError(t, conn.Close())
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	messages := func() []string {
		return antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, sessionID))
	}
	archived := messages()
	require.Contains(t, archived, "Initial assistant response text")

	conn = openAntigravityCLITestDB(t, path)
	insertAntigravityCLIStep(t, conn, 2, 15, "Committed reply")
	require.NoError(t, conn.Close())
	// Recovery removes this incomplete header without rewriting the database.
	require.NoError(t, os.WriteFile(path+"-journal", []byte{0xd9, 0xd5, 0x05, 0xf9}, 0o600))
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), sessionID, db.CurrentDataVersion()-1))

	first := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, first.Failed)
	require.Contains(t, first.FileFailure, filepath.Base(path))
	require.Zero(t, env.Engine.SyncAll(t.Context(), nil).Failed)

	// Activity in another conversation changes the shared files, but not this transcript.
	const other = "11111111-2222-4333-8444-555555555555"
	history := `{"conversationId":"` + other + `","workspace":"/work/other","display":"Another prompt","timestamp":1716244800000}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(env.AntigravityCLIDir, "history.jsonl"), []byte(history), 0o600))
	assert.Zero(t, env.Engine.SyncAll(t.Context(), nil).Failed)
	cache := filepath.Join(env.AntigravityCLIDir, "cache", "last_conversations.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(cache), 0o755))
	require.NoError(t, os.WriteFile(cache, []byte(`{"/work/other":"`+other+`"}`), 0o600))
	assert.Zero(t, env.Engine.SyncAll(t.Context(), nil).Failed)
	require.NoError(t, env.Engine.ReconcileWatchRoots(t.Context(), []string{env.AntigravityCLIDir}, true))
	assert.Equal(t, archived, messages())

	// A writable connection lets SQLite remove the incomplete journal.
	conn = openAntigravityCLITestDB(t, path)
	var count int
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT count(*) FROM steps").Scan(&count))
	require.NoError(t, conn.Close())
	require.Equal(t, 3, count)
	require.NoFileExists(t, path+"-journal")
	require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{path + "-journal"}))
	assert.Equal(t, append(archived, "Committed reply"), messages())
}

func TestAntigravityUpgradeRestoresClearedInputs(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root := t.TempDir()
			require.NoError(t, os.CopyFS(root, os.DirFS(filepath.Join("../parser/testdata/data-version-corpus", string(agent)))))
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local",
			})
			t.Cleanup(engine.Close)
			require.Zero(t, engine.SyncAll(ctx, nil).Failed)
			id := string(agent) + ":77777777-8888-9999-aaaa-bbbbbbbbbbbb"
			read := func() db.Message {
				messages, err := database.GetAllMessages(ctx, id)
				require.NoError(t, err)
				for _, message := range messages {
					for _, call := range message.ToolCalls {
						if call.ToolName == "read_file" {
							return message
						}
					}
				}
				require.FailNow(t, "no read_file call")
				return db.Message{}
			}
			whole := read()
			require.JSONEq(t, `{"EndLine":20,"Path":"/workspace/project/a.go"}`, whole.ToolCalls[0].InputJSON)
			note := "keep this"
			_, err := database.PinMessage(ctx, id, whole.ID, &note)
			require.NoError(t, err)

			// Earlier versions saved the call without its input, and showed
			// the tool's name in place of the file.
			const legacy = "[Read: read_file]"
			require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET input_json = NULL, file_path = NULL WHERE message_id = ?`, whole.ID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE messages SET content = ?, content_length = ? WHERE id = ?`, legacy, len(legacy), whole.ID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version = 294`); err != nil {
					return err
				}
				return db.WriteUserVersion(ctx, tx, 294)
			}))
			require.Empty(t, read().ToolCalls[0].InputJSON)
			require.Equal(t, legacy, read().Content)
			require.NotEqual(t, legacy, whole.Content)
			require.NoError(t, database.SetDataVersion(ctx))

			require.Zero(t, engine.SyncAll(ctx, nil).Failed)
			restored := read()
			assert.Equal(t, whole.ToolCalls[0].InputJSON, restored.ToolCalls[0].InputJSON)
			assert.Equal(t, whole.Content, restored.Content)
			assert.Equal(t, whole.ID, restored.ID, "the message is updated in place")
			assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, id))
			pins, err := database.ListPinnedMessages(ctx, id, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, restored.ID, pins[0].MessageID)
			assert.Equal(t, &note, pins[0].Note)
		})
	}
}

// A repair can arrive together with another change that moves the message. The
// pinned message shares its earlier text with other calls of the same tool.
func TestReplacementFindsRepairedPinAmongEqualHeadings(t *testing.T) {
	t.Parallel()
	const legacy = "[Read: read_file]"
	for _, tc := range []struct {
		name    string
		sameSec bool
		want    bool
	}{{"own time", false, true}, {"shared time", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := dbtest.OpenTestDB(t)
			stamp := func(i int) string {
				if tc.sameSec {
					return "2026-05-17T01:40:10Z"
				}
				return fmt.Sprintf("2026-05-17T01:40:1%dZ", i)
			}
			reply := func(ordinal, i int, text, prior string) db.Message {
				return db.Message{SessionID: "s", Ordinal: ordinal, Role: "assistant", Content: text, PriorContent: prior, Timestamp: stamp(i)}
			}
			require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "s", Project: "p", Machine: "local", Agent: "antigravity-cli"}))
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []db.Message{
				reply(0, 0, "first reply", ""), reply(1, 1, legacy, ""), reply(2, 2, legacy, ""), reply(3, 3, legacy, ""),
			}))
			saved, err := d.GetAllMessages(ctx, "s")
			require.NoError(t, err)
			note := "the second file"
			_, err = d.PinMessage(ctx, "s", saved[2].ID, &note)
			require.NoError(t, err)

			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []db.Message{
				{SessionID: "s", Ordinal: 0, Role: "user", Content: "an inserted prompt", Timestamp: "2026-05-17T01:40:00Z"},
				reply(1, 0, "another first reply", ""), reply(2, 1, "[Read: a.go]", legacy), reply(3, 2, "[Read: b.go]", legacy), reply(4, 3, "[Read: a.go]", legacy),
			}))
			pins, err := d.ListPinnedMessages(ctx, "s", "")
			require.NoError(t, err)
			if !tc.want {
				assert.Empty(t, pins, "nothing tells the calls apart")
				return
			}
			require.Len(t, pins, 1)
			assert.Equal(t, 3, pins[0].Ordinal)
			assert.Equal(t, &note, pins[0].Note)
		})
	}
}

func TestRebuildAntigravityCLIDeferredKeepsArchivedHistory(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	const uuid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	const healthy = "11111111-2222-4333-8444-555555555555"
	const sessionID = "antigravity-cli:" + uuid
	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	history := `{"conversationId":"` + uuid + `","workspace":"/work/project","timestamp":1716244800000,"display":"Initial database prompt text"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(env.AntigravityCLIDir, "history.jsonl"), []byte(history), 0o600))
	path := filepath.Join(convDir, uuid+".db")
	createAntigravityCLIDisplayStepDB(t, path, "Initial database prompt text")
	conn := openAntigravityCLITestDB(t, path)
	insertAntigravityCLIStep(t, conn, 1, 15, "Initial assistant response text")
	require.NoError(t, conn.Close())
	initial := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, initial.Deferred)
	archived := antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, sessionID))
	require.Contains(t, archived, "Initial assistant response text")
	conn = openAntigravityCLITestDB(t, path)
	_, err := conn.ExecContext(t.Context(), "DELETE FROM steps")
	require.NoError(t, err)
	// A checkpoint step (23) carries no body this reader shows.
	_, err = conn.ExecContext(t.Context(),
		`INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 23, ?)`,
		[]byte{0x08, 23})
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	healthyPath := filepath.Join(convDir, healthy+".db")
	createAntigravityCLIDisplayStepDB(t, healthyPath, "healthy database prompt text")
	stats := env.Engine.ResyncAll(t.Context(), nil)
	require.Positive(t, stats.Failed)
	require.True(t, stats.ArchiveRebuilt)
	assert.Equal(t, archived, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, sessionID)))
	assert.Contains(t, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, "antigravity-cli:"+healthy)), "healthy database prompt text")
	assert.Less(t, env.DB.GetSessionDataVersion(t.Context(), sessionID), db.CurrentDataVersion())
	env.Engine.SyncAll(t.Context(), nil)
	assert.Equal(t, archived, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, sessionID)))
	require.NoError(t, env.Engine.SyncSingleSession(sessionID))
	assert.Equal(t, archived, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, sessionID)))
	conn = openAntigravityCLITestDB(t, path)
	_, err = conn.ExecContext(t.Context(), "DELETE FROM steps")
	require.NoError(t, err)
	insertAntigravityCLIStep(t, conn, 0, 14, "Recovered database prompt text")
	insertAntigravityCLIStep(t, conn, 1, 15, "Recovered assistant response text")
	require.NoError(t, conn.Close())
	env.Engine.SyncAll(t.Context(), nil)
	assert.Contains(t, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, sessionID)), "Recovered assistant response text")
	assert.Equal(t, db.CurrentDataVersion(), env.DB.GetSessionDataVersion(t.Context(), sessionID))
}

func TestRebuildAntigravityCLIFallbackPreservesPushedSnapshot(t *testing.T) {
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	const uuid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	const id = "antigravity-cli:" + uuid
	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	history := `{"conversationId":"` + uuid + `","workspace":"/work/project","timestamp":1716244800000,"display":"History Prompt"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(env.AntigravityCLIDir, "history.jsonl"), []byte(history), 0o600))
	createAntigravityCLIUndisplayableStepDB(t, filepath.Join(convDir, uuid+".db"))
	receipt := db.SessionPushReceipt{SessionID: id, SourceOrigin: "source", PayloadHash: strings.Repeat("a", 64)}
	write := db.SessionBatchWrite{Session: db.Session{ID: id, Agent: string(parser.AgentAntigravityCLI), Machine: "source", MessageCount: 1, UserMessageCount: 1}, Messages: []db.Message{{SessionID: id, Role: "user", Content: "accepted snapshot"}}, ReplaceMessages: true, DataVersion: db.CurrentDataVersion()}
	_, err := env.DB.ApplySessionPush(t.Context(), receipt, write)
	require.NoError(t, err)
	const deferredUUID = "11111111-2222-4333-8444-555555555555"
	deferredID := "antigravity-cli:" + deferredUUID
	createAntigravityCLIUndisplayableStepDB(t, filepath.Join(convDir, deferredUUID+".db"))
	_, err = env.DB.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{Session: db.Session{ID: deferredID, Agent: string(parser.AgentAntigravityCLI), Machine: "local", MessageCount: 1}, Messages: []db.Message{{SessionID: deferredID, Role: "user", Content: "saved history"}}, ReplaceMessages: true, DataVersion: db.CurrentDataVersion()}})
	require.NoError(t, err)
	kiroDir := t.TempDir()
	kiro := syncenv.CreateKiroSQLiteDB(t, kiroDir)
	payload := syncenv.ReadKiroSQLiteFixture(t, "standard_payload.json")
	for _, member := range []string{"one", "two"} {
		kiro.AddSession(t, "/work/project", member, payload, 1779012000000, 1779012030000)
		kiroID := "kiro:" + member
		kiroReceipt := db.SessionPushReceipt{SessionID: kiroID, SourceOrigin: "source", PayloadHash: strings.Repeat("a", 64)}
		kiroWrite := db.SessionBatchWrite{Session: db.Session{ID: kiroID, Agent: "kiro", Machine: "source", MessageCount: 1}, Messages: []db.Message{{SessionID: kiroID, Role: "user", Content: "kiro snapshot"}}, ReplaceMessages: true, DataVersion: db.CurrentDataVersion()}
		_, err := env.DB.ApplySessionPush(t.Context(), kiroReceipt, kiroWrite)
		require.NoError(t, err)
	}
	engine := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {env.AntigravityCLIDir}, parser.AgentKiro: {kiroDir}}, Machine: "local"})
	t.Cleanup(engine.Close)
	stats := engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "%v", stats.Warnings)
	require.True(t, stats.ArchiveRebuilt)
	assert.Equal(t, db.CurrentDataVersion(), env.DB.GetSessionDataVersion(t.Context(), id))
	assert.Equal(t, []string{"accepted snapshot"}, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, id)))
	assert.Equal(t, []string{"saved history"}, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, deferredID)))
	assert.Less(t, env.DB.GetSessionDataVersion(t.Context(), deferredID), db.CurrentDataVersion())
	for _, id := range []string{"kiro:one", "kiro:two"} {
		assert.Equal(t, []string{"kiro snapshot"}, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, id)))
	}
}

func TestRebuildAntigravityCLIFallbackWithFilteredSource(t *testing.T) {
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	const uuid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	const id = "antigravity-cli:" + uuid
	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	history := `{"conversationId":"` + uuid + `","workspace":"/allowed/project","timestamp":1716244800000,"display":"History Prompt"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(env.AntigravityCLIDir, "history.jsonl"), []byte(history), 0o600))
	createAntigravityCLIUndisplayableStepDB(t, filepath.Join(convDir, uuid+".db"))
	receipt := db.SessionPushReceipt{SessionID: id, SourceOrigin: "source", PayloadHash: strings.Repeat("a", 64)}
	write := db.SessionBatchWrite{Session: db.Session{ID: id, Agent: string(parser.AgentAntigravityCLI), Machine: "source", MessageCount: 1, UserMessageCount: 1}, Messages: []db.Message{{SessionID: id, Role: "user", Content: "accepted snapshot"}}, ReplaceMessages: true, DataVersion: db.CurrentDataVersion()}
	_, err := env.DB.ApplySessionPush(t.Context(), receipt, write)
	require.NoError(t, err)
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	path := filepath.Join(project, "filtered.jsonl")
	content := testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:00Z", "native", "/outside/project").String()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	_, err = env.DB.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{Session: db.Session{ID: "filtered", Agent: "claude", Machine: "local", Cwd: "/outside/project", FilePath: &path, MessageCount: 1, UserMessageCount: 1}, Messages: []db.Message{{SessionID: "filtered", Role: "user", Content: "archived local"}}, ReplaceMessages: true, DataVersion: db.CurrentDataVersion()}})
	require.NoError(t, err)
	engine := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {env.AntigravityCLIDir}, parser.AgentClaude: {root}}, Machine: "local", IncludeCwdPrefixes: []string{"/allowed"}})
	t.Cleanup(engine.Close)
	stats := engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "%v", stats.Warnings)
	require.True(t, stats.ArchiveRebuilt)
	assert.Equal(t, db.CurrentDataVersion(), env.DB.GetSessionDataVersion(t.Context(), id))
	assert.Equal(t, []string{"accepted snapshot"}, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, id)))
	assert.Equal(t, []string{"archived local"}, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, "filtered")))
}

func TestSyncSingleSessionAntigravityCLI_UnreadableDBKeepsArchivedMessages(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	uuid := "99999999-aaaa-bbbb-cccc-dddddddddddd"
	sessionID := "antigravity-cli:" + uuid

	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))

	historyLine := `{"conversationId": "` + uuid + `", "workspace": "/home/user/workspace-db-single", "timestamp": 1716244800000, "display": "Initial database prompt text"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(env.AntigravityCLIDir, "history.jsonl"), []byte(historyLine), 0o644))

	dbPath := filepath.Join(convDir, uuid+".db")
	createAntigravityCLIDisplayStepDB(t, dbPath, "Initial database prompt text")
	conn := openAntigravityCLITestDB(t, dbPath)
	insertAntigravityCLIStep(t, conn, 1, 15, "Initial assistant response text")
	require.NoError(t, conn.Close())
	require.NoError(t, env.Engine.SyncSingleSession(sessionID))
	archived := antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, sessionID))
	require.Contains(t, archived, "Initial assistant response text")

	// An explicit single-session sync (the file-watcher path) of a .db
	// that can no longer be read reports the error and keeps the
	// archived transcript rather than storing history prompts over it.
	require.NoError(t, os.WriteFile(dbPath, []byte("not a sqlite database"), 0o644))
	require.Error(t, env.Engine.SyncSingleSession(sessionID))

	assert.Equal(t, archived, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, sessionID)))
}

func antigravityCLIMessageContents(msgs []db.Message) []string {
	contents := make([]string, len(msgs))
	for i, m := range msgs {
		contents[i] = m.Content
	}
	return contents
}

// writeAntigravityCLIInferredProjectFixture writes a .db session whose
// history.jsonl row omits conversationId, so the workspace can only reach
// the session row through the GH #579 prompt/timestamp inference fallback.
// The fixture step carries no timestamp, so the parser falls back to the
// .db mtime; pinning it with Chtimes keeps the 60s window deterministic.
func writeAntigravityCLIInferredProjectFixture(
	t *testing.T, env *syncenv.Env, uuid, display, workspace string,
	dbMtime, rowTime time.Time,
) {
	t.Helper()

	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))

	historyLine := fmt.Sprintf(
		`{"workspace": %q, "timestamp": %d, "display": %q}`+"\n",
		workspace, rowTime.UnixMilli(), display,
	)
	require.NoError(t, os.WriteFile(
		filepath.Join(env.AntigravityCLIDir, "history.jsonl"),
		[]byte(historyLine), 0o644,
	))

	dbPath := filepath.Join(convDir, uuid+".db")
	createAntigravityCLIDisplayStepDB(t, dbPath, "Fix the flux capacitor BUG")
	require.NoError(t, os.Chtimes(dbPath, dbMtime, dbMtime))
}

func TestSyncEngineAntigravityCLI_InferredProjectWithoutConversationID(t *testing.T) {
	base := time.UnixMilli(1716244800000)
	// Display differs from the stored prompt in case and extra
	// leading/trailing/internal whitespace; only the normalized
	// (lowercased, whitespace-collapsed) forms match.
	const display = "  fix  THE Flux   Capacitor Bug "
	const workspace = "/home/user/inferred-project"

	tests := []struct {
		name        string
		rowTime     time.Time
		wantProject string
		wantCwd     string
	}{
		{
			name:        "normalized match within window infers project",
			rowTime:     base.Add(10 * time.Second),
			wantProject: "inferred_project",
			wantCwd:     workspace,
		},
		{
			name:        "match outside 60s window leaves project empty",
			rowTime:     base.Add(2 * time.Minute),
			wantProject: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
			uuid := "ab12cd34-1111-2222-3333-444455556666"
			sessionID := "antigravity-cli:" + uuid

			writeAntigravityCLIInferredProjectFixture(
				t, env, uuid, display, workspace, base, tt.rowTime,
			)

			syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
				TotalSessions: 1,
				Synced:        1,
				Skipped:       0,
				Anomalies:     agyCLIUnknownSchemaAnomaly(1),
			})

			assertSessionProjectAndCwd(
				t, env.DB, sessionID, tt.wantProject, tt.wantCwd,
			)
			syncenv.AssertSessionMessageCount(t, env.DB, sessionID, 1)
			msgs := syncenv.FetchMessages(t, env.DB, sessionID)
			require.Len(t, msgs, 1)
			assert.Equal(t, "Fix the flux capacitor BUG", msgs[0].Content)
		})
	}
}

func TestSyncSingleSessionAntigravityCLI_InferredProjectWithoutConversationID(t *testing.T) {
	t.Parallel()
	base := time.UnixMilli(1716244800000)
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	uuid := "cd34ef56-7777-8888-9999-aaaabbbbcccc"
	sessionID := "antigravity-cli:" + uuid

	writeAntigravityCLIInferredProjectFixture(
		t, env, uuid, "  fix  THE Flux   Capacitor Bug ",
		"/home/user/inferred-project-single",
		base, base.Add(10*time.Second),
	)

	// The file-watcher path must persist the inferred project too.
	require.NoError(t, env.Engine.SyncSingleSession(sessionID))

	assertSessionProjectAndCwd(
		t, env.DB, sessionID,
		"inferred_project_single", "/home/user/inferred-project-single",
	)
	syncenv.AssertSessionMessageCount(t, env.DB, sessionID, 1)
}

func TestSyncPathsAntigravityCLIHistoryOnlyUpdateRefreshesProject(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	uuid := "de45fa67-8888-9999-aaaa-bbbbccccdddd"
	sessionID := "antigravity-cli:" + uuid
	early := time.UnixMilli(1716244800000)
	late := early.Add(time.Minute)

	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	dbPath := filepath.Join(convDir, uuid+".db")
	createAntigravityCLIDisplayStepDB(t, dbPath, "History arrives later")
	require.NoError(t, os.Chtimes(dbPath, early, early))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
		Anomalies:     agyCLIUnknownSchemaAnomaly(1),
	})
	assertSessionProject(t, env.DB, sessionID, "")

	historyPath := filepath.Join(env.AntigravityCLIDir, "history.jsonl")
	historyLine := fmt.Sprintf(
		`{"conversationId": %q, "workspace": "/home/user/history-arrived", "timestamp": %d, "display": "History arrives later"}`+"\n",
		uuid, late.UnixMilli(),
	)
	require.NoError(t, os.WriteFile(historyPath, []byte(historyLine), 0o644))
	require.NoError(t, os.Chtimes(historyPath, late, late))

	env.Engine.SyncPaths([]string{historyPath})

	assertSessionProjectAndCwd(
		t, env.DB, sessionID, "history_arrived", "/home/user/history-arrived",
	)
	syncenv.AssertSessionMessageCount(t, env.DB, sessionID, 1)
}

// TestAntigravityCLISyncRewritesOnlyAffectedSessions changes one file at a time
// under a root of three conversations. history.jsonl and the workspace cache
// belong to all of them, so a change there must reach only the conversations
// whose own rows or folder changed.
func TestAntigravityCLISyncRewritesOnlyAffectedSessions(t *testing.T) {
	t.Parallel()
	const (
		activeID = "11111111-aaaa-bbbb-cccc-000000000001"
		cachedID = "11111111-aaaa-bbbb-cccc-000000000002"
		idleID   = "11111111-aaaa-bbbb-cccc-000000000003"
		rowTime  = 1716244800000
	)
	tests := []struct {
		name string
		// change edits files under root and returns the path to sync.
		change      func(t *testing.T, root string) string
		wantChanged []string
		check       func(t *testing.T, env *syncenv.Env)
	}{
		{
			name: "prompt tagged with its conversation",
			change: func(t *testing.T, root string) string {
				t.Helper()
				return appendAntigravityCLIHistory(t, root, fmt.Sprintf(
					`{"conversationId": %q, "workspace": "/home/user/active", "timestamp": %d, "display": "Second prompt"}`,
					activeID, rowTime+60_000))
			},
			wantChanged: []string{activeID},
			check: func(t *testing.T, env *syncenv.Env) {
				t.Helper()
				msgs := syncenv.FetchMessages(t, env.DB, "antigravity-cli:"+activeID)
				require.Len(t, msgs, 2)
				assert.Equal(t, "Second prompt", msgs[1].Content)
			},
		},
		{
			name: "slash command without a conversation",
			change: func(t *testing.T, root string) string {
				t.Helper()
				return appendAntigravityCLIHistory(t, root, fmt.Sprintf(
					`{"workspace": "/home/user/active", "timestamp": %d, "display": "/usage"}`, rowTime))
			},
		},
		{
			name: "untagged copy of a first prompt",
			change: func(t *testing.T, root string) string {
				t.Helper()
				return appendAntigravityCLIHistory(t, root, fmt.Sprintf(
					`{"workspace": "/home/user/active", "timestamp": %d, "display": "First prompt"}`, rowTime))
			},
		},
		{
			name: "workspace cache names a new folder",
			change: func(t *testing.T, root string) string {
				t.Helper()
				return writeAntigravityCLIWorkspaceCache(t, root,
					`{"/home/user/cached-moved": "`+cachedID+`"}`)
			},
			wantChanged: []string{cachedID},
			check: func(t *testing.T, env *syncenv.Env) {
				t.Helper()
				assertSessionProjectAndCwd(t, env.DB, "antigravity-cli:"+cachedID,
					"cached_moved", "/home/user/cached-moved")
			},
		},
		{
			name: "workspace cache gains an unrelated conversation",
			change: func(t *testing.T, root string) string {
				t.Helper()
				return writeAntigravityCLIWorkspaceCache(t, root,
					`{"/home/user/cached": "`+cachedID+`", "/home/user/new": "11111111-aaaa-bbbb-cccc-000000000004"}`)
			},
		},
		{
			name: "workspace cache removed",
			change: func(t *testing.T, root string) string {
				t.Helper()
				path := filepath.Join(root, "cache", "last_conversations.json")
				require.NoError(t, os.Remove(path))
				return path
			},
			wantChanged: []string{cachedID},
		},
		{
			name: "WAL write",
			change: func(t *testing.T, root string) string {
				t.Helper()
				path := filepath.Join(root, "conversations", activeID+".db")
				writer := openAntigravityCLITestWALDB(t, path)
				t.Cleanup(func() { assert.NoError(t, writer.Close()) })
				insertAntigravityCLIStep(t, writer, 1, 15, "Reply from the WAL")
				return path + "-wal"
			},
			wantChanged: []string{activeID},
			check: func(t *testing.T, env *syncenv.Env) {
				t.Helper()
				syncenv.AssertSessionMessageCount(t, env.DB, "antigravity-cli:"+activeID, 2)
			},
		},
		{
			name: "trajectory sidecar",
			change: func(t *testing.T, root string) string {
				t.Helper()
				path := filepath.Join(root, "conversations", activeID+".trajectory.json")
				require.NoError(t, os.WriteFile(path,
					[]byte(antigravityCLISingleUserTrajectory(activeID, "First prompt")), 0o644))
				return path
			},
			wantChanged: []string{activeID},
		},
		{
			name: "brain file",
			change: func(t *testing.T, root string) string {
				t.Helper()
				path := filepath.Join(root, "brain", activeID, "task.md")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte("# Plan"), 0o644))
				return path
			},
			wantChanged: []string{activeID},
			check: func(t *testing.T, env *syncenv.Env) {
				t.Helper()
				syncenv.AssertSessionMessageCount(t, env.DB, "antigravity-cli:"+activeID, 2)
			},
		},
	}
	runs := []struct {
		name string
		sync func(t *testing.T, env *syncenv.Env, path string, cutoff time.Time)
	}{
		{"changed path", func(_ *testing.T, env *syncenv.Env, path string, _ time.Time) {
			env.Engine.SyncPaths([]string{path})
		}},
		{"full sync", func(t *testing.T, env *syncenv.Env, _ string, _ time.Time) {
			t.Helper()
			env.Engine.SyncAll(t.Context(), nil)
		}},
		{"polling cutoff", func(t *testing.T, env *syncenv.Env, _ string, cutoff time.Time) {
			t.Helper()
			env.Engine.SyncAllSince(t.Context(), cutoff, nil)
		}},
	}
	for _, tt := range tests {
		for _, run := range runs {
			t.Run(tt.name+"/"+run.name, func(t *testing.T) {
				t.Parallel()
				env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
				root := env.AntigravityCLIDir
				convDir := filepath.Join(root, "conversations")
				require.NoError(t, os.MkdirAll(convDir, 0o755))
				past := time.Now().Add(-time.Hour)
				ids := []string{activeID, cachedID, idleID}
				for _, id := range ids {
					path := filepath.Join(convDir, id+".db")
					createAntigravityCLIDisplayStepDB(t, path, "First prompt")
					require.NoError(t, os.Chtimes(path, past, past))
				}
				history := ""
				var historySb1109 strings.Builder
				for id, workspace := range map[string]string{
					activeID: "/home/user/active", idleID: "/home/user/idle",
				} {
					fmt.Fprintf(&historySb1109, `{"conversationId": %q, "workspace": %q, "timestamp": %d, "display": "First prompt"}`+"\n",
						id, workspace, rowTime)
				}
				history += historySb1109.String()
				historyPath := filepath.Join(root, "history.jsonl")
				require.NoError(t, os.WriteFile(historyPath, []byte(history), 0o644))
				require.NoError(t, os.Chtimes(historyPath, past, past))
				cachePath := writeAntigravityCLIWorkspaceCache(t, root,
					`{"/home/user/cached": "`+cachedID+`"}`)
				require.NoError(t, os.Chtimes(cachePath, past, past))
				require.Equal(t, len(ids), env.Engine.SyncAll(t.Context(), nil).Synced)

				before := make(map[string]*db.Session, len(ids))
				for _, id := range ids {
					before[id] = fullAntigravityCLISession(t, env.DB, id)
				}
				path := tt.change(t, root)
				run.sync(t, env, path, past.Add(time.Minute))

				var changed []string
				for _, id := range ids {
					// The whole row must match, including file_mtime and
					// local_modified_at, which select sessions for a push.
					if !assert.ObjectsAreEqual(before[id], fullAntigravityCLISession(t, env.DB, id)) {
						changed = append(changed, id)
					}
				}
				if path == cachePath && run.name == "polling cutoff" && !parser.IsRegularFile(cachePath) {
					// A deleted file leaves no mtime for the cutoff, so the
					// next full sync picks it up.
					assert.Empty(t, changed)
					return
				}
				assert.Equal(t, tt.wantChanged, changed)
				if tt.check != nil {
					tt.check(t, env)
				}
			})
		}
	}
}

// TestAntigravityCLISourceMtimeFollowsOwnFiles covers an open session view,
// which force-syncs its session whenever SourceMtime moves.
func TestAntigravityCLISourceMtimeFollowsOwnFiles(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	root := env.AntigravityCLIDir
	const id = "11111111-aaaa-bbbb-cccc-000000000001"
	convDir := filepath.Join(root, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	dbPath := filepath.Join(convDir, id+".db")
	createAntigravityCLIDisplayStepDB(t, dbPath, "First prompt")
	past := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(dbPath, past, past))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	before := env.Engine.SourceMtime(t.Context(), "antigravity-cli:"+id)
	require.Equal(t, past.UnixNano(), before)

	appendAntigravityCLIHistory(t, root, `{"workspace": "/home/user/other", "timestamp": 1716244800000, "display": "/usage"}`)
	writeAntigravityCLIWorkspaceCache(t, root, `{"/home/user/other": "11111111-aaaa-bbbb-cccc-000000000002"}`)
	assert.Equal(t, before, env.Engine.SourceMtime(t.Context(), "antigravity-cli:"+id))

	require.NoError(t, os.WriteFile(filepath.Join(convDir, id+".trajectory.json"),
		[]byte(antigravityCLISingleUserTrajectory(id, "First prompt")), 0o644))
	assert.Greater(t, env.Engine.SourceMtime(t.Context(), "antigravity-cli:"+id), before)
}

// TestSyncPathsAntigravityCLIUntaggedHistoryInfersProject covers a conversation
// with no recorded workspace, which takes it from a matching untagged row.
func TestSyncPathsAntigravityCLIUntaggedHistoryInfersProject(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	const id = "11111111-aaaa-bbbb-cccc-000000000001"
	base := time.UnixMilli(1716244800000)
	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	dbPath := filepath.Join(convDir, id+".db")
	createAntigravityCLIDisplayStepDB(t, dbPath, "First prompt")
	require.NoError(t, os.Chtimes(dbPath, base, base))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	env.Engine.SyncPaths([]string{appendAntigravityCLIHistory(t, env.AntigravityCLIDir, fmt.Sprintf(
		`{"workspace": "/home/user/inferred", "timestamp": %d, "display": "First prompt"}`,
		base.UnixMilli()))})

	assertSessionProjectAndCwd(t, env.DB, "antigravity-cli:"+id, "inferred", "/home/user/inferred")
}

func fullAntigravityCLISession(t *testing.T, database *archivedb.DB, id string) *db.Session {
	t.Helper()
	sess, err := database.GetSessionFull(t.Context(), "antigravity-cli:"+id)
	require.NoError(t, err)
	require.NotNil(t, sess)
	return sess
}

func appendAntigravityCLIHistory(t *testing.T, root, row string) string {
	t.Helper()
	path := filepath.Join(root, "history.jsonl")
	content, err := os.ReadFile(path)
	if !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	require.NoError(t, os.WriteFile(path, append(content, row+"\n"...), 0o644))
	return path
}

func writeAntigravityCLIWorkspaceCache(t *testing.T, root, content string) string {
	t.Helper()
	path := filepath.Join(root, "cache", "last_conversations.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func TestSyncPathsAntigravityCLIHistoryRetagClearsRemovedProject(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	removedID := "ee45fa67-8888-9999-aaaa-bbbbccccdddd"
	retaggedID := "ff45fa67-8888-9999-aaaa-bbbbccccdddd"
	removedSessionID := "antigravity-cli:" + removedID
	retaggedSessionID := "antigravity-cli:" + retaggedID
	base := time.UnixMilli(1716244800000)

	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	for id, prompt := range map[string]string{
		removedID:  "Original history prompt",
		retaggedID: "Retagged history prompt",
	} {
		dbPath := filepath.Join(convDir, id+".db")
		createAntigravityCLIDisplayStepDB(t, dbPath, prompt)
		require.NoError(t, os.Chtimes(dbPath, base, base))
	}
	historyPath := filepath.Join(env.AntigravityCLIDir, "history.jsonl")
	initialHistory := fmt.Sprintf(
		`{"conversationId": %q, "workspace": "/home/user/removed", "timestamp": %d, "display": "Original history prompt"}`+"\n",
		removedID, base.UnixMilli(),
	) + fmt.Sprintf(
		`{"conversationId": %q, "workspace": "/home/user/retagged", "timestamp": %d, "display": "Retagged history prompt"}`+"\n",
		retaggedID, base.UnixMilli(),
	)
	require.NoError(t, os.WriteFile(historyPath, []byte(initialHistory), 0o644))
	require.NoError(t, os.Chtimes(historyPath, base, base))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2,
		Synced:        2,
		Skipped:       0,
		Anomalies:     agyCLIUnknownSchemaAnomaly(2),
	})
	assertSessionProjectAndCwd(
		t, env.DB, removedSessionID, "removed", "/home/user/removed",
	)
	assertSessionProjectAndCwd(
		t, env.DB, retaggedSessionID, "retagged", "/home/user/retagged",
	)

	updated := base.Add(time.Minute)
	retaggedHistory := fmt.Sprintf(
		`{"conversationId": %q, "workspace": "/home/user/retagged-now", "timestamp": %d, "display": "Retagged history prompt"}`+"\n",
		retaggedID, updated.UnixMilli(),
	)
	require.NoError(t, os.WriteFile(historyPath, []byte(retaggedHistory), 0o644))
	require.NoError(t, os.Chtimes(historyPath, updated, updated))

	env.Engine.SyncPaths([]string{historyPath})

	assertSessionProjectAndCwd(t, env.DB, removedSessionID, "", "")
	assertSessionProjectAndCwd(
		t, env.DB, retaggedSessionID, "retagged_now", "/home/user/retagged-now",
	)
	syncenv.AssertSessionMessageCount(t, env.DB, removedSessionID, 1)
	syncenv.AssertSessionMessageCount(t, env.DB, retaggedSessionID, 1)
}

func TestSyncEngineAntigravityCLI_MissingPbOrphanSidecar(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	uuid := "66666666-7777-8888-9999-000000000000"

	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))

	// Write ONLY .trajectory.json, no .pb
	trajPath := filepath.Join(convDir, uuid+".trajectory.json")
	require.NoError(t, os.WriteFile(trajPath, []byte("{}"), 0o644))

	// Sync: should discover no sessions
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 0,
		Synced:        0,
		Skipped:       0,
	})
}

func createAntigravityCLIUndisplayableStepDB(t *testing.T, path string) {
	t.Helper()
	copyAntigravityCLITestSchemaTemplate(t, path)
	conn := openAntigravityCLITestDB(t, path)
	defer conn.Close()

	// A checkpoint step (23) carries no body this reader shows.
	_, err := conn.ExecContext(t.Context(),
		`INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 23, ?)`,
		[]byte{0x08, 23})
	require.NoError(t, err)
}

func createAntigravityCLIDisplayStepDB(t *testing.T, path, prompt string) {
	t.Helper()
	copyAntigravityCLITestSchemaTemplate(t, path)
	conn := openAntigravityCLITestDB(t, path)
	defer conn.Close()

	// The step carries no timestamp, so the parser falls back to the .db
	// mtime.
	_, err := conn.ExecContext(t.Context(),
		`INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 14, ?)`,
		antigravityCLIStepPayload(0, 14, prompt))
	require.NoError(t, err)
}

func antigravityCLISingleUserTrajectory(uuid, prompt string) string {
	return fmt.Sprintf(`{
		"trajectoryId": %q,
		"steps": [
			{
				"type": "CORTEX_STEP_TYPE_USER_INPUT",
				"status": "STATUS_COMPLETED",
				"metadata": {
					"createdAt": "2026-05-20T22:45:00Z"
				},
				"userInput": {
					"userResponse": %q
				}
			}
		]
	}`, uuid, prompt)
}

func antigravityCLIParentedTrajectory(uuid, parent, prompt string) string {
	return fmt.Sprintf(`{
		"trajectoryId": %q,
		"agyReader": {"parentCascadeId": %q},
		"steps": [
			{
				"type": "CORTEX_STEP_TYPE_USER_INPUT",
				"status": "STATUS_COMPLETED",
				"metadata": {"createdAt": "2026-05-20T22:45:00Z"},
				"userInput": {"userResponse": %q}
			}
		]
	}`, uuid, parent, prompt)
}

func copyAntigravityCLITestSchemaTemplate(t *testing.T, path string) {
	t.Helper()
	syncenv.CopySQLiteSchemaTemplate(
		t, path, "antigravity cli", &antigravityCLISchemaOnce,
		&antigravityCLISchemaBytes, &errAntigravityCLISchema,
		antigravityCLITestSchema,
	)
}

func openAntigravityCLITestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	conn, err := sql.Open("sqlite3", path)
	require.NoError(t, err, "open antigravity cli test db")

	return conn
}

func openAntigravityCLITestWALDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	conn := openAntigravityCLITestDB(t, path)

	_, err := conn.ExecContext(t.Context(), `PRAGMA journal_mode=WAL`)
	require.NoError(t, err, "enable WAL mode")
	_, err = conn.ExecContext(t.Context(), `PRAGMA wal_autocheckpoint=0`)
	require.NoError(t, err, "disable WAL autocheckpoint")

	return conn
}

func insertAntigravityCLIStep(
	t *testing.T, conn *sql.DB, idx, stepType int, content string,
) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(),
		`INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
		idx, stepType, antigravityCLIStepPayload(uint64(1779000000+10*idx), stepType, content),
	)
	require.NoError(t, err, "insert antigravity cli step")
}

// antigravityCLIStepPayload encodes a gemini_coder.Step carrying text: a
// user_input item for a USER_INPUT step (14), and a planner_response reply
// for any other kind. A zero created leaves out metadata.created_at.
func antigravityCLIStepPayload(created uint64, stepType int, text string) []byte {
	body := agyTestPB(20, agyTestPB(1, []byte(text)))
	if stepType == 14 {
		body = agyTestPB(19, agyTestPB(3, agyTestPB(1, []byte(text))))
	}
	out := binary.AppendUvarint([]byte{0x08}, uint64(stepType))
	if created != 0 {
		stamp := binary.AppendUvarint([]byte{0x08}, created)
		out = append(out, agyTestPB(5, agyTestPB(1, stamp))...)
	}
	return append(out, body...)
}

// A rebuild whose only work is a preserved low-fidelity fallback must still
// install, or a required data-version rebuild could never finish.
func TestAntigravityCLIRebuildInstallsWhenOnlyFallbackIsPreserved(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	const uuid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	const sessionID = "antigravity-cli:" + uuid
	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	history := `{"conversationId":"` + uuid + `","workspace":"/work/project","timestamp":1716244800000,"display":"Initial database prompt text"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(env.AntigravityCLIDir, "history.jsonl"), []byte(history), 0o600))
	path := filepath.Join(convDir, uuid+".db")
	createAntigravityCLIDisplayStepDB(t, path, "Initial database prompt text")
	conn := openAntigravityCLITestDB(t, path)
	insertAntigravityCLIStep(t, conn, 1, 15, "Initial assistant response text")
	require.NoError(t, conn.Close())
	require.Zero(t, env.Engine.SyncAll(t.Context(), nil).Failed)
	archived := antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, sessionID))
	require.Contains(t, archived, "Initial assistant response text")

	conn = openAntigravityCLITestDB(t, path)
	_, err := conn.ExecContext(t.Context(), "DELETE FROM steps")
	require.NoError(t, err)
	// A checkpoint step (23) carries no body this reader shows.
	_, err = conn.ExecContext(t.Context(),
		`INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 23, ?)`,
		[]byte{0x08, 23})
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	stats := env.Engine.ResyncAll(t.Context(), nil)
	assert.False(t, stats.Aborted)
	assert.True(t, stats.ArchiveRebuilt)
	assert.Equal(t, archived, antigravityCLIMessageContents(syncenv.FetchMessages(t, env.DB, sessionID)))
	assert.Less(t, env.DB.GetSessionDataVersion(t.Context(), sessionID), db.CurrentDataVersion(),
		"the preserved session must stay marked for retry")
}

func TestAntigravityCLIT3ContainerSyncsRuntimeCreatedInstance(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	container := filepath.Join(t.TempDir(), ".t3", "userdata", "providers", "antigravity")
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravityCLI: {container},
		},
		Machine: "devbox",
	})

	// Missing container at startup yields zero sessions with no error.
	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	require.Zero(t, stats.Synced)

	// Runtime creation of an isolated T3 Code antigravity-acp instance.
	const uuid = "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"
	const sessionID = "antigravity-cli:" + uuid
	acpRoot := filepath.Join(container, "deadbeef01234567", "antigravity-acp")
	convDir := filepath.Join(acpRoot, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	dbPath := filepath.Join(convDir, uuid+".db")
	createAntigravityCLIDisplayStepDB(t, dbPath, "Initial prompt from T3 ACP")
	conn := openAntigravityCLITestDB(t, dbPath)
	insertAntigravityCLIStep(t, conn, 1, 15, "Initial reply from Gemini 4 Neon")
	require.NoError(t, conn.Close())

	brainLog := filepath.Join(acpRoot, "brain", uuid, ".system_generated", "logs", "transcript.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(brainLog), 0o755))
	brainContent := `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-11-23T10:00:00Z","content":"<USER_REQUEST>\nFix T3 ACP discovery\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nnow\n</ADDITIONAL_METADATA>"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-11-23T10:00:05Z","content":"Found the container path."}` + "\n"
	require.NoError(t, os.WriteFile(brainLog, []byte(brainContent), 0o600))

	stats = engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Synced)
	msgs := antigravityCLIMessageContents(syncenv.FetchMessages(t, database, sessionID))
	assert.Equal(t, []string{"Initial prompt from T3 ACP", "Initial reply from Gemini 4 Neon"}, msgs)

	// Changed-path sync routes a write inside the nested instance without a full scan.
	conn = openAntigravityCLITestDB(t, dbPath)
	insertAntigravityCLIStep(t, conn, 2, 14, "Follow-up prompt")
	require.NoError(t, conn.Close())
	brainContent += `{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-11-23T10:01:00Z","content":"Follow-up prompt"}` + "\n"
	require.NoError(t, os.WriteFile(brainLog, []byte(brainContent), 0o600))

	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{dbPath}))
	msgs = antigravityCLIMessageContents(syncenv.FetchMessages(t, database, sessionID))
	assert.Equal(t, []string{"Initial prompt from T3 ACP", "Initial reply from Gemini 4 Neon", "Follow-up prompt"}, msgs)
}

func TestAntigravityCLIPartialDiscoverySyncsHealthyStandaloneWhenContainerUnreadable(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 permission test requires non-root unix")
	}
	base := t.TempDir()
	standaloneRoot := filepath.Join(base, ".gemini", "antigravity-cli")
	container := filepath.Join(base, ".t3", "userdata", "providers", "antigravity")

	const (
		containerUUID  = "cccccccc-1111-4222-8333-444444444441"
		standaloneUUID = "cccccccc-1111-4222-8333-444444444442"
	)

	// Seed an initial container session so we verify an unreadable container
	// also preserves previously archived sessions without tombstoning them.
	acpConvDir := filepath.Join(container, "inst1", "antigravity-acp", "conversations")
	require.NoError(t, os.MkdirAll(acpConvDir, 0o755))
	createAntigravityCLIDisplayStepDB(t, filepath.Join(acpConvDir, containerUUID+".db"), "Archived container prompt")

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAntigravityCLI: {standaloneRoot, container},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)

	initial := engine.SyncAll(t.Context(), nil)
	require.Zero(t, initial.Failed)
	require.Equal(t, 1, initial.Synced)

	// Add a new standalone session while making the container unreadable.
	standaloneConvDir := filepath.Join(standaloneRoot, "conversations")
	require.NoError(t, os.MkdirAll(standaloneConvDir, 0o755))
	createAntigravityCLIDisplayStepDB(t, filepath.Join(standaloneConvDir, standaloneUUID+".db"), "Healthy standalone prompt")

	require.NoError(t, os.Chmod(container, 0o000))
	t.Cleanup(func() { _ = os.Chmod(container, 0o755) })

	stats := engine.SyncAll(t.Context(), nil)
	assert.Positive(t, stats.Failed, "unreadable container must still report incomplete discovery")
	assert.Equal(t, 1, stats.Synced, "healthy standalone session must sync despite unreadable container")

	standaloneMsgs := antigravityCLIMessageContents(syncenv.FetchMessages(t, database, "antigravity-cli:"+standaloneUUID))
	assert.Equal(t, []string{"Healthy standalone prompt"}, standaloneMsgs)

	// Previously archived container session must remain intact and untombstoned.
	archived, err := database.GetSession(t.Context(), "antigravity-cli:"+containerUUID)
	require.NoError(t, err)
	require.NotNil(t, archived)
	assert.Nil(t, archived.SourceMissingAt)
}

// agyTestPB encodes one length-delimited protobuf field.
func agyTestPB(num int, value []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(num<<3|2))
	out = binary.AppendUvarint(out, uint64(len(value)))
	return append(out, value...)
}

// agyTestToolCall encodes a ChatToolCall {id, name, arguments_json}.
func agyTestToolCall(id, name, args string) []byte {
	return slices.Concat(
		agyTestPB(1, []byte(id)), agyTestPB(2, []byte(name)), agyTestPB(3, []byte(args)),
	)
}

// TestSyncEngineAntigravityCLI_ToolOutputsPairWithCalls pins that a tool's
// output is stored as the result of the call that produced it, not as an
// assistant message. The outputs arrive in the reverse of call order, so only
// the call IDs the database records can pair them. The brain transcript beside
// the database logs the same steps and must not add messages of its own.
func TestSyncEngineAntigravityCLI_ToolOutputsPairWithCalls(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentAntigravityCLI)
	uuid := "44444444-5555-6666-7777-888888888888"
	convDir := filepath.Join(env.AntigravityCLIDir, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	dbPath := filepath.Join(convDir, uuid+".db")
	copyAntigravityCLITestSchemaTemplate(t, dbPath)
	conn := openAntigravityCLITestDB(t, dbPath)
	insertAntigravityCLIStep(t, conn, 0, 14, "Read both files")
	// planner_response (20) with tool_calls (7) for a.txt then b.txt.
	created := func(sec uint64) []byte {
		return agyTestPB(1, binary.AppendUvarint([]byte{0x08}, sec))
	}
	planner := slices.Concat(agyTestPB(5, created(1779000010)), agyTestPB(20, slices.Concat(
		agyTestPB(7, agyTestToolCall("call_a", "read_file", `{"Path":"/w/a.txt"}`)),
		agyTestPB(7, agyTestToolCall("call_b", "read_file", `{"Path":"/w/b.txt"}`)),
	)))
	// A generic step names the call it ran in metadata (5) tool_call (4)
	// and holds the output in generic (140) result (2) result (1).
	result := func(sec uint64, id, path, output string) []byte {
		return slices.Concat(
			agyTestPB(5, slices.Concat(created(sec), agyTestPB(4, agyTestToolCall(id, "read_file", `{"Path":"`+path+`"}`)))),
			agyTestPB(140, agyTestPB(2, agyTestPB(1, []byte(output)))),
		)
	}
	for _, step := range []struct {
		idx, kind int
		payload   []byte
	}{
		{1, 15, planner},
		{2, 132, result(1779000020, "call_b", "/w/b.txt", "Created At: 2026-11-30T20:43:02Z\nShowing lines 1-1 of 1\n1: bravo")},
		{3, 132, result(1779000030, "call_a", "/w/a.txt", "Created At: 2026-11-30T20:43:03Z\nShowing lines 1-1 of 1\n1: alpha")},
		{4, 15, antigravityCLIStepPayload(1779000040, 15, "Both files are short.")},
	} {
		_, err := conn.ExecContext(t.Context(),
			`INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			step.idx, step.kind, step.payload)
		require.NoError(t, err)
	}
	require.NoError(t, conn.Close())

	brainLog := filepath.Join(env.AntigravityCLIDir, "brain", uuid,
		".system_generated", "logs", "transcript.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(brainLog), 0o755))
	require.NoError(t, os.WriteFile(brainLog, []byte(
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-11-30T20:43:00Z","content":"Read both files"}`+"\n"+
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-30T20:43:01Z","thinking":"Read both.","tool_calls":[{"name":"read_file","args":{"Path":"/w/a.txt"}},{"name":"read_file","args":{"Path":"/w/b.txt"}}]}`+"\n"+
			`{"step_index":2,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-11-30T20:43:02Z","content":"Created At: 2026-11-30T20:43:02Z\nCompleted At: 2026-11-30T20:43:02Z\nShowing lines 1-1 of 1\n1: bravo"}`+"\n"+
			`{"step_index":3,"source":"MODEL","type":"GENERIC","status":"DONE","created_at":"2026-11-30T20:43:03Z","content":"Created At: 2026-11-30T20:43:03Z\nCompleted At: 2026-11-30T20:43:03Z\nShowing lines 1-1 of 1\n1: alpha"}`+"\n"+
			`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-11-30T20:43:04Z","content":"Both files are short."}`+"\n",
	), 0o600))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1, Anomalies: agyCLIUnknownSchemaAnomaly(1),
	})

	sessionID := "antigravity-cli:" + uuid
	assertMessageRoles(t, env.DB, sessionID, "user", "assistant", "assistant")
	msgs := syncenv.FetchMessages(t, env.DB, sessionID)
	require.Len(t, msgs, 3)
	assert.Equal(t, "Read both files", msgs[0].Content)
	require.Len(t, msgs[1].ToolCalls, 2)
	assert.Equal(t, "call_a", msgs[1].ToolCalls[0].ToolUseID)
	assert.Equal(t, "Showing lines 1-1 of 1\n1: alpha", msgs[1].ToolCalls[0].ResultContent)
	assert.Equal(t, "call_b", msgs[1].ToolCalls[1].ToolUseID)
	assert.Equal(t, "Showing lines 1-1 of 1\n1: bravo", msgs[1].ToolCalls[1].ResultContent)
	assert.Equal(t, "Both files are short.", msgs[2].Content)

	sess, err := env.DB.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 1, sess.UserMessageCount)
}

func TestAntigravityCLIRecentEdits(t *testing.T) {
	const id = "04385df3-99c4-4772-81a9-24fb6508046a"
	root := t.TempDir()
	convDir := filepath.Join(root, "conversations")
	require.NoError(t, os.MkdirAll(convDir, 0o755))
	copyAntigravityCLITestSchemaTemplate(t, filepath.Join(convDir, id+".db"))
	testjsonl.WriteAntigravityBrainTranscript(t, root, id, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-03T12:00:00Z","content":"Update settings"}
{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-03T12:01:00Z","tool_calls":[{"name":"edit_file","args":{"Path":"\"\\/demo\\/review\\/first.ini\""}},{"name":"write_file","args":{"Path":"\u0060settings.ini\u0060"}},{"name":"replace_file_content","args":{"TargetFile":"/demo/review/third.ini"}},{"name":"write_to_file","args":{"TargetFile":"/demo/review/fourth.ini"}},{"name":"edit_file","args":{"file_path":"\"literal.ini\""}}]}
`)
	ctx := t.Context()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts} {
		t.Run(string(policy), func(t *testing.T) {
			engine, archive := newAntigravitySummaryEngine(t, parser.AgentAntigravityCLI, root, policy)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			engine.Close()

			// Version 240 stored these calls without paths, and transcript archives dropped the arguments.
			require.NoError(t, archive.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE tool_calls SET file_path=NULL; UPDATE sessions SET data_version=240; PRAGMA user_version=240`)
				return err
			}))
			path := archive.Path()
			require.NoError(t, archive.Close())
			upgraded, err := archivedb.Wrap(db.OpenIsolatedWithArchiveContent(ctx, path, policy))
			require.NoError(t, err)
			t.Cleanup(func() { upgraded.Close() })
			reparse := sync.NewEngine(ctx, upgraded, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}},
				Machine:   "host-a", ArchiveContent: policy,
			})
			t.Cleanup(reparse.Close)
			require.Equal(t, 1, reparse.SyncAll(ctx, nil).Synced)
			result, err := upgraded.RecentFileActivity(ctx, analyticsdb.RecentFileActivityParams{Search: ".ini"})
			require.NoError(t, err)
			var paths []string
			for _, file := range result.Files {
				assert.Equal(t, "antigravity-cli:"+id, file.LastSessionID)
				paths = append(paths, file.FilePath)
			}
			assert.ElementsMatch(t, []string{"/demo/review/first.ini", "`settings.ini`", "/demo/review/third.ini", "/demo/review/fourth.ini", `"literal.ini"`}, paths)
		})
	}
}
