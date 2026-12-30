package sessionwrite_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/exportdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestUsageOnlyFullRebuildRestoresReadOnlyAfterCheckoutDeleted(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	appDir, docsDir := filepath.Join(root, "app"), filepath.Join(root, "docs")
	for _, dir := range []string{appDir, docsDir} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "config"), []byte(fmt.Sprintf("[remote \"origin\"]\nurl = https://example.com/%s.git\n", filepath.Base(dir))), 0o644))
	}
	sources := filepath.Join(root, "sources", "project")
	require.NoError(t, os.MkdirAll(sources, 0o755))
	source := filepath.Join(sources, "session.jsonl")
	builder := testjsonl.NewSessionBuilder()
	builder.AddRaw(testjsonl.ClaudeUserJSON("read docs", "2026-07-28T12:00:00Z", appDir))
	builder.AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{
		{"type": "tool_use", "id": "docs_read", "name": "Read", "input": map[string]any{"file_path": filepath.Join(docsDir, "guide.md")}},
	}, "2026-07-28T12:01:00Z"))
	builder.AddClaudeAssistantUsage("2026-07-28T12:01:01Z", "answer", testjsonl.ClaudeAssistantUsage{MessageID: "m1", RequestID: "r1", Model: "model-a", OutputTokens: 19})
	require.NoError(t, os.WriteFile(source, []byte(builder.String()), 0o644))

	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		Machine:        "local",
		ArchiveContent: config.ArchiveContentUsage,
		AgentDirs:      map[parser.AgentType][]string{parser.AgentClaude: {filepath.Join(root, "sources")}},
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	// Simulate a pre-v213 usage-only row stored without read_only.
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE tool_calls SET repository_touches = REPLACE(repository_touches, ',"read_only":true', '') WHERE session_id='session'`)
		return err
	}))
	before := syncfixture.StoredRepositoryTouches(t, database, "session")
	require.Contains(t, before[1], "example.com/docs")
	require.NotContains(t, before[1], `"read_only":true`)

	// Delete the touched checkout before running a full archive rebuild.
	require.NoError(t, os.RemoveAll(docsDir))
	stats := engine.ResyncAll(t.Context(), nil)
	require.True(t, stats.ArchiveRebuilt)

	after := syncfixture.StoredRepositoryTouches(t, database, "session")
	assert.Contains(t, after[1], "example.com/docs")
	assert.Contains(t, after[1], `"read_only":true`)

	var leftoverCategories int
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM tool_calls WHERE category <> ''`).Scan(&leftoverCategories))
	assert.Zero(t, leftoverCategories, "transient rebuild category sentinel must be cleared")

	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := database.ExportReportingDay(t.Context(), exportdb.ReportingExportOptions{
		Date: date, Now: date.Add(24 * time.Hour),
		SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true,
	})
	require.NoError(t, err)
	got := map[string]int64{}
	for _, row := range day.Hours[12].Usage.ByProject {
		got[row.Project] += row.OutputTokens
	}
	assert.Equal(t, map[string]int64{"app": 19}, got)
}
