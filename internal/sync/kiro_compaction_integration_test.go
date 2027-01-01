package sync_test

import (
	"database/sql"
	"encoding/json/v2"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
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
