package antigravity

import (
	"database/sql"
	"encoding/json/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestAntigravityCLIReadPaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "read.trajectory.json")
	mustWrite(t, path, []byte(`{"steps":[{"type":"CORTEX_STEP_TYPE_PLANNER_RESPONSE","plannerResponse":{"toolCalls":[
        {"id":"read","name":"read_file","argumentsJson":"{\"Path\":\"\\\"/w/a.go\\\"\",\"offset\":1,\"offset\":2}"},
        {"id":"view","name":"view_file","argumentsJson":"{\"AbsolutePathURI\":\"file:///w/a%20b.go\"}"},
        {"id":"win_uri","name":"view_file","argumentsJson":"{\"AbsolutePathURI\":\"file:///c%3A/w/win.go\"}"},
        {"id":"win_path","name":"read_file","argumentsJson":"{\"Path\":\"C:\\\\w\\\\back.go\"}"}
    ]}}]}`))
	result, err := parseAntigravityCLITrajectory(path, nil)
	require.NoError(t, err)
	require.Len(t, result.messages, 1)
	msg := result.messages[0]
	require.Len(t, msg.ToolCalls, 4)
	assert.Equal(t, "/w/a.go", msg.ToolCalls[0].FilePath)
	assert.Equal(t, "/w/a b.go", msg.ToolCalls[1].FilePath)
	assert.Equal(t, `c:\w\win.go`, msg.ToolCalls[2].FilePath)
	assert.Equal(t, `C:\w\back.go`, msg.ToolCalls[3].FilePath)
	assert.Equal(t, "[Read: a.go]\n[Read: a%20b.go]\n[Read: win.go]\n[Read: back.go]", msg.Content)
}

