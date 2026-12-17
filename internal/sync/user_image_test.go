package sync

import (
	"database/sql"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestScopedReparseRestoresPromptImagesInPlace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const (
		id         = "c3fb39cf-e132-4de9-a89b-bf0401ca2da1"
		text       = "Review this screenshot"
		timestamp  = "2026-01-07T12:00:00Z"
		sourceUUID = "71c64df8-0076-4a64-baab-df009db08a11"
	)
	root := t.TempDir()
	project := filepath.Join(root, "project-a")
	require.NoError(t, os.Mkdir(project, 0o700))
	path := filepath.Join(project, id+".jsonl")
	png := testjsonl.SolidPNGBase64(2, 2, color.RGBA{G: 150, A: 255})
	log := `{"type":"user","uuid":"` + sourceUUID + `","timestamp":"` + timestamp + `","message":{"content":[{"type":"text","text":"` + text + `"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}}]}}`
	require.NoError(t, os.WriteFile(path, []byte(log+"\n"), 0o600))

	d := openTestDB(t)
	d.SetAssetsDir(t.TempDir())
	require.NoError(t, d.UpsertSession(ctx, db.Session{
		ID: id, Agent: "claude", Machine: "local", Project: "project-a", FilePath: &path,
		FirstMessage: new(text), MessageCount: 1, UserMessageCount: 1, DataVersion: 231,
	}))
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: id, Role: "user", Content: text, Timestamp: timestamp, SourceUUID: sourceUUID}}))
	before, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 231"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET data_version = 231 WHERE id = ?", id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO stats (key, value) VALUES ('scoped_upgrade_pending', '1') ON CONFLICT(key) DO UPDATE SET value = '1'")
		return err
	}))

	e := NewEngine(ctx, d, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
	t.Cleanup(e.Close)
	result := e.SyncAll(ctx, nil)
	require.Zero(t, result.Failed)
	assert.Equal(t, 1, result.Synced)
	assert.False(t, result.ArchiveRebuilt)
	session, err := d.GetSessionFull(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, path, *session.FilePath)
	assert.Equal(t, text, *session.FirstMessage)
	assert.Equal(t, db.CurrentDataVersion(), session.DataVersion)
	after, err := d.GetAllMessages(ctx, id)
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, before[0].SourceUUID, after[0].SourceUUID)
	assert.Contains(t, after[0].Content, text+"\n\n![image](asset://")
	files, err := os.ReadDir(d.AssetsDir())
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Contains(t, after[0].Content, files[0].Name())
}

func TestCodexForkPreviewKeepsTextWithPromptImages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, d, childPath, parentPath, childMeta := forkReviewEngine(t, 1, parser.AgentCodex)
	d.SetAssetsDir(t.TempDir())
	parentTurns := testjsonl.JoinJSONL(
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", forkReviewTime),
		testjsonl.CodexMsgJSON("assistant", "parent answer", forkReviewTime),
	)
	png := testjsonl.SolidPNGBase64(2, 2, color.RGBA{G: 150, A: 255})
	const text = "Review the fork screenshot"
	childTurns := testjsonl.JoinJSONL(
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", forkReviewTime),
		`{"timestamp":"`+forkReviewTime+`","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"`+text+`"},{"type":"input_image","image_url":"data:image/png;base64,`+png+`"}]}}`,
	)
	require.NoError(t, os.WriteFile(childPath, []byte(childMeta+parentTurns+childTurns), 0o600))
	require.Equal(t, 1, e.SyncAll(ctx, nil).Deferred)
	parentMeta := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(forkReviewParent, "/work/project", "user", forkReviewTime))
	require.NoError(t, os.WriteFile(parentPath, []byte(parentMeta+parentTurns), 0o600))
	id := "codex:" + forkReviewChild
	require.NoError(t, e.TrySyncSessionWithSubagentsContext(ctx, id))
	session, err := d.GetSessionFull(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, new(text), session.FirstMessage)
	messages := messageContents(t, d, id)
	require.Len(t, messages, 1)
	assert.True(t, strings.HasPrefix(messages[0], text+"\n\n![image](asset://"))
}
