package db

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
)

// BenchmarkExportReportingDayLongSessions measures a day export where 32
// sessions each emit a message every two minutes from noon on the prior day,
// so every hour has candidates drawn from the same long event lists.
func BenchmarkExportReportingDayLongSessions(b *testing.B) {
	d := testDB(b)
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	start := date.Add(-12 * time.Hour)
	for i := range 32 {
		id := fmt.Sprintf("long-session-%d", i)
		require.NoError(b, d.UpsertSession(b.Context(), Session{
			ID: id, Project: "project-a", Agent: "claude",
			StartedAt:    Ptr(start.Format(time.RFC3339)),
			EndedAt:      Ptr(start.Add(719 * 2 * time.Minute).Format(time.RFC3339)),
			MessageCount: 720, UserMessageCount: 1,
		}))
		messages := make([]Message, 720)
		for j := range messages {
			messages[j] = Message{
				SessionID: id, Ordinal: j, Role: "assistant", Model: "model-a",
				Content:   "benchmark activity",
				Timestamp: start.Add(time.Duration(j) * 2 * time.Minute).Format(time.RFC3339),
			}
		}
		messages[0].Role = "user"
		require.NoError(b, d.InsertMessages(b.Context(), messages))
	}
	options := ReportingExportOptions{Date: date, Now: date.Add(36 * time.Hour)}
	b.ReportAllocs()
	for b.Loop() {
		day, err := d.ExportReportingDay(b.Context(), options)
		require.NoError(b, err)
		require.Len(b, day.Hours, 24)
		require.InDelta(b, 1920, day.Hours[0].Activity.Totals.AgentMinutes, 0.0001)
	}
}

// BenchmarkExportReportingDayLargeArchive exports one day from an archive
// that holds two years of usage (146,000 usage rows). Finding the day's usage sessions should touch
// that day's rows, not every usage row in the archive.
func BenchmarkExportReportingDayLargeArchive(b *testing.B) {
	d := testDB(b)
	for _, stmt := range []string{
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 7299)
		INSERT INTO sessions(id, project, agent, started_at, ended_at,
			message_count, user_message_count)
		SELECT printf('usage-%04d', i), 'project-' || (i % 10), 'claude',
			strftime('%Y-%m-%dT%H:%M:%SZ', '2024-07-29T00:00:00Z', printf('+%d minutes', i * 144)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2024-07-29T00:39:00Z', printf('+%d minutes', i * 144)),
			40, 20
		FROM n`,
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 39)
		INSERT INTO messages(session_id, ordinal, role, content, timestamp, model, token_usage)
		SELECT s.id, n.i,
			CASE WHEN n.i % 2 = 0 THEN 'user' ELSE 'assistant' END,
			'benchmark message',
			strftime('%Y-%m-%dT%H:%M:%SZ', s.started_at, printf('+%d minutes', n.i)),
			CASE WHEN n.i % 2 = 1 THEN 'claude-sonnet-4-5' ELSE '' END,
			CASE WHEN n.i % 2 = 1
				THEN '{"input_tokens":100,"output_tokens":40,"cache_read_input_tokens":2000}'
				ELSE '' END
		FROM sessions s CROSS JOIN n`,
		`ANALYZE`,
	} {
		_, err := d.getWriter().Exec(b.Context(), stmt)
		require.NoError(b, err)
	}
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	options := ReportingExportOptions{Date: date, Now: date.Add(36 * time.Hour)}
	b.ReportAllocs()
	for b.Loop() {
		day, err := d.ExportReportingDay(b.Context(), options)
		require.NoError(b, err)
		require.Len(b, day.Hours, 24)
		require.True(b, day.Hours[12].HasData)
	}
}

// BenchmarkReportingScopedReplyAttribution compares scoped exports over a
// synthetic archive whose selected project holds one tenth of its sessions.
func BenchmarkReportingScopedReplyAttribution(b *testing.B) {
	d := testDB(b)
	require.NoError(b, d.ConfigureArtifactLocalMachine(b.Context(), "0123456789abcdef0123456789abcdef"))
	for _, stmt := range []string{
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i<999)
		INSERT INTO sessions(id,project,machine,agent,started_at,ended_at,message_count,user_message_count)
		SELECT printf('s-%04d',i),printf('project-%d',i%10),'local','codex','2026-07-28T12:00:00Z','2026-07-28T12:39:00Z',40,20 FROM n`,
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i<39)
		INSERT INTO messages(session_id,ordinal,role,content,timestamp,model,token_usage)
		SELECT s.id,n.i,CASE WHEN n.i%2=0 THEN 'user' ELSE 'assistant' END,'benchmark',strftime('%Y-%m-%dT%H:%M:%SZ',s.started_at,printf('+%d minutes',n.i)),CASE WHEN n.i%2=1 THEN 'model-a' ELSE '' END,CASE WHEN n.i%2=1 THEN '{"output_tokens":10}' ELSE '' END FROM sessions s CROSS JOIN n`,
	} {
		_, err := d.getWriter().ExecContext(b.Context(), stmt)
		require.NoError(b, err)
	}
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	opts := ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: 8, ByMachine: true}
	day, err := d.ExportReportingDay(b.Context(), opts)
	require.NoError(b, err)
	for key := range day.Hours[12].Joint.Projects {
		opts.ProjectKeys = []string{key}
		break
	}
	require.Len(b, opts.ProjectKeys, 1)
	tx, err := d.getReader().BeginTx(b.Context(), nil)
	require.NoError(b, err)
	b.Cleanup(func() { _ = tx.Rollback() })
	var all, selected []activity.SessionMeta
	for i := range 1000 {
		meta := activity.SessionMeta{SessionID: fmt.Sprintf("s-%04d", i)}
		all = append(all, meta)
		if i%10 == 0 {
			selected = append(selected, meta)
		}
	}
	var oldTime, newTime, selectedRead, allRead time.Duration
	b.ResetTimer()
	for b.Loop() {
		opts.SchemaVersion = 7
		start := time.Now()
		_, err = d.ExportReportingDay(b.Context(), opts)
		oldTime += time.Since(start)
		require.NoError(b, err)
		opts.SchemaVersion = 8
		start = time.Now()
		_, err = d.ExportReportingDay(b.Context(), opts)
		newTime += time.Since(start)
		require.NoError(b, err)
		start = time.Now()
		_, err = loadReportingReplies(b.Context(), tx, selected)
		selectedRead += time.Since(start)
		require.NoError(b, err)
		start = time.Now()
		_, err = loadReportingReplies(b.Context(), tx, all)
		allRead += time.Since(start)
		require.NoError(b, err)
	}
	b.ReportMetric(float64(oldTime.Nanoseconds())/float64(b.N), "schema7-ns/op")
	b.ReportMetric(float64(newTime.Nanoseconds())/float64(b.N), "schema8-ns/op")
	b.ReportMetric(float64(selectedRead.Nanoseconds())/float64(b.N), "selected-read-ns/op")
	b.ReportMetric(float64(allRead.Nanoseconds())/float64(b.N), "all-read-ns/op")
}
