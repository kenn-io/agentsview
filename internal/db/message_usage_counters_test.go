package db_test

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestOpenFillsMessageUsageCountersOnOlderArchive(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := coretest.OpenUnmanaged(t, path, "source")
	coretest.InsertSession(t, d, "s", "proj")
	withUsage := func(ordinal int, usage string) db.Message {
		m := coretest.AsstMsg("s", ordinal, "reply")
		m.TokenUsage = jsontext.Value(usage)
		return m
	}
	coretest.InsertMessages(t, d,
		coretest.UserMsg("s", 0, "question"),
		withUsage(1, `{"output_tokens":250,"server_tool_use":{"web_search_requests":3}}`),
		withUsage(2, `{"output_tokens":-5,"server_tool_use":{"web_search_requests":-2}}`),
		withUsage(3, `{"output_tokens":40,"server_tool_use":{"web_sea`),
	)
	// Rebuild the shape an older release wrote: no stored counter columns, and
	// a covering index without them.
	_, err := d.Writer().Exec(t.Context(), `DROP INDEX idx_messages_usage_session_covering;
 ALTER TABLE messages DROP COLUMN usage_output_tokens;
 ALTER TABLE messages DROP COLUMN usage_web_search_requests;`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	d, err = db.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	assert.Equal(t, []coretest.StoredUsageCounters{
		{OutputTokens: 0, WebSearchRequests: 0},
		{OutputTokens: 250, WebSearchRequests: 3},
		{OutputTokens: 0, WebSearchRequests: 0},
		// A cut-off blob still yields the output tokens read before the cut.
		{OutputTokens: 40, WebSearchRequests: 0},
	}, coretest.ReadStoredUsageCounters(t, d, "s"))
}

func TestLateMessageUsageStoresUsageCounters(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s1", "proj")
	coretest.InsertMessages(t, d, coretest.AsstMsg("s1", 0, "reply"))

	_, err := d.WriteSessionIncremental(t.Context(), "s1", nil, db.IncrementalSessionUpdate{
		MsgCount:    1,
		NextOrdinal: 1,
		MessageTokenUsageUpdates: []db.MessageTokenUsageUpdate{{
			Ordinal:          0,
			TokenUsage:       jsontext.Value(`{"input_tokens":10,"output_tokens":250,"server_tool_use":{"web_search_requests":2}}`),
			ContextTokens:    10,
			OutputTokens:     250,
			HasContextTokens: true,
			HasOutputTokens:  true,
		}},
	})
	require.NoError(t, err)

	assert.Equal(t, []coretest.StoredUsageCounters{{OutputTokens: 250, WebSearchRequests: 2}}, coretest.ReadStoredUsageCounters(t, d, "s1"))
}

func TestDaemonOpenDefersUsageCounterFill(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := coretest.OpenUnmanaged(t, path, "source")
	coretest.InsertSession(t, d, "s", "proj")
	m := coretest.AsstMsg("s", 0, "reply")
	m.TokenUsage = jsontext.Value(`{"output_tokens":12,"server_tool_use":{"web_search_requests":2}}`)
	coretest.InsertMessages(t, d, m)
	_, err := d.Writer().Exec(t.Context(), `DROP INDEX idx_messages_usage_session_covering;
 ALTER TABLE messages DROP COLUMN usage_output_tokens;
 ALTER TABLE messages DROP COLUMN usage_web_search_requests;
 PRAGMA user_version=167;`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	d, err = db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	pending, err := db.UsageCounterFillPendingForTest(d.Reader().QueryRowContext(t.Context(), db.UsageCounterFillPendingSQLForTest))
	require.NoError(t, err)
	assert.True(t, pending)
	var version int
	require.NoError(t, d.Reader().QueryRow(t.Context(), `PRAGMA user_version`).Scan(&version))
	assert.Equal(t, db.CurrentDataVersion()+db.UsageCounterFillVersionBase, version)
	assert.Equal(t, []coretest.StoredUsageCounters{{OutputTokens: 0, WebSearchRequests: 0}}, coretest.ReadStoredUsageCounters(t, d, "s"))
	reader, err := db.OpenReadOnly(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	pending, err = db.UsageCounterFillPendingForTest(d.Reader().QueryRowContext(t.Context(), db.UsageCounterFillPendingSQLForTest))
	require.NoError(t, err)
	assert.False(t, pending)
	require.NoError(t, d.Reader().QueryRow(t.Context(), `PRAGMA user_version`).Scan(&version))
	assert.Equal(t, db.CurrentDataVersion(), version)
	assert.Equal(t, []coretest.StoredUsageCounters{{OutputTokens: 12, WebSearchRequests: 2}}, coretest.ReadStoredUsageCounters(t, d, "s"))
}

func TestMessageUsageCounterFillResumesByCursor(t *testing.T) {
	// Mutates package-level usageCounterFillBatchSize; keep this test serial.
	t.Cleanup(db.SetUsageCounterFillBatchSizeForTest(16))

	path := filepath.Join(t.TempDir(), "archive.db")
	d := coretest.OpenUnmanaged(t, path, "source")
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	coretest.InsertSession(t, d, "s", "proj")
	w := d.Writer()
	_, err := w.Exec(t.Context(), `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<18)
 INSERT INTO messages(id, session_id, ordinal, role, content, token_usage, model, timestamp, claude_message_id, claude_request_id)
 SELECT x, 's', x, 'assistant', '', CASE WHEN x=1 THEN '{"output_tokens":4}' WHEN x=17 THEN '{"output_tokens":10}' ELSE '' END, 'claude-sonnet', '2024-01-01T00:00:00Z', 'message', 'request' FROM n;
 INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0);
 CREATE TABLE counter_updates(id INTEGER);
 CREATE TRIGGER count_counter_updates AFTER UPDATE ON messages BEGIN INSERT INTO counter_updates VALUES(new.id); END;`)
	require.NoError(t, err)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error { return db.SetUsageCounterFillVersion(t.Context(), tx, true) }))
	_, err = w.Exec(t.Context(), `CREATE TRIGGER abort_counter_update BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'test rollback'); END`)
	require.NoError(t, err)
	_, err = db.FillMessageUsageCounterBatchForTest(t.Context(), w)
	require.Error(t, err)
	var before int
	require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT value FROM stats WHERE key='usage_counter_fill_cursor'`).Scan(&before))
	assert.Zero(t, before)
	require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT count(*) FROM counter_updates`).Scan(&before))
	assert.Zero(t, before)
	_, err = w.Exec(t.Context(), `DROP TRIGGER abort_counter_update`)
	require.NoError(t, err)
	done, err := db.FillMessageUsageCounterBatchForTest(t.Context(), w)
	require.NoError(t, err)
	assert.False(t, done)
	var cursor, count int
	require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT value FROM stats WHERE key='usage_counter_fill_cursor'`).Scan(&cursor))
	assert.Equal(t, 16, cursor)
	// A row already filled is not rewritten on resume.
	_, err = w.Exec(t.Context(), `UPDATE messages SET usage_output_tokens=9 WHERE id=1;
 DELETE FROM messages WHERE id=18;
 INSERT INTO messages(id, session_id, ordinal, role, content, token_usage, usage_output_tokens) VALUES(18, 's', 18, 'assistant', '', '{"output_tokens":6}', 6);
 INSERT INTO messages(id, session_id, ordinal, role, content, token_usage, usage_output_tokens) VALUES(19, 's', 19, 'assistant', '', '{"output_tokens":4}', 4);`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	var progress []string
	d, err = db.OpenWithProgress(t.Context(), path, config.ArchiveContentFull, func(p db.OpenProgress) {
		progress = append(progress, p.Detail)
	})
	require.NoError(t, err)
	assert.Contains(t, progress, "Filling message usage counters")
	pending, err := db.UsageCounterFillPendingForTest(d.Reader().QueryRowContext(t.Context(), db.UsageCounterFillPendingSQLForTest))
	require.NoError(t, err)
	assert.False(t, pending)
	rows, err := d.Reader().Query(t.Context(), `SELECT usage_output_tokens FROM messages WHERE id IN (1, 17, 18, 19) ORDER BY id`)
	require.NoError(t, err)
	defer rows.Close()
	var values []int
	for rows.Next() {
		var value int
		require.NoError(t, rows.Scan(&value))
		values = append(values, value)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	assert.Equal(t, []int{9, 10, 6, 4}, values)
	require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT count(*) FROM counter_updates`).Scan(&count))
	assert.Equal(t, 5, count)
}

