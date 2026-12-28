package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestSessionRetries(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	archive, err := db.Open(t.Context(), filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = archive.Close() })
	start := time.Date(2026, 2, 1, 14, 0, 0, 0, time.UTC)
	const capacity = "Selected model is at capacity."
	const threadA = "00000000-0000-4000-8000-000000000001"
	const threadB = "00000000-0000-4000-8000-000000000002"
	const turn = "00000000-0000-4000-8000-000000000003"
	transportWait, err := time.ParseDuration("183ms")
	require.NoError(t, err)
	_, err = archive.SaveCodexRetryPage(t.Context(), "fixture", "", []parser.CodexRetryLogEvent{
		{Key: "1", ThreadID: threadA, TurnID: turn, OccurredAt: start, Retries: 1, MaxRetries: 5, Wait: 331995495834 * time.Nanosecond, Reason: capacity},
		{Key: "2", ThreadID: threadA, TurnID: turn, OccurredAt: start.Add(time.Second), Retries: 2, MaxRetries: 5, Wait: transportWait, Reason: "Transport error."},
		{Key: "3", ThreadID: threadB, TurnID: "other", OccurredAt: start.Add(time.Minute), Retries: 1, MaxRetries: 5, Wait: time.Second, Reason: capacity},
		{Key: "4", ThreadID: threadA, TurnID: "other", OccurredAt: start.Add(time.Hour), Retries: 3, MaxRetries: 5, Wait: time.Second, Reason: capacity},
	}, &parser.CodexRetryLogCursor{ID: 4}, nil)
	require.NoError(t, err)
	t.Run("session and turn", func(t *testing.T) {
		out, err := clitest.ExecuteCommand(newRootCommand(), "session", "retries", "codex:"+threadA, "--turn", turn, "--json")
		require.NoError(t, err)
		events := decodeCLIJSON[[]db.CodexRetryEvent](t, out)
		require.Len(t, events, 2)
		assert.Equal(t, []string{"Transport error.", capacity}, []string{events[0].Reason, events[1].Reason})
		assert.EqualValues(t, 331995495834, events[1].WaitNS)
	})
	t.Run("search is literal and includes session IDs", func(t *testing.T) {
		out, err := clitest.ExecuteCommand(newRootCommand(), "session", "retries", "--error", "CAPACITY.", "--json")
		require.NoError(t, err)
		events := decodeCLIJSON[[]db.CodexRetryEvent](t, out)
		require.Len(t, events, 3)
		assert.Equal(t, "codex:"+threadB, events[1].SessionID)
		out, err = clitest.ExecuteCommand(newRootCommand(), "session", "retries", "--error", "%", "--json")
		require.NoError(t, err)
		assert.Empty(t, decodeCLIJSON[[]db.CodexRetryEvent](t, out))
	})
	t.Run("aggregate in half-open window", func(t *testing.T) {
		out, err := clitest.ExecuteCommand(newRootCommand(), "session", "retries", "--group-by-error", "--since", start.Format(time.RFC3339),
			"--until", start.Add(time.Hour).Format(time.RFC3339), "--json")
		require.NoError(t, err)
		groups := decodeCLIJSON[[]db.CodexRetryGroup](t, out)
		assert.Equal(t, []db.CodexRetryGroup{
			{Reason: capacity, Count: 2, TotalWaitNS: 332995495834},
			{Reason: "Transport error.", Count: 1, TotalWaitNS: 183000000},
		}, groups)
	})
	t.Run("hide diagnostics under restricted content policy", func(t *testing.T) {
		t.Setenv("AGENTSVIEW_ARCHIVE_CONTENT", "usage")
		out, err := clitest.ExecuteCommand(newRootCommand(), "session", "retries", "--json")
		require.NoError(t, err)
		assert.Empty(t, decodeCLIJSON[[]db.CodexRetryEvent](t, out))
	})
	t.Run("reject remote selection", func(t *testing.T) {
		_, err := clitest.ExecuteCommand(newRootCommand(), "session", "retries", "--server", "https://example.invalid")
		require.ErrorContains(t, err, "local SQLite archive only")
	})
}

