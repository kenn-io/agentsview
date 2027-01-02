package vscode

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

const testVSCodeCopilotHardRecordLimit = 16 * 1024

func TestCopilotTerminalOversizedGap(t *testing.T) {
	var td vscodeCopilotToolData
	td.Output.Text = "a\x1b[999999999999999999999999Cb"
	assert.Equal(t, "a"+strings.Repeat(" ", 4096)+"b", td.terminalText())
}

func TestParseVSCodeCopilotSession(t *testing.T) {
	tests := []struct {
		name         string
		json         string
		wantNil      bool
		wantMessages int
		wantTitle    string
		wantAgent    parser.AgentType
		wantToolUse  bool
	}{
		{
			name:    "empty requests",
			json:    `{"version":3,"sessionId":"abc","requests":[]}`,
			wantNil: true,
		},
		{
			name: "single user+assistant turn",
			json: `{
				"version": 3,
				"sessionId": "test-123",
				"creationDate": 1755347684754,
				"lastMessageDate": 1755347728048,
				"customTitle": "Test session",
				"requests": [{
					"requestId": "req1",
					"message": {"text": "Hello world", "parts": []},
					"response": [
						{"value": "Hi there! ", "supportThemeIcons": false},
						{"value": "How can I help?", "supportThemeIcons": false}
					],
					"timestamp": 1755347728047,
					"modelId": "copilot/gpt-5"
				}]
			}`,
			wantMessages: 2,
			wantTitle:    "Hello world",
			wantAgent:    parser.AgentVSCodeCopilot,
		},
		{
			name: "with tool invocations",
			json: `{
				"version": 3,
				"sessionId": "tools-456",
				"creationDate": 1755347684754,
				"lastMessageDate": 1755347728048,
				"customTitle": "Tool session",
				"requests": [{
					"requestId": "req1",
					"message": {"text": "Read the file", "parts": []},
					"response": [
						{"value": "Reading the file... "},
						{"kind": "prepareToolInvocation", "toolName": "copilot_readFile"},
						{"kind": "toolInvocationSerialized", "toolId": "copilot_readFile", "toolCallId": "tc1", "isConfirmed": true, "isComplete": true},
						{"value": "Done reading."}
					],
					"timestamp": 1755347728047,
					"modelId": "copilot/gpt-5"
				}]
			}`,
			wantMessages: 2,
			wantToolUse:  true,
		},
		{
			name: "multiple requests",
			json: `{
				"version": 3,
				"sessionId": "multi-789",
				"creationDate": 1755340000000,
				"lastMessageDate": 1755350000000,
				"customTitle": "Multi turn",
				"requests": [
					{
						"requestId": "req1",
						"message": {"text": "First question"},
						"response": [{"value": "First answer"}],
						"timestamp": 1755340000000
					},
					{
						"requestId": "req2",
						"message": {"text": "Second question"},
						"response": [{"value": "Second answer"}],
						"timestamp": 1755350000000
					}
				]
			}`,
			wantMessages: 4,
			wantTitle:    "First question",
		},
		{
			name: "no user text uses customTitle",
			json: `{
				"version": 3,
				"sessionId": "notitle-000",
				"creationDate": 1755340000000,
				"lastMessageDate": 1755340000000,
				"customTitle": "Fallback Title",
				"requests": [{
					"requestId": "req1",
					"message": {"text": ""},
					"response": [{"value": "Some response"}],
					"timestamp": 1755340000000
				}]
			}`,
			wantMessages: 1,
			wantTitle:    "Fallback Title",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "test-session.json")
			require.NoError(t, os.WriteFile(
				path, []byte(tt.json), 0o644,
			))

			sess, msgs, err := parseVSCodeCopilotTestSession(t,
				path, "testproject", "local",
			)
			require.NoError(t, err)

			if tt.wantNil {
				assert.Nil(t, sess, "expected nil session")
				return
			}

			require.NotNil(t, sess, "expected non-nil session")

			assert.Len(t, msgs, tt.wantMessages, "messages")

			if tt.wantTitle != "" {
				assert.Equal(t, tt.wantTitle, sess.FirstMessage, "first message")
			}

			if tt.wantAgent != "" {
				assert.Equal(t, tt.wantAgent, sess.Agent, "agent")
			}

			assert.Equal(t, "testproject", sess.Project, "project")

			if tt.wantToolUse {
				found := false
				for _, m := range msgs {
					if m.HasToolUse {
						found = true
						break
					}
				}
				assert.True(t, found, "expected tool use in messages")
			}
		})
	}
}

func TestParseVSCodeCopilotSession_NonExistent(t *testing.T) {
	t.Parallel()
	sess, msgs, err := parseVSCodeCopilotTestSession(t,
		"/nonexistent/path.json", "proj", "local",
	)
	require.NoError(t, err, "expected nil error")
	assert.Nil(t, sess, "expected nil session for non-existent file")
	assert.Nil(t, msgs, "expected nil messages for non-existent file")
}

func TestParseVSCodeCopilotSession_MixedTextAndTools(t *testing.T) {
	t.Parallel()
	data := `{
		"version": 3,
		"sessionId": "mixed-001",
		"creationDate": 1755340000000,
		"lastMessageDate": 1755340000000,
		"customTitle": "Mixed content",
		"requests": [{
			"requestId": "req1",
			"message": {"text": "Read the file"},
			"response": [
				{"kind": "toolInvocationSerialized", "toolId": "copilot_readFile", "toolCallId": "tc1", "isConfirmed": true, "isComplete": true, "pastTenseMessage": {"value": "Read main.go, lines 1 to 50"}},
				{"value": "Here is the file content."}
			],
			"timestamp": 1755340000000
		}]
	}`

	dir := t.TempDir()
	path := filepath.Join(dir, "test.json")
	require.NoError(t, os.WriteFile(path, []byte(data), 0o644))

	sess, msgs, err := parseVSCodeCopilotTestSession(t, path, "proj", "local")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "Mixed content", sess.SessionName)
	assert.Equal(t, "Read the file", sess.FirstMessage)

	// Find assistant message
	var assistant *parser.ParsedMessage
	for i := range msgs {
		if msgs[i].Role == parser.RoleAssistant {
			assistant = &msgs[i]
			break
		}
	}
	require.NotNil(t, assistant, "no assistant message")

	assert.True(t, assistant.HasToolUse, "expected HasToolUse=true")

	// Content should include both tool markers and text
	assert.NotEmpty(t, assistant.Content, "expected non-empty content")

	// Tool calls should have InputJSON populated
	require.Len(t, assistant.ToolCalls, 1)
	tc := assistant.ToolCalls[0]
	assert.NotEmpty(t, tc.InputJSON, "expected non-empty InputJSON")
	assert.Equal(t, "Read", tc.Category, "category")
}

func TestParseVSCodeCopilotSession_TerminalToolData(t *testing.T) {
	t.Parallel()
	data := `{
		"version": 3,
		"sessionId": "term-001",
		"creationDate": 1755340000000,
		"lastMessageDate": 1755340000000,
		"customTitle": "Terminal session",
		"requests": [{
			"requestId": "req1",
			"message": {"text": "Run tests"},
			"response": [
				{"kind": "toolInvocationSerialized", "toolId": "copilot_runInTerminal", "toolCallId": "tc1", "isConfirmed": true, "isComplete": true, "invocationMessage": "Using \"Run In Terminal\"", "toolSpecificData": {"kind": "terminal", "language": "sh", "command": "npm test"}}
			],
			"timestamp": 1755340000000
		}]
	}`

	dir := t.TempDir()
	path := filepath.Join(dir, "test.json")
	require.NoError(t, os.WriteFile(path, []byte(data), 0o644))

	_, msgs, err := parseVSCodeCopilotTestSession(t, path, "proj", "local")
	require.NoError(t, err)

	var assistant *parser.ParsedMessage
	for i := range msgs {
		if msgs[i].Role == parser.RoleAssistant {
			assistant = &msgs[i]
			break
		}
	}
	require.NotNil(t, assistant, "no assistant message")

	require.Len(t, assistant.ToolCalls, 1)
	tc := assistant.ToolCalls[0]
	assert.Equal(t, "Bash", tc.Category, "category")
	assert.NotEmpty(t, tc.InputJSON, "expected non-empty InputJSON")

	// Content should include the command
	assert.Contains(t, assistant.Content, "npm test",
		"content should contain command, got: %s", assistant.Content)
}

