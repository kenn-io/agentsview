package parser

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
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
			name: "compaction checkpoint is a system row with its summary",
			kind: 23,
			payload: agTestStep(23, 1779000000, nil, pbField{num: 30, wire: pbWireBytes, bytes: encodePB([]pbField{
				// captured_user_requests (30) holds CapturedUserRequest.text (1).
				{num: 30, wire: pbWireBytes, bytes: encodePB([]pbField{{num: 1, wire: pbWireBytes, bytes: []byte("fix the build")}})},
				{num: 30, wire: pbWireBytes, bytes: encodePB([]pbField{{num: 1, wire: pbWireBytes, bytes: []byte("then ship it")}})},
				{num: 5, wire: pbWireBytes, bytes: []byte("The build was fixed.")},
			})}),
			want: ParsedMessage{
				Role: RoleUser, IsSystem: true,
				Content: "[Checkpoint]\nUser Requests: fix the build, then ship it\nThe build was fixed.",
			},
		},
		{
			name: "slash command before the prompt text is written as /name",
			kind: 14,
			payload: agTestStep(14, 1779000000, nil, pbField{num: 19, wire: pbWireBytes, bytes: encodePB([]pbField{
				{num: 3, wire: pbWireBytes, bytes: agTestSlashItem("plan")},
				{num: 3, wire: pbWireBytes, bytes: encodePB([]pbField{{num: 1, wire: pbWireBytes, bytes: []byte(" Summarize calc.py")}})},
				{num: 3, wire: pbWireBytes, bytes: encodePB([]pbField{{num: 1, wire: pbWireBytes, bytes: []byte("<runtime_info>harness</runtime_info>")}})},
			})}),
			want: ParsedMessage{Role: RoleUser, Content: "/plan Summarize calc.py"},
		},
		{
			name: "error step that ran a call becomes that call's result",
			kind: 17,
			payload: agTestStep(17, 1779000000,
				[]pbField{{num: 4, wire: pbWireBytes, bytes: read.encode()}},
				pbField{num: 24, wire: pbWireBytes, bytes: encodePB([]pbField{{num: 3, wire: pbWireBytes, bytes: encodePB([]pbField{
					{num: 1, wire: pbWireBytes, bytes: []byte("file does not exist")},
				})}})}),
			want: ParsedMessage{
				Role: RoleUser,
				ToolResults: []ParsedToolResult{{
					ToolUseID: "call_read", ContentRaw: `"file does not exist"`, ContentLength: 19,
				}},
			},
		},
		{
			name: "older checkpoint with deprecated user_requests",
			kind: 23,
			payload: agTestStep(23, 1779000000, nil, pbField{num: 30, wire: pbWireBytes, bytes: encodePB([]pbField{
				{num: 19, wire: pbWireBytes, bytes: []byte("fix the build")},
				{num: 5, wire: pbWireBytes, bytes: []byte("The build was fixed.")},
			})}),
			want: ParsedMessage{
				Role: RoleUser, IsSystem: true,
				Content: "[Checkpoint]\nUser Requests: fix the build\nThe build was fixed.",
			},
		},
		{
			name: "two slash commands are separated",
			kind: 14,
			payload: agTestStep(14, 1779000000, nil, pbField{num: 19, wire: pbWireBytes, bytes: encodePB([]pbField{
				{num: 3, wire: pbWireBytes, bytes: agTestSlashItem("plan")},
				{num: 3, wire: pbWireBytes, bytes: agTestSlashItem("compact")},
			})}),
			want: ParsedMessage{Role: RoleUser, Content: "/plan /compact"},
		},
		{
			name: "slash command is separated from text without leading space",
			kind: 14,
			payload: agTestStep(14, 1779000000, nil, pbField{num: 19, wire: pbWireBytes, bytes: encodePB([]pbField{
				{num: 3, wire: pbWireBytes, bytes: agTestSlashItem("plan")},
				{num: 3, wire: pbWireBytes, bytes: encodePB([]pbField{{num: 1, wire: pbWireBytes, bytes: []byte("Summarize calc.py")}})},
			})}),
			want: ParsedMessage{Role: RoleUser, Content: "/plan Summarize calc.py"},
		},
		{
			name: "bare slash command is the whole prompt",
			kind: 14,
			payload: agTestStep(14, 1779000000, nil, pbField{num: 19, wire: pbWireBytes, bytes: encodePB([]pbField{
				{num: 3, wire: pbWireBytes, bytes: agTestSlashItem("compact")},
			})}),
			want: ParsedMessage{Role: RoleUser, Content: "/compact"},
		},
		{
			name: "output of only timing lines falls through to the step error",
			kind: 132,
			payload: agTestStep(132, 1779000000,
				[]pbField{{num: 4, wire: pbWireBytes, bytes: read.encode()}},
				pbField{num: 140, wire: pbWireBytes, bytes: encodePB([]pbField{{num: 2, wire: pbWireBytes, bytes: encodePB([]pbField{
					{num: 1, wire: pbWireBytes, bytes: []byte("Created At: 2026-11-30T20:43:42Z\nCompleted At: 2026-11-30T20:43:43Z\n")},
				})}})},
				pbField{num: 31, wire: pbWireBytes, bytes: encodePB([]pbField{{num: 1, wire: pbWireBytes, bytes: []byte("command timed out")}})}),
			want: ParsedMessage{
				Role: RoleUser,
				ToolResults: []ParsedToolResult{{
					ToolUseID: "call_read", ContentRaw: `"command timed out"`, ContentLength: 17,
				}},
			},
		},
		{
			name:    "body this decoder does not read has nothing to show",
			kind:    8,
			payload: agTestStep(8, 1779000000, nil, pbField{num: 41, wire: pbWireBytes, bytes: []byte("x")}),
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

// agTestSlashItem is a TextOrScopeItem holding slash command name.
func agTestSlashItem(name string) []byte {
	info := encodePB([]pbField{{num: 1, wire: pbWireBytes, bytes: []byte(name)}})
	slash := encodePB([]pbField{{num: 1, wire: pbWireBytes, bytes: info}})
	scope := encodePB([]pbField{{num: 27, wire: pbWireBytes, bytes: slash}})
	return encodePB([]pbField{{num: 2, wire: pbWireBytes, bytes: scope}})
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

// agTestBrainLine is one brain transcript line.
func agTestBrainLine(t *testing.T, line map[string]any) string {
	t.Helper()
	data, err := json.Marshal(line)
	require.NoError(t, err)
	return string(data) + "\n"
}

// agTestInsertSteps writes step rows of the given kinds and payloads.
func agTestInsertSteps(rows ...[]byte) func(*testing.T, *sql.DB) {
	return func(t *testing.T, db *sql.DB) {
		t.Helper()
		for idx, payload := range rows {
			fields, err := agProtoParse(payload)
			require.NoError(t, err)
			kind, _ := agProtoFind(fields, 1)
			mustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
				idx, kind.Varint, payload)
		}
	}
}

// TestAntigravityDBFillsClearedStepsFromBrainTranscript pins that steps whose
// content Antigravity cleared from the database take it from the brain
// transcript line with the same step_index, while content the database holds
// stays as decoded.
func TestAntigravityDBFillsClearedStepsFromBrainTranscript(t *testing.T) {
	const id = "eeee6666-ffff-0000-1111-222222222222"
	run := agTestToolCall{id: "call_run", name: "run_command", args: `{"CommandLine":"make"}`}
	// A cleared generic step keeps its call but not its output.
	clearedOutput := agTestStep(132, 1779000020,
		[]pbField{{num: 4, wire: pbWireBytes, bytes: run.encode()}},
		pbField{num: 140, wire: pbWireBytes, bytes: encodePB([]pbField{
			{num: 2, wire: pbWireBytes, bytes: encodePB([]pbField{{num: 3, wire: pbWireBytes, bytes: []byte{0x08, 0x01}}})},
		})})
	path := antigravityCLIBrainFixture{
		setupDB: agTestInsertSteps(
			agTestUserStep(1779000000, "build it"),
			agTestPlannerStep(1779000010, "", "", run),
			clearedOutput,
			// A cleared system message has no body left.
			agTestStep(101, 1779000030, nil),
			agTestPlannerStep(1779000040, "Built.", ""),
		),
		transcript: agTestBrainLine(t, map[string]any{"step_index": 0, "source": "USER_EXPLICIT", "type": "USER_INPUT", "content": "build it"}) +
			agTestBrainLine(t, map[string]any{"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE", "tool_calls": []any{map[string]any{"name": "run_command", "args": map[string]any{}}}}) +
			agTestBrainLine(t, map[string]any{"step_index": 2, "source": "MODEL", "type": "GENERIC", "content": "Created At: 2026-05-17T06:40:20Z\nok: built"}) +
			agTestBrainLine(t, map[string]any{"step_index": 3, "source": "SYSTEM", "type": "SYSTEM_MESSAGE", "content": "task finished"}) +
			agTestBrainLine(t, map[string]any{"step_index": 4, "source": "MODEL", "type": "PLANNER_RESPONSE", "content": "brain copy of the reply", "thinking": "Make succeeded."}),
	}.write(t, id)

	sess, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
	require.NoError(t, err)
	assert.Equal(t, TranscriptFidelityFull, sess.TranscriptFidelity)
	require.Len(t, msgs, 5)
	require.Len(t, msgs[2].ToolResults, 1)
	assert.Equal(t, "call_run", msgs[2].ToolResults[0].ToolUseID)
	assert.Equal(t, "ok: built", msgs[2].ToolResults[0].DecodedContent())
	assert.True(t, msgs[3].IsSystem)
	assert.Equal(t, "task finished", msgs[3].Content)
	assert.Equal(t, "Built.", msgs[4].Content, "database text wins over the brain copy")
	assert.Equal(t, "Make succeeded.", msgs[4].ThinkingText)
}

// TestAntigravityDBUnreadToolStepSelection pins the sources for a database
// step whose body the decoder does not read, as older builds' typed tool
// steps are: a covering sidecar wins, and without one the brain transcript
// fills the step's output.
func TestAntigravityDBUnreadToolStepSelection(t *testing.T) {
	const id = "eeee8888-ffff-0000-1111-222222222222"
	view := agTestToolCall{id: "call_view", name: "view_file", args: `{"AbsolutePath":"/w/a.go"}`}
	steps := agTestInsertSteps(
		agTestUserStep(1779000000, "show a.go"),
		agTestPlannerStep(1779000010, "", "", view),
		// A typed VIEW_FILE body (field 41 here) the decoder does not read.
		agTestStep(8, 1779000020,
			[]pbField{{num: 4, wire: pbWireBytes, bytes: view.encode()}},
			pbField{num: 41, wire: pbWireBytes, bytes: []byte("package a")}),
	)
	const sidecar = `{"steps":[
		{"type":"CORTEX_STEP_TYPE_USER_INPUT","metadata":{"createdAt":"2026-05-17T06:40:00Z"},"userInput":{"userResponse":"show a.go"}},
		{"type":"CORTEX_STEP_TYPE_PLANNER_RESPONSE","metadata":{"createdAt":"2026-05-17T06:40:10Z"},"plannerResponse":{"toolCalls":[{"id":"call_view","name":"view_file","argumentsJson":"{}"}]}},
		{"type":"CORTEX_STEP_TYPE_VIEW_FILE","metadata":{"createdAt":"2026-05-17T06:40:20Z","executionId":"call_view"},"viewFile":{"content":"sidecar: package a"}}
	]}`
	transcript := agTestBrainLine(t, map[string]any{"step_index": 2, "source": "MODEL", "type": "VIEW_FILE", "content": "brain: package a"})

	t.Run("covering sidecar wins", func(t *testing.T) {
		path := antigravityCLIBrainFixture{setupDB: steps, sidecar: sidecar}.write(t, id)
		_, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
		require.NoError(t, err)
		assert.Equal(t, "sidecar: package a", agTestToolResultText(msgs, "call_view"))
	})
	t.Run("brain transcript fills the output", func(t *testing.T) {
		path := antigravityCLIBrainFixture{setupDB: steps, transcript: transcript}.write(t, id)
		_, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
		require.NoError(t, err)
		assert.Equal(t, "brain: package a", agTestToolResultText(msgs, "call_view"))
	})
	t.Run("without a copy the database is kept and retried", func(t *testing.T) {
		path := antigravityCLIBrainFixture{setupDB: steps}.write(t, id)
		sess, _, _, status, err := parseAntigravityCLITestSessionWithStatus(t, path, "", "m")
		require.NoError(t, err)
		assert.True(t, status.NeedsRetry)
		assert.Equal(t, TranscriptFidelitySummary, sess.TranscriptFidelity)
	})
}

// TestAntigravityDBClearedOutputUsesCoveringSidecar pins that a tool output
// Antigravity cleared from the database counts as missing: with no brain
// transcript line to fill it, a covering trajectory sidecar that still has the
// output wins over the empty database result.
func TestAntigravityDBClearedOutputUsesCoveringSidecar(t *testing.T) {
	const id = "eeeeaaaa-ffff-0000-1111-222222222222"
	view := agTestToolCall{id: "call_view", name: "view_file", args: `{"AbsolutePath":"/w/a.go"}`}
	path := antigravityCLIBrainFixture{
		setupDB: agTestInsertSteps(
			agTestUserStep(1779000000, "show a.go"),
			agTestPlannerStep(1779000010, "", "", view),
			agTestWithStatus(t, agTestToolStep(1779000020, view, ""), 5),
		),
		sidecar: `{"steps":[
			{"type":"CORTEX_STEP_TYPE_USER_INPUT","metadata":{"createdAt":"2026-05-17T06:40:00Z"},"userInput":{"userResponse":"show a.go"}},
			{"type":"CORTEX_STEP_TYPE_PLANNER_RESPONSE","metadata":{"createdAt":"2026-05-17T06:40:10Z"},"plannerResponse":{"toolCalls":[{"id":"call_view","name":"view_file","argumentsJson":"{}"}]}},
			{"type":"CORTEX_STEP_TYPE_VIEW_FILE","metadata":{"createdAt":"2026-05-17T06:40:20Z","executionId":"call_view"},"viewFile":{"content":"package a"}}
		]}`,
	}.write(t, id)

	_, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
	require.NoError(t, err)
	assert.Equal(t, "package a", agTestToolResultText(msgs, "call_view"))
}

// TestMergeAntigravityDBHistoryKeepsSystemRowsAndToolResults pins that history
// prompts line up with user turns only, so a system row or a tool result is
// never taken for a prompt and overwritten. Each case has as many database
// user-role rows as history prompts, which is when history used to be copied
// onto them by position.
func TestMergeAntigravityDBHistoryKeepsSystemRowsAndToolResults(t *testing.T) {
	prompt := ParsedMessage{Role: RoleUser, Content: "first prompt", antigravityTypedPrompt: true}
	history := []ParsedMessage{
		{Role: RoleUser, Content: "first prompt"},
		{Role: RoleUser, Content: "second prompt"},
	}
	tests := []struct {
		name  string
		other ParsedMessage
	}{
		{
			name:  "quota error",
			other: ParsedMessage{Role: RoleUser, IsSystem: true, Content: "Individual quota reached."},
		},
		{
			name:  "tool result",
			other: ParsedMessage{Role: RoleUser, ToolResults: []ParsedToolResult{{ToolUseID: "call", ContentRaw: `"ok"`}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeAntigravityDBHistoryMessages([]ParsedMessage{prompt, tt.other}, history)

			require.Len(t, got, 3)
			assert.Equal(t, "first prompt", got[0].Content)
			assert.Equal(t, tt.other.Content, got[1].Content)
			assert.Equal(t, tt.other.IsSystem, got[1].IsSystem)
			assert.Equal(t, tt.other.ToolResults, got[1].ToolResults)
			assert.Equal(t, "second prompt", got[2].Content)
			assert.False(t, got[2].IsSystem)
		})
	}
}

// TestAntigravityDBRestoresClearedToolCallsWithinTurn pins that a restored
// call never joins a planner step from an earlier turn.
func TestAntigravityDBRestoresClearedToolCallsWithinTurn(t *testing.T) {
	const id = "eeee9999-ffff-0000-1111-222222222222"
	first := agTestToolCall{id: "call_first", name: "run_command", args: `{"CommandLine":"a"}`}
	later := agTestToolCall{id: "call_later", name: "run_command", args: `{"CommandLine":"b"}`}
	path := antigravityCLIBrainFixture{
		setupDB: agTestInsertSteps(
			agTestUserStep(1779000000, "first turn"),
			agTestPlannerStep(1779000010, "Running a.", ""),
			agTestToolStep(1779000020, first, "a done"),
			agTestUserStep(1779000030, "second turn"),
			agTestToolStep(1779000040, later, "b done"),
		),
	}.write(t, id)

	_, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
	require.NoError(t, err)
	require.Len(t, msgs, 5)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "call_first", msgs[1].ToolCalls[0].ToolUseID)
	// The second turn has no planner, so its tool step shows its own call
	// beside the output rather than losing the output.
	orphan := msgs[4]
	assert.Equal(t, RoleAssistant, orphan.Role)
	require.Len(t, orphan.ToolCalls, 1)
	assert.Equal(t, "call_later", orphan.ToolCalls[0].ToolUseID)
	require.Len(t, orphan.ToolResults, 1)
	assert.Equal(t, "b done", orphan.ToolResults[0].DecodedContent())
}

// TestAntigravityDBClearedPlannerNeedsTranscript pins that a cleared planner
// is complete once its calls are restored and the brain transcript accounts
// for it, but not before: the database cannot tell thinking it cleared from
// thinking the turn never had, so without the transcript the session waits.
func TestAntigravityDBClearedPlannerNeedsTranscript(t *testing.T) {
	const id = "eeeebbbb-ffff-0000-1111-222222222222"
	run := agTestToolCall{id: "call_run", name: "run_command", args: `{"CommandLine":"make"}`}
	// A cleared planner: status CLEARED (5) and an empty planner_response.
	clearedPlanner := agTestWithStatus(t, agTestPlannerStep(1779000010, "", ""), 5)
	steps := agTestInsertSteps(
		agTestUserStep(1779000000, "build it"),
		clearedPlanner,
		agTestToolStep(1779000020, run, "built"),
	)
	tests := []struct {
		name       string
		transcript string
		wantRetry  bool
	}{
		{
			name: "transcript logs the planner with only its call",
			transcript: agTestBrainLine(t, map[string]any{
				"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE",
				"tool_calls": []any{map[string]any{"name": "run_command", "args": map[string]any{}}},
			}),
		},
		{name: "no transcript", wantRetry: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := antigravityCLIBrainFixture{setupDB: steps, transcript: tt.transcript}.write(t, id)
			_, msgs, _, status, err := parseAntigravityCLITestSessionWithStatus(t, path, "", "m")
			require.NoError(t, err)
			assert.Equal(t, tt.wantRetry, status.NeedsRetry)
			require.Len(t, msgs, 3)
			require.Len(t, msgs[1].ToolCalls, 1)
			assert.Equal(t, "call_run", msgs[1].ToolCalls[0].ToolUseID)
		})
	}
	t.Run("transcript lists fewer calls than the database restored", func(t *testing.T) {
		second := agTestToolCall{id: "call_two", name: "run_command", args: `{"CommandLine":"make test"}`}
		path := antigravityCLIBrainFixture{
			setupDB: agTestInsertSteps(
				agTestUserStep(1779000000, "build it"),
				clearedPlanner,
				agTestToolStep(1779000020, run, "built"),
				agTestToolStep(1779000030, second, "tested"),
			),
			transcript: agTestBrainLine(t, map[string]any{
				"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE",
				"tool_calls": []any{map[string]any{"name": "run_command", "args": map[string]any{}}},
			}),
		}.write(t, id)
		_, _, _, status, err := parseAntigravityCLITestSessionWithStatus(t, path, "", "m")
		require.NoError(t, err)
		assert.False(t, status.NeedsRetry, "the database shows every call the transcript recorded")
	})
	t.Run("cleared reply that kept its text but not its thinking", func(t *testing.T) {
		path := antigravityCLIBrainFixture{setupDB: agTestInsertSteps(
			agTestUserStep(1779000000, "build it"),
			agTestWithStatus(t, agTestPlannerStep(1779000010, "Built.", ""), 5),
		)}.write(t, id)
		_, _, _, status, err := parseAntigravityCLITestSessionWithStatus(t, path, "", "m")
		require.NoError(t, err)
		assert.True(t, status.NeedsRetry, "the database cannot tell cleared thinking from none")
	})
}