// TestDecodeAntigravityStepBodies pins how each gemini_coder.Step body
// becomes a message.
func TestDecodeAntigravityStepBodies(t *testing.T) {
	read := agTestToolCall{id: "call_read", name: "read_file", args: `{"Path":"/w/a.go"}`}
	tests := []struct {
		name    string
		kind    int
		payload []byte
		want    parser.ParsedMessage
		wantNo  bool
	}{
		{
			name:    "user input",
			kind:    14,
			payload: agTestUserStep(1779000000, "  fix the build  "),
			want:    parser.ParsedMessage{Role: parser.RoleUser, Content: "fix the build", DialogueText: new("fix the build")},
		},
		{
			name:    "planner reply with thinking",
			kind:    15,
			payload: agTestPlannerStep(1779000000, "Done.", "Checked the log."),
			want: parser.ParsedMessage{
				Role: parser.RoleAssistant, Content: "Done.", DialogueText: new("Done."),
				ThinkingText: "Checked the log.", HasThinking: true,
			},
		},
		{
			name:    "planner thinking only has empty dialogue",
			kind:    15,
			payload: agTestPlannerStep(1779000000, "", "Checked the log."),
			want: parser.ParsedMessage{
				Role: parser.RoleAssistant, Content: "", DialogueText: new(""),
				ThinkingText: "Checked the log.", HasThinking: true,
			},
		},
		{
			name:    "planner whitespace response with thinking has empty dialogue",
			kind:    15,
			payload: agTestPlannerStep(1779000000, "  \n", "Checked the log."),
			want: parser.ParsedMessage{
				Role: parser.RoleAssistant, Content: "  \n", DialogueText: new(""),
				ThinkingText: "Checked the log.", HasThinking: true,
			},
		},
		{
			name:    "planner that only calls a tool shows the call header",
			kind:    15,
			payload: agTestPlannerStep(1779000000, "", "", read),
			want: parser.ParsedMessage{
				Role: parser.RoleAssistant, Content: "[Read: a.go]", DialogueText: new(""), HasToolUse: true,
				ToolCalls: []parser.ParsedToolCall{{
					ToolUseID: "call_read", ToolName: "read_file", Category: "Read",
					InputJSON: `{"Path":"/w/a.go"}`, FilePath: "/w/a.go", Rendering: "[Read: a.go]",
				}},
			},
		},
		{
			name: "tool output becomes the result of its call",
			kind: 132,
			payload: agTestToolStep(1779000000, read,
				"Created At: 2026-11-30T20:43:42Z\nCompleted At: 2026-11-30T20:43:43Z\npackage a"),
			want: parser.ParsedMessage{
				Role: parser.RoleUser, DialogueText: new(""),
				ToolResults: []parser.ParsedToolResult{{
					ToolUseID: "call_read", ContentRaw: `"package a"`, ContentLength: 9,
				}},
			},
		},
		{
			name:    "tool output keeps a leading label that is not a timestamp",
			kind:    132,
			payload: agTestToolStep(1779000000, read, "Created At: application record"),
			want: parser.ParsedMessage{
				Role: parser.RoleUser, DialogueText: new(""),
				ToolResults: []parser.ParsedToolResult{{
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
			want:    parser.ParsedMessage{Role: parser.RoleUser, IsSystem: true, Content: "Individual quota reached."},
		},
		{
			name:    "system message is a system row",
			kind:    101,
			payload: agTestSystemStep(1779000000, "task finished\x00"),
			want:    parser.ParsedMessage{Role: parser.RoleUser, IsSystem: true, Content: "task finished�"},
		},
		{
			name: "compaction checkpoint is a system row with its summary",
			kind: 23,
			payload: agTestStep(23, 1779000000, nil, testkit.ProtoField{Num: 30, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB([]testkit.ProtoField{
				// captured_user_requests (30) holds CapturedUserRequest.text (1).
				{Num: 30, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte("fix the build")}})},
				{Num: 30, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte("then ship it")}})},
				{Num: 5, Wire: parser.PbWireBytes, Bytes: []byte("The build was fixed.")},
			})}),
			want: parser.ParsedMessage{
				Role: parser.RoleUser, IsSystem: true,
				Content: "[Checkpoint]\nUser Requests: fix the build, then ship it\nThe build was fixed.",
			},
		},
		{
			name: "slash command before the prompt text is written as /name",
			kind: 14,
			payload: agTestStep(14, 1779000000, nil, testkit.ProtoField{Num: 19, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB([]testkit.ProtoField{
				{Num: 3, Wire: parser.PbWireBytes, Bytes: agTestSlashItem("plan")},
				{Num: 3, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte(" Summarize calc.py")}})},
				{Num: 3, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte("<runtime_info>harness</runtime_info>")}})},
			})}),
			want: parser.ParsedMessage{Role: parser.RoleUser, Content: "/plan Summarize calc.py", DialogueText: new("/plan Summarize calc.py")},
		},
		{
			name: "prompt text around quotes is kept whole",
			kind: 14,
			payload: agTestPromptStep(1779000000, "Rename @[Quote] to total, and drop @[Quote] entirely",
				agTestTextItem("Rename "), agTestQuoteItem("subtotal"), agTestTextItem(" to total, and drop "),
				agTestQuoteItem("the retry loop"), agTestTextItem(" entirely")),
			want: parser.ParsedMessage{Role: parser.RoleUser, Content: "Rename @[Quote] to total, and drop @[Quote] entirely", DialogueText: new("Rename @[Quote] to total, and drop @[Quote] entirely")},
		},
		{
			name: "prompt that opens with a quote keeps its marker",
			kind: 14,
			payload: agTestPromptStep(1779000000, "@[Quote] why?",
				agTestQuoteItem("subtotal"), agTestTextItem(" why?")),
			want: parser.ParsedMessage{Role: parser.RoleUser, Content: "@[Quote] why?", DialogueText: new("@[Quote] why?")},
		},
		{
			name: "text after a slash command inside the prompt is kept",
			kind: 14,
			payload: agTestPromptStep(1779000000, "First run /plan on calc.py",
				agTestTextItem("First run "), agTestSlashItem("plan"), agTestTextItem(" on calc.py")),
			want: parser.ParsedMessage{Role: parser.RoleUser, Content: "First run /plan on calc.py", DialogueText: new("First run /plan on calc.py")},
		},
		{
			name: "prompt text around quotes after a leading slash command is kept",
			kind: 14,
			payload: agTestPromptStep(1779000000, "/plan @[Quote] fix this and @[Quote] too",
				agTestSlashItem("plan"), agTestTextItem(" "), agTestQuoteItem("subtotal"),
				agTestTextItem(" fix this and "), agTestQuoteItem("the retry loop"), agTestTextItem(" too")),
			want: parser.ParsedMessage{
				Role: parser.RoleUser, Content: "/plan @[Quote] fix this and @[Quote] too",
				DialogueText: new("/plan @[Quote] fix this and @[Quote] too"),
			},
		},
		{
			name: "block that T3 Code appends is dropped",
			kind: 14,
			payload: agTestPromptStep(1779000000, "Fix the tests then /commit"+agTestT3Block,
				agTestTextItem("Fix the tests then "), agTestSlashItem("commit"), agTestTextItem(agTestT3Block)),
			want: parser.ParsedMessage{Role: parser.RoleUser, Content: "Fix the tests then /commit", DialogueText: new("Fix the tests then /commit")},
		},
		{
			name: "block that T3 Code appends to a lone slash command is dropped",
			kind: 14,
			payload: agTestPromptStep(1779000000, "/plan "+agTestT3Block,
				agTestSlashItem("plan"), agTestTextItem(" "), agTestTextItem(agTestT3Block)),
			want: parser.ParsedMessage{Role: parser.RoleUser, Content: "/plan", DialogueText: new("/plan")},
		},
		{
			name: "attachments after a request that T3 Code wraps are dropped",
			kind: 14,
			payload: agTestPromptStep(1779000000, agTestT3Request+"@[/tmp/note.txt]"+agTestT3Block,
				agTestTextItem(agTestT3Request), agTestFileItem("file:///tmp/note.txt"), agTestTextItem(agTestT3Block)),
			want: parser.ParsedMessage{Role: parser.RoleUser, Content: agTestT3Request, DialogueText: new(agTestT3Request)},
		},
		{
			name: "attachments after a wrapped request with app context are dropped",
			kind: 14,
			payload: agTestPromptStep(1779000000, agTestT3Context+agTestT3Request+"@[/tmp/note.txt]"+agTestT3Block,
				agTestTextItem(agTestT3Context), agTestTextItem(agTestT3Request), agTestFileItem("file:///tmp/note.txt"), agTestTextItem(agTestT3Block)),
			want: parser.ParsedMessage{Role: parser.RoleUser, Content: agTestT3Context + agTestT3Request, DialogueText: new(agTestT3Context + agTestT3Request)},
		},
		{
			name: "text the user typed after quoting a wrapped request is kept",
			kind: 14,
			payload: agTestPromptStep(1779000000, agTestT3Request+"@[Quote] why?",
				agTestTextItem(agTestT3Request), agTestQuoteItem("subtotal"), agTestTextItem(" why?")),
			want: parser.ParsedMessage{Role: parser.RoleUser, Content: agTestT3Request + "@[Quote] why?", DialogueText: new(agTestT3Request + "@[Quote] why?")},
		},
		{
			name: "tag the user typed after a quote is kept",
			kind: 14,
			payload: agTestPromptStep(1779000000, "Explain @[Quote]<runtime_info> is what?",
				agTestTextItem("Explain "), agTestQuoteItem("subtotal"), agTestTextItem("<runtime_info> is what?")),
			want: parser.ParsedMessage{
				Role: parser.RoleUser, Content: "Explain @[Quote]<runtime_info> is what?",
				DialogueText: new("Explain @[Quote]<runtime_info> is what?"),
			},
		},
		{
			name: "block the user typed after a quote is kept",
			kind: 14,
			payload: agTestPromptStep(1779000000, "@[Quote]<runtime_info>example</runtime_info>\nExplain this block",
				agTestQuoteItem("subtotal"), agTestTextItem("<runtime_info>example</runtime_info>\nExplain this block")),
			want: parser.ParsedMessage{
				Role: parser.RoleUser, Content: "@[Quote]<runtime_info>example</runtime_info>\nExplain this block",
				DialogueText: new("@[Quote]<runtime_info>example</runtime_info>\nExplain this block"),
			},
		},
		{
			name:    "body this decoder does not read has nothing to show",
			kind:    8,
			payload: agTestStep(8, 1779000000, nil, testkit.ProtoField{Num: 41, Wire: parser.PbWireBytes, Bytes: []byte("x")}),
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
			got.AntigravityTypedPrompt = false
			assert.Equal(t, want, got)
		})
	}
}

