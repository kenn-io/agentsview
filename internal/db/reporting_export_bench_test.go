package db

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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

// BenchmarkExportReportingDayReportedSession loads a long selected session and
// nearby usage from two unrelated sessions.
func BenchmarkExportReportingDayReportedSession(b *testing.B) {
	d := testDB(b)
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	cost := money.MustParseDollars("40")
	for _, id := range []string{"selected", "other-a", "other-b"} {
		require.NoError(b, d.UpsertSession(b.Context(), Session{ID: id, Project: "project-a", Agent: "copilot", StartedAt: Ptr(start.Format(time.RFC3339))}))
		events := make([]UsageEvent, 5000)
		for i := range events {
			day := i % 40
			if id != "selected" {
				day++
			}
			events[i] = UsageEvent{Source: "usage-record", Model: "model-a", InputTokens: 1, OccurredAt: start.AddDate(0, 0, day).Add(time.Hour).Format(time.RFC3339), DedupKey: fmt.Sprint(i)}
		}
		events = append(events, UsageEvent{Source: "shutdown", Model: "copilot", Cost: &cost, CostStatus: "exact", CostSource: CopilotReportedCostSource, OccurredAt: start.AddDate(0, 0, 41).Format(time.RFC3339), DedupKey: "total"})
		require.NoError(b, d.ReplaceSessionUsageEvents(b.Context(), id, events))
	}
	options := ReportingExportOptions{Date: start, Now: start.AddDate(0, 0, 42)}
	var stats reportingSourceLoadStats
	options.afterSourceLoad = func(got reportingSourceLoadStats) { stats = got }
	_, err := d.ExportReportingDay(b.Context(), options)
	require.NoError(b, err)
	require.Equal(b, 5251, stats.PaddedUsageRows)
	options.afterSourceLoad = nil
	b.ReportAllocs()
	for b.Loop() {
		_, err := d.ExportReportingDay(b.Context(), options)
		require.NoError(b, err)
	}
}

func BenchmarkReportingDigestReportedSessions(b *testing.B) {
	d := testDB(b)
	start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	cost := money.MustParseDollars("40")
	for i := range 5 {
		id := fmt.Sprintf("session-%d", i)
		require.NoError(b, d.UpsertSession(b.Context(), Session{ID: id, Project: "project-a", Agent: "copilot", StartedAt: Ptr(start.Format(time.RFC3339))}))
		events := make([]UsageEvent, 500)
		for j := range events {
			events[j] = UsageEvent{Source: "usage-record", Model: "model-a", InputTokens: 10, OccurredAt: start.AddDate(0, 0, j%14).Add(time.Hour).Format(time.RFC3339), DedupKey: fmt.Sprint(j)}
		}
		events = append(events, UsageEvent{Source: "shutdown", Model: "copilot", Cost: &cost, CostStatus: "exact", CostSource: CopilotReportedCostSource, OccurredAt: start.AddDate(0, 0, 13).Add(2 * time.Hour).Format(time.RFC3339), DedupKey: "total"})
		require.NoError(b, d.ReplaceSessionUsageEvents(b.Context(), id, events))
	}
	for _, count := range []int{1, 14} {
		b.Run(fmt.Sprintf("days-%d", count), func(b *testing.B) {
			opts := ReportingDigestExportOptions{From: start, To: start.AddDate(0, 0, count-1), Now: start.AddDate(0, 0, 15)}
			b.ReportAllocs()
			for b.Loop() {
				days, err := d.ExportReportingDigest(b.Context(), opts)
				require.NoError(b, err)
				require.Len(b, days, count)
			}
		})
	}
}
