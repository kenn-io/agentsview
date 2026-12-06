package sync_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestOpenClawShortenedLegacySourcePreservesArchive(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		remote bool
	}{
		{name: "full sync"},
		{name: "changed path"},
		{name: "single session"},
		{name: "remote changed path", remote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, other := t.TempDir(), t.TempDir()
			path := filepath.Join(root, "main", "sessions", "shortened.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			const shortened = `{"type":"session","version":3,"id":"shortened","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}
{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"saved question","timestamp":"2026-09-22T10:00:01Z"}}
`
			const complete = shortened + `{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":"saved response","timestamp":"2026-09-22T10:00:02Z"}}
`
			require.NoError(t, os.WriteFile(path, []byte(complete), 0o600))
			base := time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)
			require.NoError(t, os.Chtimes(path, base, base))
			database := dbtest.OpenTestDB(t)
			cfg := sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root, other}},
				Machine:   "local",
			}
			sessionID := "openclaw:main:shortened"
			if tc.remote {
				cfg.IDPrefix = "host~"
				cfg.PathRewriter = func(path string) string { return "host:" + path }
				cfg.StoredPathResolver = func(path string) (string, bool) { return strings.CutPrefix(path, "host:") }
				sessionID = "host~" + sessionID
			}
			engine := sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

			require.NoError(t, os.WriteFile(path, []byte(shortened), 0o600))
			shortenedAt := base.Add(time.Hour)
			require.NoError(t, os.Chtimes(path, shortenedAt, shortenedAt))
			switch tc.name {
			case "full sync":
				stats := engine.SyncAll(t.Context(), nil)
				require.False(t, stats.Aborted)
				require.Zero(t, stats.Failed)
			case "single session":
				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), sessionID))
			default:
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
			}
			assertMessageContent(t, database, sessionID, "saved question", "saved response")
			session, err := database.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, 2, session.MessageCount)
			assert.Equal(t, 1, session.UserMessageCount)

			// A preferred different source is still an authoritative replacement.
			replacement := filepath.Join(other, "main", "sessions", "shortened.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(replacement), 0o755))
			require.NoError(t, os.WriteFile(replacement,
				[]byte(strings.Replace(shortened, "saved question", "replacement question", 1)), 0o600))
			replacedAt := base.Add(2 * time.Hour)
			require.NoError(t, os.Chtimes(replacement, replacedAt, replacedAt))
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{replacement}))
			assertMessageContent(t, database, sessionID, "replacement question")
			session, err = database.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, 1, session.MessageCount)
			assert.Equal(t, 1, session.UserMessageCount)
			if tc.remote {
				replacement = cfg.PathRewriter(replacement)
			}
			assert.Equal(t, replacement, database.GetSessionFilePath(t.Context(), sessionID))
		})
	}
}

func TestReconcileWatchRootsOpenClawRanksAcrossRoots(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		firstSuffix  string
		preferredAge time.Duration
	}{
		{name: "live beats archive", firstSuffix: ".deleted.2026-09-22T10-00-00.000Z", preferredAge: -time.Hour},
		{name: "newer live copy", preferredAge: time.Hour},
		{name: "equal timestamps use path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			first, preferred := filepath.Join(root, "z-first"), filepath.Join(root, "a-preferred")
			firstPath := filepath.Join(first, "main", "sessions", "duplicate.jsonl"+tc.firstSuffix)
			preferredPath := filepath.Join(preferred, "main", "sessions", "duplicate.jsonl")
			for _, path := range []string{firstPath, preferredPath} {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(`{"type":"session","version":3,"id":"duplicate","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}
{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"saved question","timestamp":"2026-09-22T10:00:01Z"}}
`), 0o600))
			}
			base := time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)
			require.NoError(t, os.Chtimes(firstPath, base, base))
			preferredTime := base.Add(tc.preferredAge)
			require.NoError(t, os.Chtimes(preferredPath, preferredTime, preferredTime))
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {first, preferred}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)
			require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{first, preferred}, false))
			assert.Equal(t, preferredPath, database.GetSessionFilePath(t.Context(), "openclaw:main:duplicate"))
		})
	}
}

func TestOpenClawSQLiteStrippedNavigationPreservesArchivedTextAndAllowsEditsDeletes(
	t *testing.T,
) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		sync func(t *testing.T, engine *sync.Engine, dbPath, sessionID string)
	}{
		{
			name: "full sync",
			sync: func(t *testing.T, engine *sync.Engine, _, _ string) {
				stats := engine.SyncAll(t.Context(), nil)
				require.False(t, stats.Aborted, "sync aborted: %+v", stats)
				require.Zero(t, stats.Failed)
			},
		},
		{
			name: "changed path",
			sync: func(t *testing.T, engine *sync.Engine, dbPath, _ string) {
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{dbPath}))
			},
		},
		{
			name: "single session",
			sync: func(t *testing.T, engine *sync.Engine, _, sessionID string) {
				require.NoError(t, engine.SyncSingleSessionContext(t.Context(), sessionID))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
			require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

			execSQL := func(query string, args ...any) {
				sqlDB, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				defer sqlDB.Close()
				_, err = sqlDB.ExecContext(t.Context(), query, args...)
				require.NoError(t, err)
			}

			execSQL(`
				CREATE TABLE transcript_events (
					session_id TEXT NOT NULL,
					seq INTEGER NOT NULL,
					event_json TEXT,
					created_at INTEGER NOT NULL,
					event_zstd BLOB,
					navigation_json TEXT,
					PRIMARY KEY (session_id, seq)
				) STRICT
			`)
			events := []struct {
				seq int
				raw string
			}{
				{0, `{"type":"session","version":3,"id":"strip-test","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`},
				{1, `{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"saved question one","timestamp":"2026-09-22T10:00:01Z"}}`},
				{2, `{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","model":"claude-sonnet-4","usage":{"input":10,"output":25},"content":[{"type":"text","text":"saved reply two"}],"timestamp":"2026-09-22T10:00:02Z"}}`},
				{3, `{"type":"message","id":"m3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"user","content":"saved follow-up three","timestamp":"2026-09-22T10:00:03Z"}}`},
				{4, `{"type":"message","id":"m4","timestamp":"2026-09-22T10:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"ephemeral four"}],"timestamp":"2026-09-22T10:00:04Z"}}`},
			}
			for _, ev := range events {
				execSQL(
					`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('strip-test', ?, ?, ?)`,
					ev.seq, ev.raw, 1_700_000_000_000+int64(ev.seq),
				)
			}
			// Include a separate session whose initial import already contains
			// one metadata-only navigation_json row alongside a full message.
			execSQL(
				`INSERT INTO transcript_events(session_id, seq, event_json, created_at, navigation_json) VALUES
					('initial-mixed', 0, ?, 1700000000000, NULL),
					('initial-mixed', 1, NULL, 1700000000001, ?),
					('initial-mixed', 2, ?, 1700000000002, NULL)`,
				`{"type":"session","version":3,"id":"initial-mixed","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
				`{"version":1,"model":{"type":"message","id":"im1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user"}}}`,
				`{"type":"message","id":"im2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"initial visible reply"}],"timestamp":"2026-09-22T10:00:02Z"}}`,
			)

			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
				Machine:   "local",
			})
			t.Cleanup(engine.Close)

			stats := engine.SyncAll(t.Context(), nil)
			require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
			require.Zero(t, stats.Failed)
			const sid = "openclaw:main:strip-test"
			assertMessageContent(t, database, sid,
				"saved question one",
				"saved reply two",
				"saved follow-up three",
				"ephemeral four",
			)
			assertMessageContent(t, database, "openclaw:main:initial-mixed", "initial visible reply")

			// Strip both seq=1 (user empty navigation_json) and seq=2 (usage-only
			// assistant navigation_json) to NULL event_json/event_zstd while
			// keeping seq=3 and seq=4 intact.
			execSQL(
				`UPDATE transcript_events SET event_json = NULL, event_zstd = NULL, navigation_json = ? WHERE session_id = 'strip-test' AND seq = 1`,
				`{"version":1,"report":{"kind":"canonical","entry":{"id":"m1","timestamp":"2026-09-22T10:00:01Z","type":"message"}},"navigation":{"type":"message","id":"m1","message":{"role":"user"}},"model":{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user"}}}`,
			)
			execSQL(
				`UPDATE transcript_events SET event_json = NULL, event_zstd = NULL, navigation_json = ? WHERE session_id = 'strip-test' AND seq = 2`,
				`{"version":1,"model":{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","model":"claude-sonnet-4","usage":{"input":10,"output":25},"content":[]}}}`,
			)
			tc.sync(t, engine, dbPath, sid)

			assertMessageContent(t, database, sid,
				"saved question one",
				"saved reply two",
				"saved follow-up three",
				"ephemeral four",
			)
			msgs, err := database.GetMessages(t.Context(), sid, 0, 10, true)
			require.NoError(t, err)
			require.Len(t, msgs, 4)
			assert.False(t, msgs[1].IsSystem, "restored assistant text must remain visible")

			// Legitimate edit + legitimate deletion in the same session still apply.
			execSQL(
				`UPDATE transcript_events SET event_json = ? WHERE session_id = 'strip-test' AND seq = 3`,
				`{"type":"message","id":"m3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"user","content":"legitimately edited three","timestamp":"2026-09-22T10:00:03Z"}}`,
			)
			execSQL(
				`DELETE FROM transcript_events WHERE session_id = 'strip-test' AND seq = 4`,
			)
			tc.sync(t, engine, dbPath, sid)

			assertMessageContent(t, database, sid,
				"saved question one",
				"saved reply two",
				"legitimately edited three",
			)
		})
	}
}