func TestVSCodeCopilotInlineReferences(t *testing.T) {
	path := "../testdata/data-version-corpus/vscode-copilot/workspaceStorage/workspace-hash/chatSessions/links.json"
	sess, msgs, err := parseVSCodeCopilotTestSession(t, path, "project", "machine")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, msgs, 2)
	assert.Equal(t, "Call `load_config` before `config.py` is read.", msgs[1].Content)
}

func TestVSCodeCopilotInlineReferenceInCode(t *testing.T) {
	ref := jsontext.Value(`{"kind":"inlineReference","inlineReference":{"name":"load_config"}}`)
	text, _, _, err := parseVSCodeCopilotResponse([]jsontext.Value{
		[]byte("{\"value\":\"```py\\n\"}"),
		ref,
		[]byte("{\"value\":\"()\\n```\\nCall `\"}"),
		ref,
		[]byte("{\"value\":\"()` or \"}"),
		ref,
	})
	require.NoError(t, err)
	assert.Equal(t, "```py\nload_config()\n```\nCall `load_config()` or `load_config`", text)
}

func TestVSCodeCopilotInlineReferenceAfterStrayBacktick(t *testing.T) {
	text, _, _, err := parseVSCodeCopilotResponse([]jsontext.Value{
		[]byte("{\"value\":\"Press the ` key.\\n\\nOpen \"}"),
		[]byte(`{"kind":"inlineReference","inlineReference":{"path":"/src/__init__.py"}}`),
	})
	require.NoError(t, err)
	assert.Equal(t, "Press the ` key.\n\nOpen `/src/__init__.py`", text)
}

func TestVSCodeCopilotInlineReferenceWindowsPaths(t *testing.T) {
	text, _, _, err := parseVSCodeCopilotResponse([]jsontext.Value{
		[]byte(`{"kind":"inlineReference","inlineReference":{"uri":{"path":"/c:/src/config.py","fsPath":"c:\\src\\config.py"},"range":{"startLineNumber":2}}}`),
		[]byte(`{"value":" in "}`),
		[]byte(`{"kind":"inlineReference","inlineReference":{"path":"/c:/src/config.py","fsPath":"c:\\src\\config.py"}}`),
	})
	require.NoError(t, err)
	assert.Equal(t, "`config.py` in `c:\\src\\config.py`", text)
}

func TestVSCodeCopilotInvalidResponseNames(t *testing.T) {
	text, _, calls, err := parseVSCodeCopilotResponse([]jsontext.Value{
		[]byte(`{"value":"Read ","name":42}`),
		[]byte(`{"kind":"inlineReference","name":42,"inlineReference":{"path":"/src/a.py"}}`),
		[]byte(`{"value":" and "}`),
		[]byte(`{"kind":"inlineReference","inlineReference":{"name":{},"path":"/src/b.py"}}`),
		[]byte(`{"kind":"toolInvocationSerialized","name":42,"toolId":"copilot_readFile","toolCallId":"read"}`),
	})
	require.NoError(t, err)
	assert.Equal(t, "Read `/src/a.py` and `/src/b.py`", text)
	require.Len(t, calls, 1)
	assert.Equal(t, "copilot_readFile", calls[0].ToolName)
}

func TestVSCodeCopilotInlineReferenceLabels(t *testing.T) {
	text, _, _, err := parseVSCodeCopilotResponse([]jsontext.Value{
		[]byte(`{"kind":"inlineReference","name":"alias","inlineReference":{"name":"original","location":{"uri":{"path":"/src/config.py"}}}}`),
		[]byte(`{"value":" in "}`),
		[]byte(`{"kind":"inlineReference","inlineReference":{"external":"file:///src/config.py"}}`),
		[]byte(`{"value":" and "}`),
		[]byte(`{"kind":"inlineReference","inlineReference":{"path":"/test/config.py"}}`),
	})
	require.NoError(t, err)
	assert.Equal(t, "`alias` in `/src/config.py` and `/test/config.py`", text)
}

func TestParseVSCodeCopilotSession_VSCode132ResponseItems(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "vscode-132.jsonl")
	lines := []string{
		`{"kind":0,"v":{"version":3,"sessionId":"vscode-132","creationDate":1786000235709,"requests":[]}}`,
		`{"kind":2,"k":["requests"],"v":[{"requestId":"request-1","timestamp":1786000291425,"message":{"text":"Read test.txt and run its command."},"response":[{"value":"I'll read "},{"kind":"inlineReference","inlineReference":{"fsPath":"/workspace/test.txt","external":"file:///workspace/test.txt","path":"/workspace/test.txt","scheme":"file"}},{"value":" first. "},{"kind":"toolInvocationSerialized","pastTenseMessage":{"value":"Read instructions"},"isConfirmed":{"type":1},"isComplete":true,"toolCallId":"call-read-instructions","toolId":"copilot_readFile"},{"kind":"toolInvocationSerialized","pastTenseMessage":{"value":"Read test.txt"},"isConfirmed":{"type":1},"isComplete":true,"toolCallId":"call-read-test","toolId":"copilot_readFile"},{"kind":"inlineReference","inlineReference":{"fsPath":"/workspace/test.txt","external":"file:///workspace/test.txt","path":"/workspace/test.txt","scheme":"file"}},{"value":" contains the command."},{"kind":"toolInvocationSerialized","pastTenseMessage":{"value":"Running uname"},"isConfirmed":{"type":1},"isComplete":true,"toolSpecificData":{"kind":"terminal","commandLine":{"original":"uname -a","forDisplay":"uname -a"}},"toolCallId":"call-terminal","toolId":"run_in_terminal"},{"value":" Done."}],"modelId":"gpt-5.6-terra"}]}`,
	}
	require.NoError(t, os.WriteFile(
		path, []byte(strings.Join(lines, "\n")+"\n"), 0o644,
	))

	_, msgs, err := parseVSCodeCopilotTestSession(
		t, path, "project", "machine",
	)
	require.NoError(t, err)
	require.Len(t, msgs, 2, "user and assistant messages")

	assistant := msgs[1]
	assert.True(t, assistant.HasToolUse)
	require.Len(t, assistant.ToolCalls, 3)
	assert.Equal(t, []string{"copilot_readFile", "copilot_readFile", "run_in_terminal"},
		[]string{
			assistant.ToolCalls[0].ToolName,
			assistant.ToolCalls[1].ToolName,
			assistant.ToolCalls[2].ToolName,
		},
	)
	assert.JSONEq(t, `{"command":"uname -a","message":"Running uname"}`,
		assistant.ToolCalls[2].InputJSON,
	)
	assert.Contains(t, assistant.Content,
		"I'll read `/workspace/test.txt` first.",
	)
	assert.Contains(t, assistant.Content,
		"`/workspace/test.txt` contains the command.",
	)
}

func TestExtractProjectFromURI(t *testing.T) {
	tests := []struct {
		uri  string
		want string
	}{
		{"file:///Users/dev/projects/myapp", "myapp"},
		{"file:///home/user/code/repo", "repo"},
		{"file:///C:/Users/dev/projects/app", "app"},
		{"some-name", "some-name"},
		{"file:///home/me/My%20Project", "My Project"},
		{"file:///home/me/My%2520Project", "My%20Project"},
		{"file:///home/me/a+b", "a+b"},
		{"vscode-remote://ssh-remote%2Bbox/home/me/My%20Project", "My Project"},
	}
	for _, tt := range tests {
		t.Run(tt.uri, func(t *testing.T) {
			assert.Equal(t, tt.want, extractProjectFromURI(tt.uri),
				"extractProjectFromURI(%q)", tt.uri)
		})
	}
}

func TestReadVSCodeWorkspaceManifest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Valid workspace.json
	content := `{"folder":"file:///Users/dev/projects/agentsview"}`
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "workspace.json"),
		[]byte(content), 0o644,
	))

	assert.Equal(t, "agentsview", ReadVSCodeWorkspaceManifest(dir))

	// Non-existent dir
	assert.Empty(t, ReadVSCodeWorkspaceManifest("/nonexistent"))
}

