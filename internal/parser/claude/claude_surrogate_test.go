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
	userLine := `{"type":"user","uuid":"u2","parentUuid":"u1","sessionId":"sess-1","timestamp":"2026-01-01T00:00:02Z","toolUseResult":{"persistedOutputPath":"` + sidecarPath + `"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"c-` + "\xff" + `","content":"<persisted-output>\nOutput too large. Full output saved to: ` + sidecarPath + `\n</persisted-output>"}]}}` + "\n"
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

func TestClaudeSidecarDoesNotNormalizeDamagedPathsOrAgentIDs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "sess-path.jsonl")
	sidecarDir := filepath.Join(dir, "sess-path", "tool-results")
	require.NoError(t, os.MkdirAll(sidecarDir, 0o755))

	// Create an unrelated file whose name contains U+FFFD.
	unrelatedPath := filepath.Join(sidecarDir, "out-\ufffd.txt")
	require.NoError(t, os.WriteFile(unrelatedPath, []byte("unrelated-file-secret"), 0o644))
	// And a legitimate clean sidecar file.
	cleanPath := filepath.Join(sidecarDir, "clean.txt")
	require.NoError(t, os.WriteFile(cleanPath, []byte("clean-output"), 0o644))

	damagedPath := filepath.Join(sidecarDir, "out-\xff.txt")
	assistantLine := `{"type":"assistant","uuid":"u1","sessionId":"sess-path","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"Read","input":{}},{"type":"tool_use","id":"call-2","name":"Agent","input":{}}]}}` + "\n"
	userDamagedPath := `{"type":"user","uuid":"u2","parentUuid":"u1","sessionId":"sess-path","timestamp":"2026-01-01T00:00:02Z","toolUseResult":{"persistedOutputPath":"` + damagedPath + `"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","content":"<persisted-output>\nOutput too large. Full output saved to: ` + damagedPath + `\n</persisted-output>"}]}}` + "\n"
	userDamagedAgent := `{"type":"user","uuid":"u3","parentUuid":"u2","sessionId":"sess-path","timestamp":"2026-01-01T00:00:03Z","toolUseResult":{"agentId":"sub-` + "\xff" + `","persistedOutputPath":"` + cleanPath + `"},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-2","content":"<persisted-output>\nOutput too large. Full output saved to: ` + cleanPath + `\n</persisted-output>"}]}}` + "\n"
	require.NoError(t, os.WriteFile(sessionPath, []byte(assistantLine+userDamagedPath+userDamagedAgent), 0o644))

	results, err := parseClaudeSession(sessionPath, "proj", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)

	for _, msg := range results[0].Messages {
		for _, tc := range msg.ToolCalls {
			assert.NotEqual(t, "agent-sub-\ufffd", tc.SubagentSessionID)
		}
		for _, tr := range msg.ToolResults {
			assert.NotContains(t, tr.ContentRaw, "unrelated-file-secret")
			assert.NotContains(t, tr.ContentText, "unrelated-file-secret")
		}
	}
}

