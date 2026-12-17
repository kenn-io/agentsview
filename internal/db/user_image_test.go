package db

import (
	"encoding/base64"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestLegacyPromptPinMatchingWithImages(t *testing.T) {
	imageA := "![image](asset://" + strings.Repeat("a", 64) + ".png)\n\nhello"
	imageB := "![image](asset://" + strings.Repeat("b", 64) + ".png)\n\nhello"
	for _, tc := range []struct {
		name   string
		before []string
		after  []string
		pinned int
		want   int
	}{
		{"same text image inserted first", []string{"hello", imageA}, []string{imageA, "hello"}, 0, 0},
		{"plain after image", []string{"hello", "hello"}, []string{imageA, "hello"}, 1, 1},
		{"plain before image", []string{"hello", "hello"}, []string{"hello", imageA}, 0, 0},
		{"changed count", []string{"hello", "hello"}, []string{imageA}, 1, -1},
		{"changed attachment", []string{imageA}, []string{imageB}, 0, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			insertSession(t, d, "session", "project")
			for i, content := range tc.before {
				insertMessages(t, d, Message{SessionID: "session", Ordinal: i, Role: "user", Content: content})
			}
			messages, err := d.GetAllMessages(ctx, "session")
			require.NoError(t, err)
			_, err = d.PinMessage(ctx, "session", messages[tc.pinned].ID, new("note"))
			require.NoError(t, err)
			var replacement []Message
			for i, content := range tc.after {
				replacement = append(replacement, Message{SessionID: "session", Ordinal: i, Role: "user", Content: content})
			}
			require.NoError(t, d.ReplaceSessionMessages(ctx, "session", replacement))
			pins, err := d.ListPinnedMessages(ctx, "session", "")
			require.NoError(t, err)
			if tc.want < 0 {
				assert.Empty(t, pins)
				return
			}
			require.Len(t, pins, 1)
			assert.Equal(t, tc.want, pins[0].Ordinal)
			assert.Equal(t, new("note"), pins[0].Note)
		})
	}
}

func TestArchivePublishesPromptImages(t *testing.T) {
	t.Parallel()
	body, err := base64.StdEncoding.DecodeString(testjsonl.SolidPNGBase64(2, 2, color.RGBA{R: 200, A: 255}))
	require.NoError(t, err)
	ref, err := assets.Reference("image/png", body)
	require.NoError(t, err)
	content := "![image](" + ref + ")\n\nSee screenshot."
	for _, tc := range []struct {
		name                      string
		mode                      config.ArchiveContent
		staged, noDir, writeFails bool
		policy                    config.ToolResultImages
	}{
		{name: "ordinary"},
		{name: "drop", policy: config.ToolResultImagesDrop},
		{name: "drop staged", staged: true, policy: config.ToolResultImagesDrop},
		{name: "offload", policy: config.ToolResultImagesOffload},
		{name: "staged", staged: true},
		{name: "transcripts", mode: config.ArchiveContentTranscripts},
		{name: "usage", mode: config.ArchiveContentUsage},
		{name: "usage staged", mode: config.ArchiveContentUsage, staged: true},
		{name: "no asset directory", noDir: true},
		{name: "asset write fails", writeFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := testDB(t)
			insertSession(t, d, "s1", "project-a")
			dir := t.TempDir()
			switch {
			case tc.noDir:
				d.SetAssetsDir("")
			case tc.writeFails:
				blocked := filepath.Join(dir, "file")
				require.NoError(t, os.WriteFile(blocked, nil, 0o600))
				d.SetAssetsDir(blocked)
			default:
				d.SetAssetsDir(dir)
			}
			d.SetArchiveContent(tc.mode)
			d.SetToolResultImages(tc.policy)
			messages := []Message{{
				SessionID: "s1", Role: "user", Content: content, ContentLength: len(content),
				DialogueText: new("See screenshot."), Images: []parser.MessageImage{{Reference: ref, MediaType: "image/png", Body: body}},
			}}
			if tc.staged {
				require.NoError(t, d.ReplaceSessionContentStaged(t.Context(), "s1", messages, newScratchStagedResults(t), nil, nil))
			} else {
				require.NoError(t, d.InsertMessages(t.Context(), messages))
			}
			stored, err := d.GetAllMessages(t.Context(), "s1")
			require.NoError(t, err)
			require.Len(t, stored, 1)
			filename := filepath.Join(dir, strings.TrimPrefix(ref, "asset://"))
			switch {
			case tc.mode == config.ArchiveContentUsage:
				assert.NoFileExists(t, filename)
				assert.Empty(t, stored[0].Content)
			case tc.writeFails:
				want := "![image](data:image/png;base64," + base64.StdEncoding.EncodeToString(body) + ")\n\nSee screenshot."
				assert.Equal(t, want, stored[0].Content)
				assert.Equal(t, len(want), stored[0].ContentLength)
			case tc.noDir || tc.policy == config.ToolResultImagesDrop:
				want := parser.ImageUnavailable + "\n\nSee screenshot."
				assert.Equal(t, want, stored[0].Content)
				assert.Equal(t, len(want), stored[0].ContentLength)
				assert.NoFileExists(t, filename)
			default:
				actual, err := os.ReadFile(filename)
				require.NoError(t, err)
				assert.Equal(t, body, actual)
				assert.Equal(t, content, stored[0].Content)
			}
		})
	}
}

func TestPromptImageSearchUsesTypedText(t *testing.T) {
	d := testDB(t)
	insertSession(t, d, "session", "project")
	content := "![image](asset://uniqueneedle.png)\n\nhello typedword"
	insertMessages(t, d, Message{SessionID: "session", Role: "user", Content: content, DialogueText: new("hello typedword")})
	for _, query := range []string{"uniqueneedle", "asset"} {
		page, err := d.Search(t.Context(), SearchFilter{Query: query})
		require.NoError(t, err)
		assert.Empty(t, page.Results)
		ordinals, err := d.SearchSession(t.Context(), "session", query)
		require.NoError(t, err)
		assert.Empty(t, ordinals)
	}
	page, err := d.Search(t.Context(), SearchFilter{Query: "typedword"})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	assert.NotContains(t, page.Results[0].Snippet, "asset://")
}

func TestDropPushedPromptImages(t *testing.T) {
	d := testDB(t)
	content := "![image](data:image/png;base64,aGVsbG8=)\n\nSee this:"
	original := []Message{{Role: "user", Content: content, ContentLength: len(content), DialogueText: new(content)}, {Role: "assistant", Content: content}}
	for name, project := range map[string]func([]Message, config.ToolResultImages) ([]Message, ToolImageStats){
		"storage":    d.ProjectToolResultImagesWithPolicy,
		"comparison": d.ProjectToolResultImagesForComparison,
	} {
		t.Run(name, func(t *testing.T) {
			got, _ := project(original, config.ToolResultImagesDrop)
			assert.Equal(t, "[image unavailable]\n\nSee this:", got[0].Content)
			assert.Equal(t, got[0].Content, *got[0].DialogueText)
			assert.Equal(t, len(got[0].Content), got[0].ContentLength)
			assert.Equal(t, content, got[1].Content)
			assert.Equal(t, content, original[0].Content)
			assert.Equal(t, content, *original[0].DialogueText)
		})
	}
}
