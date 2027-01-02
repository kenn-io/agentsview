package sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

const dropResyncPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFBQIAX8jx0gAAAABJRU5ErkJggg=="

// resyncUnderDrop syncs path under keep, loses it, rebuilds the archive under
// drop, and puts returned back at the same path.
func resyncUnderDrop(t *testing.T, agent parser.AgentType, root, path, original, returned string) (*Engine, *archivedb.DB) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	database := openTestDB(t)
	database.SetAssetsDir(t.TempDir())
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", DisableFilesystemProjectDiscovery: true}
	engine := NewEngine(t.Context(), database, cfg)
	engine.SyncAll(t.Context(), nil)
	engine.Close()
	require.NoError(t, os.Remove(path))
	database.SetToolResultImages(config.ToolResultImagesDrop)
	cfg.ToolResultImages = config.ToolResultImagesDrop
	engine = NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	require.True(t, engine.ResyncAll(t.Context(), nil).ArchiveRebuilt)
	require.NoError(t, os.WriteFile(path, []byte(returned), 0o600))
	return engine, database
}

func TestClaudeTruncatedReturnUnderDropKeepsArchivedMessages(t *testing.T) {
	t.Parallel()
	const ts = "2026-09-01T10:00:00Z"
	const id = "drop-image-session"
	prompt := `{"type":"user","uuid":"u1","timestamp":"` + ts + `","message":{"content":[{"type":"text","text":"look at this"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + dropResyncPNG + `"}}]}}` + "\n"
	original := prompt + testjsonl.NewSessionBuilder().AddClaudeAssistant(ts, "answer").AddClaudeUser(ts, "follow up").AddClaudeAssistant(ts, "later answer").String()
	root := t.TempDir()
	path := filepath.Join(root, "test-proj", id+".jsonl")
	// A rebuild that finds no session files at all keeps the old archive.
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "present.jsonl"), []byte(testjsonl.NewSessionBuilder().AddClaudeUser(ts, "hello").String()), 0o600))
	engine, database := resyncUnderDrop(t, parser.AgentClaude, root, path, original, prompt+`{"type":"assistant","timest`)
	before := syncfixture.MessageContents(t, database, id)
	require.Len(t, before, 4)
	require.Contains(t, before[0], "![image](")

	require.NoError(t, engine.SyncSingleSession(id))

	assert.Equal(t, before, syncfixture.MessageContents(t, database, id))
}

func TestCodexForkReturnUnderDropDoesNotDuplicateImagePrompt(t *testing.T) {
	t.Parallel()
	const parent = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const child = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const ts = "2026-09-01T10:00:00Z"
	source := testjsonl.JoinJSONL(
		testjsonl.CodexForkedSessionMetaJSON(child, parent, "/work/project", "user", ts),
		testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", ts),
		`{"type":"response_item","timestamp":"`+ts+`","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"look at this"},{"type":"input_image","image_url":"data:image/png;base64,`+dropResyncPNG+`"}]}}`,
		testjsonl.CodexMsgJSON("assistant", "child answer", ts),
	)
	root := t.TempDir()
	path := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+child+".jsonl")
	engine, database := resyncUnderDrop(t, parser.AgentCodex, root, path, source, source)
	before := syncfixture.MessageContents(t, database, "codex:"+child)
	require.Len(t, before, 2)
	require.Contains(t, before[0], "![image](")

	require.NoError(t, engine.SyncSingleSession("codex:"+child))

	assert.Len(t, syncfixture.MessageContents(t, database, "codex:"+child), 2)
}
