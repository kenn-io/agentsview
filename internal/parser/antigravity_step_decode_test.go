package parser

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDecodeAntigravityStepBodies pins how each gemini_coder.Step body
// becomes a message.
func TestDecodeAntigravityStepBodies(t *testing.T) {
	read := agTestToolCall{id: "call_read", name: "read_file", args: `{"Path":"/w/a.go"}`}
	tests := []struct {
		name    string
		kind    int
		payload []byte
		want    ParsedMessage
		wantNo  bool
	}{
		{
			name:    "user input",
			kind:    14,
			payload: agTestUserStep(1779000000, "  fix the build  "),
			want:    ParsedMessage{Role: RoleUser, Content: "fix the build"},
		},
		{
			name:    "planner reply with thinking",
			kind:    15,
			payload: agTestPlannerStep(1779000000, "Done.", "Checked the log."),
			want: ParsedMessage{
				Role: RoleAssistant, Content: "Done.",
				ThinkingText: "Checked the log.", HasThinking: true,
			},
		},
		{
			name:    "planner that only calls a tool shows the call header",
			kind:    15,
			payload: agTestPlannerStep(1779000000, "", "", read),
			want: ParsedMessage{
				Role: RoleAssistant, Content: "[Read: read_file]", HasToolUse: true,
				ToolCalls: []ParsedToolCall{{
					ToolUseID: "call_read", ToolName: "read_file", Category: "Read",
					InputJSON: `{"Path":"/w/a.go"}`, Rendering: "[Read: read_file]",
				}},
			},
		},
		{
			name: "tool output becomes the result of its call",
			kind: 132,
			payload: agTestToolStep(1779000000, read,
				"Created At: 2026-11-30T20:43:42Z\nCompleted At: 2026-11-30T20:43:43Z\npackage a"),
			want: ParsedMessage{
				Role: RoleUser,
				ToolResults: []ParsedToolResult{{
					ToolUseID: "call_read", ContentRaw: `"package a"`, ContentLength: 9,
				}},
			},
		},
		{
			name:    "tool output keeps a leading label that is not a timestamp",
			kind:    132,
			payload: agTestToolStep(1779000000, read, "Created At: application record"),
			want: ParsedMessage{
				Role: RoleUser,
				ToolResults: []ParsedToolResult{{
					ToolUseID:     "call_read",
					ContentRaw:    `"Created At: application record"`,
					ContentLength: 30,
				}},
			},
		},
		{
			name:    "error message is a system row",
			kind:    17,
			payload: agTestErrorStep(1779000000, "Individual quota reached."),
			want:    ParsedMessage{Role: RoleUser, IsSystem: true, Content: "Individual quota reached."},
		},
		{
			name:    "system message is a system row",
			kind:    101,
			payload: agTestSystemStep(1779000000, "task finished\x00"),
			want:    ParsedMessage{Role: RoleUser, IsSystem: true, Content: "task finished�"},
		},
		{
			name:    "step without a known body has nothing to show",
			kind:    23,
			payload: agTestStep(23, 1779000000, nil),
			wantNo:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := decodeAntigravityStep(4, tt.kind, tt.payload)
			if tt.wantNo {
				assert.False(t, ok)
				return
			}
			require.True(t, ok)
			want := tt.want
			want.Timestamp = time.Unix(1779000000, 0)
			want.ContentLength = len(want.Content)
			got.antigravityTypedPrompt = false
			assert.Equal(t, want, got)
		})
	}
}

// TestAntigravityDBRestoresClearedToolCalls pins that a planner step that
// lost its tool_calls when Antigravity cleared it gets each call back from
// the tool step that ran it, so the output still pairs with a call.
func TestAntigravityDBRestoresClearedToolCalls(t *testing.T) {
	root := t.TempDir()
	id := "eeee5555-ffff-0000-1111-222222222222"
	mustMkdir(t, filepath.Join(root, "conversations"))
	path := filepath.Join(root, "conversations", id+".db")
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	createAntigravityStepTables(t, db)
	run := agTestToolCall{id: "call_run", name: "run_command", args: `{"CommandLine":"go test ./..."}`}
	for _, step := range []struct {
		idx, kind int
		payload   []byte
	}{
		{0, 14, agTestUserStep(1779000000, "run the tests")},
		// A cleared planner keeps its thinking but not its tool_calls.
		{1, 15, agTestPlannerStep(1779000010, "", "Run them.")},
		{2, 132, agTestToolStep(1779000020, run, "ok")},
		{3, 15, agTestPlannerStep(1779000030, "All tests pass.", "")},
	} {
		mustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			step.idx, step.kind, step.payload)
	}
	require.NoError(t, db.Close())

	sess, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
	require.NoError(t, err)
	require.Len(t, msgs, 4)
	assert.Equal(t, TranscriptFidelityFull, sess.TranscriptFidelity)
	assert.Equal(t, 1, sess.UserMessageCount)
	planner := msgs[1]
	assert.Equal(t, RoleAssistant, planner.Role)
	assert.Equal(t, "Run them.", planner.ThinkingText)
	require.Len(t, planner.ToolCalls, 1)
	assert.Equal(t, "call_run", planner.ToolCalls[0].ToolUseID)
	assert.Equal(t, "run_command", planner.ToolCalls[0].ToolName)
	assert.Equal(t, planner.ToolCalls[0].Rendering, planner.Content)
	require.Len(t, msgs[2].ToolResults, 1)
	assert.Equal(t, "call_run", msgs[2].ToolResults[0].ToolUseID)
	assert.Equal(t, "All tests pass.", msgs[3].Content)
}
