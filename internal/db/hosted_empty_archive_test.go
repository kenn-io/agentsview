//go:build fts5

package db

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenEmptyReadOnlyEnforcesReadOnlyAndSupportsComplexReads(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	d, err := OpenEmptyReadOnly(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	assert.True(t, d.ReadOnly())

	// Writer APIs must reject mutations with ErrReadOnly.
	err = d.UpsertSession(ctx, Session{
		ID:      "claude:empty-ro",
		Agent:   "claude",
		Project: "demo",
	})
	require.ErrorIs(t, err, ErrReadOnly)

	// Reader connection itself must reject direct writes to main (mode=ro),
	// while still allowing temporary tables for complex reads.
	_, err = d.rawReader().ExecContext(ctx,
		`INSERT INTO stats(key, value) VALUES ('probe', '1')`)
	require.Error(t, err)

	// Multi-word content search uses temporary state / FTS and must return empty.
	searchPage, err := d.SearchContent(ctx, ContentSearchFilter{Pattern: "alpha beta", Mode: "fts", Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, searchPage.Matches)

	// Complete session summary export uses temporary tables and must return an empty page.
	exportPages, err := d.ExportAllSessionSummaries(ctx, SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, exportPages, 1)
	assert.Empty(t, exportPages[0].Rows)

	// Daily usage runs through the temporary usage cache and returns empty.
	usage, err := d.GetDailyUsage(ctx, UsageFilter{
		From:     "2026-01-01",
		To:       "2026-01-02",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Empty(t, usage.Daily)
}

func TestUseTemporaryUsageCacheLeavesArchiveDirectoryUntouched(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "sessions.db")

	w, err := Open(ctx, archivePath)
	require.NoError(t, err)
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	require.NoError(t, w.UpsertSession(ctx, Session{
		ID:                   "claude:usage-temp",
		Agent:                "claude",
		Project:              "demo",
		StartedAt:            new(now),
		EndedAt:              new(now),
		MessageCount:         1,
		TotalOutputTokens:    100,
		HasTotalOutputTokens: true,
	}))
	require.NoError(t, w.InsertMessages(ctx, []Message{{
		SessionID:    "claude:usage-temp",
		Ordinal:      0,
		Role:         "assistant",
		Content:      "hello",
		Model:        "claude-sonnet-4-5-20250929",
		TokenUsage:   jsontext.Value(`{"input_tokens":50,"output_tokens":100}`),
		OutputTokens: 100,
		Timestamp:    now,
	}}))
	require.NoError(t, w.Close())

	ro, err := OpenReadOnly(ctx, archivePath)
	require.NoError(t, err)
	ro.UseTemporaryUsageCache()

	result, err := ro.GetDailyUsage(ctx, UsageFilter{
		From:     "2026-05-01",
		To:       "2026-05-31",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 100, result.Totals.OutputTokens)
	require.NoError(t, ro.Close())

	afterEntries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range afterEntries {
		assert.True(t, strings.HasPrefix(entry.Name(), "sessions.db"),
			"unexpected sidecar file beside archive: %s", entry.Name())
	}
}
