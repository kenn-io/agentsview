package sync_test

import (
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestQClawInlineToolImageUpgrade(t *testing.T) {
	t.Parallel()
	var (
		id        = "image-upgrade"
		sessionID = "qclaw:main:" + id
		caption   = "Workspace screenshot"
		png       = toolImagePNG
	)
	transcript := `{"type":"session","version":3,"id":"image-upgrade","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/example"}
{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Show a screenshot"}]}}
{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"read_img","name":"read","arguments":{"path":"image.png"}}]}}
{"type":"message","id":"m3","timestamp":"2026-09-22T10:00:03Z","message":{"role":"toolResult","toolCallId":"read_img","content":[{"type":"text","text":"` + caption + `"},{"type":"image","mimeType":"image/png","data":"` + png + `"}]}}
`
	wantImage, err := base64.StdEncoding.DecodeString(png)
	require.NoError(t, err)
	root := t.TempDir()
	source := filepath.Join(root, "main", "sessions", id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
	require.NoError(t, os.WriteFile(source, []byte(transcript), 0o600))
	original, err := os.Stat(source)
	require.NoError(t, err)

	ctx := t.Context()
	archivePath := filepath.Join(t.TempDir(), "archive.db")
	cfg := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentQClaw: {root}},
		Machine:   "local",
	}
	readResult := func(database *archivedb.DB) string {
		t.Helper()
		msgs, err := database.GetAllMessages(t.Context(), sessionID)
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		assert.Equal(t, "Show a screenshot", msgs[0].Content)
		require.Len(t, msgs[1].ToolCalls, 1)
		assert.Equal(t, "read_img", msgs[1].ToolCalls[0].ToolUseID)
		return msgs[1].ToolCalls[0].ResultContent
	}
	assertImage := func(result string) {
		t.Helper()
		assert.Contains(t, result, caption)
		got, err := db.ReadRetainedImage(ctx, result, 0, "", 1024)
		require.NoError(t, err)
		assert.Equal(t, wantImage, got)
	}

	initialDB, err := archivedb.Wrap(db.OpenIsolated(ctx, archivePath))
	require.NoError(t, err)
	initial := sync.NewEngine(ctx, initialDB, cfg)
	require.Equal(t, 1, initial.SyncAll(ctx, nil).Synced)
	assertImage(readResult(initialDB))
	initial.Close()
	// Recreate the old result rows through the archive's registered SQLite writer.
	require.NoError(t, initialDB.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tool_calls SET result_content = ?, result_content_length = ? WHERE session_id = ?`, caption, len(caption), sessionID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tool_result_events SET content = ?, content_length = ?, raw_content_digest = NULL WHERE session_id = ?`, caption, len(caption), sessionID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET data_version = 294 WHERE id = ?`, sessionID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `PRAGMA user_version = 294`)
		return err
	}))
	require.NoError(t, initialDB.Close())

	upgradedDB, err := archivedb.Wrap(db.OpenIsolated(ctx, archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, upgradedDB.Close()) })
	require.Equal(t, caption, readResult(upgradedDB))
	upgraded := sync.NewEngine(ctx, upgradedDB, cfg)
	t.Cleanup(upgraded.Close)
	stats := upgraded.SyncAll(ctx, nil)
	require.False(t, stats.Aborted)
	require.Zero(t, stats.Failed)
	assertImage(readResult(upgradedDB))
	assert.Equal(t, 1, stats.Synced)
	assert.Equal(t, db.CurrentDataVersion(), upgradedDB.GetSessionDataVersion(ctx, sessionID))
	assert.Equal(t, source, upgradedDB.GetSessionFilePath(ctx, sessionID))
	unchanged, err := os.Stat(source)
	require.NoError(t, err)
	assert.Equal(t, original.ModTime(), unchanged.ModTime())
	body, err := os.ReadFile(source)
	require.NoError(t, err)
	assert.Equal(t, transcript, string(body))
}