func TestSessionRetriesFromRevertPage(t *testing.T) {
	ctx := t.Context()
	archive, err := db.Open(ctx, filepath.Join(clitest.NewAgentDataDir(t), "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, archive.Close()) })

	const thread = "00000000-0000-4000-8000-000000000001"
	const rollout = "00000000-0000-4000-8000-000000000002"
	const turn = "00000000-0000-4000-8000-000000000003"
	const otherThread = "00000000-0000-4000-8000-000000000004"
	const prefix = "workstation~"
	const timestamp = "2026-02-01T14:00:00Z"
	const reason = "Selected model is at capacity."
	at, err := time.Parse(time.RFC3339, timestamp)
	require.NoError(t, err)
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	dir := filepath.Join(root, "2026", "02", "01")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	cwd := filepath.Join(home, "project")
	writeRollout := func(key string, lines ...string) {
		t.Helper()
		path := filepath.Join(dir, "rollout-2026-02-01T14-00-00-"+key+".jsonl")
		require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines...)), 0o600))
	}
	pageKey := thread + "_" + rollout
	writeRollout(thread, testjsonl.CodexSessionMetaJSON(thread, cwd, "codex_cli_rs", timestamp),
		testjsonl.CodexMsgJSON("user", "root turn", timestamp))
	writeRollout(pageKey, testjsonl.CodexSessionMetaWithFieldsJSON(thread, cwd, "codex_cli_rs", timestamp,
		map[string]any{"history_mode": "paginated"}), testjsonl.CodexTurnContextWithIDJSON("gpt-5", turn, timestamp),
		testjsonl.CodexMsgJSON("user", "page turn", timestamp))

	store := newSessionRetryLog(t, home)
	for _, id := range []string{thread, otherThread} {
		writeSessionRetryWarning(t, store, id, turn, reason, at)
	}
	engine := syncpkg.NewEngine(ctx, archive, syncpkg.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "workstation", IDPrefix: prefix,
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(ctx, nil)
	require.Equal(t, 2, stats.Synced)
	require.Zero(t, stats.Failed)

	rootID := prefix + "codex:" + thread
	page, err := archive.GetSessionFull(ctx, prefix+"codex:"+pageKey)
	require.NoError(t, err)
	require.NotNil(t, page)
	require.NotNil(t, page.ParentSessionID)
	require.Equal(t, rootID, *page.ParentSessionID)
	// Same native thread on a different machine, and another turn of the requested thread.
	control := parser.CodexRetryLogEvent{
		Key: "control", ThreadID: thread, TurnID: turn,
		OccurredAt: at, Retries: 1, MaxRetries: 5, Wait: time.Second, Reason: reason,
	}
	_, err = archive.SaveCodexRetryPage(ctx, "local-fixture", "", []parser.CodexRetryLogEvent{control}, nil, nil)
	require.NoError(t, err)
	control.TurnID = "different-turn"
	_, err = archive.SaveCodexRetryPage(ctx, "workstation-fixture", prefix, []parser.CodexRetryLogEvent{control}, nil, nil)
	require.NoError(t, err)

	query := func(id string, flags ...string) string {
		t.Helper()
		out, err := clitest.ExecuteCommand(newRootCommand(), append([]string{"session", "retries", id, "--turn", turn, "--json"}, flags...)...)
		require.NoError(t, err)
		return out
	}
	want := []db.CodexRetryEvent{{
		SessionID: rootID, TurnID: turn, OccurredAt: at.Add(time.Nanosecond),
		Retries: 1, MaxRetries: 5, WaitNS: 183000000, Reason: reason,
	}}
	assert.Equal(t, want, decodeCLIJSON[[]db.CodexRetryEvent](t, query(rootID)))
	assert.Equal(t, want, decodeCLIJSON[[]db.CodexRetryEvent](t, query(page.ID)))
	assert.Equal(t, []db.CodexRetryGroup{{Reason: reason, Count: 1, TotalWaitNS: 183000000}},
		decodeCLIJSON[[]db.CodexRetryGroup](t, query(page.ID, "--group-by-error")))
	for _, invalidID := range []string{rootID + "_not-a-rollout", rootID + "_" + otherThread, "codex:" + pageKey} {
		assert.Empty(t, decodeCLIJSON[[]db.CodexRetryEvent](t, query(invalidID)), invalidID)
	}

	require.NoError(t, archive.SoftDeleteSession(ctx, page.ID))
	assert.Empty(t, decodeCLIJSON[[]db.CodexRetryEvent](t, query(page.ID)))
	assert.Equal(t, want, decodeCLIJSON[[]db.CodexRetryEvent](t, query(rootID)))
	_, err = archive.RestoreSession(ctx, page.ID)
	require.NoError(t, err)
	require.NoError(t, archive.SoftDeleteSession(ctx, rootID))
	assert.Empty(t, decodeCLIJSON[[]db.CodexRetryGroup](t, query(page.ID, "--group-by-error")))
}

