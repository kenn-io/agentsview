package db

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// BenchmarkFullWindow measures first-time terms and Analytics after a sync.
// Run with -benchtime=1x so each term is searched only once.
func BenchmarkFullWindow(b *testing.B) {
	for _, window := range []struct{ name, from string }{{"365d", "2025-12-11"}, {"90d", "2026-09-12"}} {
		b.Run(window.name, func(b *testing.B) {
			d := fullWindowFixture(b)
			ctx := b.Context()
			direct, err := OpenReadOnly(ctx, d.Path())
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, direct.Close()) })
			f := AnalyticsFilter{From: window.from, To: "2026-12-10", Timezone: "America/New_York", ExcludeOneShot: true, ExcludeAutomated: true}
			page := func(started func()) {
				calls := []func() error{
					func() error { _, e := d.GetAnalyticsVelocity(ctx, f); return e }, func() error { _, e := d.GetAnalyticsTools(ctx, f); return e },
					func() error { _, e := d.GetAnalyticsSignals(ctx, f); return e }, func() error { _, e := d.GetAnalyticsSummary(ctx, f); return e },
					func() error { _, e := d.GetAnalyticsActivity(ctx, f, "day"); return e }, func() error { _, e := d.GetAnalyticsHeatmap(ctx, f, "messages"); return e },
					func() error { _, e := d.GetAnalyticsProjects(ctx, f); return e }, func() error { _, e := d.GetAnalyticsHourOfWeek(ctx, f); return e },
					func() error { _, e := d.GetAnalyticsSessionShape(ctx, f); return e }, func() error { _, e := d.GetAnalyticsSkills(ctx, f, "day"); return e },
					func() error { _, e := d.GetAnalyticsTopSessions(ctx, f, "messages"); return e },
				}
				errs := make([]error, len(calls))
				var wg, launched sync.WaitGroup
				launched.Add(len(calls))
				for i, call := range calls {
					wg.Add(1)
					go func() { defer wg.Done(); launched.Done(); errs[i] = call() }()
				}
				if started != nil {
					launched.Wait()
					started()
				}
				wg.Wait()
				for _, err := range errs {
					require.NoError(b, err)
				}
			}
			page(nil)
			syncSessions := func(iter int) {
				var writes []SessionBatchWrite
				for i := range 300 {
					id := fmt.Sprintf("new-%s-%d-%03d", window.name, iter, i)
					ts := "2026-12-10T12:00:00Z"
					msgs := make([]Message, 40)
					for j := range msgs {
						msgs[j] = Message{SessionID: id, Ordinal: j, Role: "user", Content: "common ubiquitous benchmark message fox boxes making", Timestamp: ts}
					}
					writes = append(writes, SessionBatchWrite{Session: Session{ID: id, Project: "project-new", Machine: "local", Agent: "claude", StartedAt: &ts, MessageCount: 40, UserMessageCount: 40}, Messages: msgs, SkipSignalUpdates: true})
				}
				result, err := d.WriteSessionBatchContext(ctx, writes)
				require.NoError(b, err)
				require.Empty(b, result.Errors)
			}
			iteration := 0
			for _, name := range []string{"rare", "common", "page", "page-concurrent"} {
				b.Run(name, func(b *testing.B) {
					if b.N != 1 {
						b.Fatal("run with -benchtime=1x")
					}
					for i := 0; i < b.N; i++ {
						b.StopTimer()
						iteration++
						syncSessions(iteration)
						term := "scarceword"
						if name == "common" {
							term = "ubiquitous"
						} else if name == "page-concurrent" {
							term = fmt.Sprintf("unseenword%d", iteration)
						}
						terms, err := ParseTrendTerms([]string{term})
						require.NoError(b, err)
						var scanDone chan error
						var resume chan struct{}
						if name == "page-concurrent" {
							scanDone = make(chan error, 1)
							ready := make(chan struct{})
							resume = make(chan struct{})
							go func() {
								release, err := d.acquireBulkRead(ctx)
								if err == nil {
									defer release()
									d.trendsPartsDisk()
									var identity string
									identity, err = d.GetDatabaseID(ctx)
									if err == nil {
										var handled bool
										_, handled, err = TrendsFromParts(ctx, &d.trendsDisk, identity, f, terms, "week", &benchTrendSource{DB: d, ready: ready, resume: resume})
										if !handled && err == nil {
											err = fmt.Errorf("Trends parts unavailable")
										}
									}
								}
								scanDone <- err
							}()
							select {
							case <-ready:
							case err := <-scanDone:
								b.Fatalf("scan ended before reading messages: %v", err)
							}
						}
						b.StartTimer()
						if name == "page" || name == "page-concurrent" {
							page(func() {
								if resume != nil {
									close(resume)
								}
							})
						} else {
							got, err := d.GetTrendsTerms(ctx, f, terms, "week")
							b.StopTimer()
							require.NoError(b, err)
							want, err := direct.trendsTerms(ctx, f, terms, "week")
							require.NoError(b, err)
							require.Equal(b, want, got)
						}
						b.StopTimer()
						if scanDone != nil {
							require.NoError(b, <-scanDone)
						}
					}
				})
			}
		})
	}
}

func fullWindowFixture(b *testing.B) *DB {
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
	return d
}

// benchTrendSource pauses at the first message until Analytics requests start.
type benchTrendSource struct {
	*DB
	once          sync.Once
	ready, resume chan struct{}
}

func (s *benchTrendSource) VisitTrendMessages(ctx context.Context, f AnalyticsFilter, ids []string, visit func(string, string, time.Time)) error {
	return s.DB.VisitTrendMessages(ctx, f, ids, func(id, content string, timestamp time.Time) {
		s.once.Do(func() { close(s.ready); <-s.resume })
		visit(id, content, timestamp)
	})
}
