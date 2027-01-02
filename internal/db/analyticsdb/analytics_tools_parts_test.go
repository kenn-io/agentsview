//go:build fts5

package analyticsdb

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/kept"
)

func setToolsPartsReadObserver(observe func([]string)) func() {
	toolsPartsReadObserver = observe
	return func() { toolsPartsReadObserver = nil }
}

func TestToolsAndSignalsSkipBusyWriter(t *testing.T) {
	for _, hold := range []string{"mutex", "connection"} {
		t.Run(hold, func(t *testing.T) {
			t.Setenv("CACHE_DIRECTORY", t.TempDir())
			d := testDB(t)
			ctx := t.Context()
			coretest.InsertSession(t, d.DB, "a", "project")
			msg := coretest.AsstMsgAt("a", 1, "call", "2025-03-10T12:00:00Z")
			msg.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Read", Category: "Read"}}
			coretest.InsertMessages(t, d.DB, coretest.UserMsg("a", 0, "this is broken"), msg)
			require.NoError(t, d.UpdateSessionSignals(ctx, "a", db.SessionSignalUpdate{QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}}))
			f := db.AnalyticsFilter{Timezone: "UTC"}
			oldWait := db.CacheWriteWait
			db.CacheWriteWait = 50 * time.Millisecond
			t.Cleanup(func() { db.CacheWriteWait = oldWait })
			var release func()
			if hold == "mutex" {
				d.Mu.Lock()
				release = d.Mu.Unlock
			} else {
				conn, err := d.RawWriter().Conn(ctx)
				require.NoError(t, err)
				release = func() { _ = conn.Close() }
			}
			for _, call := range []struct {
				name string
				run  func() error
			}{
				{"tools", func() error {
					got, err := d.analyticsTools(ctx, f)
					assert.Equal(t, 1, got.TotalCalls)
					return err
				}},
				{"signals", func() error {
					got, err := d.analyticsSignals(ctx, f)
					assert.Equal(t, 1, got.QualityHealth.Totals.FrustrationMarkerCount)
					return err
				}},
			} {
				done := make(chan error, 1)
				go func() { done <- call.run() }()
				select {
				case err := <-done:
					if err != nil {
						release()
						require.NoError(t, err)
					}
				case <-time.After(5 * time.Second):
					release()
					<-done
					require.FailNowf(t, "waited for the writer", "%s waited for the writer", call.name)
				}
			}
			release()
			var stamped, markers int
			require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT tools_generation IS NOT NULL FROM sessions WHERE id='a'`).Scan(&stamped))
			require.Zero(t, stamped)
			require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT count(*) FROM session_frustration_markers WHERE session_id='a'`).Scan(&markers))
			require.Zero(t, markers)
			_, err := d.analyticsTools(ctx, f)
			require.NoError(t, err)
			_, err = d.analyticsSignals(ctx, f)
			require.NoError(t, err)
			require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT tools_generation IS NOT NULL FROM sessions WHERE id='a'`).Scan(&stamped))
			require.Equal(t, 1, stamped)
			require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT count(*) FROM session_frustration_markers WHERE session_id='a'`).Scan(&markers))
			require.Equal(t, 1, markers)
		})
	}
}

func TestToolsPartsReuseCleanSessionsWithBusyWriter(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b"} {
		coretest.InsertSession(t, d.DB, id, "project")
		msg := coretest.AsstMsgAt(id, 0, "call", "2025-03-10T12:00:00Z")
		msg.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: "Read", Category: "Read"}}
		coretest.InsertMessages(t, d.DB, msg)
	}
	f := db.AnalyticsFilter{Timezone: "UTC"}
	_, err := d.analyticsTools(ctx, f)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET tool_name='Write' WHERE session_id='a'`)
	require.NoError(t, err)
	identity, err := d.GetDatabaseID(ctx)
	require.NoError(t, err)
	oldWait := db.CacheWriteWait
	db.CacheWriteWait = 50 * time.Millisecond
	t.Cleanup(func() { db.CacheWriteWait = oldWait })
	var reads [][]string
	reset := setToolsPartsReadObserver(func(ids []string) { reads = append(reads, append([]string(nil), ids...)) })
	defer reset()
	for i := range 2 {
		if i == 1 {
			_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET tool_name='Grep' WHERE session_id='a'`)
			require.NoError(t, err)
		}
		rows, err := d.analyticsToolRows(ctx, f)
		require.NoError(t, err)
		d.Mu.Lock()
		done := make(chan error, 1)
		go func() {
			got, handled, err := d.toolsFromParts(ctx, identity, f)
			assert.True(t, handled)
			assert.Equal(t, [][]string{{"a"}}, reads)
			assert.Equal(t, BuildToolsAnalytics(rows), got)
			done <- err
		}()
		select {
		case err := <-done:
			if err != nil {
				d.Mu.Unlock()
				require.NoError(t, err)
			}
		case <-time.After(5 * time.Second):
			d.Mu.Unlock()
			<-done
			require.FailNow(t, "tools parts waited for the writer")
		}
		d.Mu.Unlock()
		reads = nil
	}
}

