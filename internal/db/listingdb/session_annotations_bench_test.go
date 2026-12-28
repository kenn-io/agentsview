package listingdb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func BenchmarkSessionAnnotationFilters(b *testing.B) {
	d := testDB(b)
	ctx := b.Context()
	_, err := d.Writer().ExecContext(ctx, `
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 100000)
		INSERT INTO sessions (id, project, machine, agent, message_count, user_message_count, started_at, ended_at, pr_links)
		SELECT printf('bench-%06d', n), printf('project-%d', n % 10), 'local', 'claude', 4, 2, '2026-01-01T00:00:00Z', '2026-01-01T00:02:00Z',
			CASE WHEN n % 10 = 0 THEN json_array(json_object(
				'url', 'https://github.com/acme/widgets/pull/' || (n % 100 + 1),
				'host', 'github.com', 'repository', 'acme/widgets', 'number', n % 100 + 1)) ELSE '' END
		FROM seq`)
	require.NoError(b, err)
	_, err = d.Writer().ExecContext(ctx, `INSERT INTO session_labels (session_id, label)
		SELECT id, 'nightly' FROM sessions WHERE CAST(substr(id, 7) AS INTEGER) % 1000 = 0`)
	require.NoError(b, err)
	where, args := db.BuildSessionFilterSQL(db.SessionFilter{Labels: []string{"nightly"}}, db.SQLiteQueryDialect())
	rows, err := d.Reader().QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT id FROM sessions WHERE "+where, args...)
	require.NoError(b, err)
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(b, rows.Scan(&id, &parent, &unused, &detail))
		b.Log(detail)
	}
	require.NoError(b, rows.Err())
	for _, tt := range []struct {
		name   string
		filter db.SessionFilter
	}{
		{"unfiltered", db.SessionFilter{}},
		{"label", db.SessionFilter{Labels: []string{"nightly"}}},
		{"pr", db.SessionFilter{PR: db.PRFilter{Repository: "acme/widgets", Number: 1}}},
		{"pr-repository", db.SessionFilter{PR: db.PRFilter{Repository: "acme/widgets"}}},
		{"pr-number", db.SessionFilter{PR: db.PRFilter{Number: 1}}},
		{"pr-host", db.SessionFilter{PR: db.PRFilter{Host: "github.com", Repository: "acme/widgets", Number: 1}}},
		{"pr-missing", db.SessionFilter{PR: db.PRFilter{Repository: "acme/widgets", Number: 999}}},
		{"pr-project", db.SessionFilter{Project: "project-0", PR: db.PRFilter{Repository: "acme/widgets", Number: 1}}},
	} {
		b.Run(tt.name, func(b *testing.B) {
			tt.filter.Limit = 40
			b.ReportAllocs()
			for range b.N {
				_, err := d.ListSessions(b.Context(), tt.filter)
				require.NoError(b, err)
			}
		})
	}
	b.Run("pr-tree", func(b *testing.B) {
		filter := db.SessionFilter{PR: db.PRFilter{Repository: "acme/widgets", Number: 1}, Limit: 40}
		for range b.N {
			_, err := d.GetSidebarSessionIndex(b.Context(), filter)
			require.NoError(b, err)
		}
	})
}
