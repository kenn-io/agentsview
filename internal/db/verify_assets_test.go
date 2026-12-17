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
				assert.ErrorContains(t, database.VerifyAssets(ctx, dir), "asset")
				require.NoError(t, os.WriteFile(path+".evicted", nil, 0o600))
				assert.NoError(t, database.VerifyAssets(ctx, dir))
				require.NoError(t, os.WriteFile(path, []byte("corrupt"), 0o600))
				assert.ErrorContains(t, database.VerifyAssets(ctx, dir), "asset")
			}
		})
	}
}

func TestVerifyAssetsAfterEvictedImageRestored(t *testing.T) {
	for _, method := range []string{"put", "copy"} {
		t.Run(method, func(t *testing.T) {
			database := testDB(t)
			dir := t.TempDir()
			body := []byte("synthetic image")
			ref, _, err := assets.Put(dir, "image/png", body)
			require.NoError(t, err)
			require.NoError(t, database.UpsertSession(t.Context(), Session{ID: "example", Agent: "test", Project: "example"}))
			require.NoError(t, database.InsertMessages(t.Context(), []Message{{SessionID: "example", Role: "user", Content: "![image](" + ref + ")"}}))
			path := filepath.Join(dir, strings.TrimPrefix(ref, "asset://"))
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.WriteFile(path+".evicted", nil, 0o600))
			require.NoError(t, database.VerifyAssets(t.Context(), dir))
			if method == "put" {
				_, _, err = assets.Put(dir, "image/png", body)
			} else {
				src := filepath.Join(t.TempDir(), "image.png")
				require.NoError(t, os.WriteFile(src, body, 0o600))
				_, err = assets.CopyAsset(src, dir)
			}
			require.NoError(t, err)
			_, err = os.Stat(path + ".evicted")
			require.ErrorIs(t, err, os.ErrNotExist)
			require.NoError(t, os.Remove(path))
			require.ErrorContains(t, database.VerifyAssets(t.Context(), dir), "asset")
		})
	}
}

func TestAssetReferenceTimes(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	dir := t.TempDir()
	old, _, err := assets.Put(dir, "image/png", []byte("old"))
	require.NoError(t, err)
	newer, _, err := assets.Put(dir, "image/png", []byte("new"))
	require.NoError(t, err)
	start := "2020-01-01T00:00:00Z"
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "times", Project: "demo", Agent: "test", StartedAt: &start}))
	require.NoError(t, d.InsertMessages(ctx, []Message{
		{SessionID: "times", Ordinal: 0, Role: "user", Content: "![image](" + old + ")"},
		{SessionID: "times", Ordinal: 1, Role: "assistant", Timestamp: "2021-01-01T00:00:00Z", ToolCalls: []ToolCall{{ToolName: "Read", ResultContent: `[ {"type":"agentsview_image","media_type":"image/png","byte_size":3,"image_ref":"` + newer + `"} ]`}}},
	}))
	times, err := d.AssetReferenceTimes(ctx)
	require.NoError(t, err)
	require.True(t, times[strings.TrimPrefix(old, "asset://")].Before(times[strings.TrimPrefix(newer, "asset://")]))
	_, err = assets.EvictOldest(ctx, dir, 4, d.AssetReferenceTimes)
	require.NoError(t, err)
	require.True(t, assets.Evicted(dir, old))
	require.False(t, assets.Evicted(dir, newer))
	_, _, err = assets.Put(dir, "image/png", []byte("old"))
	require.NoError(t, err)
	require.False(t, assets.Evicted(dir, old))
	require.NoError(t, d.InsertMessages(ctx, []Message{{SessionID: "times", Ordinal: 2, Role: "user", Timestamp: "2022-01-01T00:00:00Z", Content: "![image](" + old + ")"}}))
	_, err = assets.EvictOldest(ctx, dir, 4, d.AssetReferenceTimes)
	require.NoError(t, err)
	require.True(t, assets.Evicted(dir, newer))
	require.False(t, assets.Evicted(dir, old))
}