func TestToolsPartsRejectOldQualityVersion(t *testing.T) {
	for _, version := range []string{"2", fmt.Sprintf("%d|%d", toolsPartsVersion, db.CurrentQualitySignalVersion-1)} {
		t.Run(version, func(t *testing.T) {
			t.Setenv("CACHE_DIRECTORY", t.TempDir())
			d := testDB(t)
			ctx := t.Context()
			coretest.InsertSession(t, d.DB, "a", "project", func(s *db.Session) { s.QualitySignalVersion = db.CurrentQualitySignalVersion - 1 })
			msg := coretest.AsstMsgAt("a", 0, "call", "2025-03-10T12:00:00Z")
			msg.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Read", Category: "Read"}}
			coretest.InsertMessages(t, d.DB, msg)
			_, err := d.Writer().ExecContext(ctx, `UPDATE tool_calls SET observed_outcome='empty' WHERE session_id='a'`)
			require.NoError(t, err)
			f := db.AnalyticsFilter{Timezone: "UTC", IncludeSubagents: true}
			_, err = d.analyticsTools(ctx, f)
			require.NoError(t, err)
			sessions, err := d.toolSessions(ctx, f, false, true)
			require.NoError(t, err)
			rows, err := d.analyticsToolRows(ctx, f)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			rows[0].ToolEffectivenessCounts = ToolEffectivenessCounts{AnalyzedCalls: 1, KnownOutcomeCalls: 1, EmptyCalls: 1}
			identity, err := d.GetDatabaseID(ctx)
			require.NoError(t, err)
			slot, err := toolsPartsSlot(f)
			require.NoError(t, err)

			kept.SaveParts(&d.TrendsDisk, slot, identity+"|"+version, []kept.Part[[]ToolAnalyticsRow]{{ID: "a", Fingerprint: sessions["a"].fingerprint, Value: rows}}, func([]ToolAnalyticsRow) int64 { return 1 }, kept.AcrossBuilds)
			got, err := d.GetAnalyticsTools(ctx, f)
			require.NoError(t, err)
			require.Equal(t, 1, got.TotalCalls)
			require.Len(t, got.ByTool, 1)
			require.Zero(t, got.ByTool[0].KnownOutcomeCalls)
			require.Nil(t, got.ByTool[0].EmptyRate)
		})
	}
}

func TestToolsPartsOmitUnusedFields(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "a", "project")
	msg := coretest.AsstMsgAt("a", 5, "call", "2025-03-10T12:00:00Z")
	msg.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, msg)
	f := db.AnalyticsFilter{Timezone: "UTC", IncludeSubagents: true}
	got, err := d.GetAnalyticsTools(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 1, got.TotalCalls)
	rows, err := d.analyticsToolRows(ctx, f)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "project", rows[0].Project)
	require.NotNil(t, rows[0].Ordinal)
	require.Equal(t, 5, *rows[0].Ordinal)
	require.Equal(t, BuildToolsAnalytics(rows), got)
	identity, err := d.GetDatabaseID(ctx)
	require.NoError(t, err)
	slot, err := toolsPartsSlot(f)
	require.NoError(t, err)

	parts := kept.LoadParts[[]ToolAnalyticsRow](&d.TrendsDisk, slot, fmt.Sprintf("%s|%d|%d", identity, toolsPartsVersion, db.CurrentQualitySignalVersion), kept.AcrossBuilds)
	require.Contains(t, parts, "a")
	require.Len(t, parts["a"].Value, 1)
	assert.Empty(t, parts["a"].Value[0].Project)
	assert.Nil(t, parts["a"].Value[0].Ordinal)
	assert.Empty(t, parts["a"].Value[0].Agent)
	assert.Empty(t, parts["a"].Value[0].SessionID)
}