func TestDiscoverVSCodeCopilotSessions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	// Create workspace structure
	hash := "abc123def456"
	chatDir := filepath.Join(
		root, "workspaceStorage", hash, "chatSessions",
	)
	require.NoError(t, os.MkdirAll(chatDir, 0o755))

	// workspace.json
	wsJSON := `{"folder":"file:///Users/dev/projects/myproject"}`
	wsPath := filepath.Join(
		root, "workspaceStorage", hash, "workspace.json",
	)
	require.NoError(t, os.WriteFile(wsPath, []byte(wsJSON), 0o644))

	// Chat session file
	sessionJSON := `{"version":3,"sessionId":"sess1","requests":[{"requestId":"r1","message":{"text":"hi"},"response":[{"value":"hello"}],"timestamp":1755340000000}]}`
	sessPath := filepath.Join(chatDir, "sess1.json")
	require.NoError(t, os.WriteFile(sessPath, []byte(sessionJSON), 0o644))

	// globalStorage/emptyWindowChatSessions
	globalDir := filepath.Join(
		root, "globalStorage", "emptyWindowChatSessions",
	)
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	globalPath := filepath.Join(globalDir, "global-sess.json")
	require.NoError(t, os.WriteFile(globalPath, []byte(sessionJSON), 0o644))

	files := discoverVSCodeCopilotTestSessions(t, root)

	require.Len(t, files, 2)

	// Check workspace session
	var wsFile, globalFile parser.DiscoveredFile
	for _, f := range files {
		switch f.Project {
		case "myproject":
			wsFile = f
		case "empty-window":
			globalFile = f
		}
	}

	assert.NotEmpty(t, wsFile.Path, "missing workspace session file")
	assert.Equal(t, parser.AgentVSCodeCopilot, wsFile.Agent, "agent")

	assert.NotEmpty(t, globalFile.Path, "missing global session file")
}

func TestNormalizeVSCodeToolName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"copilot_readFile", "read_file"},
		{"copilot_replaceString", "edit_file"},
		{"copilot_runCommand", "shell"},
		{"copilot_searchFiles", "grep"},
		{"copilot_listDir", "glob"},
		{"copilot_createFile", "create_file"},
		{"copilot_runInTerminal", "shell"},
		{"copilot_getTerminalOutput", "shell"},
		{"copilot_findTextInFiles", "grep"},
		{"copilot_findFiles", "glob"},
		{"copilot_listDirectory", "glob"},
		{"copilot_applyPatch", "edit_file"},
		{"copilot_multiReplaceString", "edit_file"},
		{"copilot_fetchWebPage", "read_web_page"},
		{"copilot_think", "Tool"},
		{"runSubagent", "Task"},
		{"unknown_tool", "unknown_tool"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			assert.Equal(t, tt.want, NormalizeVSCodeToolName(tt.input))
		})
	}
}

func TestExtractVSCopilotInputJSON(t *testing.T) {
	tests := []struct {
		name     string
		invMsg   string
		pastMsg  string
		toolData string
		wantKey  string
		wantVal  string
	}{
		{
			name:    "string invocation message",
			invMsg:  `"Using Run In Terminal"`,
			wantKey: "message",
			wantVal: "Using Run In Terminal",
		},
		{
			name:    "object invocation message",
			invMsg:  `{"value": "Reading file.txt, lines 1 to 50"}`,
			wantKey: "message",
			wantVal: "Reading file.txt, lines 1 to 50",
		},
		{
			name:    "prefers pastTenseMessage",
			invMsg:  `"Reading file..."`,
			pastMsg: `"Read file.txt, lines 1 to 50"`,
			wantKey: "message",
			wantVal: "Read file.txt, lines 1 to 50",
		},
		{
			name:     "terminal tool data",
			invMsg:   `"Using Run In Terminal"`,
			toolData: `{"kind":"terminal","language":"sh","command":"ls -la"}`,
			wantKey:  "command",
			wantVal:  "ls -la",
		},
		{
			name: "empty fields",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var inv, past jsontext.Value
			var td vscodeCopilotToolData
			if tt.invMsg != "" {
				inv = jsontext.Value(tt.invMsg)
			}
			if tt.pastMsg != "" {
				past = jsontext.Value(tt.pastMsg)
			}
			if tt.toolData != "" {
				require.NoError(t, json.Unmarshal([]byte(tt.toolData), &td))
			}
			got := extractVSCopilotInputJSON(inv, past, td)

			if tt.wantKey == "" {
				assert.Empty(t, got, "expected empty")
				return
			}

			var m map[string]any
			err := json.Unmarshal([]byte(got), &m)
			require.NoError(t, err, "invalid JSON")
			val, ok := m[tt.wantKey].(string)
			assert.True(t, ok, "value not a string")
			assert.Equal(t, tt.wantVal, val, "value for key %q", tt.wantKey)
		})
	}
}

func TestParseVSCodeCopilotSession_JSONL(t *testing.T) {
	tests := []struct {
		name         string
		lines        []string
		wantNil      bool
		wantMessages int
		wantTitle    string
		wantToolUse  bool
	}{
		{
			name: "simple session with mutations",
			lines: []string{
				// kind=0: initial snapshot with empty requests
				`{"kind":0,"v":{"version":3,"sessionId":"jsonl-001","creationDate":1770650022790,"customTitle":"","requests":[],"responderUsername":"GitHub Copilot"}}`,
				// kind=1: set customTitle
				`{"kind":1,"k":["customTitle"],"v":"Test JSONL Session"}`,
				// kind=2: push a request
				`{"kind":2,"k":["requests"],"v":[{"requestId":"req1","timestamp":1770650031889,"message":{"text":"Hello JSONL","parts":[]},"response":[{"value":"Hi from JSONL!"}],"modelId":"copilot/gpt-4o"}]}`,
			},
			wantMessages: 2,
			wantTitle:    "Hello JSONL",
		},
		{
			name: "empty session no requests",
			lines: []string{
				`{"kind":0,"v":{"version":3,"sessionId":"jsonl-empty","creationDate":1770650022790,"requests":[]}}`,
			},
			wantNil: true,
		},
		{
			name: "session with tool calls",
			lines: []string{
				`{"kind":0,"v":{"version":3,"sessionId":"jsonl-tools","creationDate":1770650022790,"requests":[]}}`,
				`{"kind":2,"k":["requests"],"v":[{"requestId":"req1","timestamp":1770650031889,"message":{"text":"Read file","parts":[]},"response":[{"kind":"toolInvocationSerialized","toolId":"copilot_readFile","toolCallId":"tc1","isConfirmed":true,"isComplete":true},{"value":"Done."}],"modelId":"copilot/gpt-4o"}]}`,
			},
			wantMessages: 2,
			wantToolUse:  true,
			wantTitle:    "Read file",
		},
		{
			name: "multiple requests via push",
			lines: []string{
				`{"kind":0,"v":{"version":3,"sessionId":"jsonl-multi","creationDate":1770650022790,"requests":[]}}`,
				`{"kind":2,"k":["requests"],"v":[{"requestId":"req1","timestamp":1770650031889,"message":{"text":"First","parts":[]},"response":[{"value":"Answer 1"}],"modelId":"copilot/gpt-4o"}]}`,
				`{"kind":2,"k":["requests"],"v":[{"requestId":"req2","timestamp":1770650041889,"message":{"text":"Second","parts":[]},"response":[{"value":"Answer 2"}],"modelId":"copilot/gpt-4o"}]}`,
			},
			wantMessages: 4,
			wantTitle:    "First",
		},
		{
			name: "set mutation on response",
			lines: []string{
				`{"kind":0,"v":{"version":3,"sessionId":"jsonl-set","creationDate":1770650022790,"requests":[{"requestId":"req1","timestamp":1770650031889,"message":{"text":"Q","parts":[]},"response":[{"value":"partial"}],"modelId":"copilot/gpt-4o"}]}}`,
				// Update the first response item
				`{"kind":1,"k":["requests",0,"response",0],"v":{"value":"Complete answer"}}`,
			},
			wantMessages: 2,
			wantTitle:    "Q",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "test-session.jsonl")

			content := strings.Join(tt.lines, "\n") + "\n"
			require.NoError(t, os.WriteFile(
				path, []byte(content), 0o644,
			))

			sess, msgs, err := parseVSCodeCopilotTestSession(t,
				path, "testproject", "local",
			)
			require.NoError(t, err)

			if tt.wantNil {
				assert.Nil(t, sess, "expected nil session")
				return
			}

			require.NotNil(t, sess, "expected non-nil session")

			assert.Len(t, msgs, tt.wantMessages, "messages")

			if tt.wantTitle != "" {
				assert.Equal(t, tt.wantTitle, sess.FirstMessage, "first message")
			}

			assert.Equal(t, parser.AgentVSCodeCopilot, sess.Agent, "agent")

			if tt.wantToolUse {
				found := false
				for _, m := range msgs {
					if m.HasToolUse {
						found = true
						break
					}
				}
				assert.True(t, found, "expected tool use in messages")
			}
		})
	}
}

