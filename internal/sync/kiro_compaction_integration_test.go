package sync_test

import (
	"database/sql"
	"encoding/json/v2"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

func createKiroTestDB(t *testing.T, kiroDir string) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(kiroDir, "data.sqlite3")
	sqldb, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqldb.Close() })
	_, err = sqldb.ExecContext(t.Context(), `
		CREATE TABLE conversations_v2 (
			key TEXT NOT NULL,
			conversation_id TEXT NOT NULL,
			value TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (key, conversation_id)
		)`)
	require.NoError(t, err)
	return sqldb
}

func kiroTurn(prompt, reply, userTS string, replyMS int64) map[string]any {
	return map[string]any{
		"user": map[string]any{
			"content":   map[string]any{"Prompt": map[string]any{"prompt": prompt}},
			"timestamp": userTS,
		},
		"assistant":        map[string]any{"Response": map[string]any{"content": reply}},
		"request_metadata": map[string]any{"stream_end_timestamp_ms": replyMS},
	}
}

func saveKiroConversation(t *testing.T, sqldb *sql.DB, id string, payload map[string]any, createdAt, updatedAt int64) {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	_, err = sqldb.ExecContext(t.Context(), `
		INSERT INTO conversations_v2 (key, conversation_id, value, created_at, updated_at)
		VALUES ('/workspace/kiro-proj', ?, ?, ?, ?)
		ON CONFLICT(key, conversation_id) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		id, string(raw), createdAt, updatedAt,
	)
	require.NoError(t, err)
}

func TestKiroCompactionPreservesArchivedHistoryAndPins(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentKiro)
	kiroDB := createKiroTestDB(t, env.KiroDir)

	const rawID = "kiro-compact-1"
	const sessionID = "kiro:" + rawID

	turn1 := kiroTurn("Explain the sync pipeline", "Sync discovers and parses sessions.", "2026-06-01T10:00:00Z", 1780308005000)
	turn2 := kiroTurn("Where are pins stored?", "Pins live in pinned_messages.", "2026-06-01T10:01:00Z", 1780308065000)
	turn3 := kiroTurn("Check compaction rules", "Compaction summarizes older turns.", "2026-06-01T10:02:00Z", 1780308125000)

	// 1. Initial sync before compaction.
	saveKiroConversation(t, kiroDB, rawID, map[string]any{
		"history": []any{turn1, turn2, turn3},
	}, 1780308000000, 1780308125000)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	initial := syncenv.FetchMessages(t, env.DB, sessionID)
	require.Len(t, initial, 6)
	note := "keep early answer"
	_, err := env.DB.PinMessage(t.Context(), sessionID, initial[1].ID, &note)
	require.NoError(t, err)

	// 2. First compaction drains turns 1-2, sets latest_summary, and keeps turn 3.
	saveKiroConversation(t, kiroDB, rawID, map[string]any{
		"latest_summary": []any{
			"Summary 1: covered sync pipeline and pins.",
			map[string]any{"stream_end_timestamp_ms": 1780308150000},
		},
		"history": []any{turn3},
	}, 1780308000000, 1780308150000)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	afterFirst := syncenv.FetchMessages(t, env.DB, sessionID)
	got := make([]string, len(afterFirst))
	for i, m := range afterFirst {
		got[i] = m.Content
	}
	assert.Equal(t, []string{
		"Explain the sync pipeline",
		"Sync discovers and parses sessions.",
		"Where are pins stored?",
		"Pins live in pinned_messages.",
		"Summary 1: covered sync pipeline and pins.",
		"Check compaction rules",
		"Compaction summarizes older turns.",
	}, got)
	assert.True(t, afterFirst[4].IsCompactBoundary)

	pins, err := env.DB.ListPinnedMessages(t.Context(), sessionID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, 1, pins[0].Ordinal)
	require.NotNil(t, pins[0].Note)
	assert.Equal(t, note, *pins[0].Note)

	sess, err := env.DB.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.NotNil(t, sess.FirstMessage)
	assert.Equal(t, "Explain the sync pipeline", *sess.FirstMessage)

	// 3. Follow-up turn 4 appended, then a second compaction drains history completely.
	turn4 := kiroTurn("Add regression tests", "Tests added.", "2026-06-01T10:04:00Z", 1780308245000)
	saveKiroConversation(t, kiroDB, rawID, map[string]any{
		"latest_summary": []any{
			"Summary 1: covered sync pipeline and pins.",
			map[string]any{"stream_end_timestamp_ms": 1780308150000},
		},
		"history": []any{turn3, turn4},
	}, 1780308000000, 1780308245000)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	saveKiroConversation(t, kiroDB, rawID, map[string]any{
		"latest_summary": []any{
			"Summary 2: finished regression tests.",
			map[string]any{"stream_end_timestamp_ms": 1780308300000},
		},
		"history": []any{},
	}, 1780308000000, 1780308300000)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	afterSecond := syncenv.FetchMessages(t, env.DB, sessionID)
	got2 := make([]string, len(afterSecond))
	for i, m := range afterSecond {
		got2[i] = m.Content
	}
	assert.Equal(t, []string{
		"Explain the sync pipeline",
		"Sync discovers and parses sessions.",
		"Where are pins stored?",
		"Pins live in pinned_messages.",
		"Summary 1: covered sync pipeline and pins.",
		"Check compaction rules",
		"Compaction summarizes older turns.",
		"Add regression tests",
		"Tests added.",
		"Summary 2: finished regression tests.",
	}, got2)
	assert.True(t, afterSecond[4].IsCompactBoundary)
	assert.True(t, afterSecond[9].IsCompactBoundary)
}

func kiroToolTurn(prompt, reply, toolID, toolName, userTS string, replyMS int64) map[string]any {
	return map[string]any{
		"user": map[string]any{
			"content":   map[string]any{"Prompt": map[string]any{"prompt": prompt}},
			"timestamp": userTS,
		},
		"assistant": map[string]any{
			"ToolUse": map[string]any{
				"content": reply,
				"tool_uses": []any{
					map[string]any{
						"id":   toolID,
						"name": toolName,
						"args": map[string]any{"cmd": "ls"},
					},
				},
			},
		},
		"request_metadata": map[string]any{"stream_end_timestamp_ms": replyMS},
	}
}

func TestKiroCompactionUsageOnlyRepeatedRebuildsToolTurnsAndPromptCount(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentKiro)
	env.DB.SetArchiveContent(config.ArchiveContentUsage)
	kiroDB := createKiroTestDB(t, env.KiroDir)

	const rawID = "kiro-compact-usage-1"
	const sessionID = "kiro:" + rawID

	turn1 := kiroToolTurn("Inspect repo", "Listing files.", "tc-1", "execute_bash", "2026-06-02T10:00:00Z", 1780394405000)
	turn2 := kiroTurn("Summarize layout", "Layout summarized.", "2026-06-02T10:01:00Z", 1780394465000)
	turn3 := kiroToolTurn("Run tests", "Running tests.", "tc-2", "execute_bash", "2026-06-02T10:02:00Z", 1780394525000)

	// 1. Initial sync before compaction.
	saveKiroConversation(t, kiroDB, rawID, map[string]any{
		"history": []any{turn1, turn2, turn3},
	}, 1780394400000, 1780394525000)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	sess, err := env.DB.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 3, sess.UserMessageCount)

	// 2. First compaction keeps tool-bearing turn3 and introduces Summary 1.
	saveKiroConversation(t, kiroDB, rawID, map[string]any{
		"latest_summary": []any{
			"Summary 1: inspected repo and summarized layout.",
			map[string]any{"stream_end_timestamp_ms": 1780394550000},
		},
		"history": []any{turn3},
	}, 1780394400000, 1780394550000)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	afterFirst := syncenv.FetchMessages(t, env.DB, sessionID)
	// 3 assistant replies + 1 compact boundary = 4 rows in usage-only mode.
	boundaryCount := func(msgs []db.Message) int {
		n := 0
		for _, m := range msgs {
			if m.IsCompactBoundary {
				n++
			}
		}
		return n
	}
	assert.Equal(t, 1, boundaryCount(afterFirst))
	require.Len(t, afterFirst, 4, "expected 3 assistant replies plus 1 compaction boundary")

	// Repeated rebuilds must stay idempotent without duplicating the boundary or tool turn.
	for range 2 {
		rebuild := env.Engine.ResyncAll(t.Context(), nil)
		assert.False(t, rebuild.Aborted)
		msgs := syncenv.FetchMessages(t, env.DB, sessionID)
		assert.Len(t, msgs, 4)
		assert.Equal(t, 1, boundaryCount(msgs))
	}

	// 3. Append a brand-new turn4 after compaction; prompt count must advance to 4.
	turn4 := kiroTurn("Verify fix", "Verified.", "2026-06-02T10:04:00Z", 1780394645000)
	saveKiroConversation(t, kiroDB, rawID, map[string]any{
		"latest_summary": []any{
			"Summary 1: inspected repo and summarized layout.",
			map[string]any{"stream_end_timestamp_ms": 1780394550000},
		},
		"history": []any{turn3, turn4},
	}, 1780394400000, 1780394645000)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	sess, err = env.DB.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, 4, sess.UserMessageCount, "new post-compaction prompt must increment UserMessageCount in usage-only mode")

	// 4. Second compaction drains history; boundary count must become 2 (no duplication).
	saveKiroConversation(t, kiroDB, rawID, map[string]any{
		"latest_summary": []any{
			"Summary 2: ran tests and verified fix.",
			map[string]any{"stream_end_timestamp_ms": 1780394700000},
		},
		"history": []any{},
	}, 1780394400000, 1780394700000)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	afterSecond := syncenv.FetchMessages(t, env.DB, sessionID)
	assert.Equal(t, 2, boundaryCount(afterSecond))
	require.Len(t, afterSecond, 6, "expected 4 assistant replies plus 2 compaction boundaries")

	rebuild := env.Engine.ResyncAll(t.Context(), nil)
	assert.False(t, rebuild.Aborted)
	afterSecondRebuild := syncenv.FetchMessages(t, env.DB, sessionID)
	assert.Len(t, afterSecondRebuild, 6)
	assert.Equal(t, 2, boundaryCount(afterSecondRebuild))
	sess, err = env.DB.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, 4, sess.UserMessageCount)

	// 5. Rebuild while this Kiro conversation is absent from the source database
	// (with another conversation present so the rebuild proceeds): the copied
	// usage-only rows must retain is_compact_boundary so returning the source
	// does not duplicate Summary 2.
	saveKiroConversation(t, kiroDB, "kiro-other", map[string]any{
		"history": []any{kiroTurn("Other prompt", "Other reply.", "2026-06-02T11:00:00Z", 1780398005000)},
	}, 1780398000000, 1780398005000)
	_, err = kiroDB.ExecContext(t.Context(), `DELETE FROM conversations_v2 WHERE conversation_id = ?`, rawID)
	require.NoError(t, err)

	absentRebuild := env.Engine.ResyncAll(t.Context(), nil)
	require.False(t, absentRebuild.Aborted)
	afterAbsent := syncenv.FetchMessages(t, env.DB, sessionID)
	assert.Equal(t, 2, boundaryCount(afterAbsent), "usage-only orphan copy must keep Kiro compaction boundaries")

	// Restore the Kiro conversation and sync again: Summary 2 must not duplicate.
	saveKiroConversation(t, kiroDB, rawID, map[string]any{
		"latest_summary": []any{
			"Summary 2: ran tests and verified fix.",
			map[string]any{"stream_end_timestamp_ms": 1780394700000},
		},
		"history": []any{},
	}, 1780394400000, 1780394700000)
	env.Engine.SyncAll(t.Context(), nil)
	afterReturn := syncenv.FetchMessages(t, env.DB, sessionID)
	assert.Equal(t, 2, boundaryCount(afterReturn), "returning Kiro source must recognize preserved compaction boundaries")
	assert.Len(t, afterReturn, 6)

	// 6. Reopening in full transcript mode after multiple usage-only compactions
	// must restore Summary 2's text only at Summary 2's timestamp (never overwriting
	// Summary 1's earlier textless marker or duplicating Summary 2).
	dbPath := env.DB.Path()
	require.NoError(t, env.DB.Close())
	fullDB, err := archivedb.Wrap(db.OpenWithArchiveContent(t.Context(), dbPath, config.ArchiveContentFull))
	require.NoError(t, err)
	t.Cleanup(func() { _ = fullDB.Close() })
	fullEngine := sync.NewEngine(t.Context(), fullDB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentKiro: {env.KiroDir}},
		Machine:   "local",
	})
	fullRebuild := fullEngine.ResyncAll(t.Context(), nil)
	require.False(t, fullRebuild.Aborted)
	afterFull := syncenv.FetchMessages(t, fullDB, sessionID)
	var boundaries []db.Message
	for _, m := range afterFull {
		if m.IsCompactBoundary {
			boundaries = append(boundaries, m)
		}
	}
	require.Len(t, boundaries, 2)
	assert.Empty(t, boundaries[0].Content, "earlier unavailable Kiro summary must stay empty rather than being overwritten by Summary 2")
	assert.Equal(t, "Summary 2: ran tests and verified fix.", boundaries[1].Content)
}
