package parsediff_test

import (
	"database/sql"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/parsediff"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

func createWindsurfWorkspaceDB(t *testing.T, root, payload string) string {
	t.Helper()

	workspaceDir := filepath.Join(root, "workspaceStorage", "workspace-hash")
	require.NoError(t, os.MkdirAll(workspaceDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(workspaceDir, "workspace.json"),
		[]byte(`{"folder":"file:///work/demo"}`),
		0o644,
	),
	)
	dbPath := filepath.Join(workspaceDir, "state.vscdb")
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		`INSERT INTO ItemTable (key, value) VALUES (?, ?)`,
		"workbench.panel.aichat.view.aichat.chatdata",
		payload,
	)
	require.NoError(t, err)
	return dbPath
}

func createTraeStateDB(t *testing.T, root string, sessions []any) string {
	t.Helper()

	storageDir := filepath.Join(root, "globalStorage")
	require.NoError(t, os.MkdirAll(storageDir, 0o755))
	dbPath := filepath.Join(storageDir, "state.vscdb")
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), `CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`)
	require.NoError(t, err)
	value, err := json.Marshal(map[string]any{"list": sessions})
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		`INSERT INTO ItemTable (key, value) VALUES (?, ?)`,
		"memento/icube-ai-agent-storage",
		string(value),
	)
	require.NoError(t, err)
	return dbPath
}

func traeParseDiffSession(id, reply string) map[string]any {
	return map[string]any{
		"sessionId": id,
		"createdAt": 1715340600000,
		"updatedAt": 1715340900000,
		"messages": []any{
			map[string]any{"role": "user", "content": "same prompt"},
			map[string]any{"role": "assistant", "content": reply},
		},
	}
}

// TestParseDiffCoversForge proves Forge's shared .forge.db, discovered as one
// virtual source per conversation, is re-parsed and compared by parse-diff.
// Examined:1/Identical:1 means the stored conversation was matched and vetted,
// not bucketed as skipped/"database-backed agent".
func TestParseDiffCoversForge(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentForge)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)
	forge.AddConversation(
		t, "forge-clean-1", "Forge Clean",
		syncenv.ForgeTestContext(t, "Add Forge coverage.", "Added Forge coverage."),
		"2026-05-02 09:58:15.741021507",
		"2026-05-02 10:00:16.848497543",
		`{"input_tokens":360,"output_tokens":55,"cached_input_tokens":85}`,
	)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1})

	report := runParseDiff(t, env, parsediff.Options{
		Agents: []parser.AgentType{parser.AgentForge},
	})
	assert.Equal(t, parsediff.Totals{Examined: 1, Identical: 1},
		report.Totals, "forge conversation must be examined, not skipped")
	assert.Equal(t, 1, report.FilesExamined, ".forge.db examined")
	assert.False(t, report.HasFailures(), "clean forge run")
}

// TestParseDiffCoversPiebald proves Piebald's shared app.db is re-parsed and
// compared per chat.
func TestParseDiffCoversPiebald(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentPiebald)
	piebald := syncenv.CreatePiebaldDB(t, env.PiebaldDir)
	piebald.AddChat(t, 7, "Piebald Clean",
		"Add Piebald coverage.", "Added Piebald coverage.",
		"2026-05-01T10:05:00Z")
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1})

	report := runParseDiff(t, env, parsediff.Options{
		Agents: []parser.AgentType{parser.AgentPiebald},
	})
	assert.Equal(t, parsediff.Totals{Examined: 1, Identical: 1},
		report.Totals, "piebald chat must be examined, not skipped")
	assert.Equal(t, 1, report.FilesExamined, "app.db examined")
	assert.False(t, report.HasFailures(), "clean piebald run")
}