func TestToolsPartsDirtyOncePerRefresh(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "a", "project")
	msg := coretest.AsstMsgAt("a", 0, "call", "2025-03-10T12:00:00Z")
	msg.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, msg)
	f := db.AnalyticsFilter{Timezone: "UTC"}
	first, err := d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 1, first.TotalCalls)
	_, err = d.Writer().ExecContext(ctx, `CREATE TABLE tools_update_count(n INTEGER NOT NULL); INSERT INTO tools_update_count VALUES(0); CREATE TRIGGER count_tools_update AFTER UPDATE OF tools_generation ON sessions BEGIN UPDATE tools_update_count SET n=n+1; END`)
	require.NoError(t, err)
	count := func() int {
		var n int
		require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT n FROM tools_update_count`).Scan(&n))
		return n
	}
	_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET result_content='stored' WHERE session_id='a'; UPDATE tool_calls SET result_content=NULL WHERE session_id='a'`)
	require.NoError(t, err)
	require.Zero(t, count())
	_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET tool_name='Write' WHERE session_id='a'; UPDATE tool_calls SET observed_outcome='empty' WHERE session_id='a'; UPDATE tool_calls SET observed_repeat='identical' WHERE session_id='a'`)
	require.NoError(t, err)
	require.Equal(t, 1, count())
	got, err := d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Len(t, got.ByTool, 1)
	require.Equal(t, "Write", got.ByTool[0].ToolName)
	require.Equal(t, 2, count())
	_, err = d.Writer().ExecContext(ctx, `DELETE FROM tool_calls WHERE session_id='a'`)
	require.NoError(t, err)
	require.Equal(t, 3, count())
	coretest.InsertSession(t, d.DB, "b", "project")
	msg = coretest.AsstMsgAt("b", 0, "call", "2025-03-10T12:00:00Z")
	msg.ToolCalls = []db.ToolCall{{SessionID: "b", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, msg)
	_, err = d.analyticsTools(ctx, f)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `UPDATE tools_update_count SET n=0; UPDATE tool_calls SET session_id='a', message_id=(SELECT id FROM messages WHERE session_id='a') WHERE session_id='b'; UPDATE tool_calls SET observed_outcome='empty' WHERE session_id='a'; UPDATE tool_calls SET observed_outcome=NULL WHERE session_id='a'`)
	require.NoError(t, err)
	require.Equal(t, 2, count())
	got, err = d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 1, got.TotalCalls)
	require.Len(t, got.ByTool, 1)
	require.Equal(t, 1, got.ByTool[0].SessionCount)
	rows, err := d.analyticsToolRows(ctx, f)
	require.NoError(t, err)
	require.Equal(t, BuildToolsAnalytics(rows), got)
}

func TestToolsPartsFiltersAndChanges(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c"} {
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) { s.QualitySignalVersion = db.CurrentQualitySignalVersion })
		msg := coretest.AsstMsgAt(id, 0, "call", "2025-03-10T12:00:00Z")
		msg.Model = "model-a"
		msg.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: "Read", Category: "Read"}}
		coretest.InsertMessages(t, d.DB, msg)
		coretest.UpdateSignals(t, d.DB, id, db.SessionSignalUpdate{QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}})
	}
	_, err := d.Writer().ExecContext(ctx, `UPDATE tool_calls SET observed_outcome='empty'`)
	require.NoError(t, err)
	hour, monday := 8, 0
	filters := []db.AnalyticsFilter{
		{Timezone: "UTC"},
		{Timezone: "Local"},
		{Timezone: "UTC", Model: "model-a"},
		{Timezone: "America/New_York", Hour: &hour, DayOfWeek: &monday},
		{Timezone: "UTC", From: "2025-03-10", To: "2025-03-10"},
		{Timezone: "UTC", ToolCategory: "Read", ToolMetric: "tool_empty_rate"},
		{Timezone: "UTC", Project: "project"},
	}
	for _, f := range []db.AnalyticsFilter{
		{Timezone: "UTC"}, {Timezone: "UTC", Model: "model-a"}, {Timezone: "UTC", ToolCategory: "Read"}, {Timezone: "UTC", ToolMetric: "tool_empty_rate"}, {Timezone: "UTC", Hour: new(12)},
	} {
		checkToolsRead(t, d, f, "a", "b", "c")
	}
	for _, f := range filters {
		_, err = d.analyticsTools(ctx, f)
		require.NoError(t, err)
	}
	_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET observed_outcome='content' WHERE session_id='a'; DELETE FROM tool_calls WHERE session_id='b'; UPDATE sessions SET deleted_at='2025-03-11' WHERE id='c'`)
	require.NoError(t, err)
	for _, f := range filters {
		got, err := d.analyticsTools(ctx, f)
		require.NoError(t, err)
		rows, err := d.analyticsToolRows(ctx, f)
		require.NoError(t, err)
		require.Equal(t, BuildToolsAnalytics(rows), got, "%+v", f)
	}
	got, err := d.analyticsTools(ctx, db.AnalyticsFilter{Timezone: "UTC", ToolMetric: "tool_empty_rate"})
	require.NoError(t, err)
	require.Zero(t, got.TotalCalls)
}

