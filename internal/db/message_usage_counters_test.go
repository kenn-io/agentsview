package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type storedUsageCounters struct {
	outputTokens, webSearchRequests int64
}

func readStoredUsageCounters(t *testing.T, d *DB, sessionID string) []storedUsageCounters {
	t.Helper()
	rows, err := d.Reader().Query(t.Context(), `
		SELECT usage_output_tokens, usage_web_search_requests
		FROM messages WHERE session_id = ? ORDER BY ordinal`, sessionID)
	require.NoError(t, err)
	defer rows.Close()
	var got []storedUsageCounters
	for rows.Next() {
		var c storedUsageCounters
		require.NoError(t, rows.Scan(&c.outputTokens, &c.webSearchRequests))
		got = append(got, c)
	}
	require.NoError(t, rows.Err())
	return got
}

func TestOpenFillsMessageUsageCountersOnOlderArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	insertSession(t, d, "s", "proj")
	withUsage := func(ordinal int, usage string) Message {
		m := asstMsg("s", ordinal, "reply")
		m.TokenUsage = jsontext.Value(usage)
		return m
	}
	insertMessages(t, d,
		userMsg("s", 0, "question"),
		withUsage(1, `{"output_tokens":250,"server_tool_use":{"web_search_requests":3}}`),
		withUsage(2, `{"output_tokens":-5,"server_tool_use":{"web_search_requests":-2}}`),
		withUsage(3, `{"output_tokens":40,"server_tool_use":{"web_sea`),
	)
	// Rebuild the shape an older release wrote: no stored counter columns, and
	// a covering index without them.
	_, err := d.getWriter().Exec(t.Context(), `DROP INDEX idx_messages_usage_session_covering;
 ALTER TABLE messages DROP COLUMN usage_output_tokens;
 ALTER TABLE messages DROP COLUMN usage_web_search_requests;`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	d, err = Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	assert.Equal(t, []storedUsageCounters{
		{0, 0},
		{250, 3},
		{0, 0},
		// A cut-off blob still yields the output tokens read before the cut.
		{40, 0},
	}, readStoredUsageCounters(t, d, "s"))
}

func TestLateMessageUsageStoresUsageCounters(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "s1", "proj")
	insertMessages(t, d, asstMsg("s1", 0, "reply"))

	_, err := d.WriteSessionIncremental(t.Context(), "s1", nil, IncrementalSessionUpdate{
		MsgCount:    1,
		NextOrdinal: 1,
		MessageTokenUsageUpdates: []MessageTokenUsageUpdate{{
			Ordinal:          0,
			TokenUsage:       jsontext.Value(`{"input_tokens":10,"output_tokens":250,"server_tool_use":{"web_search_requests":2}}`),
			ContextTokens:    10,
			OutputTokens:     250,
			HasContextTokens: true,
			HasOutputTokens:  true,
		}},
	})
	require.NoError(t, err)

	assert.Equal(t, []storedUsageCounters{{250, 2}}, readStoredUsageCounters(t, d, "s1"))
}