// TestParseDiffCoversWarp proves Warp's shared warp.sqlite is re-parsed and
// compared per conversation.
func TestParseDiffCoversWarp(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentWarp)
	warp := syncenv.CreateWarpDB(t, env.WarpDir)
	warp.AddConversation(t, "warp-clean-1", "2026-04-07 10:00:00",
		"Fix the JSON parsing bug.")
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1})

	report := runParseDiff(t, env, parsediff.Options{
		Agents: []parser.AgentType{parser.AgentWarp},
	})
	assert.Equal(t, parsediff.Totals{Examined: 1, Identical: 1},
		report.Totals, "warp conversation must be examined, not skipped")
	assert.Equal(t, 1, report.FilesExamined, "warp.sqlite examined")
	assert.False(t, report.HasFailures(), "clean warp run")
}

// TestParseDiffForgeDetectsStoredDrift mutates a stored Forge row after a sync
// and verifies the re-parse from the unchanged .forge.db surfaces the drift as
// DiffChanged. This proves the DB-backed re-parse+compare path is real, not a
// no-op that always reports identical, and that the raced guard does not mask
// the change (the virtual DB source is held out of the guard, so it keeps its
// real changed verdict).
func TestParseDiffForgeDetectsStoredDrift(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentForge)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)
	forge.AddConversation(
		t, "forge-drift-1", "Forge Drift",
		syncenv.ForgeTestContext(t, "Original prompt.", "Original answer."),
		"2026-05-02 09:58:15.741021507",
		"2026-05-02 10:00:16.848497543",
		`{"input_tokens":360,"output_tokens":55,"cached_input_tokens":85}`,
	)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1})

	// Stored-row drift against the unchanged source.
	syncenv.MutateDB(t, env,
		"UPDATE sessions SET first_message = ? WHERE id = ?",
		"drifted first message", "forge:forge-drift-1")

	report := runParseDiff(t, env, parsediff.Options{
		Agents: []parser.AgentType{parser.AgentForge},
	})
	assert.Equal(t, parsediff.Totals{Examined: 1, Changed: 1},
		report.Totals, "forge drift must be detected as changed")

	sd := findSessionDiff(report, "forge:forge-drift-1")
	require.NotNil(t, sd, "drifted forge session must be listed")
	assert.Equal(t, parsediff.DiffChanged, sd.Class, "class")
	assert.ElementsMatch(t, []string{parsediff.FieldFirstMessage},
		sessionDiffFieldNames(sd, false), "non-informational fields")
	assert.Equal(t, 1, report.FieldCounts[parsediff.FieldFirstMessage],
		"FieldCounts[first_message]")
	assert.True(t, report.HasFailures(), "drift must trip --fail-on-change")
}

// TestParseDiffDBBackedLimitScopesPerSession is the per-session-keying acid
// test. A shared .forge.db holds two conversations; --limit 1 samples one and
// cuts the other. Because these providers discover one virtual source per
// session, the cut conversation must be reported as an ordinary
// not-sampled skip -- NOT fanned into a presence "changed" false positive
// (which a shared-DB base key would produce) and NOT bucketed as
// "database-backed agent" (which the pre-relaxation sweep would produce for a
// FileBased=false agent). Totals.Changed must stay 0.
func TestParseDiffDBBackedLimitScopesPerSession(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentForge)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)
	forge.AddConversation(
		t, "forge-a", "Conversation A",
		syncenv.ForgeTestContext(t, "Prompt A.", "Answer A."),
		"2026-05-02 09:00:00", "2026-05-02 09:01:00",
		`{"input_tokens":100,"output_tokens":20}`,
	)
	forge.AddConversation(
		t, "forge-b", "Conversation B",
		syncenv.ForgeTestContext(t, "Prompt B.", "Answer B."),
		"2026-05-02 09:00:00", "2026-05-02 09:02:00",
		`{"input_tokens":120,"output_tokens":25}`,
	)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 2, Synced: 2})

	report := runParseDiff(t, env, parsediff.Options{
		Agents: []parser.AgentType{parser.AgentForge},
		Limit:  1,
	})

	assert.True(t, report.FilesLimited, "files limited")
	assert.Equal(t, parsediff.Totals{
		Examined: 1, Identical: 1, Skipped: 1,
	}, report.Totals, "one conversation sampled, one cut")
	// The cut conversation must never be counted as parser drift.
	assert.Zero(t, report.Totals.Changed,
		"cut sibling conversation must not become a presence change")
	assert.Empty(t, report.FieldCounts,
		"no field drift from an unsampled sibling")

	// Exactly one session is listed: the cut one, as a not-sampled skip.
	var skipped []parsediff.SessionDiff
	for _, s := range report.Sessions {
		if s.Class == parsediff.DiffSkipped {
			skipped = append(skipped, s)
		}
	}
	require.Len(t, skipped, 1, "exactly one skipped session listed")
	assert.Contains(t, skipped[0].Reason, "limit",
		"cut DB-backed session must read as not-sampled, "+
			"not 'database-backed agent'")
}