func TestToolsPartsConcurrentChangeRefreshesOnlyEditedSession(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b"} {
		coretest.InsertSession(t, d.DB, id, "project")
		msg := coretest.AsstMsgAt(id, 0, "call", "2025-03-10T12:00:00Z")
		msg.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: "Read", Category: "Read"}}
		coretest.InsertMessages(t, d.DB, msg)
	}
	f := db.AnalyticsFilter{Timezone: "UTC"}
	_, err := d.analyticsTools(ctx, f)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET tool_name='Write' WHERE session_id='a'`)
	require.NoError(t, err)
	var writeErr error
	reset := setToolsPartsReadObserver(func([]string) {
		_, writeErr = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET tool_name='Write' WHERE session_id='b'`)
	})
	got, err := d.analyticsTools(ctx, f)
	reset()
	require.NoError(t, writeErr)
	require.NoError(t, err)
	require.Equal(t, 2, got.TotalCalls)
	require.Len(t, got.ByTool, 2)
	require.ElementsMatch(t, []string{"Read", "Write"}, []string{got.ByTool[0].ToolName, got.ByTool[1].ToolName})
	checkToolsRead(t, d, f, "b")
}

func checkToolsRead(t *testing.T, d *Analytics, f db.AnalyticsFilter, want ...string) ToolsAnalyticsResponse {
	t.Helper()
	var read []string
	reset := setToolsPartsReadObserver(func(ids []string) { read = append(read, ids...) })
	defer reset()
	got, err := d.analyticsTools(t.Context(), f)
	require.NoError(t, err)
	require.Equal(t, want, read, "%+v", f)
	rows, err := d.analyticsToolRows(t.Context(), f)
	require.NoError(t, err)
	require.Equal(t, BuildToolsAnalytics(rows), got, "%+v", f)
	return got
}

func TestToolsPartsShareDatesAndProjects(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	for _, id := range []string{"a", "b"} {
		coretest.InsertSession(t, d.DB, id, id)
		for i, date := range []string{"2025-02-28", "2025-03-01", "2025-03-30", "2025-03-31"} {
			msg := coretest.AsstMsgAt(id, i, "call", date+"T12:00:00Z")
			if id == "a" {
				msg.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: "Read", Category: "Read"}}
			}
			coretest.InsertMessages(t, d.DB, msg)
		}
	}
	f := db.AnalyticsFilter{Timezone: "UTC", From: "2025-03-01", To: "2025-03-30"}
	require.Equal(t, 2, checkToolsRead(t, d, f, "a", "b").TotalCalls)
	f.From, f.To = "2025-03-02", "2025-03-31"
	require.Equal(t, 2, checkToolsRead(t, d, f).TotalCalls)
	f.From = "2025-03-31"
	require.Equal(t, 1, checkToolsRead(t, d, f).TotalCalls)
	f.Project = "b"
	require.Zero(t, checkToolsRead(t, d, f).TotalCalls)
	f.Project, f.From = "", "2024-04-01"
	require.Equal(t, 4, checkToolsRead(t, d, f, "a", "b").TotalCalls)
}

func TestToolsPartsReadOnlySessionsInWindow(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	for id, ts := range map[string]string{"old": "2023-01-01T12:00:00Z", "current": "2025-03-10T12:00:00Z", "later": "2025-06-01T12:00:00Z"} {
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) { s.StartedAt = &ts })
		msg := coretest.AsstMsgAt(id, 0, "call", ts)
		msg.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: "Read", Category: "Read"}}
		coretest.InsertMessages(t, d.DB, msg)
	}
	f := db.AnalyticsFilter{Timezone: "UTC", From: "2025-03-01", To: "2025-03-31"}
	require.Equal(t, 1, checkToolsRead(t, d, f, "current").TotalCalls)
	require.Equal(t, 1, checkToolsRead(t, d, f).TotalCalls)
	f.To = "2025-06-30"
	require.Equal(t, 2, checkToolsRead(t, d, f, "later").TotalCalls)
	require.Equal(t, 2, checkToolsRead(t, d, f).TotalCalls)
	f.From = "2023-01-01"
	require.Equal(t, 3, checkToolsRead(t, d, f, "current", "later", "old").TotalCalls)
	_, err := d.Writer().ExecContext(t.Context(), `UPDATE sessions SET started_at='2025-08-01T12:00:00Z' WHERE id='later';
		UPDATE messages SET timestamp='2025-08-01T12:00:00Z' WHERE session_id='later'`)
	require.NoError(t, err)
	f.From = ""
	require.Equal(t, 2, checkToolsRead(t, d, f, "current", "old").TotalCalls)
	f.To = "2025-08-31"
	require.Equal(t, 3, checkToolsRead(t, d, f, "later").TotalCalls)
}

