package db

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// BenchmarkDeleteSkippedFileAndPrefix clears a source with no cached entry,
// the usual case when sync clears a file that parsed.
func BenchmarkDeleteSkippedFileAndPrefix(b *testing.B) {
	d := testDB(b)
	entries := make(map[string]int64, 50_000)
	for i := range 50_000 {
		entries[fmt.Sprintf("/archive/project-%03d/session-%06d.jsonl?agent=claude", i%200, i)] = int64(i)
	}
	require.NoError(b, d.ReplaceSkippedFiles(b.Context(), entries))
	const key = "/archive/project-100/parsed.jsonl?agent=claude"
	b.ReportAllocs()
	for b.Loop() {
		require.NoError(b, d.DeleteSkippedFileAndPrefix(b.Context(), key, key+"?source_hash="))
	}
}

// BenchmarkPendingSignalSessions checks an archive where few sessions wait for
// deferred signals.
func BenchmarkPendingSignalSessions(b *testing.B) {
	d := testDB(b)
	_, err := d.getWriter().Exec(b.Context(), `
		WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 49999)
		INSERT INTO sessions(id, project, machine, agent, first_message, file_path, signals_pending_since)
		SELECT printf('session-%06d', i), printf('project-%03d', i % 200), 'local', 'claude',
			printf('%0300d', i), printf('/archive/project-%03d/session-%06d.jsonl', i % 200, i),
			CASE WHEN i % 5000 = 0 THEN '2024-06-01T10:00:00Z' END
		FROM n`)
	require.NoError(b, err)
	b.ReportAllocs()
	for b.Loop() {
		ids, err := d.PendingSignalSessions(b.Context(), "2024-06-01T12:00:00Z")
		require.NoError(b, err)
		require.Len(b, ids, 10)
	}
}