// agTestT3Block is the text item that T3 Code appends to a prompt.
const agTestT3Block = "<runtime_info>In case you're asked: you are running in T3 Code through the Antigravity harness.</runtime_info>\n\n<pull_request_linking>\nlinks\n</pull_request_linking>"

// agTestT3Context is a text item with app context that T3 Code sends before a request.
const agTestT3Context = `<external_browser updated_at="2026-12-29T10:00:00Z">Open tab: example.com</external_browser>`

// agTestT3Request is the text item in which T3 Code wraps a request. The
// request lists its attachments.
const agTestT3Request = "<user_request>\nSummarize this\n\n[Attached file \"note.txt\" is saved at: /tmp/note.txt]\n</user_request>\n\n<t3_code_instructions>\nInstructions\n\n[T3 Code 0123456789abcdef]\n</t3_code_instructions>"

// agTestPromptStep is a user_input step whose user_response is response and
// whose items are the given TextOrScopeItem messages.
func agTestPromptStep(sec uint64, response string, items ...[]byte) []byte {
	input := []testkit.ProtoField{{Num: 2, Wire: parser.PbWireBytes, Bytes: []byte(response)}}
	for _, item := range items {
		input = append(input, testkit.ProtoField{Num: 3, Wire: parser.PbWireBytes, Bytes: item})
	}
	return agTestStep(14, sec, nil, testkit.ProtoField{Num: 19, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB(input)})
}