func TestToolsPartsOverlappingFillsKeepWiderRange(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	for _, id := range []string{"a", "b", "c"} {
		coretest.InsertSession(t, d.DB, id, id)
		msg := coretest.AsstMsgAt(id, 0, "call", "2025-03-10T12:00:00Z")
		msg.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: "Read", Category: "Read"}}
		coretest.InsertMessages(t, d.DB, msg)
	}
	wide := db.AnalyticsFilter{Timezone: "UTC", From: "2025-01-01", ExcludeProject: "c"}
	narrow := db.AnalyticsFilter{Timezone: "UTC", From: "2025-03-01", ExcludeProject: "a"}
	reset := setToolsPartsReadObserver(func(ids []string) {
		require.Equal(t, []string{"b", "c"}, ids)
		checkToolsRead(t, d, wide, "a", "b")
	})
	defer reset()
	got, err := d.analyticsTools(t.Context(), narrow)
	require.NoError(t, err)
	require.Equal(t, 2, got.TotalCalls)
	checkToolsRead(t, d, wide)
	narrow.ExcludeProject = ""
	checkToolsRead(t, d, narrow)
}

func TestToolsPartsStampUsesCurrentStart(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "a", "project", func(s *db.Session) { s.StartedAt = new("2025-03-01T12:00:00Z") })
	msg := coretest.AsstMsgAt("a", 0, "call", "")
	msg.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, msg)
	toolsPartsAfterSessionsObserver = func() {
		_, err := d.Writer().ExecContext(t.Context(), `UPDATE sessions SET started_at='2025-03-10T12:00:00Z' WHERE id='a'`)
		require.NoError(t, err)
	}
	t.Cleanup(func() { toolsPartsAfterSessionsObserver = nil })
	f := db.AnalyticsFilter{Timezone: "UTC", From: "2025-03-01", Hour: new(12)}
	require.Equal(t, 1, checkToolsRead(t, d, f, "a").TotalCalls)
	toolsPartsAfterSessionsObserver = nil
	checkToolsRead(t, d, f)
}

func TestToolsChunkOrderWithBusyReaders(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ids := make([]string, 2*db.MaxSQLVars+1)
	sessions := map[string]toolSessionInfo{}
	for i := range ids {
		id := strconv.Itoa(i)
		ids[i] = id
		if i%db.MaxSQLVars != 0 {
			continue
		}
		coretest.InsertSession(t, d.DB, id, "project")
		msg := coretest.AsstMsgAt(id, 0, "call", "2025-03-10T12:00:00Z")
		msg.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: "Read", Category: "Read"}}
		coretest.InsertMessages(t, d.DB, msg)
		sessions[id] = toolSessionInfo{}
	}
	f := db.AnalyticsFilter{Timezone: "UTC"}
	release, err := d.AcquireBulkRead(t.Context())
	require.NoError(t, err)
	defer release()
	parallel, err := d.toolRowsFor(t.Context(), f, sessions, ids)
	require.NoError(t, err)
	require.Len(t, parallel, 3)
	for range db.BulkReadSlots - 1 {
		release, ok := d.TryAcquireBulkRead()
		require.True(t, ok)
		defer release()
	}
	serial, err := d.toolRowsFor(t.Context(), f, sessions, ids)
	require.NoError(t, err)
	require.Equal(t, serial, parallel)
}

