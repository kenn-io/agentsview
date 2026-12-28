package listingdb

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func BenchmarkSidebarSessionIndexRoots(b *testing.B) {
	for _, roots := range []int{1000, 5000} {
		for _, limit := range []int{20, 0} {
			for _, kind := range []string{"none", "subagent", "continuation"} {
				b.Run(fmt.Sprintf("roots=%d/limit=%d/children=%s", roots, limit, kind), func(b *testing.B) {
					d := testDB(b)
					_, err := d.Writer().ExecContext(b.Context(), `
				WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < ?)
				INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, started_at, ended_at)
				SELECT printf('bench-%06d', n), 'project', 'local', 'claude', 4, 2, '2026-01-01T00:00:00Z', printf('2026-01-%02dT%02d:%02d:%02dZ', 1 + n / 86400, (n / 3600) % 24, (n / 60) % 60, n % 60)
				FROM seq`, roots)
					require.NoError(b, err)
					if kind == "subagent" {
						_, err = d.Writer().ExecContext(b.Context(), `
					WITH RECURSIVE seq(n) AS (SELECT 2 UNION ALL SELECT n + 2 FROM seq WHERE n + 2 <= ?),
					child(k) AS (VALUES (1), (2))
					INSERT INTO sessions (id, parent_session_id, relationship_type, project, machine, agent, message_count, user_message_count, started_at, ended_at)
					SELECT printf('bench-%06d-child-%d', n, k), printf('bench-%06d', n), 'subagent', 'project', 'local', 'claude', 4, 2, '2026-01-01T00:00:00Z', printf('2026-01-%02dT%02d:%02d:%02dZ', 1 + n / 86400, (n / 3600) % 24, (n / 60) % 60, n % 60)
					FROM seq CROSS JOIN child`, roots)
						require.NoError(b, err)
					}
					if kind == "continuation" {
						_, err = d.Writer().ExecContext(b.Context(), `
                            UPDATE sessions SET user_message_count=1 WHERE rowid % 2 = 0;
                            INSERT INTO sessions (id,parent_session_id,relationship_type,project,machine,agent,message_count,user_message_count,started_at,ended_at)
                            SELECT id || '-next',id,'continuation',project,machine,agent,4,2,started_at,ended_at FROM sessions`)
						require.NoError(b, err)
					}
					path := d.Path()
					require.NoError(b, d.Close())
					dReopened41, err := db.OpenIsolated(b.Context(), path)
					require.NoError(b, err)
					d = New(dReopened41)
					b.Cleanup(func() { require.NoError(b, d.Close()) })

					filter := db.SessionFilter{Limit: limit, IncludeChildren: true, ExcludeAutomated: true, ExcludeOneShot: true}
					wantSessions := limit
					if limit == 0 {
						wantSessions = roots
					}
					if kind == "subagent" {
						wantSessions *= 2
					}
					if kind == "continuation" {
						wantSessions += wantSessions / 2
					}
					first, err := d.GetSidebarSessionIndex(b.Context(), filter)
					require.NoError(b, err)
					for _, page := range []struct{ name, cursor string }{{"first", ""}, {"second", first.NextCursor}} {
						if page.name == "second" && page.cursor == "" {
							continue
						}
						b.Run(page.name, func(b *testing.B) {
							filter.Cursor = page.cursor
							b.ReportAllocs()
							b.ResetTimer()
							b.ReportMetric(float64(first.Total), "roots")
							b.ReportMetric(float64(wantSessions), "rows")
							for range b.N {
								index, err := d.GetSidebarSessionIndex(b.Context(), filter)
								require.NoError(b, err)
								require.Len(b, index.Sessions, wantSessions)
							}
						})
					}
				})
			}
		}
	}
}

func BenchmarkSidebarRecentRootsDeepChain(b *testing.B) {
	for _, depth := range []int{1000, 4000} {
		b.Run(fmt.Sprintf("depth=%d", depth), func(b *testing.B) {
			d := testDB(b)
			_, err := d.Writer().ExecContext(b.Context(), `
				WITH RECURSIVE seq(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM seq WHERE n + 1 < ?)
				INSERT INTO sessions (id, parent_session_id, relationship_type, project, machine, agent, message_count, user_message_count, started_at, ended_at)
				SELECT printf('chain-%04d', n), CASE WHEN n = 0 THEN NULL ELSE printf('chain-%04d', n - 1) END,
					CASE WHEN n = 0 THEN '' ELSE 'continuation' END, 'project', 'local', 'claude', 4, 2,
					'2024-01-01T00:00:00Z', printf('2024-01-01T%02d:%02d:%02dZ', n / 3600, n / 60 % 60, n % 60)
				FROM seq`, depth)
			require.NoError(b, err)
			f := db.SessionFilter{Limit: 1, IncludeOrphans: true}
			predicates := buildSidebarPredicates(f)
			b.ResetTimer()
			for range b.N {
				roots, err := d.sidebarFirstRootPage(b.Context(), f, db.SessionCursor{}, predicates, depth+1)
				require.NoError(b, err)
				require.Len(b, roots, 1)
			}
		})
	}
}