// agTestTextItem is a TextOrScopeItem holding text.
func agTestTextItem(text string) []byte {
	return parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte(text)}})
}

// agTestQuoteItem is a TextOrScopeItem holding a quoted passage: a text_block
// scope item with its content (1) and label (3).
func agTestQuoteItem(quoted string) []byte {
	block := parsertest.EncodePB([]testkit.ProtoField{
		{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte(quoted)},
		{Num: 3, Wire: parser.PbWireBytes, Bytes: []byte("Quote")},
	})
	scope := parsertest.EncodePB([]testkit.ProtoField{{Num: 11, Wire: parser.PbWireBytes, Bytes: block}})
	return parsertest.EncodePB([]testkit.ProtoField{{Num: 2, Wire: parser.PbWireBytes, Bytes: scope}})
}

// agTestFileItem is a TextOrScopeItem holding a linked file: a file scope
// item (1) with its URI (9).
func agTestFileItem(uri string) []byte {
	file := parsertest.EncodePB([]testkit.ProtoField{{Num: 9, Wire: parser.PbWireBytes, Bytes: []byte(uri)}})
	scope := parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: file}})
	return parsertest.EncodePB([]testkit.ProtoField{{Num: 2, Wire: parser.PbWireBytes, Bytes: scope}})
}

// agTestSlashItem is a TextOrScopeItem holding slash command name.
func agTestSlashItem(name string) []byte {
	info := parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: []byte(name)}})
	slash := parsertest.EncodePB([]testkit.ProtoField{{Num: 1, Wire: parser.PbWireBytes, Bytes: info}})
	scope := parsertest.EncodePB([]testkit.ProtoField{{Num: 27, Wire: parser.PbWireBytes, Bytes: slash}})
	return parsertest.EncodePB([]testkit.ProtoField{{Num: 2, Wire: parser.PbWireBytes, Bytes: scope}})
}