func TestToolsPartsAppendAndProjectMove(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c"} {
		coretest.InsertSession(t, d.DB, id, "project")
		msg := coretest.AsstMsgAt(id, 0, "call", "2025-03-10T12:00:00Z")
		msg.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: "Read", Category: "Read"}}
		coretest.InsertMessages(t, d.DB, msg)
	}
	f := db.AnalyticsFilter{Timezone: "UTC", Project: "project"}
	first, err := d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 3, first.TotalCalls)
	msg := coretest.AsstMsgAt("a", 1, "call", "2025-03-10T13:00:00Z")
	msg.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Write", Category: "Write"}}
	coretest.InsertMessages(t, d.DB, msg)
	var reads [][]string
	reset := setToolsPartsReadObserver(func(ids []string) { reads = append(reads, append([]string(nil), ids...)) })
	defer reset()
	got, err := d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 4, got.TotalCalls)
	require.Equal(t, [][]string{{"a"}}, reads)
	appendedRows, err := d.analyticsToolRows(ctx, f)
	require.NoError(t, err)
	require.Equal(t, BuildToolsAnalytics(appendedRows), got)
	unfiltered := db.AnalyticsFilter{Timezone: "UTC"}
	beforeRename, err := d.analyticsTools(ctx, unfiltered)
	require.NoError(t, err)
	reads = nil
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET project='elsewhere' WHERE id='b'`)
	require.NoError(t, err)
	afterRename, err := d.analyticsTools(ctx, unfiltered)
	require.NoError(t, err)
	require.Empty(t, reads)
	require.Equal(t, beforeRename, afterRename)
	unfilteredRows, err := d.analyticsToolRows(ctx, unfiltered)
	require.NoError(t, err)
	require.Equal(t, BuildToolsAnalytics(unfilteredRows), afterRename)
	got, err = d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 3, got.TotalCalls)
	rows, err := d.analyticsToolRows(ctx, f)
	require.NoError(t, err)
	require.Equal(t, BuildToolsAnalytics(rows), got)
}

func TestToolsPartsFreshArchive(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := New(usagedb.New(coretest.TestFreshDB(t)))
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "a", "project")
	msg := coretest.AsstMsgAt("a", 0, "call", "2025-03-10T12:00:00Z")
	msg.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, msg)
	f := db.AnalyticsFilter{Timezone: "UTC"}
	got, err := d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 1, got.TotalCalls)
	_, err = d.Writer().ExecContext(ctx, `DELETE FROM tool_calls WHERE session_id='a'`)
	require.NoError(t, err)
	got, err = d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Zero(t, got.TotalCalls)
}

func TestToolsPartsFingerprintSeparatesSessionFields(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "a", "project")
	msg := coretest.AsstMsgAt("a", 0, "call", "2025-03-10T12:00:00Z")
	msg.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, msg)
	_, err := d.Writer().ExecContext(ctx, `UPDATE sessions SET agent='a|b', started_at='c' WHERE id='a'`)
	require.NoError(t, err)
	f := db.AnalyticsFilter{Timezone: "UTC"}
	first, err := d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Len(t, first.ByAgent, 1)
	require.Equal(t, "a|b", first.ByAgent[0].Agent)
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET agent='a', started_at='b|c' WHERE id='a'`)
	require.NoError(t, err)
	got, err := d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Len(t, got.ByAgent, 1)
	require.Equal(t, "a", got.ByAgent[0].Agent)
	rows, err := d.analyticsToolRows(ctx, f)
	require.NoError(t, err)
	require.Equal(t, BuildToolsAnalytics(rows), got)
}

func TestToolsPartsMigrationInvalidatesOldParts(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := New(usagedb.New(coretest.OpenUnmanaged(t, path, "archive")))
	coretest.InsertSession(t, d.DB, "a", "project")
	msg := coretest.AsstMsgAt("a", 0, "call", "2025-03-10T12:00:00Z")
	msg.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, msg)
	_, err := d.Writer().ExecContext(ctx, `UPDATE sessions SET tools_generation=NULL WHERE id='a'`)
	require.NoError(t, err)
	f := db.AnalyticsFilter{Timezone: "UTC"}
	before, err := d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Len(t, before.ByTool, 1)
	require.Equal(t, "Read", before.ByTool[0].ToolName)
	_, err = d.Writer().ExecContext(ctx, `DROP TRIGGER messages_dashboard_generation_insert; DROP TRIGGER messages_dashboard_generation_update; DROP TRIGGER sessions_tools_generation_insert; DROP TRIGGER tool_calls_tools_generation_insert; DROP TRIGGER tool_calls_tools_generation_update; DROP TRIGGER tool_calls_tools_generation_delete; ALTER TABLE sessions DROP COLUMN tools_generation; UPDATE tool_calls SET tool_name='Write' WHERE session_id='a'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	dReopened476, err := db.Open(ctx, path)
	require.NoError(t, err)
	d = New(usagedb.New(dReopened476))
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	_, err = d.Writer().ExecContext(ctx, `CREATE TABLE tools_update_count(n INTEGER NOT NULL); INSERT INTO tools_update_count VALUES(0); CREATE TRIGGER count_tools_update AFTER UPDATE OF tools_generation ON sessions BEGIN UPDATE tools_update_count SET n=n+1; END`)
	require.NoError(t, err)
	got, err := d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Len(t, got.ByTool, 1)
	require.Equal(t, "Write", got.ByTool[0].ToolName)
	var count int
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT n FROM tools_update_count`).Scan(&count))
	require.Zero(t, count)
	_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET tool_name='Grep' WHERE session_id='a'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	dReopened491, err := db.Open(ctx, path)
	require.NoError(t, err)
	d = New(usagedb.New(dReopened491))
	var generation *string
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT tools_generation FROM sessions WHERE id='a'`).Scan(&generation))
	require.Nil(t, generation)
	got, err = d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Len(t, got.ByTool, 1)
	require.Equal(t, "Grep", got.ByTool[0].ToolName)
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT n FROM tools_update_count`).Scan(&count))
	require.Equal(t, 2, count)
}