// TestParseDiffDBBackedLimitOrdersByPerSessionMtime is the ordering acid test.
// A shared .forge.db holds two conversations whose virtual-path order (by
// conversation ID) is the opposite of their updated_at order: forge-a sorts
// lexicographically first but is older, forge-b sorts later but is newer. Under
// --limit 1 the newest session must be the one sampled, so forge-a is cut.
// Before the ordering fix both virtual sources stat to mtime 0, --limit
// tie-breaks on the lexicographically-earlier path, forge-a is sampled instead,
// and the newer forge-b is dropped -- so this asserted skip would be
// "forge:forge-b" and the test would fail.
func TestParseDiffDBBackedLimitOrdersByPerSessionMtime(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentForge)
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)
	// forge-a: sorts first by path, older updated_at.
	forge.AddConversation(
		t, "forge-a", "Older A",
		syncenv.ForgeTestContext(t, "Prompt A.", "Answer A."),
		"2026-05-01 09:00:00", "2026-05-01 09:00:00",
		`{"input_tokens":100,"output_tokens":20}`,
	)
	// forge-b: sorts later by path, newer updated_at.
	forge.AddConversation(
		t, "forge-b", "Newer B",
		syncenv.ForgeTestContext(t, "Prompt B.", "Answer B."),
		"2026-06-01 09:00:00", "2026-06-01 09:00:00",
		`{"input_tokens":120,"output_tokens":25}`,
	)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 2, Synced: 2})

	report := runParseDiff(t, env, parsediff.Options{
		Agents: []parser.AgentType{parser.AgentForge},
		Limit:  1,
	})

	assert.True(t, report.FilesLimited, "files limited")
	assert.Equal(t, parsediff.Totals{
		Examined: 1, Identical: 1, Skipped: 1,
	}, report.Totals, "the newer conversation is sampled, the older cut")

	// A clean identical sample is not listed, so the sole listed session is the
	// cut (older) one -- and it must be forge-a, proving the newer forge-b won
	// the --limit slot by mtime rather than by lexicographic path.
	var skipped []parsediff.SessionDiff
	for _, s := range report.Sessions {
		if s.Class == parsediff.DiffSkipped {
			skipped = append(skipped, s)
		}
	}
	require.Len(t, skipped, 1, "exactly one skipped session listed")
	assert.Equal(t, "forge:forge-a", skipped[0].SessionID,
		"the older conversation must be the one cut by --limit")
	assert.Contains(t, skipped[0].Reason, "limit",
		"cut session reads as not-sampled")
}

func TestParseDiffOpenClawSQLiteLimitNewestFirst(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "a-older")
	syncenv.AddOpenClawSyncSQLiteSession(t, dbPath, "z-newer")
	setOpenClawSyncSQLiteSessionCreatedAt(t, dbPath, "a-older", 1_700_000_000_100)
	setOpenClawSyncSQLiteSessionCreatedAt(t, dbPath, "z-newer", 1_700_000_000_300)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	require.Equal(t, 2, stats.Synced)
	engine.Close()

	diffEngine := sync.NewDiffEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	defer diffEngine.Close()
	report, err := parsediff.Run(t.Context(), diffEngine, parsediff.Options{
		Agents: []parser.AgentType{parser.AgentOpenClaw},
		Limit:  1,
	})
	require.NoError(t, err)
	require.NotNil(t, report)

	assert.True(t, report.FilesLimited)
	assert.Equal(t, parsediff.Totals{
		Examined: 1, Identical: 1, Skipped: 1,
	}, report.Totals)
	assert.Zero(t, report.Totals.Changed)

	skipped := findSessionDiff(report, "openclaw:main:a-older")
	require.NotNil(t, skipped)
	assert.Equal(t, parsediff.DiffSkipped, skipped.Class)
	assert.Contains(t, skipped.Reason, "limit")
	assert.Nil(t, findSessionDiff(report, "openclaw:main:z-newer"))
}

