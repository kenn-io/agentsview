package sync_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestGrokSourceRootEvidenceSurvivesExport(t *testing.T) {
	root := t.TempDir()
	sep := string(filepath.Separator)
	recorded := filepath.VolumeName(root) + sep + "recorded" + sep
	for _, tc := range []struct{ id, gitRoot string }{
		{"exact", recorded + "repo"},
		{"lossy", recorded + "\uFFFDrepo"},
	} {
		dir := filepath.Join(root, tc.id, tc.id)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		summary := fmt.Sprintf(`{"info":{"id":%q,"cwd":%q},"git_root_dir":%q,"session_summary":"test root","created_at":"2026-07-08T10:00:00Z","updated_at":"2026-07-08T10:30:00Z","num_messages":1}`, tc.id, recorded+"repo"+sep+"subdir", tc.gitRoot)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0o644))
		usage := `{"params":{"update":{"usage":{"inputTokens":100,"outputTokens":10,"modelUsage":{"grok-4.5-build":{"inputTokens":100,"outputTokens":10}}}}}}` + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "updates.jsonl"), []byte(usage), 0o644))
	}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}, Machine: "local"})
	require.GreaterOrEqual(t, engine.SyncAll(t.Context(), nil).Synced, 2)
	snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	require.Len(t, snapshots, 2)
	for _, snapshot := range snapshots {
		if snapshot.SessionID == "grok:exact" {
			assert.Equal(t, filepath.ToSlash(recorded+"repo"), filepath.ToSlash(snapshot.RootPath))
			assert.True(t, snapshot.PathExact)
		} else {
			assert.False(t, snapshot.PathExact, snapshot.SessionID)
		}
	}
	result, err := database.ExportSessionSummaries(t.Context(), db.SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Rows, 2)
	for _, row := range result.Rows {
		require.NotNil(t, row.ModelUsage)
		if row.ID == "grok:exact" {
			if assert.NotNil(t, row.ProjectReference.Identity) {
				assert.NotEmpty(t, row.ProjectReference.Identity.RootKey)
			}
		} else if row.ProjectReference.Identity != nil {
			assert.Empty(t, row.ProjectReference.Identity.RootKey)
		}
	}
}