func TestAssetReferenceTimesParsedReferences(t *testing.T) {
	d := testDB(t)
	dir := t.TempDir()
	refs := make([]string, 4)
	for i, content := range []string{"event", "message fallback", "session fallback", "code"} {
		ref, _, err := assets.Put(dir, "image/png", []byte(content))
		require.NoError(t, err)
		refs[i] = ref
	}
	image := func(ref string) string {
		return `[{"type":"agentsview_image","media_type":"image/png","byte_size":5,"image_ref":"` + ref + `"}]`
	}
	start := "2020-01-01T00:00:00Z"
	require.NoError(t, d.UpsertSession(t.Context(), Session{ID: "references", Project: "demo", Agent: "test", StartedAt: &start}))
	require.NoError(t, d.InsertMessages(t.Context(), []Message{
		{SessionID: "references", Ordinal: 0, Role: "assistant", Timestamp: "2021-01-01T00:00:00Z", Content: "`![image](" + refs[3] + ")`\n\n```\n![image](" + refs[3] + ")\n```", ToolCalls: []ToolCall{{ToolName: "Read", ResultEvents: []ToolResultEvent{
			{Source: "tool_result", Status: "success", Timestamp: "2022-01-01T00:00:00Z", Content: image(refs[0])},
			{Source: "tool_result", Status: "success", Content: image(refs[1])},
		}}}},
		{SessionID: "references", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{{ToolName: "Read", ResultEvents: []ToolResultEvent{{Source: "tool_result", Status: "success", Content: image(refs[2])}}}}},
	}))
	times, err := d.AssetReferenceTimes(t.Context())
	require.NoError(t, err)
	for i, timestamp := range []string{"2022-01-01T00:00:00Z", "2021-01-01T00:00:00Z", start} {
		want, err := time.Parse(time.RFC3339, timestamp)
		require.NoError(t, err)
		assert.Equal(t, want, times[strings.TrimPrefix(refs[i], "asset://")])
	}
	assert.NotContains(t, times, strings.TrimPrefix(refs[3], "asset://"))
}

func TestAssetReferenceTimesAfterCopyFS(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	source := t.TempDir()
	newer, _, err := assets.Put(source, "image/png", []byte("new"))
	require.NoError(t, err)
	older, _, err := assets.Put(source, "image/png", []byte("old"))
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "copy", Project: "demo", Agent: "test"}))
	require.NoError(t, d.InsertMessages(ctx, []Message{
		{SessionID: "copy", Ordinal: 0, Role: "user", Timestamp: "2020-01-01T00:00:00Z", Content: "![image](" + older + ")"},
		{SessionID: "copy", Ordinal: 1, Role: "user", Timestamp: "2021-01-01T00:00:00Z", Content: "![image](" + newer + ")"},
	}))
	dest := t.TempDir()
	require.NoError(t, os.CopyFS(dest, os.DirFS(source)))
	_, err = assets.EvictOldest(ctx, dest, 4, d.AssetReferenceTimes)
	require.NoError(t, err)
	require.True(t, assets.Evicted(dest, older))
	require.False(t, assets.Evicted(dest, newer))
}

func TestAssetReferenceTimesUntimedAndUnreadable(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	start, end := "2020-01-01T00:00:00Z", "2022-01-01T00:00:00Z"
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "dated", Project: "demo", Agent: "test", StartedAt: &start, EndedAt: &end}))
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "undated", Project: "demo", Agent: "test"}))
	names := []string{strings.Repeat("a", 64) + ".png", strings.Repeat("b", 64) + ".png", strings.Repeat("c", 64) + ".png", strings.Repeat("d", 64) + ".png"}
	image := func(n string) string {
		return `[{"type":"agentsview_image","media_type":"image/png","byte_size":5,"image_ref":"asset://` + n + `"}]`
	}
	require.NoError(t, d.InsertMessages(ctx, []Message{
		{SessionID: "dated", Ordinal: 0, Role: "user", Content: "![image](asset://" + names[0] + ")"},
		{SessionID: "dated", Ordinal: 1, Role: "assistant", ToolCalls: []ToolCall{{ToolName: "Read", ResultContent: image(names[1]), ResultEvents: []ToolResultEvent{{Source: "tool_result", Status: "success", Content: image(names[2])}}}}},
		{SessionID: "undated", Ordinal: 0, Role: "user", Timestamp: "invalid", Content: "![image](asset://" + names[3] + ")"},
	}))
	times, err := d.AssetReferenceTimes(ctx)
	require.NoError(t, err)
	want, err := time.Parse(time.RFC3339, end)
	require.NoError(t, err)
	for _, name := range names[:3] {
		assert.Equal(t, want, times[name], name)
	}
	assert.Contains(t, times, names[3])
	assert.True(t, times[names[3]].IsZero())
}
