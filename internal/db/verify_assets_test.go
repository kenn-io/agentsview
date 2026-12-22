package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/assets"
)

func TestVerifyAssets(t *testing.T) {
	t.Parallel()
	for _, location := range []string{"message", "tool", "event", "quoted-code", "example-reference", "unsupported extension", "directory"} {
		t.Run(location, func(t *testing.T) {
			database := testDB(t)
			ctx := t.Context()
			dir := t.TempDir()
			ref, _, err := assets.Put(dir, "image/png", []byte("synthetic image"))
			require.NoError(t, err)
			switch location {
			case "unsupported extension":
				ref = strings.TrimSuffix(ref, ".png") + ".svg"
				require.NoError(t, os.WriteFile(filepath.Join(dir, strings.TrimPrefix(ref, "asset://")), []byte("synthetic image"), 0o600))
			case "directory":
				path := filepath.Join(dir, strings.TrimPrefix(ref, "asset://"))
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Mkdir(path, 0o700))
			}
			content := "![image](" + ref + ")"
			toolContent := `[{"type":"agentsview_image","media_type":"image/png","byte_size":15,"image_ref":"` + ref + `"}]`
			message := Message{SessionID: "example", Ordinal: 0, Role: "assistant", Content: "reply"}
			switch location {
			case "message", "unsupported extension", "directory":
				message.Content = content
			case "quoted-code":
				message.Content = "`" + content + "`\n\n```\n" + content + "\n```"
			case "example-reference":
				message.Content = "![example](asset://nested/example)"
			case "tool":
				message.ToolCalls = []ToolCall{{ToolName: "Read", ResultContent: "agent-a:\n" + toolContent}}
			case "event":
				message.ToolCalls = []ToolCall{{ToolName: "Read", ResultEvents: []ToolResultEvent{{Source: "tool_result", Status: "success", Content: toolContent}}}}
			}
			require.NoError(t, database.UpsertSession(ctx, Session{ID: "example", Agent: "claude", Project: "example"}))
			require.NoError(t, database.InsertMessages(ctx, []Message{message}))
			if location == "unsupported extension" || location == "directory" {
				assert.ErrorContains(t, database.VerifyAssets(ctx, dir), "unsupported file type")
				return
			}
			require.NoError(t, database.VerifyAssets(ctx, dir))
			path := filepath.Join(dir, strings.TrimPrefix(ref, "asset://"))
			require.NoError(t, os.WriteFile(path, []byte("corrupt"), 0o600))
			if location != "quoted-code" && location != "example-reference" {
				require.ErrorContains(t, database.VerifyAssets(ctx, dir), "asset")
			}
			require.NoError(t, os.Remove(path))
			if location == "quoted-code" || location == "example-reference" {
				assert.NoError(t, database.VerifyAssets(ctx, dir))
			} else {
				require.ErrorContains(t, database.VerifyAssets(ctx, dir), "asset")
				require.NoError(t, os.WriteFile(path+".evicted", nil, 0o600))
				assert.NoError(t, database.VerifyAssets(ctx, dir))
				require.NoError(t, os.WriteFile(path, []byte("corrupt"), 0o600))
				assert.ErrorContains(t, database.VerifyAssets(ctx, dir), "asset")
			}
		})
	}
}

func TestAssetReferenceTimes(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	start, end := "2020-01-01T00:00:00Z", "2022-01-01T00:00:00Z"
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "dated", Project: "demo", Agent: "test", StartedAt: &start, EndedAt: &end}))
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "start", Project: "demo", Agent: "test", StartedAt: &start}))
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "undated", Project: "demo", Agent: "test"}))
	names := make([]string, 8)
	for i := range names {
		names[i] = strings.Repeat(string("abcdef01"[i]), 64) + ".png"
	}
	image := func(n string) string {
		return `[{"type":"agentsview_image","media_type":"image/png","byte_size":5,"image_ref":"asset://` + n + `"}]`
	}
	require.NoError(t, d.InsertMessages(ctx, []Message{
		{SessionID: "dated", Ordinal: 0, Role: "user", Content: "![image](asset://" + names[0] + ") ![image](asset://" + names[7] + ")"},
		{SessionID: "dated", Ordinal: 1, Role: "assistant", Timestamp: "2021-01-01T00:00:00Z", Content: "`![image](asset://" + names[6] + ")`\n\n```\n![image](asset://" + names[6] + ")\n```", ToolCalls: []ToolCall{{ToolName: "Read", ResultContent: image(names[1]), ResultEvents: []ToolResultEvent{
			{Source: "tool_result", Status: "success", Timestamp: "2023-01-01T00:00:00Z", Content: image(names[2])},
			{Source: "tool_result", Status: "success", Content: image(names[3])},
		}}}},
		{SessionID: "dated", Ordinal: 2, Role: "user", Timestamp: "2024-01-01T00:00:00Z", Content: "![image](asset://" + names[0] + ")"},
		{SessionID: "start", Ordinal: 0, Role: "user", Content: "![image](asset://" + names[4] + ")"},
		{SessionID: "undated", Ordinal: 0, Role: "user", Content: "![image](asset://" + names[5] + ")"},
	}))
	times, err := d.AssetReferenceTimes(ctx)
	require.NoError(t, err)
	parse := func(value string) time.Time {
		v, err := time.Parse(time.RFC3339, value)
		require.NoError(t, err)
		return v
	}
	assert.Equal(t, map[string]time.Time{
		names[0]: parse("2024-01-01T00:00:00Z"),
		names[1]: parse("2021-01-01T00:00:00Z"),
		names[2]: parse("2021-01-01T00:00:00Z"),
		names[3]: parse("2021-01-01T00:00:00Z"),
		names[4]: parse(start),
		names[5]: {},
		names[7]: parse(end),
	}, times)
}

func TestProjectMarkdownAssetImagesDeleted(t *testing.T) {
	t.Parallel()
	content := "before ![caption](asset://image.png) after"
	got, err := projectMarkdownAssetImages(content, func(string) (string, error) { return "", nil })
	require.NoError(t, err)
	assert.Equal(t, "before [image unavailable] after", got)
}
