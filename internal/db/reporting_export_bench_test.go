package db

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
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

// BenchmarkReportingDigestWithTouches compares 31-day exports over 600
// sessions with 60,000 calls touching six repositories.
func BenchmarkReportingDigestWithTouches(b *testing.B) {
	d := testDB(b)
	ctx := b.Context()
	require.NoError(b, d.ConfigureArtifactLocalMachine(ctx, "0123456789abcdef0123456789abcdef"))
	require.NoError(b, d.UpsertModelPricing([]ModelPricing{{ModelPattern: "model-a", OutputPerMTok: money.MustParseDollars("1")}}))
	scope, err := d.RepositoryTouchScope(ctx)
	require.NoError(b, err)
	var refs []export.ProjectReference
	for i := range 6 {
		name := fmt.Sprintf("repo%d", i)
		ref, ok := export.RepositoryTouchReference(export.ProjectIdentityObservation{Project: name, Machine: "local", RootPath: "/workspace/" + name, GitRemote: "https://example.com/" + name + ".git"}, scope)
		require.True(b, ok)
		refs = append(refs, ref)
	}
	base := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	for day := range 30 {
		for session := range 20 {
			id := fmt.Sprintf("s-%d-%d", day, session)
			start := base.Add(time.Duration(day)*24*time.Hour + time.Duration(8+session%8)*time.Hour)
			require.NoError(b, d.UpsertSession(ctx, Session{ID: id, Agent: "codex", Machine: "local", Project: "notes", StartedAt: new(start.Format(time.RFC3339)), EndedAt: new(start.Add(59 * time.Minute).Format(time.RFC3339)), MessageCount: 40, UserMessageCount: 20}))
			var messages []Message
			for reply := range 20 {
				at := start.Add(time.Duration(reply*3) * time.Minute)
				messages = append(messages, Message{SessionID: id, Ordinal: reply * 2, Role: "user", Timestamp: at.Format(time.RFC3339)})
				var calls []ToolCall
				for call := range 5 {
					calls = append(calls, ToolCall{ToolUseID: fmt.Sprintf("c%d-%d", reply, call), ToolName: "Read", InputJSON: fmt.Sprintf(`{"path":"f%d"}`, call), RepositoryTouches: []export.ProjectReference{refs[(reply+call+session)%len(refs)]}})
				}
				messages = append(messages, Message{SessionID: id, Ordinal: reply*2 + 1, Role: "assistant", Timestamp: at.Add(time.Minute).Format(time.RFC3339), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: calls})
			}
			require.NoError(b, d.ReplaceSessionMessages(ctx, id, messages))
		}
	}
	opts := ReportingDigestExportOptions{From: base, To: base.Add(30 * 24 * time.Hour), Now: base.Add(40 * 24 * time.Hour), ByMachine: true}
	var schema7, schema8 time.Duration
	for b.Loop() {
		opts.SchemaVersion = 7
		start := time.Now()
		days, err := d.ExportReportingDigest(ctx, opts)
		schema7 += time.Since(start)
		require.NoError(b, err)
		require.Len(b, days, 31)
		opts.SchemaVersion = export.ReportingTouchSchemaVersion
		start = time.Now()
		days, err = d.ExportReportingDigest(ctx, opts)
		schema8 += time.Since(start)
		require.NoError(b, err)
		require.Len(b, days, 31)
	}
	b.ReportMetric(float64(schema7.Nanoseconds())/float64(b.N), "schema7-ns/op")
	b.ReportMetric(float64(schema8.Nanoseconds())/float64(b.N), "schema8-ns/op")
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
