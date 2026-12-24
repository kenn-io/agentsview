package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/parser/providers"
)

// uploadedSplitResponseLines builds one Claude response whose usage is
// repeated across assistant records separated by a tool result: the same
// shape as TestClaudeSplitResponseUsageCountsOnce, which sums to 465.
func uploadedSplitResponseLines(t *testing.T, sessionID string) string {
	t.Helper()
	type record struct {
		kind, messageID string
		output          int
	}
	records := []record{
		{kind: "prompt"},
		{kind: "thinking", messageID: "msg_split", output: 460},
		{kind: "tool_a", messageID: "msg_split", output: 460},
		{kind: "result"},
		{kind: "tool_b", messageID: "msg_split", output: 460},
		{kind: "text", messageID: "msg_final", output: 5},
	}
	var out []byte
	parent := ""
	for i, r := range records {
		uuid := "c4000000-0000-4000-8000-00010100000" + string(rune('0'+i))
		line := map[string]any{
			"sessionId": sessionID, "cwd": "/synthetic/project",
			"isSidechain": false, "uuid": uuid,
			"timestamp": "2026-01-10T11:00:0" + string(rune('0'+i)) + "Z",
		}
		if parent != "" {
			line["parentUuid"] = parent
		}
		parent = uuid
		switch r.kind {
		case "prompt":
			line["type"] = "user"
			line["message"] = map[string]any{"role": "user", "content": "Synthetic prompt"}
		case "result":
			line["type"] = "user"
			line["message"] = map[string]any{"role": "user", "content": []any{map[string]any{
				"type": "tool_result", "tool_use_id": "toolu_a", "content": "Synthetic",
			}}}
		default:
			var block map[string]any
			switch r.kind {
			case "thinking":
				block = map[string]any{"type": "thinking", "thinking": "Synthetic", "signature": "sig"}
			case "tool_a", "tool_b":
				id := "toolu_" + r.kind[len("tool_"):]
				block = map[string]any{
					"type": "tool_use", "id": id, "name": "Synthetic",
					"input": map[string]any{"text": id},
				}
			default:
				block = map[string]any{"type": "text", "text": "Synthetic"}
			}
			line["type"] = "assistant"
			line["message"] = map[string]any{
				"role": "assistant", "id": r.messageID, "model": "claude-sonnet-4-6",
				"content": []any{block},
				"usage": map[string]any{
					"input_tokens": 2, "output_tokens": r.output,
					"cache_creation_input_tokens": 100,
					"cache_read_input_tokens":     1000,
				},
			}
		}
		encoded, err := json.Marshal(line)
		require.NoError(t, err)
		out = append(out, encoded...)
		out = append(out, '\n')
	}
	return string(out)
}

// TestUploadedSplitResponseReportsCountedTotal checks that an upload is
// stored at the current data version, so the split-response dedupe already
// applied to the uploaded total is not applied a second time when read.
func TestUploadedSplitResponseReportsCountedTotal(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const sessionID = "c4000000-0000-4000-8000-000101000000"
	path := filepath.Join(root, sessionID+".jsonl")
	log := uploadedSplitResponseLines(t, sessionID)
	require.NoError(t, os.WriteFile(path, []byte(log), 0o600))
	provider, ok := providers.New(parser.AgentClaude, parser.ProviderConfig{})
	require.True(t, ok)
	parsed, err := provider.(claude.ClaudeUploadParser).ParseUploadedTranscript(
		t.Context(), path, "project", "local",
	)
	require.NoError(t, err)
	require.Len(t, parsed, 1)

	write := mustUploadWrite(t, parsed[0].Session, parsed[0].Messages)

	database := dbtest.OpenTestDB(t)
	result, err := database.WriteSessionBatchContext(
		t.Context(), []db.SessionBatchWrite{write},
	)
	require.NoError(t, err)
	require.Empty(t, result.Errors)

	usage, err := database.GetSessionUsage(t.Context(), sessionID, false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 465, usage.TotalOutputTokens,
		"uploaded split response must report its counted total once")
	assert.Equal(t, db.CurrentDataVersion(), write.DataVersion)
}