func TestReconstructJSONL(t *testing.T) {
	tests := []struct {
		name    string
		lines   []string
		wantErr bool
		check   func(t *testing.T, data []byte)
	}{
		{
			name: "initial only",
			lines: []string{
				`{"kind":0,"v":{"sessionId":"s1","version":3}}`,
			},
			check: func(t *testing.T, data []byte) {
				t.Helper()

				var m map[string]any
				require.NoError(t, json.Unmarshal(data, &m))
				assert.Equal(t, "s1", m["sessionId"], "sessionId")
			},
		},
		{
			name: "set nested property",
			lines: []string{
				`{"kind":0,"v":{"a":{"b":"old"}}}`,
				`{"kind":1,"k":["a","b"],"v":"new"}`,
			},
			check: func(t *testing.T, data []byte) {
				t.Helper()

				var m map[string]any
				require.NoError(t, json.Unmarshal(data, &m))
				a := m["a"].(map[string]any)
				assert.Equal(t, "new", a["b"])
			},
		},
		{
			name: "push to array",
			lines: []string{
				`{"kind":0,"v":{"items":["a"]}}`,
				`{"kind":2,"k":["items"],"v":["b","c"]}`,
			},
			check: func(t *testing.T, data []byte) {
				t.Helper()

				var m map[string]any
				require.NoError(t, json.Unmarshal(data, &m))
				items := m["items"].([]any)
				require.Len(t, items, 3, "len")
				assert.Equal(t, "c", items[2], "items[2]")
			},
		},
		{
			name: "indexed push discards the old tail",
			lines: []string{
				`{"kind":0,"v":{"items":["a","old","c"]}}`,
				`{"kind":2,"k":["items"],"v":["b"],"i":1}`,
			},
			check: func(t *testing.T, data []byte) {
				t.Helper()

				var m map[string]any
				require.NoError(t, json.Unmarshal(data, &m))
				assert.Equal(t, []any{"a", "b"}, m["items"])
			},
		},
		{
			name: "push with negative splice index rewinds to the front",
			lines: []string{
				`{"kind":0,"v":{"items":["a","b"]}}`,
				`{"kind":2,"k":["items"],"v":["z"],"i":-1}`,
			},
			check: func(t *testing.T, data []byte) {
				t.Helper()

				var m map[string]any
				require.NoError(t, json.Unmarshal(data, &m))
				assert.Equal(t, []any{"z"}, m["items"])
			},
		},
		{
			name: "delete property",
			lines: []string{
				`{"kind":0,"v":{"a":"keep","b":"remove"}}`,
				`{"kind":3,"k":["b"]}`,
			},
			check: func(t *testing.T, data []byte) {
				t.Helper()

				var m map[string]any
				require.NoError(t, json.Unmarshal(data, &m))
				_, ok := m["b"]
				assert.False(t, ok, "expected b to be deleted")
				assert.Equal(t, "keep", m["a"], "a")
			},
		},
		{
			name: "set array element by index",
			lines: []string{
				`{"kind":0,"v":{"arr":["x","y","z"]}}`,
				`{"kind":1,"k":["arr",1],"v":"Y"}`,
			},
			check: func(t *testing.T, data []byte) {
				t.Helper()

				var m map[string]any
				require.NoError(t, json.Unmarshal(data, &m))
				arr := m["arr"].([]any)
				assert.Equal(t, "Y", arr[1], "arr[1]")
			},
		},
		{
			name:  "empty file returns nil",
			lines: []string{},
			check: func(t *testing.T, data []byte) {
				t.Helper()

				assert.Nil(t, data, "expected nil")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "test.jsonl")

			content := strings.Join(tt.lines, "\n") + "\n"
			require.NoError(t, os.WriteFile(
				path, []byte(content), 0o644,
			))

			data, err := ReconstructJSONL(path)
			if tt.wantErr {
				require.Error(t, err, "expected error")
				return
			}
			require.NoError(t, err)
			tt.check(t, data)
		})
	}
}

func TestReconstructJSONLOversizedCopilotIssueShape(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "oversized.jsonl")
	response := oversizedVSCodeCopilotResponse(
		testVSCodeCopilotHardRecordLimit/2 + 512,
	)
	indexedResponse := strings.Repeat("preserved-", 150)
	line := `{"kind":0,"v":{"version":3,"sessionId":"large","creationDate":1770650022790,"requests":[{"requestId":"req1","timestamp":1770650031889,"message":{"text":"Run subagents"},"response":[` + response + `,{"value":` + strconv.Quote(indexedResponse) + `}]}]}}` + "\n"
	var raw struct {
		V jsontext.Value `json:"v"`
	}
	require.NoError(t, json.Unmarshal([]byte(line), &raw))
	require.Greater(t, len(raw.V), testVSCodeCopilotHardRecordLimit/2)
	require.Less(t, len([]byte(line)), 20*1024)
	require.NoError(t, os.WriteFile(path, []byte(line), 0o644))

	sess, msgs, err := parseVSCodeCopilotTestSession(t,
		path, "proj", "local",
	)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "vscode-copilot:large", sess.ID)
	assert.Len(t, msgs, 2)
	require.True(t, msgs[1].HasToolUse)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Contains(t, msgs[1].Content, indexedResponse)

	data, err := reconstructJSONLWithLimit(path, testVSCodeCopilotHardRecordLimit)
	require.NoError(t, err)
	var state map[string]any
	require.NoError(t, json.Unmarshal(data, &state))
	request := state["requests"].([]any)[0].(map[string]any)
	responseState := request["response"].([]any)[0].(map[string]any)
	resultDetails := responseState["resultDetails"].(map[string]any)
	assert.Empty(t, resultDetails["output"])
	assert.Equal(t, "retained input", resultDetails["input"])
	toolData := responseState["toolSpecificData"].(map[string]any)
	terminal := toolData["terminalCommandOutput"].(map[string]any)
	assert.Len(t, terminal["text"], 1024)
	assert.InDelta(t, float64(200), terminal["lineCount"], 0)
	assert.InDelta(t, float64(0), toolData["terminalCommandState"].(map[string]any)["exitCode"], 0)
}

func TestReconstructJSONLOversizedKindOneAndTwo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	response := oversizedVSCodeCopilotResponse(
		testVSCodeCopilotHardRecordLimit/2 + 512,
	)
	lines := []string{
		`{"kind":0,"v":{"version":3,"sessionId":"mutations","requests":[{"message":{"text":"initial"},"response":[{}]}]}}`,
		`{"kind":1,"k":["requests",0,"response",0],"v":` + response + `}`,
		`{"kind":2,"k":["requests"],"v":[{"message":{"text":"pushed"},"response":[` + response + `]}]}`,
	}
	path := filepath.Join(dir, "mutations.jsonl")
	for _, line := range lines {
		require.Less(t, len(line), 12*1024)
	}
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
	data, err := reconstructJSONLWithLimit(path, testVSCodeCopilotHardRecordLimit)
	require.NoError(t, err)
	var state struct {
		Requests []struct {
			Response []map[string]any `json:"response"`
		} `json:"requests"`
	}
	require.NoError(t, json.Unmarshal(data, &state))
	require.Len(t, state.Requests, 2)
	require.Len(t, state.Requests[0].Response, 1)
	require.Len(t, state.Requests[1].Response, 1)
	for _, item := range []map[string]any{
		state.Requests[0].Response[0], state.Requests[1].Response[0],
	} {
		assert.Empty(t, item["resultDetails"].(map[string]any)["output"])
	}
}

