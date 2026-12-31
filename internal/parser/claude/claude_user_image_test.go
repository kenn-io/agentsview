package claude

import (
	"encoding/base64"
	"image/color"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestClaudePromptImages(t *testing.T) {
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

func TestPromptImagesKeepAttachmentOrder(t *testing.T) {
	t.Parallel()
	first := testjsonl.SolidPNGBase64(2, 2, color.RGBA{R: 200, A: 255})
	svg := base64.StdEncoding.EncodeToString([]byte("<svg></svg>"))
	last := testjsonl.SolidPNGBase64(2, 2, color.RGBA{B: 200, A: 255})
	content := gjson.Parse(`[{"type":"image","source":{"type":"base64","data":"` + first + `"}},{"type":"image","source":{"type":"base64","data":"` + svg + `"}},{"type":"image","source":{"type":"base64","data":"` + last + `"}}]`)
	msg := parser.ParsedMessage{Content: "Review these"}
	images := claudePromptImages(content)
	images.AppendTo(&msg)
	require.Len(t, msg.Images, 2)
	firstLine := "![image](" + msg.Images[0].Reference + ")"
	lastLine := "![image](" + msg.Images[1].Reference + ")"
	assert.Equal(t, firstLine+"\n"+parser.ImageUnavailable+"\n"+lastLine+"\n\nReview these", msg.Content)
	assert.Equal(t, firstLine+"\n"+parser.ImageUnavailable+"\n"+parser.ImageUnavailable+"\n\nReview these",
		parser.DowngradeUserImageAssets(msg.Content, func(ref string) bool { return ref == msg.Images[1].Reference }))
}