func setOpenClawSyncSQLiteSessionCreatedAt(
	t *testing.T, dbPath, sessionID string, createdAt int64,
) {
	t.Helper()
	database, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer database.Close()
	_, err = database.ExecContext(t.Context(), `
		UPDATE transcript_events SET created_at = ? WHERE session_id = ?
	`, createdAt, sessionID)
	require.NoError(t, err)
}

func TestParseDiffWindsurfLimitScopesPerSession(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentWindsurf)
	createWindsurfWorkspaceDB(t, env.WindsurfDir, `{
		"tabs": [
			{
				"tabId": "windsurf-a",
				"chatTitle": "Conversation A",
				"bubbles": [
					{"type": "user", "text": "Prompt A."},
					{"type": "assistant", "text": "Answer A."}
				]
			},
			{
				"tabId": "windsurf-b",
				"chatTitle": "Conversation B",
				"bubbles": [
					{"type": "user", "text": "Prompt B."},
					{"type": "assistant", "text": "Answer B."}
				]
			}
		]
	}`)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 2, Synced: 2})

	report := runParseDiff(t, env, parsediff.Options{
		Agents: []parser.AgentType{parser.AgentWindsurf},
		Limit:  1,
	})

	assert.True(t, report.FilesLimited, "files limited")
	assert.Equal(t, parsediff.Totals{
		Examined: 1, Identical: 1, Skipped: 1,
	}, report.Totals, "one Windsurf tab sampled, one cut")
	assert.Zero(t, report.Totals.Changed,
		"cut Windsurf sibling must not become a presence change")
	assert.Empty(t, report.FieldCounts,
		"no field drift from an unsampled Windsurf sibling")

	var skipped []parsediff.SessionDiff
	for _, s := range report.Sessions {
		if s.Class == parsediff.DiffSkipped {
			skipped = append(skipped, s)
		}
	}
	require.Len(t, skipped, 1, "exactly one skipped Windsurf session listed")
	assert.Contains(t, skipped[0].Reason, "limit",
		"cut Windsurf session reads as not-sampled")
}

func TestParseDiffTraePartialRemovalUsesContainerPresenceSweep(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentTrae)
	dbPath := createTraeStateDB(t, env.TraeDir, []any{
		traeParseDiffSession("trae-a", "Answer A."),
		traeParseDiffSession("trae-b", "Answer B."),
	})
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 2})

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer conn.Close()
	value, err := json.Marshal(map[string]any{
		"list": []any{traeParseDiffSession("trae-a", "Answer A.")},
	})
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(),
		`UPDATE ItemTable SET value = ? WHERE key = ?`,
		string(value), "memento/icube-ai-agent-storage",
	)
	require.NoError(t, err)

	report := runParseDiff(t, env, parsediff.Options{
		Agents: []parser.AgentType{parser.AgentTrae},
	})

	assert.Equal(t, 1, report.FilesExamined, "Trae parses one container source")
	assert.Equal(t, parsediff.Totals{
		Examined: 2, Identical: 1, Changed: 1,
	}, report.Totals)
	sd := findSessionDiff(report, "trae:trae-b")
	require.NotNil(t, sd, "removed Trae sibling must be listed")
	assert.Equal(t, parsediff.DiffChanged, sd.Class)
	assert.ElementsMatch(t, []string{parsediff.FieldPresence},
		sessionDiffFieldNames(sd, false))
	assert.True(t, report.HasFailures(),
		"partial Trae removal must trip --fail-on-change")
}
