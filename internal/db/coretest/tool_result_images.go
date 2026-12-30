package coretest

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func AssertOffloadedImage(t *testing.T, content, dir string) {
	t.Helper()

	var blocks []struct {
		Ref string `json:"image_ref"`
	}
	require.NoError(t, json.Unmarshal([]byte(content), &blocks))
	var ref string
	for _, block := range blocks {
		if block.Ref != "" {
			ref = block.Ref
		}
	}
	require.True(t, strings.HasPrefix(ref, "asset://"), content)
	body, err := os.ReadFile(filepath.Join(dir, strings.TrimPrefix(ref, "asset://")))
	require.NoError(t, err)
	assert.Equal(t, []byte{0, 1, 2}, body)
}

func TestImageMessage(sessionID string) db.Message {
	content := TestInlineImageContent()
	return db.Message{
		SessionID: sessionID,
		Ordinal:   0,
		Role:      "assistant",
		Content:   "answer",
		ToolCalls: []db.ToolCall{{
			ToolName:      "Read",
			Category:      "Read",
			ToolUseID:     "call-1",
			ResultContent: content,
			ResultEvents: []db.ToolResultEvent{{
				ToolUseID: "call-1",
				Source:    "tool",
				Status:    "completed",
				Content:   content,
			}},
		}},
	}
}

func TestInlineImageContent() string {
	return `[{"type":"text","text":"before"},{"type":"input_image","image_url":"data:image/png;base64,AAEC"},{"type":"text","text":"after"}]`
}