func TestDaemonOpenDefersUsageCounterFill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	insertSession(t, d, "s", "proj")
	first := asstMsg("s", 0, "first")
	first.TokenUsage = jsontext.Value(`{"output_tokens":12,"server_tool_use":{"web_search_requests":2}}`)
	first.Timestamp = "2026-06-16T10:00:00Z"
	first.Model = "claude-sonnet-4-20250514"
	first.ClaudeMessageID, first.ClaudeRequestID = "message", "request"
	second := asstMsg("s", 1, "second")
	second.TokenUsage = jsontext.Value(`{"output_tokens":7,"server_tool_use":{"web_search_requests":3}}`)
	second.Timestamp = "2026-06-16T10:01:00Z"
	second.Model = first.Model
	second.ClaudeMessageID, second.ClaudeRequestID = first.ClaudeMessageID, first.ClaudeRequestID
	insertMessages(t, d, first, second)
	want, err := d.getDailyUsageUncached(t.Context(), UsageFilter{})
	require.NoError(t, err)
	wantLegacy, err := d.getDailyUsageLegacy(t.Context(), UsageFilter{})
	require.NoError(t, err)
	_, err = d.getWriter().Exec(t.Context(), `DROP INDEX idx_messages_usage_session_covering;
 ALTER TABLE messages DROP COLUMN usage_output_tokens;
 ALTER TABLE messages DROP COLUMN usage_web_search_requests;
 PRAGMA user_version=167;`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	d, err = OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	pending, err := usageCounterFillPending(d.getReader().QueryRowContext(t.Context(), usageCounterFillPendingSQL))
	require.NoError(t, err)
	assert.True(t, pending)
	var version int
	require.NoError(t, d.Reader().QueryRow(t.Context(), `PRAGMA user_version`).Scan(&version))
	assert.Equal(t, CurrentDataVersion()+usageCounterFillVersionBase, version)
	// Older readers subtract the archive-only offset before comparing versions.
	assert.Greater(t, version-archiveOnlyVersionBase, CurrentDataVersion())
	decoded, archiveOnly := DecodeUserVersion(version)
	assert.Equal(t, CurrentDataVersion(), decoded)
	assert.False(t, archiveOnly)
	decoded, archiveOnly = DecodeUserVersion(version + archiveOnlyVersionBase)
	assert.Equal(t, CurrentDataVersion(), decoded)
	assert.True(t, archiveOnly)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error { return writeUserVersion(t.Context(), tx, 168) }))
	require.NoError(t, d.Reader().QueryRow(t.Context(), `PRAGMA user_version`).Scan(&version))
	assert.Equal(t, 168+usageCounterFillVersionBase, version)
	assert.Equal(t, []storedUsageCounters{{0, 0}, {0, 0}}, readStoredUsageCounters(t, d, "s"))
	got, err := d.getDailyUsageUncached(t.Context(), UsageFilter{})
	require.NoError(t, err)
	assert.Equal(t, 12, got.Totals.OutputTokens)
	assert.Equal(t, want, got)
	legacy, err := d.getDailyUsageLegacy(t.Context(), UsageFilter{})
	require.NoError(t, err)
	assert.Equal(t, 12, legacy.Totals.OutputTokens)
	assert.Equal(t, wantLegacy.Totals.TotalCost, legacy.Totals.TotalCost)
	reader, err := OpenReadOnly(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	got, err = reader.getDailyUsageUncached(t.Context(), UsageFilter{})
	require.NoError(t, err)
	assert.Equal(t, want, got)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = fillMessageUsageCounterBatch(ctx, d.getWriter())
	require.Error(t, err)
	assert.Equal(t, []storedUsageCounters{{0, 0}, {0, 0}}, readStoredUsageCounters(t, d, "s"))
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	pending, err = usageCounterFillPending(d.getReader().QueryRowContext(t.Context(), usageCounterFillPendingSQL))
	require.NoError(t, err)
	assert.False(t, pending)
	require.NoError(t, d.Reader().QueryRow(t.Context(), `PRAGMA user_version`).Scan(&version))
	assert.Equal(t, 168, version)
	ranked := querySnapshotRankedRows(t, d, UsageFilter{})
	require.Len(t, ranked, 1)
	assert.Equal(t, string(first.TokenUsage), ranked[0][2])
	assert.Equal(t, []storedUsageCounters{{12, 2}, {7, 3}}, readStoredUsageCounters(t, d, "s"))
	got, err = d.getDailyUsageUncached(t.Context(), UsageFilter{})
	require.NoError(t, err)
	assert.Equal(t, want, got)
	var count int
	require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT count(*) FROM stats WHERE key LIKE 'usage_counter_fill_%'`).Scan(&count))
	assert.Zero(t, count)
}

func TestMessageUsageCounterFillResumesByCursor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	insertSession(t, d, "s", "proj")
	w := d.getWriter()
	_, err := w.Exec(t.Context(), `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<5002)
 INSERT INTO messages(id, session_id, ordinal, role, content, token_usage, model, timestamp, claude_message_id, claude_request_id)
 SELECT x, 's', x, 'assistant', '', CASE WHEN x=1 THEN '{"output_tokens":4}' WHEN x=5001 THEN '{"output_tokens":10}' ELSE '' END, 'claude-sonnet', '2024-01-01T00:00:00Z', 'message', 'request' FROM n;
 INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0);
 CREATE TABLE counter_updates(id INTEGER);
 CREATE TRIGGER count_counter_updates AFTER UPDATE ON messages BEGIN INSERT INTO counter_updates VALUES(new.id); END;`)
	require.NoError(t, err)
	_, err = w.Exec(t.Context(), `CREATE TRIGGER abort_counter_update BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'test rollback'); END`)
	require.NoError(t, err)
	_, err = fillMessageUsageCounterBatch(t.Context(), w)
	require.Error(t, err)
	var before int
	require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT value FROM stats WHERE key='usage_counter_fill_cursor'`).Scan(&before))
	assert.Zero(t, before)
	require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT count(*) FROM counter_updates`).Scan(&before))
	assert.Zero(t, before)
	_, err = w.Exec(t.Context(), `DROP TRIGGER abort_counter_update`)
	require.NoError(t, err)
	done, err := fillMessageUsageCounterBatch(t.Context(), w)
	require.NoError(t, err)
	assert.False(t, done)
	var cursor, count int
	require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT value FROM stats WHERE key='usage_counter_fill_cursor'`).Scan(&cursor))
	assert.Equal(t, 5000, cursor)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = fillMessageUsageCounterBatch(ctx, w)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, d.Reader().QueryRow(t.Context(), `SELECT count(*) FROM counter_updates`).Scan(&count))
	assert.Equal(t, 1, count)
	require.NoError(t, d.Close())
	d, err = OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	pending, err := usageCounterFillPending(d.getReader().QueryRowContext(t.Context(), usageCounterFillPendingSQL))
	require.NoError(t, err)
	assert.True(t, pending)
	w = d.getWriter()
	// Rows already filled and new writes retain their values.
	_, err = w.Exec(t.Context(), `UPDATE messages SET usage_output_tokens=9 WHERE id=1;
 DELETE FROM messages WHERE id=5002;
 INSERT INTO messages(id, session_id, ordinal, role, content, token_usage, usage_output_tokens) VALUES(5002, 's', 5002, 'assistant', '', '{"output_tokens":6}', 6);
 INSERT INTO messages(id, session_id, ordinal, role, content, token_usage, usage_output_tokens) VALUES(5003, 's', 5003, 'assistant', '', '{"output_tokens":4}', 4);`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	var progress []string
	d, err = OpenWithProgress(t.Context(), path, config.ArchiveContentFull, func(p OpenProgress) {
		progress = append(progress, p.Detail)
	})
	require.NoError(t, err)
	assert.Contains(t, progress, "Filling message usage counters")
	pending, err = usageCounterFillPending(d.getReader().QueryRowContext(t.Context(), usageCounterFillPendingSQL))
	require.NoError(t, err)
	assert.False(t, pending)
	rows, err := d.Reader().Query(t.Context(), `SELECT usage_output_tokens FROM messages WHERE id IN (1, 5001, 5002, 5003) ORDER BY id`)
	require.NoError(t, err)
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
	d := testDB(t)
	insertSession(t, d, "s", "proj")
	m := asstMsg("s", 0, "needle")
	m.TokenUsage = jsontext.Value(`{"output_tokens":7}`)
	insertMessages(t, d, m)
	require.NoError(t, d.DropFTS(t.Context()))
	_, err := d.getWriter().Exec(t.Context(), `INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0);
 CREATE TRIGGER abort_counter_fill BEFORE UPDATE ON messages BEGIN SELECT RAISE(ABORT, 'fill failed'); END;`)
	require.NoError(t, err)
	d.messageFTSRepairPending.Store(true)
	err = d.RepairMessageFTS(t.Context())
	require.ErrorContains(t, err, "filling message usage counters")
	assert.True(t, d.HasFTS(t.Context()))
	pending, err := usageCounterFillPending(d.getReader().QueryRowContext(t.Context(), usageCounterFillPendingSQL))
	require.NoError(t, err)
	assert.True(t, pending)
}