// TestAntigravityDBRestoresClearedToolCalls pins that a planner step that
// lost its tool_calls when Antigravity cleared it gets each call back from
// the tool step that ran it, so the output still pairs with a call.
func TestAntigravityDBRestoresClearedToolCalls(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	id := "eeee5555-ffff-0000-1111-222222222222"
	mustMkdir(t, filepath.Join(root, "conversations"))
	path := filepath.Join(root, "conversations", id+".db")
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	createAntigravityStepTables(t, db)
	run := agTestToolCall{id: "call_run", name: "run_command", args: `{"CommandLine":"go test ./..."}`}
	read := agTestToolCall{id: "call_read", name: "read_file", args: `{"Path":"/w/a.go"}`}
	for _, step := range []struct {
		idx, kind int
		payload   []byte
	}{
		{0, 14, agTestUserStep(1779000000, "run the tests")},
		// A cleared planner keeps its thinking but not its tool_calls.
		{1, 15, agTestPlannerStep(1779000010, "", "Run them.")},
		{2, 132, agTestToolStep(1779000020, run, "ok")},
		// A completely cleared planner has neither prose nor thinking left.
		{3, 15, agTestStep(15, 1779000025, nil)},
		{4, 132, agTestToolStep(1779000027, read, "package a")},
		{5, 15, agTestPlannerStep(1779000030, "All tests pass.", "")},
	} {
		testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
			step.idx, step.kind, step.payload)
	}
	require.NoError(t, db.Close())

	sess, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
	require.NoError(t, err)
	require.Len(t, msgs, 6)
	assert.Equal(t, parser.TranscriptFidelityFull, sess.TranscriptFidelity)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, new("run the tests"), msgs[0].DialogueText)
	planner := msgs[1]
	assert.Equal(t, parser.RoleAssistant, planner.Role)
	assert.Equal(t, "Run them.", planner.ThinkingText)
	assert.Equal(t, new(""), planner.DialogueText)
	require.Len(t, planner.ToolCalls, 1)
	assert.Equal(t, "call_run", planner.ToolCalls[0].ToolUseID)
	assert.Equal(t, "run_command", planner.ToolCalls[0].ToolName)
	assert.Equal(t, planner.ToolCalls[0].Rendering, planner.Content)
	require.Len(t, msgs[2].ToolResults, 1)
	assert.Equal(t, "call_run", msgs[2].ToolResults[0].ToolUseID)
	assert.Equal(t, new(""), msgs[2].DialogueText)
	assert.Equal(t, parser.RoleAssistant, msgs[3].Role)
	assert.Equal(t, new(""), msgs[3].DialogueText)
	require.Len(t, msgs[3].ToolCalls, 1)
	assert.Equal(t, "call_read", msgs[3].ToolCalls[0].ToolUseID)
	assert.Equal(t, "All tests pass.", msgs[5].Content)
	assert.Equal(t, new("All tests pass."), msgs[5].DialogueText)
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
			fields, err := parser.AgProtoParse(payload)
			require.NoError(t, err)
			kind, _ := parser.AgProtoFind(fields, 1)
			testkit.MustExec(t, db, `INSERT INTO steps (idx, step_type, step_payload) VALUES (?, ?, ?)`,
				idx, kind.Varint, payload)
		}
	}
}