func TestReconstructJSONLResultOutputDestinationMatrix(t *testing.T) {
	resultDetails := `{"input":"keep input","output":[{"value":"drop"}],"outputLabel":"keep sibling"}`
	initial := `{"kind":0,"v":{"sessionId":"matrix","requests":[{"response":[{"resultDetails":` + resultDetails + `,"output":"unrelated"}]}]}}`
	tests := []struct {
		name  string
		line  string
		check func(t *testing.T, item map[string]any)
	}{
		{
			name: "kind zero",
			line: initial,
		},
		{
			name: "kind one exact result details",
			line: `{"kind":1,"k":["requests",0,"response",0,"resultDetails"],"v":` + resultDetails + `}`,
		},
		{
			name: "kind one exact output",
			line: `{"kind":1,"k":["requests",0,"response",0,"resultDetails","output"],"v":[{"value":"drop"}]}`,
		},
		{
			name: "kind two exact result details",
			line: `{"kind":2,"k":["requests",0,"response",0,"resultDetails"],"v":[` + resultDetails + `]}`,
		},
		{
			name: "kind one below output",
			line: `{"kind":1,"k":["requests",0,"response",0,"resultDetails","output",0],"v":{"value":"drop"}}`,
		},
		{
			name: "kind two exact output",
			line: `{"kind":2,"k":["requests",0,"response",0,"resultDetails","output"],"v":[{"value":"drop"}]}`,
		},
		{
			name: "kind two outside with nested output",
			line: `{"kind":2,"k":["requests"],"v":[{"response":[{"resultDetails":` + resultDetails + `,"output":"unrelated"}]}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := []string{initial}
			if tt.name != "kind zero" {
				lines = append(lines, tt.line)
			}
			path := filepath.Join(t.TempDir(), "matrix.jsonl")
			require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644))

			data, err := reconstructJSONLWithLimit(path, testVSCodeCopilotHardRecordLimit)
			require.NoError(t, err)
			var state map[string]any
			require.NoError(t, json.Unmarshal(data, &state))
			requests := state["requests"].([]any)
			item := requests[0].(map[string]any)["response"].([]any)[0].(map[string]any)
			if tt.name == "kind two outside with nested output" {
				item = requests[1].(map[string]any)["response"].([]any)[0].(map[string]any)
			}
			result := item["resultDetails"].(map[string]any)
			assert.Empty(t, result["output"])
			assert.Equal(t, "keep input", result["input"])
			assert.Equal(t, "keep sibling", result["outputLabel"])
			assert.Equal(t, "unrelated", item["output"])
		})
	}
}

func TestReconstructJSONLResultDetailsArrayProjection(t *testing.T) {
	detail := func(input string) string {
		return `{"input":` + strconv.Quote(input) + `,"output":[{"value":"drop"}],"label":"keep"}`
	}
	tests := []struct {
		name  string
		lines []string
		want  []string
	}{
		{
			name: "initial snapshot",
			lines: []string{
				`{"kind":0,"v":{"requests":[{"response":[{"resultDetails":[` + detail("initial") + `]}]}]}}`,
			},
			want: []string{"initial"},
		},
		{
			name: "set mutation",
			lines: []string{
				`{"kind":0,"v":{"requests":[{"response":[{"resultDetails":[]}]}]}}`,
				`{"kind":1,"k":["requests",0,"response",0,"resultDetails"],"v":[` + detail("set") + `]}`,
			},
			want: []string{"set"},
		},
		{
			name: "push mutation",
			lines: []string{
				`{"kind":0,"v":{"requests":[{"response":[{"resultDetails":[]}]}]}}`,
				`{"kind":2,"k":["requests",0,"response",0,"resultDetails"],"v":[` + detail("push") + `]}`,
			},
			want: []string{"push"},
		},
		{
			name: "nested push mutation",
			lines: []string{
				`{"kind":0,"v":{"requests":[]}}`,
				`{"kind":2,"k":["requests"],"v":[{"response":[{"resultDetails":[` + detail("nested") + `]}]}]}`,
			},
			want: []string{"nested"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "result-details-array.jsonl")
			require.NoError(t, os.WriteFile(path, []byte(strings.Join(tt.lines, "\n")+"\n"), 0o644))
			data, err := reconstructJSONLWithLimit(path, testVSCodeCopilotHardRecordLimit)
			require.NoError(t, err)
			var state map[string]any
			require.NoError(t, json.Unmarshal(data, &state))
			for i, want := range tt.want {
				details := state["requests"].([]any)[i].(map[string]any)["response"].([]any)[0].(map[string]any)["resultDetails"].([]any)
				require.Len(t, details, 1)
				item := details[0].(map[string]any)
				assert.Equal(t, want, item["input"])
				assert.Empty(t, item["output"])
				assert.Equal(t, "keep", item["label"])
			}
		})
	}
}

func TestReconstructJSONLIndexedResultDetailsMutations(t *testing.T) {
	initial := `{"kind":0,"v":{"requests":[{"response":[{"resultDetails":[{"input":"initial","output":[{"value":"drop"}],"label":"keep"}]}]}]}}`
	tests := []struct {
		name string
		line string
		want string
	}{
		{
			name: "set indexed detail",
			line: `{"kind":1,"k":["requests",0,"response",0,"resultDetails",0],"v":{"input":"replacement","output":[{"value":"drop"}],"label":"keep"}}`,
			want: "replacement",
		},
		{
			name: "set indexed output",
			line: `{"kind":1,"k":["requests",0,"response",0,"resultDetails",0,"output"],"v":[{"value":"drop"}]}`,
			want: "initial",
		},
		{
			name: "push indexed output",
			line: `{"kind":2,"k":["requests",0,"response",0,"resultDetails",0,"output"],"v":[{"value":"drop"}]}`,
			want: "initial",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "indexed-result-details.jsonl")
			content := strings.Join([]string{initial, tt.line}, "\n") + "\n"
			require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			data, err := reconstructJSONLWithLimit(path, testVSCodeCopilotHardRecordLimit)
			require.NoError(t, err)
			var state map[string]any
			require.NoError(t, json.Unmarshal(data, &state))
			item := state["requests"].([]any)[0].(map[string]any)["response"].([]any)[0].(map[string]any)["resultDetails"].([]any)[0].(map[string]any)
			assert.Equal(t, tt.want, item["input"])
			assert.Empty(t, item["output"])
			assert.Equal(t, "keep", item["label"])
		})
	}
}

func TestReconstructJSONLNestedResultDetailsMutations(t *testing.T) {
	initial := `{"kind":0,"v":{"requests":[{"response":[{"resultDetails":{"nested":{"resultDetails":{"input":"nested","output":[{"value":"drop"}],"label":"keep"}}}}]}]}}`
	tests := []struct {
		name string
		line string
	}{
		{
			name: "set nested output",
			line: `{"kind":1,"k":["requests",0,"response",0,"resultDetails","nested","resultDetails","output"],"v":[{"value":"drop"}]}`,
		},
		{
			name: "push nested output",
			line: `{"kind":2,"k":["requests",0,"response",0,"resultDetails","nested","resultDetails","output"],"v":[{"value":"drop"}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nested-result-details.jsonl")
			content := strings.Join([]string{initial, tt.line}, "\n") + "\n"
			require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
			data, err := reconstructJSONLWithLimit(path, testVSCodeCopilotHardRecordLimit)
			require.NoError(t, err)
			var state map[string]any
			require.NoError(t, json.Unmarshal(data, &state))
			details := state["requests"].([]any)[0].(map[string]any)["response"].([]any)[0].(map[string]any)["resultDetails"].(map[string]any)["nested"].(map[string]any)["resultDetails"].(map[string]any)
			assert.Equal(t, "nested", details["input"])
			assert.Empty(t, details["output"])
			assert.Equal(t, "keep", details["label"])
		})
	}
}

func TestReconstructJSONLCumulativeResultOutputPushes(t *testing.T) {
	t.Parallel()
	lines := []string{
		`{"kind":0,"v":{"sessionId":"cumulative","requests":[{"response":[{"resultDetails":{"input":"keep","output":[]}}]}]}}`,
	}
	for range 20 {
		lines = append(lines, `{"kind":2,"k":["requests",0,"response",0,"resultDetails","output"],"v":[{"value":"drop"}]}`)
	}
	path := filepath.Join(t.TempDir(), "cumulative.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
	data, err := reconstructJSONLWithLimit(path, testVSCodeCopilotHardRecordLimit)
	require.NoError(t, err)
	var state map[string]any
	require.NoError(t, json.Unmarshal(data, &state))
	result := state["requests"].([]any)[0].(map[string]any)["response"].([]any)[0].(map[string]any)["resultDetails"].(map[string]any)
	assert.Empty(t, result["output"])
	assert.Equal(t, "keep", result["input"])
}

func TestReconstructJSONLKindTwoExactResultDetailsProjectsItems(t *testing.T) {
	t.Parallel()
	lines := []string{
		`{"kind":0,"v":{"sessionId":"exact-details","requests":[{"response":[{"resultDetails":[]}]}]}}`,
		`{"kind":2,"k":["requests",0,"response",0,"resultDetails"],"v":[{"input":"keep","output":[{"value":"drop"}]}]}`,
	}
	path := filepath.Join(t.TempDir(), "exact-result-details.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
	data, err := reconstructJSONLWithLimit(path, testVSCodeCopilotHardRecordLimit)
	require.NoError(t, err)
	var state map[string]any
	require.NoError(t, json.Unmarshal(data, &state))
	details := state["requests"].([]any)[0].(map[string]any)["response"].([]any)[0].(map[string]any)["resultDetails"].([]any)
	require.Len(t, details, 1)
	item := details[0].(map[string]any)
	assert.Equal(t, "keep", item["input"])
	assert.Empty(t, item["output"])
}

func TestReconstructJSONLHardCeiling(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hard-ceiling.jsonl")
	f, err := os.Create(path)
	require.NoError(t, err)
	_, err = f.WriteString(strings.Repeat(
		"x", testVSCodeCopilotHardRecordLimit+1,
	))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	_, err = reconstructJSONLWithLimit(path, testVSCodeCopilotHardRecordLimit)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "safety ceiling")
}

func TestReconstructJSONLRejectsTrailingJSON(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "trailing.jsonl")
	lines := []string{
		`{"kind":0,"v":{"version":3,"sessionId":"trailing","requests":[]}}`,
		`{"kind":2,"k":["requests"],"v":[]}{"kind":2}`,
		`{"kind":2,"k":["requests"],"v":[{"message":{"text":"after malformed"},"response":[{"value":"kept"}]}]}`,
	}
	require.NoError(t, os.WriteFile(path,
		[]byte(strings.Join(lines, "\n")+"\n"), 0o644,
	))

	data, err := ReconstructJSONL(path)
	require.NoError(t, err)
	var state struct {
		SessionID string `json:"sessionId"`
		Requests  []any  `json:"requests"`
	}
	require.NoError(t, json.Unmarshal(data, &state))
	assert.Equal(t, "trailing", state.SessionID)
	assert.Len(t, state.Requests, 1)
}

func TestReconstructJSONLAtHardCeiling(t *testing.T) {
	t.Parallel()
	prefix := `{"kind":0,"v":{"version":3,"sessionId":"normal-boundary","requests":[{"message":{"text":"boundary"},"response":[{"value":"`
	suffix := `"}]}]}}`
	value := strings.Repeat("x", testVSCodeCopilotHardRecordLimit)
	line := prefix + value + suffix
	value = value[:len(value)-(len([]byte(line))-testVSCodeCopilotHardRecordLimit)]
	line = prefix + value + suffix
	require.Len(t, []byte(line), testVSCodeCopilotHardRecordLimit)
	require.Less(t, len([]byte(line)), 20*1024)

	path := filepath.Join(t.TempDir(), "normal-boundary.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(line), 0o644))
	data, err := reconstructJSONLWithLimit(path, testVSCodeCopilotHardRecordLimit)
	require.NoError(t, err)
	var state map[string]any
	require.NoError(t, json.Unmarshal(data, &state))
	assert.Equal(t, "normal-boundary", state["sessionId"])
	assert.Len(t, state["requests"].([]any)[0].(map[string]any)["response"].([]any)[0].(map[string]any)["value"], len(value))
}

func oversizedVSCodeCopilotResponse(outputSize int) string {
	output := strings.Repeat("x", outputSize)
	var b strings.Builder
	b.WriteString(`{"kind":"toolInvocationSerialized","toolId":"runSubagent","toolCallId":"tc1","subAgentInvocationId":"toolu_1","isComplete":true,"invocationMessage":{"value":"Run subagent","isTrusted":false},"resultDetails":{"input":"retained input","output":[`)
	fmt.Fprintf(&b, `{"type":"embed","isText":true,"value":%q}`, output)
	b.WriteString(`]},"toolSpecificData":{"kind":"terminal","commandLine":{"original":"go test","toolEdited":"go test ./..."},"cwd":{"path":"/Users/user/project","scheme":"file"},"terminalCommandOutput":{"text":`)
	b.WriteString(strconv.Quote(strings.Repeat("y", 1024)))
	b.WriteString(`,"lineCount":200},"terminalCommandState":{"exitCode":0,"timestamp":1786390616101}}}`)
	return b.String()
}

func TestVSCodeCopilotReplayLimitRejectsInvalid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unused.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(`{"kind":0,"v":{}}`), 0o644))
	for name, test := range map[string]struct {
		limit int
		want  string
	}{
		"zero": {
			limit: 0,
			want:  "hard replay limit must be positive",
		},
		"negative": {
			limit: -1,
			want:  "hard replay limit must be positive",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := reconstructJSONLWithLimit(path, test.limit)
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestDiscoverVSCodeCopilot_JSONLDedup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()

	hash := "abc123def456"
	chatDir := filepath.Join(
		root, "workspaceStorage", hash, "chatSessions",
	)
	require.NoError(t, os.MkdirAll(chatDir, 0o755))

	wsJSON := `{"folder":"file:///Users/dev/projects/myproject"}`
	wsPath := filepath.Join(
		root, "workspaceStorage", hash, "workspace.json",
	)
	require.NoError(t, os.WriteFile(wsPath, []byte(wsJSON), 0o644))

	// Session with both .json and .jsonl - jsonl should win
	sessionJSON := `{"version":3,"sessionId":"dup1","requests":[{"requestId":"r1","message":{"text":"hi"},"response":[{"value":"hello"}],"timestamp":1755340000000}]}`
	require.NoError(t, os.WriteFile(
		filepath.Join(chatDir, "dup1.json"),
		[]byte(sessionJSON), 0o644,
	))
	jsonlContent := `{"kind":0,"v":{"version":3,"sessionId":"dup1","creationDate":1755340000000,"requests":[{"requestId":"r1","timestamp":1755340000000,"message":{"text":"hi"},"response":[{"value":"hello"}]}]}}` + "\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(chatDir, "dup1.jsonl"),
		[]byte(jsonlContent), 0o644,
	))

	// Session with only .jsonl
	require.NoError(t, os.WriteFile(
		filepath.Join(chatDir, "only-jsonl.jsonl"),
		[]byte(jsonlContent), 0o644,
	))

	// Session with only .json
	require.NoError(t, os.WriteFile(
		filepath.Join(chatDir, "only-json.json"),
		[]byte(sessionJSON), 0o644,
	))

	files := discoverVSCodeCopilotTestSessions(t, root)

	// Should get 3 files: dup1.jsonl, only-jsonl.jsonl, only-json.json
	if !assert.Len(t, files, 3, "expected 3 files") {
		for _, f := range files {
			t.Logf("  %s", f.Path)
		}
		require.FailNow(t, "expected 3 files")
	}

	// Verify dup1.json was excluded (dup1.jsonl present)
	for _, f := range files {
		assert.NotEqual(t, "dup1.json", filepath.Base(f.Path),
			"dup1.json should be excluded when dup1.jsonl exists")
	}
}