func TestSearchRepairPrecedesUsageCounterFill(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s", "proj")
	m := coretest.AsstMsg("s", 0, "needle")
	m.TokenUsage = jsontext.Value(`{"output_tokens":7}`)
	coretest.InsertMessages(t, d, m)
	require.NoError(t, d.DropFTS(t.Context()))
	_, err := d.Writer().Exec(t.Context(), `INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0);
 CREATE TRIGGER abort_counter_fill BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'fill failed'); END;`)
	require.NoError(t, err)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error { return db.SetUsageCounterFillVersion(t.Context(), tx, true) }))
	d.MessageFTSRepairPending.Store(true)
	err = d.RepairMessageFTS(t.Context())
	require.ErrorContains(t, err, "filling message usage counters")
	assert.True(t, d.HasFTS(t.Context()))
	pending, err := db.UsageCounterFillPendingForTest(d.Reader().QueryRowContext(t.Context(), db.UsageCounterFillPendingSQLForTest))
	require.NoError(t, err)
	assert.True(t, pending)
}

func TestUsageCounterFillAfterArchiveSwap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path, replacement := filepath.Join(dir, "archive.db"), filepath.Join(dir, "replacement.db")
	d := coretest.OpenUnmanaged(t, path, "source")
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	next, err := db.Open(t.Context(), replacement)
	require.NoError(t, err)
	coretest.InsertSession(t, next, "replacement", "proj")
	m := coretest.AsstMsg("replacement", 0, "reply")
	m.TokenUsage = jsontext.Value(`{"output_tokens":7}`)
	coretest.InsertMessages(t, next, m)
	_, err = next.Writer().Exec(t.Context(), `UPDATE messages SET usage_output_tokens=0; INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0)`)
	require.NoError(t, err)
	require.NoError(t, next.Update(t.Context(), func(tx *sql.Tx) error { return db.SetUsageCounterFillVersion(t.Context(), tx, true) }))
	require.NoError(t, next.Close())
	require.NoError(t, d.CloseConnections(t.Context()))
	require.NoError(t, os.Rename(replacement, path))
	require.NoError(t, d.Reopen())
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	remaining, err := db.UsageCounterFillPendingForTest(d.Reader().QueryRowContext(t.Context(), db.UsageCounterFillPendingSQLForTest))
	require.NoError(t, err)
	assert.False(t, remaining)
	assert.Equal(t, []coretest.StoredUsageCounters{{OutputTokens: 7, WebSearchRequests: 0}}, coretest.ReadStoredUsageCounters(t, d, "replacement"))
	var version int
	require.NoError(t, d.Reader().QueryRow(t.Context(), `PRAGMA user_version`).Scan(&version))
	assert.False(t, db.IsUsageCounterFillVersionForTest(version))
}

func TestUsageCounterFillRejectsFutureVersionCollision(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	future := db.CurrentDataVersion() | (1 << 19)
	_, err = d.Writer().Exec(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", future))
	require.NoError(t, err)
	require.NoError(t, d.Close())
	reopened, err := db.Open(t.Context(), path)
	if reopened != nil {
		t.Cleanup(func() { _ = reopened.Close() })
	}
	require.True(t, db.IsDataVersionTooNew(err), "future version %d must be rejected: %v", future, err)
}