func TestSessionRetriesFromRevertPageWithoutRoot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		allowlist bool
	}{
		{name: "no allowlist"},
		{name: "allowlist waits for root", allowlist: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			archive, err := db.Open(ctx, filepath.Join(clitest.NewAgentDataDir(t), "sessions.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, archive.Close()) })
			home := t.TempDir()
			root := filepath.Join(home, "sessions")
			require.NoError(t, os.MkdirAll(root, 0o700))
			cwd := filepath.Join(home, "project")
			const thread = "11111111-1111-4111-8111-111111111111"
			const rollout = "22222222-2222-4222-8222-222222222222"
			const turn = "33333333-3333-4333-8333-333333333333"
			const admitted = "44444444-4444-4444-8444-444444444444"
			const timestamp = "2026-02-01T14:00:00Z"
			const pageReason = "Page retry"
			const admittedReason = "Admitted root retry"
			at, err := time.Parse(time.RFC3339, timestamp)
			require.NoError(t, err)
			writeRollout := func(key, meta string, lines ...string) string {
				t.Helper()
				path := filepath.Join(root, "rollout-2026-02-01T14-00-00-"+key+".jsonl")
				body := testjsonl.JoinJSONL(append([]string{meta}, lines...)...)
				require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
				return path
			}
			writeRoot := func(id string) string {
				t.Helper()
				return writeRollout(id, testjsonl.CodexSessionMetaJSON(id, cwd, "codex_cli_rs", timestamp),
					testjsonl.CodexMsgJSON("user", "root turn", timestamp))
			}
			const rootID = "codex:" + thread
			const pageKey = thread + "_" + rollout
			const pageID = "codex:" + pageKey
			writeRollout(pageKey, testjsonl.CodexSessionMetaWithFieldsJSON(thread, cwd, "codex_cli_rs", timestamp,
				map[string]any{"history_mode": "paginated"}), testjsonl.CodexTurnContextWithIDJSON("gpt-5", turn, timestamp),
				testjsonl.CodexMsgJSON("user", "page turn", timestamp))
			store := newSessionRetryLog(t, home)
			writeSessionRetryWarning(t, store, thread, turn, pageReason, at)
			cfg := syncpkg.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local"}
			wantSynced := 1
			if tc.allowlist {
				cfg.IncludeCwdPrefixes = []string{cwd}
				writeRoot(admitted)
				writeSessionRetryWarning(t, store, admitted, turn, admittedReason, at)
				wantSynced++
			}
			engine := syncpkg.NewEngine(ctx, archive, cfg)
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(ctx, nil)
			require.Equal(t, wantSynced, stats.Synced)
			require.Zero(t, stats.Failed)
			page, err := archive.GetSessionFull(ctx, pageID)
			require.NoError(t, err)
			require.NotNil(t, page)
			require.NotNil(t, page.ParentSessionID)
			assert.Equal(t, rootID, *page.ParentSessionID)
			assert.Equal(t, cwd, page.Cwd, "the page itself matches the workspace allowlist")
			missing, err := archive.GetSession(ctx, rootID)
			require.NoError(t, err)
			require.Nil(t, missing)

			query := func(id string, flags ...string) string {
				t.Helper()
				out, err := clitest.ExecuteCommand(newRootCommand(), append([]string{"session", "retries", id, "--turn", turn, "--json"}, flags...)...)
				require.NoError(t, err)
				return out
			}
			checkArchivedPage := func() {
				t.Helper()
				assert.Equal(t, []db.CodexRetryEvent{{
					SessionID: rootID, TurnID: turn, OccurredAt: at.Add(time.Nanosecond),
					Retries: 1, MaxRetries: 5, WaitNS: 183000000, Reason: pageReason,
				}}, decodeCLIJSON[[]db.CodexRetryEvent](t, query(pageID)))
				assert.Equal(t, []db.CodexRetryGroup{{Reason: pageReason, Count: 1, TotalWaitNS: 183000000}},
					decodeCLIJSON[[]db.CodexRetryGroup](t, query(pageID, "--group-by-error")))
			}
			checkCursor := func(want int64) {
				t.Helper()
				var rowID int64
				require.NoError(t, archive.Reader().QueryRow(ctx, "SELECT COALESCE(MAX(row_id), 0) FROM codex_retry_cursors").Scan(&rowID))
				assert.Equal(t, want, rowID)
			}
			if !tc.allowlist {
				checkArchivedPage()
				checkCursor(1)
				return
			}

			var stored int
			require.NoError(t, archive.Reader().QueryRow(ctx, "SELECT count(*) FROM codex_retry_events WHERE session_id = ?", rootID).Scan(&stored))
			assert.Zero(t, stored, "the allowlisted page alone must not admit its thread's warnings")
			checkCursor(0)
			assert.Empty(t, decodeCLIJSON[[]db.CodexRetryEvent](t, query(pageID)))
			assert.Empty(t, decodeCLIJSON[[]db.CodexRetryGroup](t, query(pageID, "--group-by-error")))
			checkAdmitted := func() {
				t.Helper()
				events := decodeCLIJSON[[]db.CodexRetryEvent](t, query("codex:"+admitted))
				require.Len(t, events, 1, "the missing root must not block later warnings for admitted threads")
				assert.Equal(t, admittedReason, events[0].Reason)
			}
			checkAdmitted()

			// Import the root without changing the log. The next timed read
			// replays the retained warning without duplicating admitted events.
			require.NoError(t, engine.SyncPathsContext(ctx, []string{writeRoot(thread)}))
			require.NoError(t, engine.SyncCodexRetryLogs(ctx))
			checkArchivedPage()
			checkAdmitted()
			checkCursor(2)
		})
	}
}

func newSessionRetryLog(t *testing.T, home string) *sql.DB {
	t.Helper()
	store, err := sql.Open("sqlite3", filepath.Join(home, codex.CodexRetryLogFilename))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.ExecContext(t.Context(), `CREATE TABLE logs (id INTEGER PRIMARY KEY, ts INTEGER, ts_nanos INTEGER,
		level TEXT, target TEXT, feedback_log_body TEXT, thread_id TEXT)`)
	require.NoError(t, err)
	return store
}

func writeSessionRetryWarning(t *testing.T, store *sql.DB, thread, turn, reason string, at time.Time) {
	t.Helper()
	body := `turn{turn.id="` + turn + `"}: stream disconnected - retrying sampling request (1/5 in 183ms)... retries=1 max_retries=5 sampling_error=` + reason
	_, err := store.ExecContext(t.Context(), `INSERT INTO logs (ts, ts_nanos, level, target, feedback_log_body, thread_id)
		VALUES (?, 1, 'WARN', 'codex_core::responses_retry', ?, ?)`, at.Unix(), body, thread)
	require.NoError(t, err)
}