func TestClaudeSidecarDamagedSecondBlockDoesNotFallBackToFirstPath(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		damaged string
	}{
		{name: "raw invalid byte", damaged: "out-2-\xff.txt"},
		{name: "lone surrogate escape", damaged: `out-2-\ud83d.txt`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			sessionPath := filepath.Join(dir, "sess-two.jsonl")
			sidecarDir := filepath.Join(dir, "sess-two", "tool-results")
			require.NoError(t, os.MkdirAll(sidecarDir, 0o755))

			firstPath := filepath.Join(sidecarDir, "out-1.txt")
			require.NoError(t, os.WriteFile(firstPath, []byte("first-payload-only"), 0o644))
			damagedPath := filepath.Join(sidecarDir, tc.damaged)

			assistantLine := `{"type":"assistant","uuid":"u1","sessionId":"sess-two","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-1","name":"Read","input":{}},{"type":"tool_use","id":"call-2","name":"Read","input":{}}]}}` + "\n"
			userLine := `{"type":"user","uuid":"u2","parentUuid":"u1","sessionId":"sess-two","timestamp":"2026-01-01T00:00:02Z","toolUseResult":{"persistedOutputPath":"` + firstPath + `"},"message":{"role":"user","content":[` +
				`{"type":"tool_result","tool_use_id":"call-1","content":"<persisted-output>\nOutput too large. Full output saved to: ` + firstPath + `\n</persisted-output>"},` +
				`{"type":"tool_result","tool_use_id":"call-2","content":"<persisted-output>\nOutput too large. Full output saved to: ` + damagedPath + `\n</persisted-output>"}` +
				`]}}` + "\n"
			require.NoError(t, os.WriteFile(sessionPath, []byte(assistantLine+userLine), 0o644))

			results, err := parseClaudeSession(sessionPath, "proj", "local")
			require.NoError(t, err)
			require.Len(t, results, 1)

			byID := map[string]string{}
			for _, msg := range results[0].Messages {
				for _, tr := range msg.ToolResults {
					byID[tr.ToolUseID] = tr.ContentText
				}
			}
			assert.Contains(t, byID["call-1"], "first-payload-only")
			assert.NotContains(t, byID["call-2"], "first-payload-only", "damaged second block must not fall back to first block's persistedOutputPath")
		})
	}
}

func TestClaudeSidecarDamagedSecondLabelDoesNotFallBackToFirstPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		label string
	}{
		{name: "lone_surrogate_in_label", label: `Full output saved to\ud83d: `},
		{name: "raw_invalid_utf8_in_label", label: "Full output saved t\xff: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			sessionPath := filepath.Join(dir, "sess-label.jsonl")
			sidecarDir := filepath.Join(dir, "sess-label", "tool-results")
			require.NoError(t, os.MkdirAll(sidecarDir, 0o755))

			firstPath := filepath.Join(sidecarDir, "first.txt")
			secondPath := filepath.Join(sidecarDir, "second.txt")
			require.NoError(t, os.WriteFile(firstPath, []byte("first-payload-only"), 0o644))
			require.NoError(t, os.WriteFile(secondPath, []byte("second-payload"), 0o644))

			assistantLine := `{"type":"assistant","uuid":"a1","sessionId":"sess-label","timestamp":"2026-04-01T10:00:00Z","message":{"role":"assistant","model":"claude-sonnet-4-5","content":[` +
				`{"type":"tool_use","id":"call-1","name":"Bash","input":{"command":"one"}},` +
				`{"type":"tool_use","id":"call-2","name":"Bash","input":{"command":"two"}}` +
				`]}}` + "\n"
			userLine := `{"type":"user","uuid":"u1","parentUuid":"a1","sessionId":"sess-label","timestamp":"2026-04-01T10:00:01Z","toolUseResult":{"persistedOutputPath":"` + firstPath + `"},"message":{"role":"user","content":[` +
				`{"type":"tool_result","tool_use_id":"call-1","content":"<persisted-output>\nOutput too large. Full output saved to: ` + firstPath + `\n</persisted-output>"},` +
				`{"type":"tool_result","tool_use_id":"call-2","content":"<persisted-output>\nOutput too large. ` + tc.label + secondPath + `\n</persisted-output>"}` +
				`]}}` + "\n"
			require.NoError(t, os.WriteFile(sessionPath, []byte(assistantLine+userLine), 0o644))

			results, err := parseClaudeSession(sessionPath, "proj", "local")
			require.NoError(t, err)
			require.Len(t, results, 1)

			byID := map[string]string{}
			for _, msg := range results[0].Messages {
				for _, tr := range msg.ToolResults {
					byID[tr.ToolUseID] = tr.ContentText
				}
			}
			assert.Contains(t, byID["call-1"], "first-payload-only")
			assert.NotContains(t, byID["call-2"], "first-payload-only", "damaged second label must not inherit first block's persistedOutputPath")
		})
	}
}
