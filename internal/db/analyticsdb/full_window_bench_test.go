package analyticsdb

import (
	"fmt"
	"sync"
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

// BenchmarkFullWindow measures trends and Analytics after a sync.
// Use -benchtime=1x to measure the first search for each term.
// The fixture uses 40 messages per session and tool calls to exercise the full analytics page.
func BenchmarkFullWindow(b *testing.B) {
	for _, window := range []struct{ name, from string }{{"365d", "2025-12-11"}, {"90d", "2026-09-12"}} {
		b.Run(window.name, func(b *testing.B) {
			d := fullWindowFixture(b)
			ctx := b.Context()
			directCore, err := db.OpenReadOnly(ctx, d.Path())
			require.NoError(b, err)
			direct := New(usagedb.New(directCore))
			b.Cleanup(func() { require.NoError(b, direct.Close()) })
			f := db.AnalyticsFilter{From: window.from, To: "2026-12-10", Timezone: "America/New_York", ExcludeOneShot: true, ExcludeAutomated: true}
			page := func() {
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
					wg.Go(func() { errs[i] = call() })
				}
				wg.Wait()
				for _, err := range errs {
					require.NoError(b, err)
				}
			}
			page()
			syncSessions := func(iter int) {
				var writes []db.SessionBatchWrite
				for i := range 300 {
					id := fmt.Sprintf("new-%s-%d-%03d", window.name, iter, i)
					ts := "2026-12-10T12:00:00Z"
					msgs := make([]db.Message, 40)
					for j := range msgs {
						msgs[j] = db.Message{SessionID: id, Ordinal: j, Role: "user", Content: "common ubiquitous benchmark message fox boxes making", Timestamp: ts}
					}
					writes = append(writes, db.SessionBatchWrite{Session: db.Session{ID: id, Project: "project-new", Machine: "local", Agent: "claude", StartedAt: &ts, MessageCount: 40, UserMessageCount: 40}, Messages: msgs, SkipSignalUpdates: true})
				}
				result, err := d.WriteSessionBatchContext(ctx, writes)
				require.NoError(b, err)
				require.Empty(b, result.Errors)
			}
			iteration := 0
			for _, name := range []string{"rare", "common", "page"} {
				b.Run(name, func(b *testing.B) {
					for range b.N {
						b.StopTimer()
						iteration++
						syncSessions(iteration)
						if name == "page" {
							b.StartTimer()
							page()
							b.StopTimer()
							continue
						}
						term := "scarceword"
						if name == "common" {
							term = "ubiquitous"
						}
						terms, err := ParseTrendTerms([]string{term})
						require.NoError(b, err)
						b.StartTimer()
						got, err := d.GetTrendsTerms(ctx, f, terms, "week")
						b.StopTimer()
						require.NoError(b, err)
						want, err := direct.trendsTerms(ctx, f, terms, "week")
						require.NoError(b, err)
						require.Equal(b, want, got)
					}
				})
			}
		})
	}
}

func fullWindowFixture(b *testing.B) *Analytics {
	b.Helper()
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
		_, err := d.Writer().ExecContext(ctx, q)
		require.NoError(b, err)
	}
	return d
}
