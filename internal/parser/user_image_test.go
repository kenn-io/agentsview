package parser

import (
	"encoding/base64"
	"image/color"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestClaudePromptImages(t *testing.T) {
	t.Parallel()
	png := testjsonl.SolidPNGBase64(2, 2, color.RGBA{B: 200, A: 255})
	image := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}}`
	const typed = "Review this screenshot"
	blocks := `[{"type":"text","text":"` + typed + `"},` + image + `]`
	for _, tc := range []struct {
		name, record, text, title string
	}{
		{"normal", `"type":"user","message":{"content":` + blocks + `}`, typed, typed},
		{"queued", `"type":"attachment","attachment":{"type":"queued_command","prompt":` + blocks + `}`, typed, typed},
		{"image only", `"type":"user","message":{"content":[` + image + `]}`, "", "Follow-up prompt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "session.jsonl")
			log := testjsonl.JoinJSONL(
				`{"timestamp":"2024-01-01T10:00:00Z",`+tc.record+`}`,
				`{"type":"user","timestamp":"2024-01-01T10:00:01Z","message":{"content":"Follow-up prompt"}}`,
			)
			require.NoError(t, os.WriteFile(path, []byte(log), 0o644))
			results, err := parseClaudeSession(path, "project-a", "local")
			require.NoError(t, err)
			require.Len(t, results, 1)
			require.Len(t, results[0].Messages, 2)
			msg := results[0].Messages[0]
			require.Len(t, msg.Images, 1)
			want := "![image](" + msg.Images[0].Reference + ")"
			if tc.text != "" {
				want += "\n\n" + tc.text
			}
			assert.Equal(t, want, msg.Content)
			assert.Equal(t, new(tc.text), msg.DialogueText)
			assert.Equal(t, 2, results[0].Session.UserMessageCount)
			assert.Equal(t, tc.title, results[0].Session.FirstMessage)
		})
	}
}

func TestCodexPromptImages(t *testing.T) {
	t.Parallel()
	png := testjsonl.SolidPNGBase64(2, 2, color.RGBA{B: 200, A: 255})
	for _, opener := range []string{`<image>`, `<image name=[Image #1]>`} {
		t.Run(opener, func(t *testing.T) {
			log := testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON("abc-123", "/workspace/project-a", "user", "2024-01-01T10:00:00Z"),
				`{"type":"response_item","timestamp":"2024-01-01T10:00:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Review this screenshot"},{"type":"input_text","text":"`+opener+`"},{"type":"input_image","image_url":"data:image/png;base64,`+png+`"},{"type":"input_text","text":"</image>"}]}}`,
			)
			session, msgs := runCodexParserTest(t, "test.jsonl", log, false)
			require.Len(t, msgs, 1)
			require.Len(t, msgs[0].Images, 1)
			assert.Equal(t, "![image]("+msgs[0].Images[0].Reference+")\n\nReview this screenshot", msgs[0].Content)
			require.NotNil(t, session)
			assert.Equal(t, "Review this screenshot", session.FirstMessage)
		})
	}
}

func TestPromptImagesKeepAttachmentOrder(t *testing.T) {
	t.Parallel()
	first := testjsonl.SolidPNGBase64(2, 2, color.RGBA{R: 200, A: 255})
	svg := base64.StdEncoding.EncodeToString([]byte("<svg></svg>"))
	last := testjsonl.SolidPNGBase64(2, 2, color.RGBA{B: 200, A: 255})
	content := gjson.Parse(`[{"type":"image","source":{"type":"base64","data":"` + first + `"}},{"type":"image","source":{"type":"base64","data":"` + svg + `"}},{"type":"image","source":{"type":"base64","data":"` + last + `"}}]`)
	msg := ParsedMessage{Content: "Review these"}
	images := claudePromptImages(content)
	images.appendTo(&msg)
	require.Len(t, msg.Images, 2)
	firstLine := "![image](" + msg.Images[0].Reference + ")"
	lastLine := "![image](" + msg.Images[1].Reference + ")"
	assert.Equal(t, firstLine+"\n"+ImageUnavailable+"\n"+lastLine+"\n\nReview these", msg.Content)
	assert.Equal(t, firstLine+"\n"+ImageUnavailable+"\n"+ImageUnavailable+"\n\nReview these",
		DowngradeUserImageAssets(msg.Content, func(ref string) bool { return ref == msg.Images[1].Reference }))
}

