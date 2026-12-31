package parsediff

import (
	"image/color"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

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
	d := dbtest.OpenTestDB(t)
	dir := t.TempDir()
	d.SetAssetsDir(dir)
	d.SetToolResultImages(config.ToolResultImagesDrop)
	engine := sync.NewEngine(ctx, d, sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, DisableFilesystemProjectDiscovery: true})
	t.Cleanup(engine.Close)
	result := engine.SyncAll(ctx, nil)
	require.Zero(t, result.Failed)
	require.Equal(t, 1, result.Synced)
	messages := syncfixture.MessageContents(t, d, "codex:"+rawID)
	require.Equal(t, []string{"[image unavailable]\n\nReview screenshot"}, messages)
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)
	diffEngine := sync.NewDiffEngine(ctx, d, sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, DisableFilesystemProjectDiscovery: true})
	t.Cleanup(diffEngine.Close)
	report, err := Run(ctx, diffEngine, Options{})
	require.NoError(t, err)
	assert.Equal(t, 1, report.Totals.Identical, "%+v", report.Sessions)
	assert.Zero(t, report.Totals.Changed)
}
