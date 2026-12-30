package exportdb

import (
	"testing"

	"go.kenn.io/agentsview/internal/db/searchdb"
	"go.kenn.io/agentsview/internal/db/usagedb"

	"go.kenn.io/agentsview/internal/db/analyticsdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestOpenEmptyReadOnlyEnforcesReadOnlyAndSupportsComplexReads(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dCore, err := db.OpenEmptyReadOnly(ctx)
	d := New(analyticsdb.New(usagedb.New(dCore)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	assert.True(t, d.ReadOnly())

	// Writer APIs must reject mutations with ErrReadOnly.
	err = d.UpsertSession(ctx, db.Session{
		ID:      "claude:empty-ro",
		Agent:   "claude",
		Project: "demo",
	})
	require.ErrorIs(t, err, db.ErrReadOnly)

	// Reader connection itself must reject direct writes to main (mode=ro),
	// while still allowing temporary tables for complex reads.
	_, err = d.RawReader().ExecContext(ctx,
		`INSERT INTO stats(key, value) VALUES ('probe', '1')`)
	require.Error(t, err)

	// Multi-word content search uses temporary state / FTS and must return empty.
	searchPage, err := searchdb.New(d.DB).SearchContent(ctx, db.ContentSearchFilter{Pattern: "alpha beta", Mode: "fts", Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, searchPage.Matches)

	// Complete session summary export uses temporary tables and must return an empty page.
	exportPages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, exportPages, 1)
	assert.Empty(t, exportPages[0].Rows)

	// Daily usage runs through the temporary usage cache and returns empty.
	usage, err := d.GetDailyUsage(ctx, usagedb.UsageFilter{
		From:     "2026-01-01",
		To:       "2026-01-02",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Empty(t, usage.Daily)
}