func TestPromptImagesAcceptOnlyPassiveBytesWithinLimit(t *testing.T) {
	t.Parallel()
	png := testjsonl.SolidPNGBase64(2, 2, color.RGBA{B: 200, A: 255})
	for _, tc := range []struct {
		name, payload, mediaType string
	}{
		{"png", png, "image/png"},
		{"jpeg", "/9j/4AAQSkZJRg==", "image/jpeg"},
		{"webp", base64.StdEncoding.EncodeToString([]byte("RIFF\x1a\x00\x00\x00WEBPVP8 ")), "image/webp"},
		{"gif", "R0lGODlh", "image/gif"},
		{"svg", base64.StdEncoding.EncodeToString([]byte("<svg></svg>")), ""},
		{"html", base64.StdEncoding.EncodeToString([]byte("<html></html>")), ""},
		{"bad base64 after header", png + "!", ""},
		{"empty payload", "", ""},
		{"over size", promptPNGAtSize(t, assets.MaxImageBytes+1), ""},
		{"at size", promptPNGAtSize(t, assets.MaxImageBytes), "image/png"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := gjson.Parse(`{"content":[{"type":"input_image","image_url":"data:image/png;base64,` + tc.payload + `"}]}`)
			images := codexPromptImages(input)
			if tc.mediaType == "" {
				require.Empty(t, images.images)
				assert.Equal(t, []string{ImageUnavailable}, images.lines)
			} else {
				require.Len(t, images.images, 1)
				assert.Equal(t, tc.mediaType, images.images[0].MediaType)
			}
		})
	}
	for _, location := range []string{"https://example.com/image.png", "http://example.com/image.png", "file:///workspace/project-a/sample.png"} {
		input := gjson.Parse(`{"content":[{"type":"input_image","image_url":"` + location + `"}]}`)
		assert.Equal(t, []string{ImageUnavailable}, codexPromptImages(input).lines)
	}
	for _, source := range []string{`"type":"url","url":"https://example.com/image.png"`, `"type":"file","file_id":"file-a"`} {
		input := gjson.Parse(`[{"type":"image","source":{` + source + `}}]`)
		assert.Equal(t, []string{ImageUnavailable}, claudePromptImages(input).lines)
	}
}

func promptPNGAtSize(t *testing.T, size int) string {
	t.Helper()
	png := testjsonl.SolidPNGBase64(2, 2, color.RGBA{B: 200, A: 255})
	body, err := base64.StdEncoding.DecodeString(png)
	require.NoError(t, err)
	padded := make([]byte, size)
	copy(padded, body)
	return base64.StdEncoding.EncodeToString(padded)
}

func TestCodexViewImageDoesNotCountAsUserPrompt(t *testing.T) {
	t.Parallel()
	const ts = "2024-01-01T10:00:00Z"
	png := testjsonl.SolidPNGBase64(2, 2, color.RGBA{B: 200, A: 255})
	image := `{"type":"input_image","image_url":"data:image/png;base64,` + png + `"}`
	const user = `{"type":"response_item","timestamp":"` + ts + `","payload":{"type":"message","role":"user","content":[`
	const end = `]}}`
	log := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("abc-123", "/workspace/project-a", "user", ts),
		testjsonl.CodexMsgJSON("user", "Read the screenshot", ts),
		user+image+end,
		user+`{"type":"input_text","text":"<image>"},`+image+`,{"type":"input_text","text":"</image>"}`+end,
	)
	session, messages := runCodexParserTest(t, "test.jsonl", log, false)
	require.NotNil(t, session)
	assert.Equal(t, 2, session.UserMessageCount)
	require.Len(t, messages, 2)
	assert.Equal(t, "Read the screenshot", messages[0].Content)
	require.Len(t, messages[1].Images, 1)
	assert.Equal(t, "![image]("+messages[1].Images[0].Reference+")", messages[1].Content)
	assert.Equal(t, new(""), messages[1].DialogueText)
}

func TestCodexInjectedImageDetail(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		content  string
		injected bool
	}{
		{"injected", `[{"type":"input_image","image_url":"data:image/png;base64,AA=="}]`, true},
		{"image with detail", `[{"type":"input_image","detail":"auto"}]`, false},
		{"image with null detail", `[{"type":"input_image","detail":null}]`, false},
		{"later image with detail", `[{"type":"input_image"},{"type":"input_image","detail":"high"}]`, false},
		{"other block with detail", `[{"type":"input_image"},{"type":"other","detail":"high"}]`, true},
		{"image with text", `[{"type":"input_image"},{"type":"input_text","text":"hello"}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.injected, isCodexInjectedImage(gjson.Parse(`{"content":`+tc.content+`}`)))
		})
	}
}
