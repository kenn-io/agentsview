package friction

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestErrorGroupKeyKeepsSemanticFields(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, left, right string
		same              bool
	}{
		{"source coordinates", "src/item.ts(8,1): error TS2304: Cannot find name 'item'.", "src/item.ts(21,3): error TS2304: Cannot find name 'item'.", true},
		{"source filename", "src/item.ts:8:1: error TS2304: Cannot find name 'item'.", "src/other.ts:8:1: error TS2304: Cannot find name 'item'.", false},
		{"later diagnostics", "src/item.ts:8:1: error TS2304: missing\nmore A", "src/item.ts:21:3: error TS2304: missing\nmore B", false},
		{"incomplete diagnostic", "src/item.ts:8:1: error TS2304: ", "src/item.ts:21:3: error TS2304: ", false},
		{"same plain bytes", "Request failed", "Request failed", true},
		{"whitespace difference", "Request failed", "Request failed\n", false},
		{"url port", "failed GET https://example.test:8080/x", "failed GET https://example.test:8081/x", false},
		{"url query", "failed GET https://example.test/x?status=401", "failed GET https://example.test/x?status=503", false},
		{"ordinary absolute path", "missing /tmp/alpha/project", "missing /tmp/beta/project", false},
		{"placeholder lookalike", "src/item.ts:<position>: error TS2304: missing", "src/item.ts:8:1: error TS2304: missing", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			left := ErrorGroupKey("claude", "Bash", "tool_result", tt.left)
			right := ErrorGroupKey("claude", "Bash", "tool_result", tt.right)
			require.NotEmpty(t, left)
			require.NotEmpty(t, right)
			assert.Equal(t, tt.same, left == right)
		})
	}
}

func TestErrorGroupKeyOnlyMasksCodexPatchWallTime(t *testing.T) {
	t.Parallel()
	const left = "Exit code: 1\nWall time: 0.001 seconds\nOutput:\nFailed to apply patch"
	const right = "Exit code: 1\nWall time: 0.19 seconds\nOutput:\nFailed to apply patch"
	const source = "custom_tool_call_output"
	key := ErrorGroupKey("codex", "apply_patch", source, left)
	require.NotEmpty(t, key)
	assert.Equal(t, key, ErrorGroupKey("codex", "apply_patch", source, right))
	assert.NotEqual(t, key, ErrorGroupKey("codex", "apply_patch", source,
		"Exit code: 2\nWall time: 0.19 seconds\nOutput:\nFailed to apply patch"))
	assert.NotEqual(t, key, ErrorGroupKey("codex", "apply_patch", source, right+"; file is locked"))
	assert.NotEqual(t, ErrorGroupKey("codex", "apply_patch", "function_call_output", left),
		ErrorGroupKey("codex", "apply_patch", "function_call_output", right))
	assert.NotEqual(t, ErrorGroupKey("codex", "exec_command", source, left),
		ErrorGroupKey("codex", "exec_command", source, right))
	assert.Empty(t, ErrorGroupKey("codex", "apply_patch", source, "Exit code: 1\nWall time: 1 seconds\nOutput:\n"))
	assert.Empty(t, ErrorGroupKey("codex", "apply_patch", source, left+TruncatedMarker))
}

func TestCodexPatchStatus(t *testing.T) {
	t.Parallel()
	const custom = "custom_tool_call_output"
	const failed = "Exit code: 1\nWall time: 0.1 seconds\nOutput:\nFailed to write file"
	for _, tt := range []struct {
		name, tool, source, status, text, want string
	}{
		{"failed write", "apply_patch", custom, "completed", failed, "errored"},
		{"successful write", "apply_patch", custom, "completed", "Exit code: 0\nWall time: 0.1 seconds\nOutput:\nSuccess.", "completed"},
		{"provider status", "apply_patch", custom, "cancelled", failed, "cancelled"},
		{"no status", "apply_patch", custom, "", failed, ""},
		{"other tool", "exec", custom, "completed", failed, "completed"},
		{"other source", "apply_patch", "function_call_output", "completed", failed, "completed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, CodexPatchStatus(tt.tool, tt.source, tt.status, tt.text))
		})
	}
}