func TestUsageCounterFillAfterArchiveSwap(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprint(pending), func(t *testing.T) {
			dir := t.TempDir()
			path, replacement := filepath.Join(dir, "archive.db"), filepath.Join(dir, "replacement.db")
			d := testDBAtPath(t, path, "source")
			t.Cleanup(func() { require.NoError(t, d.Close()) })
			if !pending {
				_, err := d.getWriter().Exec(t.Context(), `INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0)`)
				require.NoError(t, err)
			}
			next, err := Open(t.Context(), replacement)
			require.NoError(t, err)
			insertSession(t, next, "replacement", "proj")
			m := asstMsg("replacement", 0, "reply")
			m.TokenUsage = jsontext.Value(`{"output_tokens":7}`)
			insertMessages(t, next, m)
			if pending {
				_, err = next.getWriter().Exec(t.Context(), `UPDATE messages SET usage_output_tokens=0; INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0)`)
				require.NoError(t, err)
				require.NoError(t, next.Update(t.Context(), func(tx *sql.Tx) error { return setUsageCounterFillVersion(t.Context(), tx, true) }))
			}
			require.NoError(t, next.Close())
			require.NoError(t, d.CloseConnections(t.Context()))
			require.NoError(t, os.Rename(replacement, path))
			require.NoError(t, d.Reopen())
			require.NoError(t, d.RepairMessageFTS(t.Context()))
			remaining, err := usageCounterFillPending(d.getReader().QueryRowContext(t.Context(), usageCounterFillPendingSQL))
			require.NoError(t, err)
			assert.False(t, remaining)
			assert.Equal(t, []storedUsageCounters{{7, 0}}, readStoredUsageCounters(t, d, "replacement"))
			var version int
			require.NoError(t, d.Reader().QueryRow(t.Context(), `PRAGMA user_version`).Scan(&version))
			assert.False(t, isUsageCounterFillVersion(version))
		})
	}
}