// TestAntigravityDBUnparsedPlannerStaysUnread pins that restoring a call onto
// a planner row whose payload does not parse does not make the row complete:
// its reply and thinking are still unknown, so a covering copy or a retry is
// still needed.
func TestAntigravityDBUnparsedPlannerStaysUnread(t *testing.T) {
	const id = "eeee1212-ffff-0000-1111-222222222222"
	run := agTestToolCall{id: "call_run", name: "run_command", args: `{"CommandLine":"make"}`}
	path := antigravityCLIBrainFixture{
		setupDB: func(t *testing.T, db *sql.DB) {
			t.Helper()
			mustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 14, ?)`,
				agTestUserStep(1779000000, "build it"))
			mustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (1, 15, X'ffffff')`)
			mustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (2, 132, ?)`,
				agTestToolStep(1779000020, run, "built"))
		},
	}.write(t, id)

	_, _, _, status, err := parseAntigravityCLITestSessionWithStatus(t, path, "", "m")
	require.NoError(t, err)
	assert.True(t, status.NeedsRetry)

	for _, content := range []string{"Building.", ""} {
		t.Run(fmt.Sprintf("transcript line %q gives the rebuilt turn its time and place", content), func(t *testing.T) {
			root := filepath.Dir(filepath.Dir(path))
			transcript := antigravityBrainTranscriptPath(root, id)
			mustMkdir(t, filepath.Dir(transcript))
			mustWrite(t, transcript, []byte(agTestBrainLine(t, map[string]any{
				"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE", "content": content,
				"created_at": "2026-05-17T06:40:10Z",
				"tool_calls": []any{map[string]any{"name": "run_command", "args": map[string]any{}}},
			})))
			_, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
			require.NoError(t, err)
			require.Len(t, msgs, 3)
			assert.Equal(t, "build it", msgs[0].Content)
			assert.Equal(t, RoleAssistant, msgs[1].Role)
			assert.False(t, msgs[1].Timestamp.IsZero())
		})
	}
}

// TestAntigravityBrainPlannerWithUnrestoredCallsStaysUnread pins that filling
// a planner from a transcript line that records calls the database could not
// restore shows the text but leaves the step missing those calls.
func TestAntigravityBrainPlannerWithUnrestoredCallsStaysUnread(t *testing.T) {
	const id = "eeee1313-ffff-0000-1111-222222222222"
	path := antigravityCLIBrainFixture{
		setupDB: func(t *testing.T, db *sql.DB) {
			t.Helper()
			mustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (0, 14, ?)`,
				agTestUserStep(1779000000, "build it"))
			mustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (1, 15, X'ffffff')`)
		},
		transcript: agTestBrainLine(t, map[string]any{"step_index": 0, "source": "USER_EXPLICIT", "type": "USER_INPUT", "content": "build it"}) +
			agTestBrainLine(t, map[string]any{
				"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE", "content": "Building.",
				"created_at": "2026-05-17T06:40:10Z",
				"tool_calls": []any{map[string]any{"name": "run_command", "args": map[string]any{}}},
			}),
	}.write(t, id)

	_, msgs, _, status, err := parseAntigravityCLITestSessionWithStatus(t, path, "", "m")
	require.NoError(t, err)
	assert.True(t, status.NeedsRetry)
	require.Len(t, msgs, 2)
	assert.Equal(t, "Building.", msgs[1].Content)
}

// agTestParsers runs a scenario through both Antigravity providers, which
// share the database decode and brain transcript fill but select sources in
// their own code.
var agTestParsers = []struct {
	name  string
	parse func(t *testing.T, path string) ([]ParsedMessage, error)
}{
	{"cli", func(t *testing.T, path string) ([]ParsedMessage, error) {
		t.Helper()
		_, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
		return msgs, err
	}},
	{"ide", func(t *testing.T, path string) ([]ParsedMessage, error) {
		t.Helper()
		_, msgs, _, err := parseAntigravityTestSession(t, path, "", "m")
		return msgs, err
	}},
}

// agTestToolResultText returns the output stored for call id, if any.
func agTestToolResultText(msgs []ParsedMessage, id string) string {
	for _, m := range msgs {
		for _, r := range m.ToolResults {
			if r.ToolUseID == id {
				return r.DecodedContent()
			}
		}
	}
	return ""
}

// TestAntigravityProvidersSelectSources pins the source rules both providers
// share: brain transcript fills, an unreadable transcript that is not needed,
// and a covering sidecar for steps nothing else could read.
func TestAntigravityProvidersSelectSources(t *testing.T) {
	const id = "eeeecccc-ffff-0000-1111-222222222222"
	view := agTestToolCall{id: "call_view", name: "view_file", args: `{"AbsolutePath":"/w/a.go"}`}
	coveringSidecar := `{"steps":[
		{"type":"CORTEX_STEP_TYPE_USER_INPUT","metadata":{"createdAt":"2026-05-17T06:40:00Z"},"userInput":{"userResponse":"show a.go"}},
		{"type":"CORTEX_STEP_TYPE_PLANNER_RESPONSE","metadata":{"createdAt":"2026-05-17T06:40:10Z"},"plannerResponse":{"toolCalls":[{"id":"call_view","name":"view_file","argumentsJson":"{}"}]}},
		{"type":"CORTEX_STEP_TYPE_VIEW_FILE","metadata":{"createdAt":"2026-05-17T06:40:20Z","executionId":"call_view"},"viewFile":{"content":"sidecar: package a"}}
	]}`
	brainOutput := agTestBrainLine(t, map[string]any{"step_index": 2, "source": "MODEL", "type": "VIEW_FILE", "content": "brain: package a"})
	tests := []struct {
		name       string
		third      []byte
		sidecar    string
		transcript string
		dirBrain   bool
		want       string
	}{
		{
			name:       "brain transcript fills an empty tool output",
			third:      agTestToolStep(1779000020, view, ""),
			transcript: brainOutput,
			want:       "brain: package a",
		},
		{
			name:     "unreadable brain transcript does not block the database",
			third:    agTestToolStep(1779000020, view, "db: package a"),
			dirBrain: true,
			want:     "db: package a",
		},
		{
			name: "covering sidecar wins for a typed body with no call",
			// An older typed body (field 41) and no metadata.tool_call: the
			// brain line can only be shown unpaired, so the step stays unread.
			third:      agTestStep(8, 1779000020, nil, pbField{num: 41, wire: pbWireBytes, bytes: []byte("package a")}),
			sidecar:    coveringSidecar,
			transcript: brainOutput,
			want:       "sidecar: package a",
		},
		{
			name: "shared custom_extensions field is not an unread body",
			third: append(agTestToolStep(1779000020, view, "db: package a"),
				encodePB([]pbField{{num: 158, wire: pbWireBytes, bytes: []byte{0x08, 0x01}}})...),
			sidecar: coveringSidecar,
			want:    "db: package a",
		},
	}
	for _, tt := range tests {
		for _, p := range agTestParsers {
			t.Run(tt.name+"/"+p.name, func(t *testing.T) {
				path := antigravityCLIBrainFixture{
					setupDB: agTestInsertSteps(
						agTestUserStep(1779000000, "show a.go"),
						agTestPlannerStep(1779000010, "", "", view),
						tt.third,
					),
					sidecar:    tt.sidecar,
					transcript: tt.transcript,
				}.write(t, id)
				if tt.dirBrain {
					mustMkdir(t, antigravityBrainTranscriptPath(filepath.Dir(filepath.Dir(path)), id))
				}
				msgs, err := p.parse(t, path)
				require.NoError(t, err)
				assert.Equal(t, tt.want, agTestToolResultText(msgs, "call_view"))
			})
		}
	}
}

// TestAntigravityFailsWhenNeededBrainTranscriptIsUnreadable pins that a
// brain transcript that must stand in for a database that yields nothing fails
// the parse in both providers, so the archived transcript is kept, rather than
// storing nothing.
func TestAntigravityFailsWhenNeededBrainTranscriptIsUnreadable(t *testing.T) {
	const id = "eeeedddd-ffff-0000-1111-222222222222"
	for _, p := range agTestParsers {
		t.Run(p.name, func(t *testing.T) {
			path := antigravityCLIBrainFixture{
				// A checkpoint step with no body: the database yields nothing.
				setupDB: agTestInsertSteps(agTestStep(23, 1779000000, nil)),
			}.write(t, id)
			mustMkdir(t, antigravityBrainTranscriptPath(filepath.Dir(filepath.Dir(path)), id))

			_, err := p.parse(t, path)
			require.Error(t, err)
		})
	}
}

// TestAntigravityBrainProseReplacesCallHeaders pins that when a planner the
// database left with only call headers takes its prose from the brain
// transcript, its calls stop carrying header renderings, since the prose,
// not the headers, is now the turn's text.
func TestAntigravityBrainProseReplacesCallHeaders(t *testing.T) {
	const id = "eeee1414-ffff-0000-1111-222222222222"
	run := agTestToolCall{id: "call_run", name: "run_command", args: `{"CommandLine":"make"}`}
	path := antigravityCLIBrainFixture{
		setupDB: agTestInsertSteps(
			agTestUserStep(1779000000, "build it"),
			agTestPlannerStep(1779000010, "", "", run),
			agTestToolStep(1779000020, run, "built"),
		),
		transcript: agTestBrainLine(t, map[string]any{
			"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE",
			"content": "Running make now.", "created_at": "2026-05-17T06:40:10Z",
			"tool_calls": []any{map[string]any{"name": "run_command", "args": map[string]any{}}},
		}),
	}.write(t, id)

	_, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
	require.NoError(t, err)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "Running make now.", msgs[1].Content)
	assert.Empty(t, msgs[1].ToolCalls[0].Rendering)
}

// TestAntigravityRestoredCallOnProseTurnHasNoRendering pins that a call put
// back on a planner step with prose carries no header rendering, since the
// prose, not the header, is the step's text.
func TestAntigravityRestoredCallOnProseTurnHasNoRendering(t *testing.T) {
	const id = "eeeeeeee-ffff-0000-1111-222222222222"
	run := agTestToolCall{id: "call_run", name: "run_command", args: `{"CommandLine":"make"}`}
	path := antigravityCLIBrainFixture{
		setupDB: agTestInsertSteps(
			agTestUserStep(1779000000, "build it"),
			agTestPlannerStep(1779000010, "Building now.", ""),
			agTestToolStep(1779000020, run, "built"),
		),
	}.write(t, id)

	_, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
	require.NoError(t, err)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "Building now.", msgs[1].Content)
	assert.Empty(t, msgs[1].ToolCalls[0].Rendering)
}

// agTestWithStatus rewrites a step payload's status (field 4).
func agTestWithStatus(t *testing.T, payload []byte, status uint64) []byte {
	t.Helper()
	fields, err := agProtoParse(payload)
	require.NoError(t, err)
	var out []pbField
	for _, f := range fields {
		if f.Number == 4 {
			out = append(out, pbField{num: 4, wire: pbWireVarint, varint: status})
			continue
		}
		out = append(out, pbField{num: f.Number, wire: f.Wire, varint: f.Varint, bytes: f.Bytes})
	}
	return encodePB(out)
}

// TestAntigravityIDEFailsWhenClearedContentHasNoSource pins that the IDE
// provider, which force-replaces stored messages and has no retry status,
// fails the parse rather than store a cleared tool output as empty when no
// brain transcript line or covering sidecar can supply it. The failure keeps
// the archived output.
func TestAntigravityIDEFailsWhenClearedContentHasNoSource(t *testing.T) {
	const id = "eeeeffff-ffff-0000-1111-222222222222"
	view := agTestToolCall{id: "call_view", name: "view_file", args: `{"AbsolutePath":"/w/a.go"}`}
	for _, unreadable := range []bool{false, true} {
		t.Run(fmt.Sprintf("unreadable brain transcript %v", unreadable), func(t *testing.T) {
			path := antigravityCLIBrainFixture{
				setupDB: agTestInsertSteps(
					agTestUserStep(1779000000, "show a.go"),
					agTestPlannerStep(1779000010, "", "", view),
					agTestWithStatus(t, agTestToolStep(1779000020, view, ""), 5),
				),
			}.write(t, id)
			if unreadable {
				mustMkdir(t, antigravityBrainTranscriptPath(filepath.Dir(filepath.Dir(path)), id))
			}
			_, _, _, err := parseAntigravityTestSession(t, path, "", "m")
			require.Error(t, err)
		})
	}
}

// TestAntigravitySidecarCheckpointReadsCapturedRequests pins that the
// trajectory sidecar reader shows the checkpoint requests current builds
// write to capturedUserRequests, as the database reader does.
func TestAntigravitySidecarCheckpointReadsCapturedRequests(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.trajectory.json")
	mustWrite(t, path, []byte(`{"steps":[{"type":"CORTEX_STEP_TYPE_CHECKPOINT",
		"metadata":{"createdAt":"2026-05-20T22:44:00Z"},
		"checkpoint":{"capturedUserRequests":[{"text":"fix the build"},{"text":"then ship it"}],
		"sessionSummary":"The build was fixed."}}]}`))

	res, err := parseAntigravityCLITrajectory(path, nil)
	require.NoError(t, err)
	require.Len(t, res.messages, 1)
	assert.Equal(t, "[Checkpoint]\nUser Requests: fix the build, then ship it\nThe build was fixed.",
		res.messages[0].Content)
}

// TestAntigravityClearedStepEdges pins three edges of waiting for cleared
// content: a transcript line that logs a tool's output as empty settles it;
// a cleared body no reader knows is not waited for; and an IDE database that
// yields nothing of its own, with no transcript to stand in, fails the parse
// so the archive keeps its content.
func TestAntigravityClearedStepEdges(t *testing.T) {
	const id = "eeee1515-ffff-0000-1111-222222222222"
	run := agTestToolCall{id: "call_run", name: "run_command", args: `{"CommandLine":"true"}`}
	clearedRun := agTestWithStatus(t, agTestToolStep(1779000020, run, ""), 5)

	t.Run("transcript logs the cleared output as empty", func(t *testing.T) {
		for _, content := range []string{"", "Created At: 2026-05-17T06:40:20Z\nCompleted At: 2026-05-17T06:40:21Z\n"} {
			path := antigravityCLIBrainFixture{
				setupDB: agTestInsertSteps(
					agTestUserStep(1779000000, "run true"),
					agTestPlannerStep(1779000010, "", "", run),
					clearedRun,
				),
				transcript: agTestBrainLine(t, map[string]any{"step_index": 2, "source": "MODEL", "type": "GENERIC", "status": "DONE", "content": content}),
			}.write(t, id)
			_, _, _, status, err := parseAntigravityCLITestSessionWithStatus(t, path, "", "m")
			require.NoError(t, err)
			assert.False(t, status.NeedsRetry)
			_, _, _, err = parseAntigravityTestSession(t, path, "", "m")
			require.NoError(t, err)
		}
	})
	t.Run("cleared typed tool body with a known call is waited for", func(t *testing.T) {
		view := agTestToolCall{id: "call_view", name: "view_file", args: `{"AbsolutePath":"/w/a.go"}`}
		path := antigravityCLIBrainFixture{
			setupDB: agTestInsertSteps(
				agTestUserStep(1779000000, "show a.go"),
				agTestPlannerStep(1779000010, "", "", view),
				agTestWithStatus(t, agTestStep(8, 1779000020,
					[]pbField{{num: 4, wire: pbWireBytes, bytes: view.encode()}},
					pbField{num: 41, wire: pbWireBytes, bytes: []byte("x")}), 5),
			),
		}.write(t, id)
		_, _, _, err := parseAntigravityTestSession(t, path, "", "m")
		require.Error(t, err)
	})
	t.Run("cleared body no reader knows is not waited for", func(t *testing.T) {
		path := antigravityCLIBrainFixture{
			setupDB: agTestInsertSteps(
				agTestUserStep(1779000000, "show a.go"),
				agTestPlannerStep(1779000010, "Done.", ""),
				agTestWithStatus(t, agTestStep(8, 1779000020, nil, pbField{num: 41, wire: pbWireBytes, bytes: []byte("x")}), 5),
			),
		}.write(t, id)
		_, msgs, _, err := parseAntigravityTestSession(t, path, "", "m")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
	})
	for _, tt := range []struct{ name, transcript string }{
		{name: "no transcript"},
		{
			name: "transcript without the cleared step",
			transcript: agTestBrainLine(t, map[string]any{
				"step_index": 0, "source": "USER_EXPLICIT", "type": "USER_INPUT",
				"content": "hello", "created_at": "2026-05-17T06:40:00Z",
			}),
		},
	} {
		t.Run("ide database with only cleared content and "+tt.name, func(t *testing.T) {
			path := antigravityCLIBrainFixture{
				setupDB: agTestInsertSteps(
					agTestWithStatus(t, agTestStep(14, 1779000000, nil), 5),
					agTestWithStatus(t, agTestStep(101, 1779000010, nil), 5),
				),
				transcript: tt.transcript,
			}.write(t, id)
			_, _, _, err := parseAntigravityTestSession(t, path, "", "m")
			require.Error(t, err)
		})
	}
}