func TestToolsPartsTimeAndLocalFilters(t *testing.T) {
	for _, tc := range []struct {
		name   string
		filter db.AnalyticsFilter
	}{
		{"termination", db.AnalyticsFilter{Timezone: "UTC", Termination: "active"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CACHE_DIRECTORY", t.TempDir())
			d := testDB(t)
			ctx := t.Context()
			now := time.Now().UTC().Format(time.RFC3339)
			for _, id := range []string{"a", "b", "c"} {
				coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) { s.StartedAt, s.EndedAt = &now, &now })
				msg := coretest.AsstMsgAt(id, 0, "call", now)
				msg.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: "Read", Category: "Read"}}
				coretest.InsertMessages(t, d.DB, msg)
			}
			first, err := d.GetAnalyticsTools(ctx, tc.filter)
			require.NoError(t, err)
			require.Equal(t, 3, first.TotalCalls)
			_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET tool_name='Write' WHERE session_id='a'`)
			require.NoError(t, err)
			var reads [][]string
			reset := setToolsPartsReadObserver(func(ids []string) { reads = append(reads, append([]string(nil), ids...)) })
			defer reset()
			got, err := d.GetAnalyticsTools(ctx, tc.filter)
			require.NoError(t, err)
			require.Equal(t, 3, got.TotalCalls)
			require.Len(t, got.ByTool, 2)
			require.Equal(t, "Write", got.ByTool[1].ToolName)
			require.Equal(t, [][]string{{"a"}}, reads)
			rows, err := d.analyticsToolRows(ctx, tc.filter)
			require.NoError(t, err)
			require.Equal(t, BuildToolsAnalytics(rows), got)
		})
	}
}

func TestToolsPartsFreshMessageMetadata(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := New(usagedb.New(coretest.TestFreshDB(t)))
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "a", "project")
	msg := coretest.AsstMsgAt("a", 0, "call", "2025-03-10T12:00:00Z")
	msg.Model = "model-a"
	msg.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Read", Category: "Read"}}
	coretest.InsertMessages(t, d.DB, msg)
	hour := 12
	f := db.AnalyticsFilter{Timezone: "UTC", Model: "model-a", Hour: &hour}
	got, err := d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 1, got.TotalCalls)
	second := coretest.AsstMsgAt("a", 1, "call", "2025-03-10T12:30:00Z")
	second.Model = "model-a"
	second.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Write", Category: "Write"}}
	coretest.InsertMessages(t, d.DB, second)
	got, err = d.analyticsTools(ctx, f)
	require.NoError(t, err)
	require.Equal(t, 2, got.TotalCalls)
	for _, change := range []struct {
		query string
		total int
	}{
		{`UPDATE messages SET model='model-b' WHERE session_id='a'`, 0},
		{`UPDATE messages SET model='model-a' WHERE session_id='a'`, 2},
		{`UPDATE messages SET timestamp='2025-03-10T13:00:00Z' WHERE session_id='a'`, 0},
	} {
		_, err := d.Writer().ExecContext(ctx, change.query)
		require.NoError(t, err)
		got, err := d.analyticsTools(ctx, f)
		require.NoError(t, err)
		require.Equal(t, change.total, got.TotalCalls)
		rows, err := d.analyticsToolRows(ctx, f)
		require.NoError(t, err)
		require.Equal(t, BuildToolsAnalytics(rows), got)
	}
}

func TestToolsPartsRestoredBackupDiverges(t *testing.T) {
	for _, dirtyBackup := range []bool{false, true} {
		t.Run(fmt.Sprintf("dirty=%t", dirtyBackup), func(t *testing.T) {
			t.Setenv("CACHE_DIRECTORY", t.TempDir())
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "archive.db")
			backup := filepath.Join(dir, "backup.db")
			d := New(usagedb.New(coretest.OpenUnmanaged(t, path, "archive")))
			coretest.InsertSession(t, d.DB, "a", "project")
			msg := coretest.AsstMsgAt("a", 0, "call", "2025-03-10T12:00:00Z")
			msg.ToolCalls = []db.ToolCall{{SessionID: "a", ToolName: "Read", Category: "Read"}}
			coretest.InsertMessages(t, d.DB, msg)
			f := db.AnalyticsFilter{Timezone: "UTC"}
			_, err := d.analyticsTools(ctx, f)
			require.NoError(t, err)
			if dirtyBackup {
				_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET observed_outcome='empty' WHERE id=1`)
				require.NoError(t, err)
			}
			_, err = d.Writer().ExecContext(ctx, `VACUUM INTO ?`, backup)
			require.NoError(t, err)
			insert := func(name string) {
				_, err := d.Writer().ExecContext(ctx, `INSERT INTO tool_calls(message_id,session_id,tool_name,category) SELECT id,session_id,?,? FROM messages WHERE session_id='a'`, name, name)
				require.NoError(t, err)
				var id int
				require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT MAX(id) FROM tool_calls`).Scan(&id))
				require.Equal(t, 2, id)
			}
			insert("Bash")
			first, err := d.analyticsTools(ctx, f)
			require.NoError(t, err)
			require.Equal(t, 2, first.TotalCalls)
			require.NoError(t, d.Close())
			bytes, err := os.ReadFile(backup)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, bytes, 0o600))
			dReopened620, err := db.Open(ctx, path)
			require.NoError(t, err)
			d = New(usagedb.New(dReopened620))
			t.Cleanup(func() { require.NoError(t, d.Close()) })
			insert("Grep")
			got, err := d.analyticsTools(ctx, f)
			require.NoError(t, err)
			require.Equal(t, 2, got.TotalCalls)
			require.Len(t, got.ByTool, 2)
			names := []string{got.ByTool[0].ToolName, got.ByTool[1].ToolName}
			require.ElementsMatch(t, []string{"Read", "Grep"}, names)
			rows, err := d.analyticsToolRows(ctx, f)
			require.NoError(t, err)
			require.Equal(t, BuildToolsAnalytics(rows), got)
		})
	}
}

func TestToolsPatchAttempts(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "a", "project", func(s *db.Session) {
		s.StartedAt = new("2025-03-10T12:00:00Z")
		s.EndedAt = new("2025-03-10T12:01:00Z")
		s.MessageCount = 5
		s.UserMessageCount = 1
	})
	prompt := coretest.UserMsgAt("a", 0, "edit files", "2025-03-10T12:00:00Z")
	prompt.Model = "gpt-4o"
	coretest.InsertMessages(t, d.DB, prompt)
	for i, tool := range []string{"apply_patch", "apply_patch", "apply_patch", "patch"} {
		msg := coretest.AsstMsgAt("a", i+1, "call", "2025-03-10T12:01:00Z")
		msg.Model = "gpt-4o"
		for j := range 6 {
			id := "patch"
			if i == 2 {
				id += fmt.Sprintf("#%d", j)
			} else if tool == "patch" {
				id = fmt.Sprintf("req#%d", 1+j/3)
			}
			msg.ToolCalls = append(msg.ToolCalls, db.ToolCall{SessionID: "a", ToolName: tool, Category: "Edit", ToolUseID: id})
		}
		if i == 2 {
			msg.ToolCalls = append(msg.ToolCalls, db.ToolCall{SessionID: "a", ToolName: "apply_patch", Category: "Edit", ToolUseID: "second"})
		}
		coretest.InsertMessages(t, d.DB, msg)
	}
	got, err := d.GetAnalyticsTools(t.Context(), db.AnalyticsFilter{Timezone: "UTC"})
	require.NoError(t, err)
	assert.Equal(t, 6, got.TotalCalls)
	ctx := t.Context()
	stats, err := d.GetSessionStats(ctx, StatsFilter{Since: "2025-03-10", Until: "2025-03-11", Timezone: "UTC", IncludeOneShot: true, IncludeAutomated: true})
	require.NoError(t, err)
	assert.Equal(t, 6, stats.ToolMix.ByCategory["Edit"])
	for _, f := range []db.AnalyticsFilter{{Timezone: "UTC"}, {Timezone: "UTC", Model: "gpt-4o"}, {Timezone: "UTC", Hour: new(12)}} {
		activity, err := d.GetAnalyticsActivity(ctx, f, "day")
		require.NoError(t, err)
		require.Len(t, activity.Series, 1)
		assert.Equal(t, 6, activity.Series[0].ToolCalls)
		velocity, err := d.analyticsVelocity(ctx, f)
		require.NoError(t, err)
		assert.InDelta(t, 6.0, velocity.Overall.ToolCallsPerActiveMin, 1e-9)
	}
}

func TestToolsPartsPruneDeletedOnOverflow(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	d := testDB(t)
	d.TrendsPartsDisk()
	require.NoError(t, d.TrendsDisk.Open("test-tools", "prune", 4096, 0))
	add := func(id string) {
		coretest.InsertSession(t, d.DB, id, id)
		msg := coretest.AsstMsgAt(id, 0, "call", "2025-03-10T12:00:00Z")
		msg.ToolCalls = []db.ToolCall{{SessionID: id, ToolName: fmt.Sprintf("%02000s", id), Category: "Read"}}
		coretest.InsertMessages(t, d.DB, msg)
	}
	add("old")
	coretest.InsertSession(t, d.DB, "other", "other")
	f := db.AnalyticsFilter{Timezone: "UTC"}
	checkToolsRead(t, d, f, "old", "other")
	checkToolsRead(t, d, f)
	require.NoError(t, d.SoftDeleteSession(t.Context(), "old"))
	add("new")
	checkToolsRead(t, d, db.AnalyticsFilter{Timezone: "UTC", Project: "new"}, "new")
	checkToolsRead(t, d, f)
}