func TestUsageCounterCompactionBarrier(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "s", "proj")
	m := asstMsg("s", 0, "reply")
	m.TokenUsage = jsontext.Value(`{"output_tokens":7}`)
	insertMessages(t, d, m)
	_, err := d.getWriter().Exec(t.Context(), `UPDATE messages SET usage_output_tokens=0; INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0)`)
	require.NoError(t, err)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error { return setUsageCounterFillVersion(t.Context(), tx, true) }))
	var fillErr error
	compactTestHookDuringBuild = func() { _, fillErr = fillMessageUsageCounterBatch(t.Context(), d.getWriter()) }
	defer func() { compactTestHookDuringBuild = nil }()
	_, err = d.Compact(t.Context(), CompactOptions{StagingDir: t.TempDir()})
	require.NoError(t, err)
	require.ErrorIs(t, fillErr, ErrWriterClosed)
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	assert.Equal(t, []storedUsageCounters{{7, 0}}, readStoredUsageCounters(t, d, "s"))
}

func TestUsageCounterReadsMatchWhilePending(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "s", "proj", func(s *Session) {
		s.Agent = "claude"
		s.StartedAt = Ptr("2026-06-16T10:00:00Z")
		s.EndedAt = Ptr("2026-06-16T10:02:00Z")
		s.UserMessageCount = 1
	})
	m := asstMsg("s", 0, "reply")
	m.Timestamp = "2026-06-16T10:01:00Z"
	m.Model = "claude-sonnet-4-20250514"
	m.TokenUsage = jsontext.Value(`{"input_tokens":20,"output_tokens":7,"server_tool_use":{"web_search_requests":2}}`)
	insertMessages(t, d, m)
	_, err := d.getWriter().Exec(t.Context(), `UPDATE messages SET usage_output_tokens=0, usage_web_search_requests=0; INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0)`)
	require.NoError(t, err)
	d.rawReader().SetMaxOpenConns(1)
	conn, err := d.rawReader().Conn(t.Context())
	require.NoError(t, err)
	calls := 0
	require.NoError(t, conn.Raw(func(raw any) error {
		register := raw.(interface{ RegisterFunc(string, any, bool) error }).RegisterFunc
		if err := register("agentsview_usage_output_tokens", func(v string) int64 { calls++; o, _ := storedMessageUsageCounters(v); return o }, true); err != nil {
			return err
		}
		return register("agentsview_usage_web_search_requests", func(v string) int64 { calls++; _, w := storedMessageUsageCounters(v); return w }, true)
	}))
	require.NoError(t, conn.Close())
	date := time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC)
	capture := func() (any, any, any, any, any) {
		all, err := d.getDailyUsageUncached(t.Context(), UsageFilter{})
		require.NoError(t, err)
		bounded, err := d.getDailyUsageUncached(t.Context(), UsageFilter{From: "2026-06-16", To: "2026-06-16"})
		require.NoError(t, err)
		rows, err := d.GetSessionUsageRows(t.Context(), []string{"s"})
		require.NoError(t, err)
		report, err := d.BuildActivityReportArtifacts(t.Context(), AnalyticsFilter{Timezone: "UTC"}, dayQuery(t, "2026-06-16", "UTC"), nil)
		require.NoError(t, err)
		day, err := d.ExportReportingDay(t.Context(), ReportingExportOptions{Date: date, Now: date.Add(48 * time.Hour)})
		require.NoError(t, err)
		return all, bounded, rows, report, day
	}
	a, b, c, report, day := capture()
	assert.Zero(t, calls)
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	a2, b2, c2, report2, day2 := capture()
	assert.Equal(t, a, a2)
	assert.Equal(t, b, b2)
	assert.Equal(t, c, c2)
	assert.Equal(t, report, report2)
	assert.Equal(t, day, day2)
	assert.Zero(t, calls)
}