// TestAntigravityDBFillsClearedStepsFromBrainTranscript pins that steps whose
// content Antigravity cleared from the database take it from the brain
// transcript line with the same step_index, while content the database holds
// stays as decoded.
func TestAntigravityDBFillsClearedStepsFromBrainTranscript(t *testing.T) {
	t.Parallel()
	const id = "eeee6666-ffff-0000-1111-222222222222"
	run := agTestToolCall{id: "call_run", name: "run_command", args: `{"CommandLine":"make"}`}
	// A cleared generic step keeps its call but not its output.
	clearedOutput := agTestStep(132, 1779000020,
		[]testkit.ProtoField{{Num: 4, Wire: parser.PbWireBytes, Bytes: run.encode()}},
		testkit.ProtoField{Num: 140, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB([]testkit.ProtoField{
			{Num: 2, Wire: parser.PbWireBytes, Bytes: parsertest.EncodePB([]testkit.ProtoField{{Num: 3, Wire: parser.PbWireBytes, Bytes: []byte{0x08, 0x01}}})},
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
	assert.Equal(t, parser.TranscriptFidelityFull, sess.TranscriptFidelity)
	require.Len(t, msgs, 5)
	require.Len(t, msgs[2].ToolResults, 1)
	assert.Equal(t, "call_run", msgs[2].ToolResults[0].ToolUseID)
	assert.Equal(t, "ok: built", msgs[2].ToolResults[0].DecodedContent())
	assert.True(t, msgs[3].IsSystem)
	assert.Equal(t, "task finished", msgs[3].Content)
	assert.Equal(t, "Built.", msgs[4].Content, "database text wins over the brain copy")
	assert.Equal(t, "Make succeeded.", msgs[4].ThinkingText)
}

func TestAntigravityDBFillsTypedToolOutput(t *testing.T) {
	t.Parallel()
	const id = "eeee8888-ffff-0000-1111-222222222222"
	view := agTestToolCall{id: "call_view", name: "view_file", args: `{"AbsolutePath":"/w/a.go"}`}
	steps := agTestInsertSteps(
		agTestUserStep(1779000000, "show a.go"),
		agTestPlannerStep(1779000010, "", "", view),
		// A typed VIEW_FILE body (field 41 here) the decoder does not read.
		agTestStep(8, 1779000020,
			[]testkit.ProtoField{{Num: 4, Wire: parser.PbWireBytes, Bytes: view.encode()}},
			testkit.ProtoField{Num: 41, Wire: parser.PbWireBytes, Bytes: []byte("package a")}),
	)
	transcript := agTestBrainLine(t, map[string]any{"step_index": 2, "source": "MODEL", "type": "VIEW_FILE", "content": "brain: package a"})

	path := antigravityCLIBrainFixture{setupDB: steps, transcript: transcript}.write(t, id)
	_, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
	require.NoError(t, err)
	assert.Equal(t, "brain: package a", agTestToolResultText(msgs, "call_view"))
}

// TestMergeAntigravityDBHistoryKeepsSystemRowsAndToolResults pins that history
// prompts line up with user turns only, so a system row or a tool result is
// never taken for a prompt and overwritten. Each case has as many database
// user-role rows as history prompts, which is when history used to be copied
// onto them by position.
func TestMergeAntigravityDBHistoryKeepsSystemRowsAndToolResults(t *testing.T) {
	prompt := parser.ParsedMessage{Role: parser.RoleUser, Content: "first prompt", AntigravityTypedPrompt: true}
	history := []parser.ParsedMessage{
		{Role: parser.RoleUser, Content: "first prompt"},
		{Role: parser.RoleUser, Content: "second prompt"},
	}
	tests := []struct {
		name  string
		other parser.ParsedMessage
	}{
		{
			name:  "quota error",
			other: parser.ParsedMessage{Role: parser.RoleUser, IsSystem: true, Content: "Individual quota reached."},
		},
		{
			name:  "tool result",
			other: parser.ParsedMessage{Role: parser.RoleUser, ToolResults: []parser.ParsedToolResult{{ToolUseID: "call", ContentRaw: `"ok"`}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeAntigravityDBHistoryMessages([]parser.ParsedMessage{prompt, tt.other}, history)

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
	t.Parallel()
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
	require.Greater(t, len(msgs), 1)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "call_first", msgs[1].ToolCalls[0].ToolUseID)
}

// agTestParsers runs a scenario through both Antigravity providers, which
// share the database decode and brain transcript fill but select sources in
// their own code.
var agTestParsers = []struct {
	name  string
	parse func(t *testing.T, path string) ([]parser.ParsedMessage, error)
}{
	{"cli", func(t *testing.T, path string) ([]parser.ParsedMessage, error) {
		t.Helper()
		_, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
		return msgs, err
	}},
	{"ide", func(t *testing.T, path string) ([]parser.ParsedMessage, error) {
		t.Helper()
		_, msgs, _, err := parseAntigravityTestSession(t, path, "", "m")
		return msgs, err
	}},
}

// agTestToolResultText returns the output stored for call id, if any.
func agTestToolResultText(msgs []parser.ParsedMessage, id string) string {
	for _, m := range msgs {
		for _, r := range m.ToolResults {
			if r.ToolUseID == id {
				return r.DecodedContent()
			}
		}
	}
	return ""
}

func TestAntigravityProvidersSelectSources(t *testing.T) {
	const id = "eeeecccc-ffff-0000-1111-222222222222"
	view := agTestToolCall{id: "call_view", name: "view_file", args: `{"AbsolutePath":"/w/a.go"}`}
	brainOutput := agTestBrainLine(t, map[string]any{"step_index": 2, "source": "MODEL", "type": "VIEW_FILE", "content": "brain: package a"})
	tests := []struct {
		name       string
		third      []byte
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

func TestAntigravityDialogueTextAcrossPaths(t *testing.T) {
	t.Run("cli db normalizes user request envelope and keeps brain artifact dialogue", func(t *testing.T) {
		const id = "eeeeaaaa-ffff-0000-1111-222222222222"
		wrapped := "<USER_REQUEST>\nFix the visible export\n</USER_REQUEST>\n<ADDITIONAL_METADATA>ignored</ADDITIONAL_METADATA>"
		path := antigravityCLIBrainFixture{
			setupDB: agTestInsertSteps(
				agTestUserStep(1779000000, wrapped),
				agTestPlannerStep(1779000010, "", "Private plan"),
				agTestPlannerStep(1779000020, "Updated the parser.", "Checked tests"),
				agTestSystemStep(1779000030, "System notice"),
			),
		}.write(t, id)
		root := filepath.Dir(filepath.Dir(path))
		mustMkdir(t, filepath.Join(root, "brain", id))
		mustWrite(t, filepath.Join(root, "brain", id, "plan.md"), []byte("# Plan\nShip it"))

		_, msgs, err := parseAntigravityCLITestSession(t, path, "", "m")
		require.NoError(t, err)
		require.Len(t, msgs, 5)
		// Brain artifact has zero timestamp so it sorts before dated steps.
		assert.Equal(t, "[plan.md]\n# Plan\nShip it", msgs[0].Content)
		assert.Equal(t, new("[plan.md]\n# Plan\nShip it"), msgs[0].DialogueText)
		assert.Equal(t, "Fix the visible export", msgs[1].Content)
		assert.Equal(t, new("Fix the visible export"), msgs[1].DialogueText)
		assert.Equal(t, new(""), msgs[2].DialogueText)
		assert.Equal(t, new("Updated the parser."), msgs[3].DialogueText)
		assert.True(t, msgs[4].IsSystem)
		assert.Nil(t, msgs[4].DialogueText)
	})

	t.Run("cli history merge updates dialogue text on replaced prompt", func(t *testing.T) {
		dbMsgs := []parser.ParsedMessage{{
			Role:         parser.RoleUser,
			Content:      "raw fallback",
			DialogueText: new("raw fallback"),
		}}
		history := []parser.ParsedMessage{{
			Role:         parser.RoleUser,
			Content:      "actual prompt",
			DialogueText: new("actual prompt"),
		}}
		merged := mergeAntigravityDBHistoryMessages(dbMsgs, history)
		require.Len(t, merged, 1)
		assert.Equal(t, "actual prompt", merged[0].Content)
		assert.Equal(t, new("actual prompt"), merged[0].DialogueText)
	})

	t.Run("trajectory sidecar classifies dialogue across step types", func(t *testing.T) {
		const id = "eeeebbbb-ffff-0000-1111-222222222222"
		root := t.TempDir()
		convDir := filepath.Join(root, "conversations")
		mustMkdir(t, convDir)
		pbPath := filepath.Join(convDir, id+".pb")
		mustWrite(t, pbPath, []byte("encrypted-placeholder"))
		sidecarPath := filepath.Join(convDir, id+".trajectory.json")
		mustWrite(t, sidecarPath, []byte(`{
			"steps": [
				{
					"type": "CORTEX_STEP_TYPE_USER_INPUT",
					"metadata": {"createdAt": "2026-05-20T10:00:00Z"},
					"userInput": {"userResponse": "<USER_REQUEST>\nSummarize diff\n</USER_REQUEST><ADDITIONAL_METADATA>meta</ADDITIONAL_METADATA>"}
				},
				{
					"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
					"metadata": {"createdAt": "2026-05-20T10:00:01Z"},
					"plannerResponse": {"thinking": "Inspecting git diff", "response": "", "toolCalls": [{"id": "tc-1", "name": "run_command", "argumentsJson": "{\"CommandLine\":\"git diff\"}"}]}
				},
				{
					"type": "CORTEX_STEP_TYPE_RUN_COMMAND",
					"metadata": {"createdAt": "2026-05-20T10:00:02Z", "executionId": "tc-1"},
					"runCommand": {"combinedOutput": "diff --git a/a.go b/a.go"}
				},
				{
					"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
					"metadata": {"createdAt": "2026-05-20T10:00:03Z"},
					"plannerResponse": {"thinking": "Thinking only", "response": ""}
				},
				{
					"type": "CORTEX_STEP_TYPE_SYSTEM_MESSAGE",
					"metadata": {"createdAt": "2026-05-20T10:00:04Z"},
					"systemMessage": {"message": "System banner"}
				},
				{
					"type": "CORTEX_STEP_TYPE_CHECKPOINT",
					"metadata": {"createdAt": "2026-05-20T10:00:05Z"},
					"checkpoint": {"sessionSummary": "Compacted state"}
				},
				{
					"type": "CORTEX_STEP_TYPE_PLANNER_RESPONSE",
					"metadata": {"createdAt": "2026-05-20T10:00:06Z"},
					"plannerResponse": {"thinking": "Ready to reply", "response": "One file changed."}
				}
			]
		}`))

		_, msgs, err := parseAntigravityCLITestSession(t, pbPath, "", "m")
		require.NoError(t, err)
		require.Len(t, msgs, 7)
		assert.Equal(t, new("Summarize diff"), msgs[0].DialogueText)
		assert.Equal(t, new(""), msgs[1].DialogueText)
		assert.Equal(t, new(""), msgs[2].DialogueText)
		require.Len(t, msgs[2].ToolResults, 1)
		assert.Equal(t, new(""), msgs[3].DialogueText)
		assert.True(t, msgs[4].IsSystem)
		assert.Nil(t, msgs[4].DialogueText)
		assert.True(t, msgs[5].IsSystem)
		assert.Nil(t, msgs[5].DialogueText)
		assert.Equal(t, new("One file changed."), msgs[6].DialogueText)
	})

	t.Run("ide db with brain artifact and brain transcript fallback populates dialogue", func(t *testing.T) {
		const id = "eeeef111-ffff-0000-1111-222222222222"
		path := antigravityCLIBrainFixture{
			setupDB: agTestInsertSteps(
				agTestUserStep(1779000000, "Explain the change"),
				agTestPlannerStep(1779000010, "", "Let me inspect"),
				agTestPlannerStep(1779000020, "It populates dialogue.", "Done thinking"),
				agTestErrorStep(1779000030, "Quota reached."),
			),
		}.write(t, id)
		root := filepath.Dir(filepath.Dir(path))
		mustMkdir(t, filepath.Join(root, "brain", id))
		mustWrite(t, filepath.Join(root, "brain", id, "plan.md"), []byte("# Plan\nVerify IDE"))

		_, msgs, _, err := parseAntigravityTestSession(t, path, "", "m")
		require.NoError(t, err)
		require.Len(t, msgs, 5)
		assert.Equal(t, new("[plan.md]\n# Plan\nVerify IDE"), msgs[0].DialogueText)
		assert.Equal(t, new("Explain the change"), msgs[1].DialogueText)
		assert.Equal(t, new(""), msgs[2].DialogueText)
		assert.Equal(t, new("It populates dialogue."), msgs[3].DialogueText)
		assert.True(t, msgs[4].IsSystem)
		assert.Nil(t, msgs[4].DialogueText)
	})

	t.Run("legacy pb history and brain artifact fallback populates dialogue", func(t *testing.T) {
		const id = "eeeef000-ffff-0000-1111-222222222222"
		root := t.TempDir()
		convDir := filepath.Join(root, "conversations")
		mustMkdir(t, convDir)
		pbPath := filepath.Join(convDir, id+".pb")
		mustWrite(t, pbPath, []byte("encrypted-placeholder"))
		mustWrite(t, filepath.Join(root, "history.jsonl"), []byte(`{"conversationId":"`+id+`","workspace":"/tmp/proj","timestamp":1779000000000,"display":"legacy prompt"}`+"\n"))
		mustMkdir(t, filepath.Join(root, "brain", id))
		mustWrite(t, filepath.Join(root, "brain", id, "task.md"), []byte("# Tasks\n- Verify export"))

		_, msgs, err := parseAntigravityCLITestSession(t, pbPath, "", "m")
		require.NoError(t, err)
		require.Len(t, msgs, 2)
		assert.Equal(t, new("[task.md]\n# Tasks\n- Verify export"), msgs[0].DialogueText)
		assert.Equal(t, new("legacy prompt"), msgs[1].DialogueText)
	})
}
