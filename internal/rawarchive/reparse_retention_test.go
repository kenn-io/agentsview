package rawarchive

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestReparseAppliesReceivingResultRetention(t *testing.T) {
	const resultBody = "contents of a file the archive must not keep"
	for _, tt := range []struct {
		name    string
		blocked []string
		want    string
	}{
		{name: "blocked", blocked: []string{"Read"}, want: ""},
		{name: "retained", want: resultBody},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			const owner = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			const foreign = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			const id = "019eb791-cf7d-75c1-8439-9ed74c122e02"
			data := t.TempDir()
			dbtest.WriteTestFile(t, filepath.Join(data, "telemetry-install-id"), []byte(owner))
			database := dbtest.OpenTestDB(t)
			require.NoError(t, database.EnableArchiveOnly(ctx))
			root := t.TempDir()
			dbtest.WriteTestFile(t, filepath.Join(root, "project", id+".jsonl"), []byte(testjsonl.NewSessionBuilder().
				AddClaudeUserWithSessionID("2026-01-01T00:00:00Z", "read the file", id).
				AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
					"type": "tool_use", "id": "toolu_read", "name": "Read",
					"input": map[string]any{"file_path": "/workspace/project-a/notes.txt"},
				}}, "2026-01-01T00:00:01Z")).
				AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_read", resultBody, "2026-01-01T00:00:02Z")).
				String()))
			archive, err := Open(ctx, database, data, nil)
			require.NoError(t, err)
			defer archive.Close()
			capture := newImportCapture(t, foreign, "foreign", RootSpec{Provider: "claude", Path: root})
			report, err := archive.Import(ctx, loadTestCapture(t, &capture))
			require.NoError(t, err)
			require.Empty(t, report.Gaps)
			require.NoError(t, os.RemoveAll(root))

			_, err = archive.Reparse(ctx, ReparseOptions{All: true, ScratchBytes: 1 << 20, BlockedResultCategories: tt.blocked})
			require.NoError(t, err)
			messages, err := database.GetAllMessages(ctx, foreign+"~"+id)
			require.NoError(t, err)
			var results []string
			for _, message := range messages {
				for _, call := range message.ToolCalls {
					if call.ToolUseID == "toolu_read" {
						results = append(results, call.ResultContent)
					}
				}
			}
			require.Len(t, results, 1, "the reparsed session keeps its Read call")
			assert.Equal(t, tt.want, results[0])
		})
	}
}

func TestReparseToolPayloadImagesWaitForInstall(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	data, root := t.TempDir(), t.TempDir()
	dbtest.WriteTestFile(t, filepath.Join(data, "telemetry-install-id"), []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	d := dbtest.OpenTestDB(t)
	require.NoError(t, d.EnableArchiveOnly(ctx))
	d.SetAssetsDir(t.TempDir())
	d.SetToolResultImages(config.ToolResultImagesOffload)
	const id = "019eb791-cf7d-75c1-8439-9ed74c122e02"
	dbtest.WriteTestFile(t, filepath.Join(root, "project", id+".jsonl"), []byte(testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID("2024-01-01T00:00:00Z", "show the image", id).
		AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": "shot", "name": "Read", "input": map[string]any{"file_path": "/example.png"},
		}}, "2024-01-01T00:00:01Z")).
		AddRaw(`{"type":"user","timestamp":"2024-01-01T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"shot","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAEC"}}]}]}}`).
		String()))
	archive, err := Open(ctx, d, data, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, archive.Close()) })
	capture := newImportCapture(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "foreign", RootSpec{Provider: "claude", Path: root})
	_, err = archive.Import(ctx, loadTestCapture(t, &capture))
	require.NoError(t, err)
	opts := ReparseOptions{All: true, ScratchBytes: 1 << 20}
	_, err = archive.Reparse(ctx, opts)
	require.NoError(t, err)
	files, err := os.ReadDir(d.AssetsDir())
	require.NoError(t, err)
	require.Len(t, files, 1)
	path := filepath.Join(d.AssetsDir(), files[0].Name())
	d.ToolPayloadRetentionDays = 30
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	archive.progress = func(message string) {
		if message == "Installing reparsed archive" {
			cancel()
		}
	}
	_, err = archive.Reparse(interrupted, opts)
	require.ErrorIs(t, err, context.Canceled)
	require.FileExists(t, path)
	require.NoError(t, d.VerifyAssets(ctx, d.AssetsDir()))
	archive.progress = nil
	_, err = archive.Reparse(ctx, opts)
	require.NoError(t, err)
	require.NoFileExists(t, path)
}