func TestUsageCounterFillRejectsFutureVersionCollision(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := Open(t.Context(), path)
	require.NoError(t, err)
	future := CurrentDataVersion() | (1 << 19)
	_, err = d.getWriter().Exec(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", future))
	require.NoError(t, err)
	require.NoError(t, d.Close())
	reopened, err := Open(t.Context(), path)
	if reopened != nil {
		t.Cleanup(func() { _ = reopened.Close() })
	}
	require.True(t, IsDataVersionTooNew(err), "future version %d must be rejected: %v", future, err)
}

func TestUsageCounterFillYieldsToUsage(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "s", "proj")
	m := asstMsg("s", 0, "reply")
	m.Model = "claude-sonnet-4-20250514"
	m.TokenUsage = jsontext.Value(`{"output_tokens":7}`)
	insertMessages(t, d, m)
	_, err := d.getWriter().Exec(t.Context(), `UPDATE messages SET usage_output_tokens=0; INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0)`)
	require.NoError(t, err)
	started, release := make(chan struct{}, 1), make(chan struct{})
	d.SetUsageWindowPrepareForTest(func(ctx context.Context) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-ctx.Done():
		}
	})
	usageDone := make(chan error, 1)
	go func() { _, err := d.getDailyUsageUncached(t.Context(), UsageFilter{}); usageDone <- err }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("usage did not start")
	}
	repairDone := make(chan error, 1)
	go func() { repairDone <- d.RepairMessageFTS(t.Context()) }()
	var repairErr error
	finished := false
	select {
	case repairErr = <-repairDone:
		finished = true
	case <-time.After(250 * time.Millisecond):
	}
	assert.False(t, finished, "counter fill ran during a Usage rollup")
	close(release)
	select {
	case err := <-usageDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("usage did not finish")
	}
	if !finished {
		select {
		case repairErr = <-repairDone:
		case <-time.After(5 * time.Second):
			t.Fatal("counter fill did not resume")
		}
	}
	require.NoError(t, repairErr)
	assert.Equal(t, []storedUsageCounters{{7, 0}}, readStoredUsageCounters(t, d, "s"))
}
