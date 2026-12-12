package db

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/pprof"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// BenchmarkFullWindow measures page loads over a year of synthetic history.
// Run with -benchtime=1x; setup and oracle comparisons are outside timings.
func BenchmarkFullWindow(b *testing.B) {
	for _, window := range []struct{ name, from string }{{"365d", "2025-12-11"}, {"90d", "2026-09-12"}} {
		b.Run(window.name, func(b *testing.B) { benchmarkFullWindow(b, window.name, window.from) })
	}
}

func benchmarkFullWindow(b *testing.B, window, from string) {
	b.Setenv("CACHE_DIRECTORY", b.TempDir())
	d := testDB(b)
	ctx := b.Context()
	for _, q := range []string{
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i<29999)
 INSERT INTO sessions(id, project, machine, agent, started_at, ended_at, created_at, message_count, user_message_count, first_message)
 SELECT printf('bench-%05d',i), 'project-'||(i%15), 'local', 'claude',
 strftime('%Y-%m-%dT12:00:00Z','2026-12-10',printf('-%d days',i%365)),
 strftime('%Y-%m-%dT12:40:00Z','2026-12-10',printf('-%d days',i%365)),
 strftime('%Y-%m-%dT12:00:00Z','2026-12-10',printf('-%d days',i%365)),40,20,'synthetic task' FROM n`,
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i+1 FROM n WHERE i<39)
 INSERT INTO messages(session_id,ordinal,role,content,timestamp,model,has_tool_use,content_length)
 SELECT s.id,n.i,CASE WHEN n.i%2=0 THEN 'user' ELSE 'assistant' END,
 'common ubiquitous benchmark message fox ' || CASE WHEN s.id='bench-00001' AND n.i=0 THEN 'rareword scarceword ' ELSE '' END || ' boxes making',
 strftime('%Y-%m-%dT%H:%M:%SZ',s.started_at,printf('+%d seconds',n.i*20)),
 CASE WHEN n.i%2=1 THEN 'claude-sonnet-4-5' ELSE '' END,CASE WHEN n.i%4=1 THEN 1 ELSE 0 END,70 FROM sessions s CROSS JOIN n`,
		`INSERT INTO tool_calls(message_id,session_id,tool_name,category) SELECT id,session_id,'Read','Read' FROM messages WHERE has_tool_use=1`,
		`ANALYZE`,
	} {
		_, err := d.getWriter().ExecContext(ctx, q)
		require.NoError(b, err)
	}
	direct, err := OpenReadOnly(ctx, d.Path())
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, direct.Close()) })
	page := func(f AnalyticsFilter) {
		calls := []func() error{
			func() error { _, e := d.GetAnalyticsVelocity(ctx, f); return e }, func() error { _, e := d.GetAnalyticsTools(ctx, f); return e },
			func() error { _, e := d.GetAnalyticsSignals(ctx, f); return e }, func() error { _, e := d.GetAnalyticsSummary(ctx, f); return e },
			func() error { _, e := d.GetAnalyticsActivity(ctx, f, "day"); return e }, func() error { _, e := d.GetAnalyticsHeatmap(ctx, f, "messages"); return e },
			func() error { _, e := d.GetAnalyticsProjects(ctx, f); return e }, func() error { _, e := d.GetAnalyticsHourOfWeek(ctx, f); return e },
			func() error { _, e := d.GetAnalyticsSessionShape(ctx, f); return e }, func() error { _, e := d.GetAnalyticsSkills(ctx, f, "day"); return e },
			func() error { _, e := d.GetAnalyticsTopSessions(ctx, f, "messages"); return e },
		}
		errs := make([]error, len(calls))
		var wg sync.WaitGroup
		for i, call := range calls {
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = call() }()
		}
		wg.Wait()
		for _, e := range errs {
			require.NoError(b, e)
		}
	}
	measure := func(label string, f AnalyticsFilter, term string) {
		var sessions, messages int
		err := d.getWriter().QueryRowContext(ctx, `SELECT count(*),coalesce(sum(message_count),0) FROM sessions WHERE date(started_at) BETWEEN ? AND ?`, f.From, f.To).Scan(&sessions, &messages)
		require.NoError(b, err)
		profile := func(suffix string) func() {
			dir := os.Getenv("FULL_WINDOW_PROFILE_DIR")
			if dir == "" {
				return func() {}
			}
			file, err := os.Create(filepath.Join(dir, window+"-"+suffix+".cpu"))
			require.NoError(b, err)
			require.NoError(b, pprof.StartCPUProfile(file))
			return func() { pprof.StopCPUProfile(); require.NoError(b, file.Close()) }
		}
		stop := func() {}
		if label == window+" after-sync" {
			stop = profile("page-after-sync")
		}
		start := time.Now()
		page(f)
		pageElapsed := time.Since(start)
		stop()
		fmt.Printf("%s page sessions=%d messages=%d elapsed=%s\n", label, sessions, messages, pageElapsed)
		terms, e := ParseTrendTerms([]string{term})
		require.NoError(b, e)
		stop = func() {}
		if label == window+" after-sync-new-rare" || label == window+" after-sync-new-common" {
			stop = profile(label[len(window)+1:])
		}
		start = time.Now()
		got, e := d.GetTrendsTerms(ctx, f, terms, "week")
		elapsed := time.Since(start)
		stop()
		require.NoError(b, e)
		want, e := direct.trendsTerms(ctx, f, terms, "week")
		require.NoError(b, e)
		require.Equal(b, want, got)
		fmt.Printf("%s trend=%s sessions=%d messages=%d elapsed=%s\n", label, term, sessions, messages, elapsed)
	}
	b.ResetTimer()
	for b.Loop() {
		f := AnalyticsFilter{From: from, To: "2026-12-10", Timezone: "America/New_York", ExcludeOneShot: true, ExcludeAutomated: true}
		measure(window+" cold", f, "rareword")
		measure(window+" repeat", f, "rareword")
		measure(window+" new-term", f, "common")
		measure(window+" variants", f, "box | make")
		var writes []SessionBatchWrite
		for i := range 300 {
			id := fmt.Sprintf("new-%s-%03d", window, i)
			ts := "2026-12-10T12:00:00Z"
			msgs := make([]Message, 40)
			for j := range msgs {
				msgs[j] = Message{SessionID: id, Ordinal: j, Role: "user", Content: "common ubiquitous benchmark message fox boxes making", Timestamp: ts}
			}
			writes = append(writes, SessionBatchWrite{Session: Session{ID: id, Project: "project-new", Machine: "local", Agent: "claude", StartedAt: &ts, MessageCount: 40, UserMessageCount: 40}, Messages: msgs, SkipSignalUpdates: true})
		}
		result, e := d.WriteSessionBatchContext(ctx, writes)
		require.NoError(b, e)
		require.Empty(b, result.Errors)
		measure(window+" after-sync", f, "rareword")
		measure(window+" after-sync-common", f, "common")
		measure(window+" after-sync-new-rare", f, "scarceword")
		measure(window+" after-sync-new-common", f, "ubiquitous")
	}
}