func TestFindVSCodeCopilotSourceFile(t *testing.T) {
	dir := t.TempDir()
	uuid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	// Set up a workspace session file
	chatDir := filepath.Join(
		dir, "workspaceStorage", "hash1", "chatSessions",
	)
	sessionPath := filepath.Join(chatDir, uuid+".json")
	require.NoError(t, os.MkdirAll(chatDir, 0o755))
	require.NoError(t, os.WriteFile(sessionPath, []byte("{}"), 0o644))

	tests := []struct {
		name string
		dir  string
		id   string
		want string
	}{
		{"valid UUID", dir, uuid, sessionPath},
		{"empty dir", "", uuid, ""},
		{"empty ID", dir, "", ""},
		{"traversal slash", dir, "../etc/passwd", ""},
		{"traversal dotdot", dir, "..", ""},
		{"path separator", dir, "foo/bar", ""},
		{"nonexistent UUID", dir, "00000000-0000-0000-0000-000000000000", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := findVSCodeCopilotTestSourceFile(t,
				tt.dir, tt.id,
			)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseVSCodeCopilotSession_TokenUsage(t *testing.T) {
	t.Parallel()
	// Two turns carry result.metadata token accounting (the
	// post-credits VSCode Copilot format); a third turn has no
	// metadata and must not produce a usage event.
	sessionJSON := `{
		"version": 3,
		"sessionId": "usage-1",
		"creationDate": 1755340000000,
		"lastMessageDate": 1755350000000,
		"requests": [
			{
				"requestId": "r1",
				"message": {"text": "First"},
				"response": [{"value": "answer one"}],
				"timestamp": 1755340000000,
				"modelId": "copilot/claude-opus-4.8",
				"result": {"metadata": {
					"promptTokens": 35875,
					"outputTokens": 221,
					"resolvedModel": "claude-opus-4-8"
				}}
			},
			{
				"requestId": "r2",
				"message": {"text": "Second"},
				"response": [{"value": "answer two"}],
				"timestamp": 1755345000000,
				"modelId": "copilot/claude-opus-4.8",
				"result": {"metadata": {
					"promptTokens": 41055,
					"outputTokens": 69,
					"resolvedModel": "claude-opus-4-8"
				}}
			},
			{
				"requestId": "r3",
				"message": {"text": "Third"},
				"response": [{"value": "answer three"}],
				"timestamp": 1755350000000,
				"modelId": "copilot/claude-opus-4.8"
			}
		]
	}`

	dir := t.TempDir()
	path := filepath.Join(dir, "usage.json")
	require.NoError(t, os.WriteFile(path, []byte(sessionJSON), 0o644))

	sess, _, err := parseVSCodeCopilotTestSession(t, path, "proj", "local")
	require.NoError(t, err)
	require.NotNil(t, sess)

	// Only the two turns with metadata yield usage events.
	require.Len(t, sess.UsageEvents, 2, "usage events")

	for i, ev := range sess.UsageEvents {
		assert.Equal(t, "vscode-copilot", ev.Source, "event[%d] source", i)
		assert.Equal(t, "claude-opus-4-8", ev.Model, "event[%d] model", i)
		assert.NotEmpty(t, ev.OccurredAt, "event[%d] occurredAt", i)
	}

	assert.Equal(t, 35875, sess.UsageEvents[0].InputTokens)
	assert.Equal(t, 221, sess.UsageEvents[0].OutputTokens)
	assert.Equal(t, 41055, sess.UsageEvents[1].InputTokens)
	assert.Equal(t, 69, sess.UsageEvents[1].OutputTokens)

	// Session output total sums the per-turn output tokens.
	assert.True(t, sess.HasTotalOutputTokens, "has total output")
	assert.Equal(t, 290, sess.TotalOutputTokens, "total output")

	// Peak context is the largest per-turn promptTokens.
	assert.True(t, sess.HasPeakContextTokens, "has peak context")
	assert.Equal(t, 41055, sess.PeakContextTokens, "peak context")
}

func TestParseVSCodeCopilotSession_TokenUsageModelFallback(t *testing.T) {
	t.Parallel()
	// No resolvedModel: fall back to the prefixed modelId and
	// normalize the claude version dots to hyphens.
	sessionJSON := `{
		"version": 3,
		"sessionId": "usage-2",
		"creationDate": 1755340000000,
		"requests": [{
			"requestId": "r1",
			"message": {"text": "Hi"},
			"response": [{"value": "Hello"}],
			"timestamp": 1755340000000,
			"modelId": "copilot/claude-sonnet-4.6",
			"result": {"metadata": {"promptTokens": 1000, "outputTokens": 50}}
		}]
	}`

	dir := t.TempDir()
	path := filepath.Join(dir, "usage2.json")
	require.NoError(t, os.WriteFile(path, []byte(sessionJSON), 0o644))

	sess, _, err := parseVSCodeCopilotTestSession(t, path, "proj", "local")
	require.NoError(t, err)
	require.NotNil(t, sess)

	require.Len(t, sess.UsageEvents, 1)
	assert.Equal(t, "claude-sonnet-4-6", sess.UsageEvents[0].Model)
}

func TestParseVSCodeCopilotSession_NoTokenUsage(t *testing.T) {
	t.Parallel()
	// A session whose requests carry no token metadata yields no
	// usage events and leaves output totals unset (cost -> n/a).
	sessionJSON := `{
		"version": 3,
		"sessionId": "no-usage",
		"creationDate": 1755340000000,
		"requests": [{
			"requestId": "r1",
			"message": {"text": "Hi"},
			"response": [{"value": "Hello"}],
			"timestamp": 1755340000000
		}]
	}`

	dir := t.TempDir()
	path := filepath.Join(dir, "nousage.json")
	require.NoError(t, os.WriteFile(path, []byte(sessionJSON), 0o644))

	sess, _, err := parseVSCodeCopilotTestSession(t, path, "proj", "local")
	require.NoError(t, err)
	require.NotNil(t, sess)

	assert.Empty(t, sess.UsageEvents, "no usage events expected")
	assert.False(t, sess.HasTotalOutputTokens, "no total output expected")
	assert.False(t, sess.HasPeakContextTokens, "no peak context expected")
}

func TestFormatVSCodeCopilotToolCallsRecordsRenderings(t *testing.T) {
	t.Parallel()
	calls := []parser.ParsedToolCall{
		{
			ToolName: "run_in_terminal", Category: "Bash",
			InputJSON: `{"command":"printenv TOKEN"}`,
		},
		{ToolName: "read_file", Category: "Read"},
	}

	text := parser.FormatVSCodeCopilotToolCalls(calls)

	assert.Equal(t, "[Bash: run_in_terminal]\n$ printenv TOKEN", calls[0].Rendering)
	assert.Equal(t, "[Read: read_file]", calls[1].Rendering)
	assert.Contains(t, text, calls[0].Rendering)
	assert.Contains(t, text, calls[1].Rendering)
}

func TestParseVSCodeCopilotSession_AssistantMessageModel(t *testing.T) {
	tests := []struct {
		name         string
		requestsJSON string
		wantModels   []string
	}{
		{
			name: "metadata resolved model and modelId fallback",
			requestsJSON: `{
				"requestId": "r1",
				"message": {"text": "First"},
				"response": [{"value": "answer one"}],
				"timestamp": 1755340000000,
				"modelId": "copilot/claude-opus-4.8",
				"result": {"metadata": {
					"promptTokens": 35875,
					"outputTokens": 221,
					"resolvedModel": "claude-opus-4-8"
				}}
			},
			{
				"requestId": "r2",
				"message": {"text": "Second"},
				"response": [{"value": "answer two"}],
				"timestamp": 1755345000000,
				"modelId": "copilot/claude-opus-4.8"
			}`,
			wantModels: []string{"claude-opus-4-8", "claude-opus-4-8"},
		},
		{
			name: "model follows the turn that produced the response",
			requestsJSON: `{
				"requestId": "r1",
				"message": {"text": "First"},
				"response": [{"value": "answer one"}],
				"timestamp": 1755340000000,
				"modelId": "copilot/claude-opus-4.8"
			},
			{
				"requestId": "r2",
				"message": {"text": "Second"},
				"response": [{"value": "answer two"}],
				"timestamp": 1755345000000,
				"modelId": "copilot/gpt-5"
			}`,
			wantModels: []string{"claude-opus-4-8", "gpt-5"},
		},
		{
			name: "turn without a model",
			requestsJSON: `{
				"requestId": "r1",
				"message": {"text": "First"},
				"response": [{"value": "answer one"}],
				"timestamp": 1755340000000
			}`,
			wantModels: []string{""},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sessionJSON := `{
				"version": 3,
				"sessionId": "model-1",
				"creationDate": 1755340000000,
				"lastMessageDate": 1755350000000,
				"requests": [` + tc.requestsJSON + `]
			}`

			dir := t.TempDir()
			path := filepath.Join(dir, "model.json")
			require.NoError(t, os.WriteFile(path, []byte(sessionJSON), 0o644))

			_, msgs, err := parseVSCodeCopilotTestSession(t, path, "proj", "local")
			require.NoError(t, err)
			require.Len(t, msgs, 2*len(tc.wantModels), "user and assistant per turn")

			for i, want := range tc.wantModels {
				user := msgs[2*i]
				assistant := msgs[2*i+1]
				assert.Equal(t, parser.RoleUser, user.Role, "turn %d user role", i)
				assert.Empty(t, user.Model, "turn %d user model", i)
				assert.Equal(t, parser.RoleAssistant, assistant.Role, "turn %d assistant role", i)
				assert.Equal(t, want, assistant.Model, "turn %d assistant model", i)
			}
		})
	}
}

func TestParseVSCodeCopilotSession_SharedToolCallID(t *testing.T) {
	t.Parallel()
	// VS Code stores one web fetch as a hidden extension placeholder and
	// the built-in tool that carries the fetch, both under one toolCallId.
	dir := t.TempDir()
	path := filepath.Join(dir, "shared-call-id.jsonl")
	lines := []string{
		`{"kind":0,"v":{"version":3,"sessionId":"shared-call-id","creationDate":1786000235709,"requests":[]}}`,
		`{"kind":2,"k":["requests"],"v":[{"requestId":"request-1","timestamp":1786000291425,"message":{"text":"What is the newest release?"},"response":[],"modelId":"copilot/claude-opus-4.8"}]}`,
		`{"kind":2,"k":["requests",0,"response"],"v":[` +
			`{"kind":"toolInvocationSerialized","presentation":"hidden","invocationMessage":"","isComplete":true,"toolCallId":"toolu_fetch","toolId":"copilot_fetchWebPage"},` +
			`{"kind":"toolInvocationSerialized","invocationMessage":{"value":"Fetching https://example.com/releases"},"pastTenseMessage":{"value":"Fetched https://example.com/releases"},"isConfirmed":{"type":1},"isComplete":true,"toolCallId":"toolu_fetch","toolId":"vscode_fetchWebPage_internal"},` +
			`{"kind":"toolInvocationSerialized","presentation":"hidden","pastTenseMessage":{"value":"Edited notes.md"},"isComplete":true,"toolCallId":"toolu_edit","toolId":"copilot_replaceString"},` +
			`{"value":"The newest release is v2."}]}`,
	}
	require.NoError(t, os.WriteFile(
		path, []byte(strings.Join(lines, "\n")+"\n"), 0o644,
	))

	_, msgs, err := parseVSCodeCopilotTestSession(
		t, path, "project", "machine",
	)
	require.NoError(t, err)
	require.Len(t, msgs, 2, "user and assistant messages")

	calls := msgs[1].ToolCalls
	require.Len(t, calls, 2, "one call per toolCallId")
	assert.Equal(t, "toolu_fetch", calls[0].ToolUseID)
	assert.Equal(t, "vscode_fetchWebPage_internal", calls[0].ToolName)
	assert.Contains(t, calls[0].InputJSON, "https://example.com/releases")
	assert.Equal(t, "toolu_edit", calls[1].ToolUseID,
		"a hidden call with its own ID is kept")
	assert.Equal(t, "copilot_replaceString", calls[1].ToolName)
}

func TestVSCodeCopilotRequestSourceIdentity(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentVSCodeCopilot, parser.AgentPositron, parser.AgentWindsurf} {
		requestIDs := []string{"r1"}
		if agent != parser.AgentWindsurf {
			requestIDs = append(requestIDs, "")
		}
		for _, requestID := range requestIDs {
			t.Run(string(agent)+"/"+requestID, func(t *testing.T) {
				var previous []parser.ParsedMessage
				for _, response := range []string{`[{"value":"Checking."}]`, `[{"kind":"toolInvocationSerialized","toolId":"fetch","toolCallId":"t1","isComplete":true},{"value":"Complete."}]`} {
					data := []byte(fmt.Sprintf(`{"sessionId":"s1","requests":[{"requestId":%q,"timestamp":1786000291425,"message":{"text":"Which release?"},"response":%s}]}`, requestID, response))
					_, messages, err := ParseVSCodeCopilotData(data, "session.json", "project", "local", agent)
					require.NoError(t, err)
					require.Len(t, messages, 2)
					if agent == parser.AgentWindsurf || requestID == "" {
						assert.Empty(t, messages[0].SourceUUID)
						assert.Empty(t, messages[1].SourceUUID)
					} else {
						assert.Equal(t, string(agent)+":user:r1", messages[0].SourceUUID)
						assert.Equal(t, string(agent)+":assistant:r1", messages[1].SourceUUID)
						if previous != nil {
							assert.Equal(t, previous[1].SourceUUID, messages[1].SourceUUID)
							assert.NotEqual(t, previous[1].Content, messages[1].Content)
						}
					}
					previous = messages
				}
			})
		}
	}
}

func TestParseVSCodeCopilotSession_Thinking(t *testing.T) {
	const data = `{"version":3,"sessionId":"thinking","requests":[
		{"message":{"text":"Which option?"},"response":[
			{"kind":"thinking","value":"Reject cormorant."},
			{"kind":"thinking","value":["Check ","gannet."]},
			{"value":"Use gannet."}
		]},
		{"message":{"text":"Why?"},"response":[
			{"kind":"thinking","value":""},
			{"kind":"thinking","value":[]},
			{"kind":"thinking","id":"boundary"},
			{"value":"It fits."}
		]},
		{"message":{"text":"Are you sure?"},"response":[
			{"kind":"thinking","value":"Recheck."}
		]}
	]}`
	path := filepath.Join(t.TempDir(), "chat.json")
	require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	_, msgs, err := parseVSCodeCopilotTestSession(t, path, "proj", "local")
	require.NoError(t, err)
	require.Len(t, msgs, 6)
	const content = "[Thinking]\nReject cormorant.\n\nCheck gannet.\n[/Thinking]\n\nUse gannet."
	assert.Equal(t, content, msgs[1].Content)
	assert.Equal(t, len(content), msgs[1].ContentLength)
	assert.Equal(t, new("Use gannet."), msgs[1].DialogueText)
	assert.True(t, msgs[1].HasThinking)
	assert.Equal(t, "Reject cormorant.\n\nCheck gannet.", msgs[1].ThinkingText)
	assert.Equal(t, "It fits.", msgs[3].Content)
	assert.False(t, msgs[3].HasThinking)
	assert.Empty(t, msgs[3].ThinkingText)
	assert.Equal(t, "[Thinking]\nRecheck.\n[/Thinking]", msgs[5].Content)
	assert.Equal(t, new(""), msgs[5].DialogueText)
	assert.Equal(t, "Recheck.", msgs[5].ThinkingText)
}

func TestVSCodeCopilotTerminalResults(t *testing.T) {
	for _, tc := range []struct{ data, status, content string }{
		{`"terminalCommandOutput":{"text":"\u001b[31mfail\u001b[0m\u001b[3Chere\r\n"},"terminalCommandState":{"exitCode":1}`, "errored", "fail   here\n"},
		{`"terminalCommandState":{"exitCode":0}`, "completed", ""},
		{`"terminalCommandOutput":{"text":"done"}`, "", "done"},
		{`"terminalCommandOutput":{"text":"partial","truncated":true}`, "", "partial\n[output truncated]"},
		{`"terminalCommandOutput":{"text":"","truncated":true}`, "", "[output truncated]"},
		{`"terminalCommandState":{}`, "", ""},
	} {
		raw := jsontext.Value(`{"kind":"toolInvocationSerialized","toolId":"copilot_runInTerminal","toolCallId":"call","toolSpecificData":{"kind":"terminal",` + tc.data + `}}`)
		_, _, calls, err := parseVSCodeCopilotResponse([]jsontext.Value{raw})
		require.NoError(t, err)
		require.Len(t, calls, 1)
		if tc.status == "" && tc.content == "" {
			assert.Empty(t, calls[0].ResultEvents)
			continue
		}
		require.Len(t, calls[0].ResultEvents, 1)
		event := calls[0].ResultEvents[0]
		assert.Equal(t, tc.status, event.Status)
		assert.Equal(t, tc.content, event.Content)
	}
}

func TestParseVSCodeCopilotRejectsDamagedSessionID(t *testing.T) {
	t.Parallel()

	// JSON input with lone surrogate in sessionId must fail instead of colliding.
	badJSON := []byte(`{"version":3,"sessionId":"sess-\ud83d","requests":[{"requestId":"r1","message":{"text":"hello"},"response":[{"value":"world"}]}]}`)
	_, _, err := ParseVSCodeCopilotData(badJSON, "/tmp/chat-a.json", "proj", "local", parser.AgentVSCodeCopilot)
	require.Error(t, err)

	// Valid/missing sessionId with damaged message text still succeeds and falls back to filename.
	okJSON := []byte(`{"version":3,"requests":[{"requestId":"r1","message":{"text":"hello \ud83d"},"response":[{"value":"world"}]}]}`)
	sess, msgs, err := ParseVSCodeCopilotData(okJSON, "/tmp/chat-fallback.json", "proj", "local", parser.AgentVSCodeCopilot)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, "chat-fallback", sess.ID)
	require.Len(t, msgs, 2)
	assert.Equal(t, "hello \ufffd", msgs[0].Content)

	// JSONL reconstruction rejects damaged sessionId in both initial and set ops.
	dir := t.TempDir()
	jsonlInitial := filepath.Join(dir, "bad-initial.jsonl")
	require.NoError(t, os.WriteFile(jsonlInitial, []byte(
		`{"kind":0,"v":{"version":3,"sessionId":"sess-\ud83d","requests":[{"requestId":"r1","message":{"text":"hi"},"response":[{"value":"ok"}]}]}}`+"\n",
	), 0o644))
	_, err = ReconstructJSONL(jsonlInitial)
	require.Error(t, err)

	jsonlSet := filepath.Join(dir, "bad-set.jsonl")
	require.NoError(t, os.WriteFile(jsonlSet, []byte(
		`{"kind":0,"v":{"version":3,"requests":[{"requestId":"r1","message":{"text":"hi \ud83d"},"response":[{"value":"ok"}]}]}}`+"\n"+
			`{"kind":1,"k":["sessionId"],"v":"sess-\ud83e"}`+"\n",
	), 0o644))
	_, err = ReconstructJSONL(jsonlSet)
	require.Error(t, err)
}
