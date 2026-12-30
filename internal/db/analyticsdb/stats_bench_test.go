package analyticsdb

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The sidebar polls these totals even when no transcript is open.
func BenchmarkGetStats(b *testing.B) {
	d := testDB(b)
	_, err := d.Writer().Exec(b.Context(), `WITH RECURSIVE n(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 10000
		) INSERT INTO sessions (id, project, machine, agent, message_count,
		user_message_count, started_at, relationship_type, parent_session_id)
		SELECT 'session-' || i, 'project-' || (i % 100), 'machine-' || (i % 3),
		'claude', 10, 5, '2026-01-01T00:00:00Z',
		CASE WHEN i % 10 = 0 THEN 'subagent' WHEN i % 10 = 1 THEN 'fork' ELSE '' END,
		CASE WHEN i % 20 = 0 THEN 'missing-' || i WHEN i % 10 IN (0, 1) THEN 'session-2' ELSE NULL END FROM n`)
	require.NoError(b, err)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		stats, err := d.GetStats(ctx, false, false)
		require.NoError(b, err)
		require.Equal(b, 8500, stats.SessionCount)
		require.Equal(b, 85000, stats.MessageCount)
	}
}
