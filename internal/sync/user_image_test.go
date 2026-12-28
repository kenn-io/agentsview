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
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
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
	assert.True(t, strings.HasPrefix(after[0].Content, "![image](asset://"))
	assert.True(t, strings.HasSuffix(after[0].Content, "\n\n"+text))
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
	assert.True(t, strings.HasPrefix(messages[0], "![image](asset://"))
	assert.True(t, strings.HasSuffix(messages[0], "\n\n"+text))
}

func TestCodexImagePromptPinsSurviveReparseAndRebuild(t *testing.T) {
	t.Parallel()
	const (
		rawID = "ec6d4dfe-1c29-44c0-a94e-205aa932abb7"
		id    = "codex:" + rawID
		ts    = "2026-01-07T12:00:00Z"
		text  = "Review this screenshot"
	)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-01-07T12-00-00-"+rawID+".jsonl")
	png := testjsonl.SolidPNGBase64(2, 2, color.RGBA{G: 150, A: 255})
	image := `{"type":"input_image","image_url":"data:image/png;base64,` + png + `"}`
	imagePrompt := func(open, closing string) string {
		return `{"timestamp":"` + ts + `","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"},` + open + image + closing + `]}}`
	}
	log := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(rawID, "/workspace/project-a", "user", ts),
		testjsonl.CodexMsgJSON("assistant", "Earlier reply", ts),
		imagePrompt(`{"type":"input_text","text":"<image>"},`, `,{"type":"input_text","text":"</image>"}`),
		imagePrompt(`{"type":"input_text","text":"<image name=[Image #2]>"},`, `,{"type":"input_text","text":"</image>"}`),
		imagePrompt("", ""),
		testjsonl.CodexMsgJSON("user", text, ts),
	)
	require.NoError(t, os.WriteFile(path, []byte(log), 0o600))
	cfg := EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, DisableFilesystemProjectDiscovery: true}

	for _, rebuild := range []bool{false, true} {
		name := "scoped reparse"
		if rebuild {
			name = "archive rebuild"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			old := openTestDB(t)
			require.NoError(t, old.UpsertSession(ctx, db.Session{
				ID: id, Agent: "codex", Machine: "local", Project: "project-a", FilePath: &path,
				FirstMessage: new(text), MessageCount: 3, UserMessageCount: 3, DataVersion: 231,
			}))
			require.NoError(t, old.InsertMessages(ctx, []db.Message{
				{SessionID: id, Ordinal: 0, Role: "user", Content: text + "\n<image>\n</image>", Timestamp: ts},
				{SessionID: id, Ordinal: 1, Role: "user", Content: text + "\n<image name=[Image #2]>\n</image>", Timestamp: ts},
				{SessionID: id, Ordinal: 2, Role: "user", Content: text, Timestamp: ts},
				{SessionID: id, Ordinal: 3, Role: "user", Content: text, Timestamp: ts},
			}))
			notes := []string{"Bare wrapper", "Named wrapper", "No wrapper", "No image"}
			before, err := old.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, before, len(notes))
			for i, msg := range before {
				_, err := old.PinMessage(ctx, id, msg.ID, new(notes[i]))
				require.NoError(t, err)
			}
			require.NoError(t, old.SetSessionDataVersion(ctx, id, 231))
			require.NoError(t, old.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, "PRAGMA user_version = 231")
				return err
			}))
			require.NoError(t, old.Close())

			target := old
			if rebuild {
				target = openTestDB(t)
			} else {
				target, err = archivedb.Wrap(db.OpenIsolated(ctx, old.Path()))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, target.Close()) })
			}
			target.SetAssetsDir(t.TempDir())
			engine := NewEngine(ctx, target, cfg)
			t.Cleanup(engine.Close)
			result := engine.SyncAll(ctx, nil)
			require.Zero(t, result.Failed)
			require.Equal(t, 1, result.Synced)
			assert.False(t, result.ArchiveRebuilt)
			if rebuild {
				require.NoError(t, target.CopySessionMetadataFrom(ctx, old.Path()))
			}
			pins, err := target.ListPinnedMessages(ctx, id, "")
			require.NoError(t, err)
			require.Len(t, pins, len(notes))
			for _, pin := range pins {
				require.GreaterOrEqual(t, pin.Ordinal, 1)
				require.LessOrEqual(t, pin.Ordinal, len(notes))
				assert.Equal(t, new(notes[pin.Ordinal-1]), pin.Note)
			}
			messages := messageContents(t, target, id)
			require.Len(t, messages, 5)
			for _, msg := range messages[1:4] {
				assert.True(t, strings.HasPrefix(msg, "![image](asset://"))
				assert.True(t, strings.HasSuffix(msg, "\n\n"+text))
			}
			assert.Equal(t, text, messages[4])
		})
	}
}

func TestDropPromptImageSyncAndParseDiff(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const rawID = "9f8d3dfe-1c29-44c0-a94e-205aa932abb7"
	const ts = "2026-01-07T12:00:00Z"
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-01-07T12-00-00-"+rawID+".jsonl")
	png := testjsonl.SolidPNGBase64(2, 2, color.RGBA{G: 150, A: 255})
	log := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(rawID, "/workspace/project-a", "user", ts), `{"timestamp":"`+ts+`","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Review screenshot"},{"type":"input_image","image_url":"data:image/png;base64,`+png+`"}]}}`)
	require.NoError(t, os.WriteFile(path, []byte(log), 0o600))
	d := openTestDB(t)
	dir := t.TempDir()
	d.SetAssetsDir(dir)
	d.SetToolResultImages(config.ToolResultImagesDrop)
	engine := NewEngine(ctx, d, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, DisableFilesystemProjectDiscovery: true})
	t.Cleanup(engine.Close)
	result := engine.SyncAll(ctx, nil)
	require.Zero(t, result.Failed)
	require.Equal(t, 1, result.Synced)
	messages := messageContents(t, d, "codex:"+rawID)
	require.Equal(t, []string{"[image unavailable]\n\nReview screenshot"}, messages)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
	diffEngine := NewDiffEngine(ctx, d, EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, DisableFilesystemProjectDiscovery: true})
	t.Cleanup(diffEngine.Close)
	report, err := diffEngine.ParseDiff(ctx, ParseDiffOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Identical, "%+v", report.Sessions)
	assert.Zero(t, report.Totals.Changed)
}

func TestClaudeTruncatedRewriteUnderKeepTakesChangedPromptImage(t *testing.T) {
	t.Parallel()
	const ts = "2026-09-01T10:00:00Z"
	const id = "changed-image-session"
	prompt := func(shade uint8) string {
		png := testjsonl.SolidPNGBase64(2, 2, color.RGBA{G: shade, A: 255})
		return `{"type":"user","uuid":"u1","timestamp":"` + ts + `","message":{"content":[{"type":"text","text":"look at this"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}}]}}` + "\n"
	}
	root := t.TempDir()
	path := filepath.Join(root, "test-proj", id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	original := prompt(100) + testjsonl.NewSessionBuilder().AddClaudeAssistant(ts, "answer").String()
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	database := openTestDB(t)
	database.SetAssetsDir(t.TempDir())
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", DisableFilesystemProjectDiscovery: true})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	before := messageContents(t, database, id)
	require.Len(t, before, 2)
	require.NoError(t, os.WriteFile(path, []byte(prompt(200)+`{"type":"assistant","timest`), 0o600))

	require.NoError(t, engine.SyncSingleSession(id))

	after := messageContents(t, database, id)
	require.Len(t, after, 1)
	assert.NotEqual(t, before[0], after[0])
}