func TestOpenClawSQLiteStrippedNavigationWithPrecedingToolResultsAndDeletes(
	t *testing.T,
) {
	t.Parallel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

	execSQL := func(query string, args ...any) {
		sqlDB, err := sql.Open("sqlite3", dbPath)
		require.NoError(t, err)
		defer sqlDB.Close()
		_, err = sqlDB.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}

	execSQL(`
		CREATE TABLE transcript_events (
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			event_json TEXT,
			created_at INTEGER NOT NULL,
			event_zstd BLOB,
			navigation_json TEXT,
			PRIMARY KEY (session_id, seq)
		) STRICT
	`)

	// Session 1 ("tool-shift"): contains a toolResult carrier row BEFORE stripped
	// user and usage-only assistant rows, shifting ParsedMessage.Ordinal relative
	// to post-PairAndFilterContext db.Message slice indices.
	for seq, raw := range []string{
		`{"type":"session","version":3,"id":"tool-shift","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"t1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"initial prompt"}}`,
		`{"type":"message","id":"t2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_1","name":"bash","arguments":{"cmd":"pwd"}}]}}`,
		`{"type":"message","id":"t3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_1","content":[{"type":"text","text":"/workspace/project-a"}]}}`,
		`{"type":"message","id":"t4","timestamp":"2026-09-22T10:00:04Z","message":{"role":"user","content":"follow-up after tool","timestamp":"2026-09-22T10:00:04Z"}}`,
		`{"type":"message","id":"t5","timestamp":"2026-09-22T10:00:05Z","message":{"role":"assistant","model":"claude-sonnet-4","usage":{"input":5,"output":15},"content":[{"type":"text","text":"answer after tool"}],"timestamp":"2026-09-22T10:00:05Z"}}`,
		`{"type":"message","id":"t6","timestamp":"2026-09-22T10:00:06Z","message":{"role":"assistant","content":[{"type":"text","text":"tail alive"}]}}`,
	} {
		execSQL(
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES ('tool-shift', ?, ?, ?)`,
			seq, raw, 1_700_000_000_000+int64(seq),
		)
	}

	// Session 2 ("mixed-delete"): starts with an initial pre-stripped user row
	// (T1) and an already usage-only empty assistant row (T2), plus sibling rows
	// at T3/T4 that will later be legitimately deleted.
	execSQL(
		`INSERT INTO transcript_events(session_id, seq, event_json, created_at, navigation_json) VALUES
			('mixed-delete', 0, ?, 1700000000000, NULL),
			('mixed-delete', 1, NULL, 1700000000001, ?),
			('mixed-delete', 2, ?, 1700000000002, NULL),
			('mixed-delete', 3, NULL, 1700000000003, ?),
			('mixed-delete', 4, ?, 1700000000004, NULL),
			('mixed-delete', 5, ?, 1700000000005, NULL)`,
		`{"type":"session","version":3,"id":"mixed-delete","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"version":1,"model":{"type":"message","id":"md1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user"}}}`,
		`{"type":"message","id":"md2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"user","content":"deletable sibling user"}}`,
		`{"version":1,"model":{"type":"message","id":"md3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"assistant","model":"claude-sonnet-4","usage":{"input":1,"output":2},"content":[]}}}`,
		`{"type":"message","id":"md4","timestamp":"2026-09-22T10:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"deletable sibling assistant"}]}}`,
		`{"type":"message","id":"md5","timestamp":"2026-09-22T10:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"keeper message"}]}}`,
	)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	require.Zero(t, stats.Failed)

	// Strip seq=3 (toolResult), seq=4 (user with message.timestamp != envelope),
	// and seq=5 (usage-only assistant) in tool-shift.
	execSQL(
		`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'tool-shift' AND seq = 3`,
		`{"version":1,"model":{"type":"message","id":"t3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_1","content":[]}}}`,
	)
	execSQL(
		`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'tool-shift' AND seq = 4`,
		`{"version":1,"model":{"type":"message","id":"t4","timestamp":"2026-09-22T10:00:99Z","message":{"role":"user","timestamp":"2026-09-22T10:00:04Z"}}}`,
	)
	execSQL(
		`UPDATE transcript_events SET event_json = NULL, navigation_json = ? WHERE session_id = 'tool-shift' AND seq = 5`,
		`{"version":1,"model":{"type":"message","id":"t5","timestamp":"2026-09-22T10:00:05Z","message":{"role":"assistant","model":"claude-sonnet-4","usage":{"input":5,"output":15},"content":[]}}}`,
	)

	// Legitimately delete the sibling rows in mixed-delete alongside pre-stripped entries.
	execSQL(`DELETE FROM transcript_events WHERE session_id = 'mixed-delete' AND seq IN (2, 4)`)

	stats = engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "second sync aborted: %+v", stats)
	require.Zero(t, stats.Failed)

	// Session 1: every saved message + tool result survives in order.
	const toolShiftID = "openclaw:main:tool-shift"
	msgs, err := database.GetMessages(t.Context(), toolShiftID, 0, 20, true)
	require.NoError(t, err)
	require.Len(t, msgs, 5)
	assert.Equal(t, "initial prompt", msgs[0].Content)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Contains(t, msgs[1].ToolCalls[0].ResultContent, "/workspace/project-a")
	assert.Equal(t, "follow-up after tool", msgs[2].Content)
	assert.Equal(t, "answer after tool", msgs[3].Content)
	assert.False(t, msgs[3].IsSystem)
	assert.Equal(t, "tail alive", msgs[4].Content)

	// Session 2: deleted sibling messages must stay deleted (not resurrected by
	// pre-stripped rows at different timestamps).
	const mixedID = "openclaw:main:mixed-delete"
	mixedMsgs, err := database.GetMessages(t.Context(), mixedID, 0, 20, true)
	require.NoError(t, err)
	require.Len(t, mixedMsgs, 2)
	assert.Equal(t, "", mixedMsgs[0].Content)
	assert.True(t, mixedMsgs[0].IsSystem)
	assert.Equal(t, "keeper message", mixedMsgs[1].Content)
}
