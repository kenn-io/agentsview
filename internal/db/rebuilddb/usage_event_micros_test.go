package rebuilddb

import (
	"database/sql"
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// Copying an orphaned session derives occurred_at_us from the old archive's
// text, so the copy is reachable by the same range seeks as a fresh write.
func TestCopyOrphanedUsageEventsDerivesMicros(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "old.db")
	old := coretest.OpenUnmanaged(t, oldPath, "old")
	require.NoError(t, old.UpsertSession(ctx, db.Session{ID: "gone", Project: "sample", Machine: "local", Agent: "hermes"}))
	require.NoError(t, usagedb.New(old).ReplaceSessionUsageEvents(ctx, "gone", []db.UsageEvent{
		{
			Source: "session", Model: "gpt-5.4", InputTokens: 1,
			OccurredAt: "2026-08-10T23:30:00-05:00", DedupKey: "offset",
		},
		{Source: "session", Model: "gpt-5.4", InputTokens: 2, DedupKey: "blank"},
	}))
	_, err := old.Writer().Exec(ctx, "UPDATE usage_events SET occurred_at_us = NULL")
	require.NoError(t, err)
	require.NoError(t, old.Close())

	fresh := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "fresh.db"), "fresh"))
	t.Cleanup(func() { require.NoError(t, fresh.Close()) })
	copied, err := fresh.CopyOrphanedDataFrom(ctx, oldPath)
	require.NoError(t, err)
	require.Equal(t, 1, copied)

	rows, err := fresh.Reader().QueryContext(ctx,
		"SELECT dedup_key, occurred_at_us FROM usage_events WHERE session_id = 'gone'")
	require.NoError(t, err)
	defer rows.Close()
	got := map[string]sql.NullInt64{}
	for rows.Next() {
		var key string
		var micros sql.NullInt64
		require.NoError(t, rows.Scan(&key, &micros))
		got[key] = micros
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[string]sql.NullInt64{
		"offset": {Int64: 1786422600000000, Valid: true},
		"blank":  {},
	}, got)
}
