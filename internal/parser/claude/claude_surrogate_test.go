package claude

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeSidecarDoesNotNormalizeDamagedToolUseID(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "sess-1.jsonl")
	sidecarDir := filepath.Join(dir, "sess-1", "tool-results")
	require.NoError(t, os.MkdirAll(sidecarDir, 0o755))
	sidecarPath := filepath.Join(sidecarDir, "out.txt")
	require.NoError(t, os.WriteFile(sidecarPath, []byte("secret-bytes"), 0o644))

	assistantLine := `{"type":"assistant","uuid":"u1","sessionId":"sess-1","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"c-\ud83d","name":"Read","input":{"\ud83d":1,"\ud83e":2}}]}}` + "\n"
	userLine := `{"type":"user","uuid":"u2","parentUuid":"u1","sessionId":"sess-1","timestamp":"2026-01-01T00:00:02Z","toolUseResult":{"persistedOutputPath":"` + sidecarPath + `"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c-` + "\xff" + `","content":"<persisted-output>Output too large. Full output saved to: ` + sidecarPath + `</persisted-output>"}]}}` + "\n"
	require.NoError(t, os.WriteFile(sessionPath, []byte(assistantLine+userLine), 0o644))

	results, err := parseClaudeSession(sessionPath, "proj", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)

	var foundCall bool
	for _, msg := range results[0].Messages {
		for _, tc := range msg.ToolCalls {
			foundCall = true
			assert.True(t, jsontext.Value(tc.InputJSON).IsValid(), "InputJSON must be valid JSON: %s", tc.InputJSON)
		}
		for _, tr := range msg.ToolResults {
			// Raw 0xff must NOT have been normalized to U+FFFD to match c-\ud83d,
			// and the saved sidecar output must NOT have been attached.
			assert.NotEqual(t, "c-\ufffd", tr.ToolUseID)
			assert.NotContains(t, tr.ContentRaw, "secret-bytes")
			assert.NotContains(t, tr.ContentText, "secret-bytes")
		}
	}
	assert.True(t, foundCall)
}

func TestClaudeStopHookSummaryRejectsDamagedUUID(t *testing.T) {
	t.Parallel()

	line1 := `{"type":"system","subtype":"stop_hook_summary","uuid":"u-\ud83d","toolUseID":"tool-1","stopReason":"blocked","preventedContinuation":true}`
	line2 := `{"type":"system","subtype":"stop_hook_summary","uuid":"u-\ud83e","toolUseID":"tool-2","stopReason":"blocked","preventedContinuation":true}`

	_, ok1 := extractClaudeHookAttachment(line1, true)
	_, ok2 := extractClaudeHookAttachment(line2, true)
	assert.False(t, ok1)
	assert.False(t, ok2)
}
