package codex

import (
	"encoding/base64"
	"image/color"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/assets"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexPromptImages(t *testing.T) {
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

func TestCodexPromptImagesAcceptOnlyPassiveBytesWithinLimit(t *testing.T) {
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
				require.Empty(t, images.Images)
				assert.Equal(t, []string{parser.ImageUnavailable}, images.Lines)
			} else {
				require.Len(t, images.Images, 1)
				assert.Equal(t, tc.mediaType, images.Images[0].MediaType)
			}
		})
	}
	for _, location := range []string{"https://example.com/image.png", "http://example.com/image.png", "file:///workspace/project-a/sample.png"} {
		input := gjson.Parse(`{"content":[{"type":"input_image","image_url":"` + location + `"}]}`)
		assert.Equal(t, []string{parser.ImageUnavailable}, codexPromptImages(input).Lines)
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
