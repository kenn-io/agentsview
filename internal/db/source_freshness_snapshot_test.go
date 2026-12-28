package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func seedSourceFreshnessUnrelatedRows(tb testing.TB, unrelatedCount int) (*DB, string) {
	tb.Helper()
	d := testDB(tb)
	ctx := tb.Context()
	path := tb.TempDir() + "/local.jsonl"
	insertSessionWithSourcePath(tb, d, "local", "claude", path)
	require.NoError(tb, d.UpsertProviderStatHash(ctx, parser.AgentClaude, path, 42))
	// Retain both local and remote rows for the same provider. Neither set's
	// paths can match the one discovered source.
	_, err := d.Writer().Exec(ctx, `
		WITH RECURSIVE retained(n) AS (
			VALUES(1) UNION ALL SELECT n+1 FROM retained WHERE n < ?
		)
		INSERT INTO sessions (id, project, machine, agent, file_path)
		SELECT 'retained-' || n, 'p', CASE WHEN n % 2 = 0 THEN 'local' ELSE 'remote' END,
		       'claude', '/retained/' || n || '.jsonl' FROM retained`, unrelatedCount)
	require.NoError(tb, err)
	_, err = d.Writer().Exec(ctx, `
		INSERT INTO provider_freshness (agent, file_path, stat_hash)
		SELECT agent, file_path, 99 FROM sessions WHERE id LIKE 'retained-%'`)
	require.NoError(tb, err)
	return d, path
}

func TestSourceFreshnessSnapshotUnrelatedRows(t *testing.T) {
	t.Parallel()
	d, path := seedSourceFreshnessUnrelatedRows(t, 100)
	snap, err := d.LoadSourceFreshnessSnapshot(t.Context(), []parser.AgentType{parser.AgentClaude}, []string{path})
	require.NoError(t, err)
	assert.Len(t, snap.statHash, 1)
	assert.Len(t, snap.rows, 1)
	hash, found := snap.StatHash("claude", path)
	assert.True(t, found)
	assert.EqualValues(t, 42, hash)
}

func BenchmarkLoadSourceFreshnessSnapshotUnrelatedRows(b *testing.B) {
	d, path := seedSourceFreshnessUnrelatedRows(b, 40_000)
	agents := []parser.AgentType{parser.AgentClaude}
	paths := []string{path}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		snap, err := d.LoadSourceFreshnessSnapshot(b.Context(), agents, paths)
		require.NoError(b, err)
		require.Len(b, snap.statHash, 1)
		require.Len(b, snap.rows, 1)
	}
}
