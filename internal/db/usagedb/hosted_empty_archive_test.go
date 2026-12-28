//go:build fts5

package usagedb

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestUseTemporaryUsageCacheLeavesArchiveDirectoryUntouched(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dir := t.TempDir()
	archivePath := filepath.Join(dir, "sessions.db")

	w, err := db.Open(ctx, archivePath)
	require.NoError(t, err)
	now := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	require.NoError(t, w.UpsertSession(ctx, db.Session{
		ID:                   "claude:usage-temp",
		Agent:                "claude",
		Project:              "demo",
		StartedAt:            new(now),
		EndedAt:              new(now),
		MessageCount:         1,
		TotalOutputTokens:    100,
		HasTotalOutputTokens: true,
	}))
	require.NoError(t, w.InsertMessages(ctx, []db.Message{{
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

	roCore, err := db.OpenReadOnly(ctx, archivePath)
	require.NoError(t, err)
	ro := New(roCore)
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
