package copilot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

// newCopilotTestProvider builds a concrete copilotProvider for the given roots
// so package tests can exercise the folded parse, discovery, and source-lookup
// behavior directly through provider methods, replacing the removed
// package-level entrypoints.
func newCopilotTestProvider(t *testing.T, roots ...string) *copilotProvider {
	t.Helper()
	provider, ok := newTestProvider(parser.AgentCopilot, parser.ProviderConfig{
		Roots:   roots,
		Machine: "local",
	})
	require.True(t, ok)
	cp, ok := provider.(*copilotProvider)
	require.True(t, ok)
	return cp
}

// parseCopilotTestSession parses a Copilot JSONL session file at path through
// the provider-owned parse method, replacing the removed package-level
// ParseCopilotSession entrypoint.
func parseCopilotTestSession(
	t *testing.T, path, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, []parser.ParsedUsageEvent, error) {
	t.Helper()
	return newCopilotTestProvider(t).parseSessionWithStore(t.Context(), path, machine, "")
}

func (p *copilotProvider) parseSessionWithStore(ctx context.Context, path, machine, storePath string) (*parser.ParsedSession, []parser.ParsedMessage, []parser.ParsedUsageEvent, error) {
	results, err := p.parseSessions(ctx, path, machine, storePath)
	if err != nil || len(results) == 0 {
		return nil, nil, nil, err
	}
	return &results[0].Session, results[0].Messages, results[0].UsageEvents, nil
}

// discoverCopilotTestSessions discovers Copilot sessions under root through the
// provider, returning the legacy DiscoveredFile shape (path) the tests assert
// against.
func discoverCopilotTestSessions(t *testing.T, root string) []parser.DiscoveredFile {
	t.Helper()
	provider := newCopilotTestProvider(t, root)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	if len(sources) == 0 {
		return nil
	}
	files := make([]parser.DiscoveredFile, 0, len(sources))
	for _, source := range sources {
		files = append(files, parser.DiscoveredFile{
			Path:  source.DisplayPath,
			Agent: parser.AgentCopilot,
		})
	}
	return files
}

// findCopilotTestSourceFile resolves a Copilot session ID to a session file
// path through the provider, replacing the removed FindCopilotSourceFile.
func findCopilotTestSourceFile(t *testing.T, root, rawID string) string {
	t.Helper()
	return newCopilotTestProvider(t, root).sources.findSourceFile(root, rawID)
}

// writeCopilotJSONL writes JSONL lines to a temp file and
// returns the file path.
func writeCopilotJSONL(
	t *testing.T, lines ...string,
) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "test-session.jsonl")
	content := strings.Join(lines, "\n") + "\n"
	require.NoError(t, os.WriteFile(
		path, []byte(content), 0o644,
	))
	return path
}

// parseAndValidateHelper parses the session and fails the test on basic errors.
func parseAndValidateHelper(t *testing.T, path string, machine string, wantMsgs int) (*parser.ParsedSession, []parser.ParsedMessage) {
	t.Helper()

	sess, msgs, _, err := parseCopilotTestSession(t, path, machine)
	require.NoError(t, err)
	require.NotNil(t, sess, "expected non-nil session")
	require.Len(t, msgs, wantMsgs)
	return sess, msgs
}

func assertEqual[T comparable](t *testing.T, want, got T, name string) {
	t.Helper()
	assert.Equal(t, want, got, name)
}

func TestCopilotInterleavedSubagents(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"parent","context":{"cwd":"/projects/shop"}}}`,
		`{"type":"assistant.message","data":{"toolRequests":[{"name":"task","toolCallId":"one"},{"name":"task","toolCallId":"two"}]}}`,
		`{"type":"subagent.started","agentId":"a","data":{"toolCallId":"one","model":"gpt-5.4"}}`,
		`{"type":"subagent.started","agentId":"b","data":{"toolCallId":"two","model":"gpt-5.5"}}`,
		`{"type":"assistant.message","agentId":"b","data":{"toolRequests":[{"name":"view","toolCallId":"read"}]}}`,
		`{"type":"assistant.message","agentId":"a","data":{"content":"First","outputTokens":4}}`,
		`{"type":"tool.execution_complete","agentId":"b","data":{"toolCallId":"read","result":"example"}}`,
		`{"type":"assistant.message","data":{"content":"Finished"}}`,
	)
	results, err := newCopilotTestProvider(t).parseSessions(t.Context(), path, "local", "")
	require.NoError(t, err)
	require.Len(t, results, 3)
	parent, a, b := results[0], results[1], results[2]
	assert.Equal(t, "/projects/shop", parent.Session.Cwd)
	assert.Equal(t, "/projects/shop", a.Session.Cwd)
	require.Len(t, parent.Messages, 2)
	require.Len(t, parent.Messages[0].ToolCalls, 2)
	assert.Equal(t, "copilot:parent:subagent:a", parent.Messages[0].ToolCalls[0].SubagentSessionID)
	assert.Equal(t, "copilot:parent:subagent:b", parent.Messages[0].ToolCalls[1].SubagentSessionID)
	assert.Empty(t, parent.Messages[1].Model)
	require.Len(t, a.Messages, 1)
	assert.Equal(t, "First", a.Messages[0].Content)
	assert.Equal(t, "gpt-5.4", a.Messages[0].Model)
	assert.JSONEq(t, `{"output_tokens":4}`, string(a.Messages[0].TokenUsage))
	require.Len(t, b.Messages, 2)
	require.Len(t, b.Messages[0].ToolCalls, 1)
	require.Len(t, b.Messages[0].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, "example", b.Messages[0].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, 1, b.Messages[1].Ordinal)
}

func TestCopilotInterruptedChildKeepsOutputWithoutReceipt(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"parent"}}`,
		`{"type":"session.usage_record","data":{"usage":{"model":"gpt-5.4","outputTokens":12}}}`,
		`{"type":"assistant.message","data":{"model":"gpt-5.4","outputTokens":7,"toolRequests":[{"name":"task","toolCallId":"call"}]}}`,
		`{"type":"subagent.started","agentId":"worker","data":{"toolCallId":"call","model":"gpt-5.4"}}`,
		`{"type":"assistant.message","agentId":"worker","data":{"content":"Partial","outputTokens":5}}`,
	)
	results, err := newCopilotTestProvider(t).parseSessions(t.Context(), path, "local", "")
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, 12, results[0].Session.TotalOutputTokens)
	assert.Equal(t, 5, results[1].Session.TotalOutputTokens)
	require.Len(t, results[1].UsageEvents, 1)
	assert.Equal(t, "transcript-output-remainder", results[1].UsageEvents[0].Source)
}

func TestParseCopilotSession_Basic(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"abc-123","context":{"cwd":"/home/alice/code/myproject","branch":"main"}},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Fix the login bug"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"I'll fix the login bug."},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	sess, msgs := parseAndValidateHelper(t, path, "test-machine", 2)

	assertEqual(t, "copilot:abc-123", sess.ID, "session ID")
	assertEqual(t, parser.AgentCopilot, sess.Agent, "agent")
	assertEqual(t, "test-machine", sess.Machine, "machine")
	assertEqual(t, "myproject", sess.Project, "project")
	assertEqual(t, "Fix the login bug", sess.FirstMessage, "first_message")
	assertEqual(t, 2, sess.MessageCount, "message_count")

	assertEqual(t, parser.RoleUser, msgs[0].Role, "msgs[0].Role")
	assertEqual(t, parser.RoleAssistant, msgs[1].Role, "msgs[1].Role")
	assertEqual(t, "Fix the login bug", msgs[0].Content, "msgs[0].Content")
}

func TestParseCopilotSession_ToolCalls(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"tool-test"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Read the config file"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"","toolRequests":[{"toolCallId":"tc-1","name":"view","arguments":"{\"path\":\"config.json\"}"}]},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"tool.execution_start","data":{"toolCallId":"tc-1"},"timestamp":"2025-01-15T10:00:02.100Z"}`,
		`{"type":"tool.execution_complete","data":{"toolCallId":"tc-1","success":true,"result":"{\"key\":\"value\"}"},"timestamp":"2025-01-15T10:00:03Z"}`,
		`{"type":"assistant.message","data":{"content":"The config file contains a key-value pair."},"timestamp":"2025-01-15T10:00:04Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 4)

	// Check tool call message.
	tcMsg := msgs[1]
	assert.True(t, tcMsg.HasToolUse, "expected HasToolUse on tool call message")
	parsertest.AssertToolCalls(t, tcMsg.ToolCalls, []parser.ParsedToolCall{{
		ToolName:  "view",
		Category:  "Read",
		ToolUseID: "tc-1",
		InputJSON: `{"path":"config.json"}`,
	}})
	require.Len(t, tcMsg.ToolCalls[0].ResultEvents, 2)
	assert.Equal(t, "started", tcMsg.ToolCalls[0].ResultEvents[0].Status)
	assert.Equal(t, "completed", tcMsg.ToolCalls[0].ResultEvents[1].Status)
	assert.Equal(t, "tool_execution", tcMsg.ToolCalls[0].ResultEvents[1].Source)
	assert.Equal(t, parser.ParseTimestamp("2025-01-15T10:00:03Z"),
		tcMsg.ToolCalls[0].ResultEvents[1].Timestamp)

	// Check tool result message.
	trMsg := msgs[2]
	assertEqual(t, 1, len(trMsg.ToolResults), "len(trMsg.ToolResults)")
	assertEqual(t, "tc-1", trMsg.ToolResults[0].ToolUseID, "tool result ID")
	assertEqual(t, 15, trMsg.ToolResults[0].ContentLength, "tool result ContentLength")

	wantTS := parser.ParseTimestamp("2025-01-15T10:00:03Z")
	assertEqual(t, wantTS, trMsg.Timestamp, "tool result timestamp")
}

func TestParseCopilotSession_ToolCompletions(t *testing.T) {
	path := "../testdata/data-version-corpus/copilot/session-state/tools.jsonl"
	session, msgs := parseAndValidateHelper(t, path, "m", 4)
	assert.Equal(t, "copilot:tools", session.ID)
	assert.Equal(t, path, session.File.Path)
	require.Len(t, msgs[1].ToolCalls, 2)
	assert.Equal(t, "Write", msgs[1].ToolCalls[0].Category)
	for i, want := range []string{"created\ntest.py", "Execution denied"} {
		call := msgs[1].ToolCalls[i]
		require.Len(t, call.ResultEvents, 1)
		assert.Equal(t, want, call.ResultEvents[0].Content)
		require.Len(t, msgs[i+2].ToolResults, 1)
		assert.Equal(t, want, msgs[i+2].ToolResults[0].DecodedContent())
		assert.Equal(t, len(want), msgs[i+2].ContentLength)
	}
	assert.Equal(t, "errored", msgs[1].ToolCalls[1].ResultEvents[0].Status)
}

func TestParseCopilotSession_ApplyPatch(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"patch"}}`,
		`{"type":"user.message","data":{"content":"Update files"}}`,
		`{"type":"assistant.message","data":{"toolRequests":[{"toolCallId":"one","name":"apply_patch","arguments":"*** Begin Patch\n*** Add File: a.go\n+package a\n*** End Patch"},{"toolCallId":"two","name":"apply_patch","arguments":"*** Begin Patch\n*** Add File: b.go\n+package b\n*** Delete File: c.go\n*** End Patch"}]}}`,
	)
	_, msgs := parseAndValidateHelper(t, path, "m", 2)
	calls := msgs[1].ToolCalls
	require.Len(t, calls, 2, "one request stays one call, so failures and retries count once")
	assert.Equal(t, "a.go", calls[0].FilePath)
	assert.Empty(t, calls[1].FilePath)
}

func TestParseCopilotSession_ToolResultTypes(t *testing.T) {
	tests := []struct {
		name        string
		resultJSON  string
		expectedLen int
	}{
		{"Object", `{"files":["a.go","b.go"]}`, 25},
		{"Array", `["one","two","three"]`, 21},
		{"EmptyString", `""`, 0},
		{"Content", `{"content":"hello"}`, 5},
		{"EmptyDetail", `{"detailedContent":"","content":"hello"}`, 5},
		{"ShorterDetail", `{"detailedContent":"hi","content":"hello"}`, 5},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeCopilotJSONL(t,
				`{"type":"session.start","data":{"sessionId":"test"},"timestamp":"2025-01-15T10:00:00Z"}`,
				`{"type":"user.message","data":{"content":"cmd"},"timestamp":"2025-01-15T10:00:01Z"}`,
				`{"type":"assistant.message","data":{"content":"","toolRequests":[{"toolCallId":"tc","name":"ls","arguments":"{}"}]},"timestamp":"2025-01-15T10:00:02Z"}`,
				`{"type":"tool.execution_complete","data":{"toolCallId":"tc","success":true,"result":`+tt.resultJSON+`},"timestamp":"2025-01-15T10:00:03Z"}`,
				`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:04Z"}`,
			)

			_, msgs := parseAndValidateHelper(t, path, "m", 4)
			trMsg := msgs[2]

			assertEqual(t, tt.expectedLen, trMsg.ContentLength, "ContentLength")
			assertEqual(t, tt.expectedLen, trMsg.ToolResults[0].ContentLength, "tool result ContentLength")
		})
	}
}

func TestParseCopilotSession_Reasoning(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"reason-test"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Explain the bug"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Here is my analysis.","reasoningText":"Let me think about this carefully..."},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 2)

	ast := msgs[1]
	assert.True(t, ast.HasThinking, "expected HasThinking on assistant message with reasoningText")
	assert.Contains(t, ast.Content, "[Thinking]\nLet me think about this carefully...\n[/Thinking]")
	assert.Contains(t, ast.Content, "Here is my analysis.")
	// Thinking block must precede the visible content.
	thinkIdx := strings.Index(ast.Content, "[Thinking]")
	visibleIdx := strings.Index(ast.Content, "Here is my analysis.")
	assert.Less(t, thinkIdx, visibleIdx, "thinking block should appear before visible content")
}

func TestParseCopilotSession_ReasoningOnly(t *testing.T) {
	t.Parallel()
	// A message with only reasoningText and no visible content or tool calls
	// should still be emitted with thinking content.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"reason-only"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"What do you think?"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"","reasoningText":"Pondering the question..."},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 2)

	ast := msgs[1]
	assert.True(t, ast.HasThinking, "expected HasThinking")
	assert.Contains(t, ast.Content, "[Thinking]\nPondering the question...\n[/Thinking]")
}

func TestParseCopilotSession_AssistantReasoningEvent(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"reason-event"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi there."},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"assistant.reasoning","data":{},"timestamp":"2025-01-15T10:00:03Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 2)
	assert.True(t, msgs[1].HasThinking, "expected HasThinking set by assistant.reasoning event")
}

func TestParseCopilotSession_DirectoryFormat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessDir := filepath.Join(dir, "abc-456")
	require.NoError(t, os.MkdirAll(sessDir, 0o755))

	content := strings.Join([]string{
		`{"type":"session.start","data":{"sessionId":"abc-456"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"hi"},"timestamp":"2025-01-15T10:00:02Z"}`,
	}, "\n") + "\n"

	path := filepath.Join(sessDir, "events.jsonl")
	require.NoError(t, os.WriteFile(
		path, []byte(content), 0o644,
	))

	sess, _ := parseAndValidateHelper(t, path, "m", 2)
	assertEqual(t, "copilot:abc-456", sess.ID, "session ID")
	// No workspace.yaml, so first user message is used.
	assertEqual(t, "hello", sess.FirstMessage, "FirstMessage")
}

// writeDirSession writes events.jsonl (and optionally
// workspace.yaml) into a temporary session directory and
// returns the path to events.jsonl.
func writeDirSession(
	t *testing.T,
	sessID string,
	events []string,
	workspaceYAML string,
) string {
	t.Helper()

	dir := t.TempDir()
	sessDir := filepath.Join(dir, sessID)
	require.NoError(t, os.MkdirAll(sessDir, 0o755))
	eventsPath := filepath.Join(sessDir, "events.jsonl")
	require.NoError(t, os.WriteFile(
		eventsPath,
		[]byte(strings.Join(events, "\n")+"\n"),
		0o644,
	))
	if workspaceYAML != "" {
		yamlPath := filepath.Join(sessDir, "workspace.yaml")
		require.NoError(t, os.WriteFile(
			yamlPath, []byte(workspaceYAML), 0o644,
		))
	}
	return eventsPath
}

func TestParseCopilotSession_WorkspaceName(t *testing.T) {
	t.Parallel()
	events := []string{
		`{"type":"session.start","data":{"sessionId":"ws-name"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Fix the login bug"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:02Z"}`,
	}
	yaml := "id: ws-name\nname: Fix Login Authentication Bug\nuser_named: false\nsummary_count: 1\n"

	path := writeDirSession(t, "ws-name", events, yaml)
	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	// A generated name is the session name; the first message stays
	// the user's prompt.
	assert.Equal(t, "Fix Login Authentication Bug", sess.SessionName)
	assert.Equal(t, "Fix the login bug", sess.FirstMessage)
}

func TestParseCopilotSession_WorkspaceNameUserNamed(t *testing.T) {
	t.Parallel()
	events := []string{
		`{"type":"session.start","data":{"sessionId":"ws-user-named"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Original prompt"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:02Z"}`,
	}
	yaml := "id: ws-user-named\nname: My Custom Session Name\nuser_named: true\nsummary_count: 0\n"

	path := writeDirSession(t, "ws-user-named", events, yaml)
	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	// A name the user chose is the session name.
	assert.Equal(t, "My Custom Session Name", sess.SessionName)
	assert.Equal(t, "Original prompt", sess.FirstMessage)
}

func TestParseCopilotSession_WorkspaceNameMissing(t *testing.T) {
	t.Parallel()
	// workspace.yaml exists but has no name field (older sessions).
	events := []string{
		`{"type":"session.start","data":{"sessionId":"ws-no-name"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"First user message"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:02Z"}`,
	}
	yaml := "id: ws-no-name\nsummary_count: 0\ncreated_at: 2026-03-08T12:38:01.203Z\n"

	path := writeDirSession(t, "ws-no-name", events, yaml)
	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	// Falls back to first user message.
	assertEqual(t, "First user message", sess.FirstMessage, "FirstMessage")
}

func TestParseCopilotSession_WorkspaceNameWhitespaceOnly(t *testing.T) {
	t.Parallel()
	events := []string{
		`{"type":"session.start","data":{"sessionId":"ws-blank"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Do something"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:02Z"}`,
	}
	yaml := "id: ws-blank\nname:   \nsummary_count: 0\n"

	path := writeDirSession(t, "ws-blank", events, yaml)
	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	// Whitespace-only name falls back to first user message.
	assertEqual(t, "Do something", sess.FirstMessage, "FirstMessage")
}

func TestParseCopilotSession_WorkspaceNoYAMLFile(t *testing.T) {
	t.Parallel()
	// Directory format session with no workspace.yaml at all.
	events := []string{
		`{"type":"session.start","data":{"sessionId":"ws-noyaml"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello there"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2025-01-15T10:00:02Z"}`,
	}

	path := writeDirSession(t, "ws-noyaml", events, "")
	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	assertEqual(t, "Hello there", sess.FirstMessage, "FirstMessage")
}

func TestParseCopilotSession_FlatFileNoWorkspaceYAML(t *testing.T) {
	t.Parallel()
	// Flat .jsonl format never looks for workspace.yaml.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"flat-sess"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Flat file prompt"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"OK."},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	assertEqual(t, "Flat file prompt", sess.FirstMessage, "FirstMessage")
}

func TestParseCopilotSession_WorkspaceNameTruncated(t *testing.T) {
	t.Parallel()
	longName := strings.Repeat("a", 350)
	events := []string{
		`{"type":"session.start","data":{"sessionId":"ws-long"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"original"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:02Z"}`,
	}
	yaml := "id: ws-long\nname: " + longName + "\nsummary_count: 1\n"

	path := writeDirSession(t, "ws-long", events, yaml)
	sess, _ := parseAndValidateHelper(t, path, "m", 2)

	// truncate(s, 300) returns at most 303 bytes (300 runes + "...").
	assert.LessOrEqual(t, len(sess.FirstMessage), 303, "FirstMessage not truncated")
	assert.NotEqual(t, len(longName), len(sess.FirstMessage), "FirstMessage was not truncated at all")
}

func TestParseCopilotSession_DirectoryFormatFallbackID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessDir := filepath.Join(dir, "def-789")
	require.NoError(t, os.MkdirAll(sessDir, 0o755))

	// No session.start event, so ID comes from dir name.
	content := strings.Join([]string{
		`{"type":"user.message","data":{"content":"test"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"ok"},"timestamp":"2025-01-15T10:00:02Z"}`,
	}, "\n") + "\n"

	path := filepath.Join(sessDir, "events.jsonl")
	require.NoError(t, os.WriteFile(
		path, []byte(content), 0o644,
	))

	sess, _ := parseAndValidateHelper(t, path, "m", 2)
	assertEqual(t, "copilot:def-789", sess.ID, "session ID")
}

func TestParseCopilotSession_EmptySession(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"empty"},"timestamp":"2025-01-15T10:00:00Z"}`,
	)

	sess, msgs, _, err := parseCopilotTestSession(t, path, "m")
	require.NoError(t, err)
	assert.Nil(t, sess, "expected nil session for empty")
	assert.Nil(t, msgs, "expected nil messages for empty")
}

func TestParseCopilotSession_NonexistentFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "nonexistent.jsonl")

	sess, msgs, _, err := parseCopilotTestSession(t, path, "m")
	require.NoError(t, err, "expected nil error")
	assert.Nil(t, sess, "expected nil session for nonexistent file")
	assert.Nil(t, msgs, "expected nil messages for nonexistent file")
}

func TestParseCopilotSession_ObjectArguments(t *testing.T) {
	t.Parallel()
	// arguments is a native JSON object, not a string.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"obj-args"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"list"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"","toolRequests":[{"toolCallId":"tc-5","name":"glob","arguments":{"pattern":"*.go"}}]},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"assistant.message","data":{"content":"done"},"timestamp":"2025-01-15T10:00:03Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 3)

	parsertest.AssertToolCalls(t, msgs[1].ToolCalls, []parser.ParsedToolCall{{
		ToolName:  "glob",
		Category:  "Glob",
		ToolUseID: "tc-5",
		InputJSON: `{"pattern":"*.go"}`,
	}})
}

func TestCopilotUserMessageCount(t *testing.T) {
	t.Parallel()
	// Tool-result user messages (Content == "") should not count
	// as user prompts. This was the exact bug: Copilot emits
	// user-role messages for tool results with empty Content,
	// inflating UserMessageCount.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"umc-test"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Fix the bug"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"","toolRequests":[{"toolCallId":"tc-1","name":"view","arguments":"{}"}]},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"tool.execution_complete","data":{"toolCallId":"tc-1","success":true,"result":"file contents"},"timestamp":"2025-01-15T10:00:03Z"}`,
		`{"type":"assistant.message","data":{"content":"I see the issue."},"timestamp":"2025-01-15T10:00:04Z"}`,
		`{"type":"user.message","data":{"content":"Ship it"},"timestamp":"2025-01-15T10:00:05Z"}`,
		`{"type":"assistant.message","data":{"content":"Done."},"timestamp":"2025-01-15T10:00:06Z"}`,
	)

	sess, _ := parseAndValidateHelper(t, path, "m", 6)

	// Only 2 real user prompts: "Fix the bug" and "Ship it".
	// The tool-result message at index 2 has empty Content.
	assertEqual(t, 2, sess.UserMessageCount, "UserMessageCount")
}

func TestParseCopilotSession_SkipsSyntheticSkillMessages(t *testing.T) {
	tests := []struct {
		name     string
		dataJSON string
	}{
		{
			name:     "SourceAndContent",
			dataJSON: `{"content":"<skill-context name=\"gh-cli\">\nbody\n</skill-context>","source":"skill-gh-cli"}`,
		},
		{
			name:     "SourceOnly",
			dataJSON: `{"content":"skill payload without wrapper","source":"skill-prd"}`,
		},
		{
			name:     "ContentOnly",
			dataJSON: `{"content":"<skill-context name=\"daily-summary\">\nbody\n</skill-context>"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeCopilotJSONL(t,
				`{"type":"session.start","data":{"sessionId":"skill-filter"},"timestamp":"2025-01-15T10:00:00Z"}`,
				`{"type":"user.message","data":`+tt.dataJSON+`,"timestamp":"2025-01-15T10:00:01Z"}`,
				`{"type":"user.message","data":{"content":"Fix the parser"},"timestamp":"2025-01-15T10:00:02Z"}`,
				`{"type":"assistant.message","data":{"content":"Working on it."},"timestamp":"2025-01-15T10:00:03Z"}`,
			)

			sess, msgs := parseAndValidateHelper(t, path, "m", 2)

			assertEqual(t, "Fix the parser", sess.FirstMessage, "FirstMessage")
			assertEqual(t, 1, sess.UserMessageCount, "UserMessageCount")
			assertEqual(t, parser.RoleUser, msgs[0].Role, "msgs[0].Role")
			assertEqual(t, "Fix the parser", msgs[0].Content, "msgs[0].Content")
			assertEqual(t, 0, msgs[0].Ordinal, "msgs[0].Ordinal")
			assertEqual(t, 1, msgs[1].Ordinal, "msgs[1].Ordinal")
		})
	}
}

func TestParseCopilotSession_ModelChange(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"model-test"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"session.model_change","data":{"newModel":"claude-sonnet-4.6"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi there"},"timestamp":"2025-01-15T10:00:03Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 2)

	assertEqual(t, "claude-sonnet-4-6", msgs[1].Model, "msgs[1].Model")
	assertEqual(t, "", msgs[0].Model, "msgs[0].Model")
}

func TestParseCopilotSession_AssistantModel(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"assistant-model"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi there","model":"claude-sonnet-4.6"},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 2)

	assert.Equal(t, "claude-sonnet-4-6", msgs[1].Model)
}

func TestParseCopilotSession_NoModel(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"no-model"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi"},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 2)
	assertEqual(t, "", msgs[1].Model, "msgs[1].Model")
}

func TestParseCopilotSession_ModelMidSessionChange(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"switch-test"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"session.model_change","data":{"newModel":"claude-sonnet-4.6"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"user.message","data":{"content":"First"},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"assistant.message","data":{"content":"Reply one"},"timestamp":"2025-01-15T10:00:03Z"}`,
		`{"type":"session.model_change","data":{"newModel":"claude-haiku-4.5"},"timestamp":"2025-01-15T10:00:04Z"}`,
		`{"type":"user.message","data":{"content":"Second"},"timestamp":"2025-01-15T10:00:05Z"}`,
		`{"type":"assistant.message","data":{"content":"Reply two"},"timestamp":"2025-01-15T10:00:06Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 4)

	assertEqual(t, "claude-sonnet-4-6", msgs[1].Model, "msgs[1].Model")
	assertEqual(t, "claude-haiku-4-5", msgs[3].Model, "msgs[3].Model")
}

func TestParseCopilotSession_ModelReset(t *testing.T) {
	t.Parallel()
	// An empty newModel clears the active model so
	// subsequent assistant messages have no model.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"reset-test"},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"session.model_change","data":{"newModel":"claude-sonnet-4.6"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"user.message","data":{"content":"First"},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"assistant.message","data":{"content":"Reply one"},"timestamp":"2025-01-15T10:00:03Z"}`,
		`{"type":"session.model_change","data":{"newModel":""},"timestamp":"2025-01-15T10:00:04Z"}`,
		`{"type":"user.message","data":{"content":"Second"},"timestamp":"2025-01-15T10:00:05Z"}`,
		`{"type":"assistant.message","data":{"content":"Reply two"},"timestamp":"2025-01-15T10:00:06Z"}`,
	)

	_, msgs := parseAndValidateHelper(t, path, "m", 4)

	assertEqual(t, "claude-sonnet-4-6", msgs[1].Model, "msgs[1].Model")
	assertEqual(t, "", msgs[3].Model, "msgs[3].Model (reset)")
}

func TestNormalizeCopilotModel(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"claude-sonnet-4.6", "claude-sonnet-4-6"},
		{"claude-haiku-4.5", "claude-haiku-4-5"},
		{"claude-opus-4.7", "claude-opus-4-7"},
		// GPT models use dots in the pricing catalog and must not be changed.
		{"gpt-5.4", "gpt-5.4"},
		{"gpt-5.5", "gpt-5.5"},
		{"gpt-4o", "gpt-4o"},
		{"o3-mini", "o3-mini"},
		{"", ""},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			assert.Equal(t, tc.want, parser.NormalizeCopilotModel(tc.input))
		})
	}
}

func TestSessionIDFromPath(t *testing.T) {
	tests := []struct {
		path string
		want string
	}{
		{"/tmp/abc-123.jsonl", "abc-123"},
		{"/tmp/abc-123/events.jsonl", "abc-123"},
		{"/tmp/foo/bar.jsonl", "bar"},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got := sessionIDFromPath(tt.path)
			assertEqual(t, tt.want, got, "sessionIDFromPath")
		})
	}
}

func TestParseCopilotSession_OutputTokens(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"tok-test","context":{"cwd":"/home/alice/proj","branch":"main"}},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi there.","outputTokens":120},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"user.message","data":{"content":"How are you?"},"timestamp":"2025-01-15T10:00:03Z"}`,
		`{"type":"assistant.message","data":{"content":"I am fine.","outputTokens":85},"timestamp":"2025-01-15T10:00:04Z"}`,
	)

	sess, msgs := parseAndValidateHelper(t, path, "m", 4)

	// Session total should be sum of both assistant messages.
	assert.True(t, sess.HasTotalOutputTokens, "HasTotalOutputTokens")
	assert.Equal(t, 205, sess.TotalOutputTokens, "TotalOutputTokens")

	// Per-message token presence.
	assert.True(t, msgs[1].HasOutputTokens, "msgs[1].HasOutputTokens")
	assert.Equal(t, 120, msgs[1].OutputTokens, "msgs[1].OutputTokens")
	assert.True(t, msgs[3].HasOutputTokens, "msgs[3].HasOutputTokens")
	assert.Equal(t, 85, msgs[3].OutputTokens, "msgs[3].OutputTokens")
}

func TestParseCopilotSession_OutputTokens_Missing(t *testing.T) {
	t.Parallel()
	// When outputTokens is absent, HasOutputTokens must be false.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"no-tok","context":{"cwd":"/home/alice/proj","branch":"main"}},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	sess, msgs := parseAndValidateHelper(t, path, "m", 2)

	assert.False(t, sess.HasTotalOutputTokens, "HasTotalOutputTokens should be false when field absent")
	assert.Equal(t, 0, sess.TotalOutputTokens, "TotalOutputTokens should be zero")
	assert.False(t, msgs[1].HasOutputTokens, "msgs[1].HasOutputTokens should be false")
}

// parseCopilotFull calls ParseCopilotSession and returns all four values.
func parseCopilotFull(
	t *testing.T, path, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, []parser.ParsedUsageEvent) {
	t.Helper()
	sess, msgs, usage, err := parseCopilotTestSession(t, path, machine)
	require.NoError(t, err)
	return sess, msgs, usage
}

func TestParseCopilotSession_ShutdownUsageEvents(t *testing.T) {
	t.Parallel()
	shutdownLine := `{"type":"session.shutdown","data":{"totalNanoAiu":1750000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":931647,"outputTokens":7150,"cacheReadTokens":873267,"cacheWriteTokens":51438,"reasoningTokens":432}}}},"timestamp":"2026-06-15T10:01:00Z"}`
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"shut-test","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2026-06-15T10:00:02Z"}`,
		shutdownLine,
	)

	sess, _, usage := parseCopilotFull(t, path, "m")
	require.NotNil(t, sess)
	require.Len(t, usage, 1)

	u := usage[0]
	assert.Equal(t, "copilot:shut-test", u.SessionID)
	assert.Equal(t, "shutdown", u.Source)
	assert.Equal(t, "claude-sonnet-4-6", u.Model)
	// Fresh input = 931647 - 873267 - 51438 = 6942
	assert.Equal(t, 6942, u.InputTokens, "InputTokens should be fresh only")
	assert.Equal(t, 7150, u.OutputTokens)
	assert.Equal(t, 873267, u.CacheReadInputTokens)
	assert.Equal(t, 51438, u.CacheCreationInputTokens)
	assert.Equal(t, 432, u.ReasoningTokens)
	require.NotNil(t, u.Cost)
	assert.Equal(t, money.MustParseDollars("0.0175"), *u.Cost)
	assert.Equal(t, "exact", u.CostStatus)
	assert.Equal(t, parser.CopilotReportedCostSource, u.CostSource)
	assert.Equal(t, "shutdown:copilot:shut-test:claude-sonnet-4-6:0", u.DedupKey)
}

func TestParseCopilotSession_ReportedCostPricingCutoff(t *testing.T) {
	tests := []struct {
		name         string
		startedAt    string
		shutdownAt   string
		wantReported bool
	}{
		{
			name:         "before cutoff",
			startedAt:    "2026-05-31T23:59:59Z",
			shutdownAt:   "2026-06-01T00:01:00Z",
			wantReported: false,
		},
		{
			name:         "exactly at cutoff",
			startedAt:    "2026-06-01T00:00:00Z",
			shutdownAt:   "2026-06-01T00:01:00Z",
			wantReported: true,
		},
		{
			name:         "after cutoff",
			startedAt:    "2026-06-01T00:00:01Z",
			shutdownAt:   "2026-06-01T00:01:00Z",
			wantReported: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeCopilotJSONL(t,
				fmt.Sprintf(`{"type":"session.start","data":{"sessionId":"cutoff"},"timestamp":%q}`, tt.startedAt),
				fmt.Sprintf(`{"type":"user.message","data":{"content":"Hello"},"timestamp":%q}`, tt.startedAt),
				fmt.Sprintf(`{"type":"session.shutdown","data":{"totalNanoAiu":2500000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50}}}},"timestamp":%q}`, tt.shutdownAt),
			)
			_, _, usage := parseCopilotFull(t, path, "m")
			require.Len(t, usage, 1)
			if tt.wantReported {
				require.NotNil(t, usage[0].Cost)
				assert.Equal(t, money.MustParseDollars("0.025"), *usage[0].Cost)
				assert.Equal(t, "copilot-reported", usage[0].CostSource)
			} else {
				assert.Nil(t, usage[0].Cost)
				assert.Empty(t, usage[0].CostSource)
			}
		})
	}
}

func TestParseCopilotSession_ShutdownMultiModel(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"multi-model","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2026-06-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":2500000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50,"cacheReadTokens":60,"cacheWriteTokens":10}},"claude-haiku-4.5":{"usage":{"inputTokens":200,"outputTokens":80,"cacheReadTokens":120,"cacheWriteTokens":20}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
	)

	_, _, usage := parseCopilotFull(t, path, "m")
	require.Len(t, usage, 2)

	byModel := make(map[string]parser.ParsedUsageEvent)
	for _, u := range usage {
		byModel[u.Model] = u
	}

	sonnet := byModel["claude-sonnet-4-6"]
	// fresh = 100 - 60 - 10 = 30
	assert.Equal(t, 30, sonnet.InputTokens)
	assert.Equal(t, 50, sonnet.OutputTokens)

	haiku := byModel["claude-haiku-4-5"]
	// fresh = 200 - 120 - 20 = 60
	assert.Equal(t, 60, haiku.InputTokens)
	assert.Equal(t, 80, haiku.OutputTokens)

	reported := money.Money{}
	carriers := 0
	for _, u := range usage {
		if u.CostSource == parser.CopilotReportedCostSource {
			require.NotNil(t, u.Cost)
			reported = money.MustAdd(reported, *u.Cost)
			carriers++
		}
	}
	assert.Equal(t, 1, carriers, "session cost must have one carrier row")
	assert.Equal(t, money.MustParseDollars("0.025"), reported)
}

func TestParseCopilotSession_MultiShutdown_SameModel(t *testing.T) {
	t.Parallel()
	// Sessions with compaction have multiple shutdown events for the
	// same model. All segments must be captured with distinct DedupKeys.
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"multi-shut","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2026-06-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":1250000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50,"cacheReadTokens":60,"cacheWriteTokens":10}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
		`{"type":"user.message","data":{"content":"Continue"},"timestamp":"2026-06-15T10:02:00Z"}`,
		`{"type":"assistant.message","data":{"content":"Sure."},"timestamp":"2026-06-15T10:02:01Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":2750000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":300,"outputTokens":80,"cacheReadTokens":250,"cacheWriteTokens":20}}}},"timestamp":"2026-06-15T10:03:00Z"}`,
	)

	_, _, usage := parseCopilotFull(t, path, "m")
	require.Len(t, usage, 2, "both shutdown segments must be captured")

	assert.Equal(t, "shutdown:copilot:multi-shut:claude-sonnet-4-6:0", usage[0].DedupKey)
	assert.Equal(t, "shutdown:copilot:multi-shut:claude-sonnet-4-6:1", usage[1].DedupKey)

	// First segment: fresh = 100 - 60 - 10 = 30
	assert.Equal(t, 30, usage[0].InputTokens)
	assert.Equal(t, 50, usage[0].OutputTokens)

	// Second segment: fresh = 300 - 250 - 20 = 30
	assert.Equal(t, 30, usage[1].InputTokens)
	assert.Equal(t, 80, usage[1].OutputTokens)
	assert.Nil(t, usage[0].Cost,
		"earlier cumulative shutdown total must be superseded")
	require.NotNil(t, usage[1].Cost)
	assert.Equal(t, money.MustParseDollars("0.0275"), *usage[1].Cost)
	assert.Equal(t, parser.CopilotReportedCostSource, usage[1].CostSource)
}

func TestParseCopilotSession_MultiShutdown_MissingTotalPreservesReportedCost(
	t *testing.T,
) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"multi-shut-missing-total","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2026-06-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":1250000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
		`{"type":"session.shutdown","data":{"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":80}}}},"timestamp":"2026-06-15T10:03:00Z"}`,
	)

	_, _, usage := parseCopilotFull(t, path, "m")
	require.Len(t, usage, 2)
	require.NotNil(t, usage[0].Cost,
		"shutdown without totalNanoAiu must preserve the last reported total")
	assert.Equal(t, money.MustParseDollars("0.0125"), *usage[0].Cost)
	assert.Equal(t, "copilot-settled", usage[0].CostSource)
	assert.Nil(t, usage[1].Cost)
	assert.Empty(t, usage[1].CostSource)
}

func TestParseCopilotSession_MultiShutdown_InvalidTotalPreservesReportedCost(
	t *testing.T,
) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "null", value: "null"},
		{name: "nonnumeric", value: `"invalid"`},
		{name: "negative", value: "-1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeCopilotJSONL(t,
				`{"type":"session.start","data":{"sessionId":"multi-shut-invalid-total","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2026-06-15T10:00:00Z"}`,
				`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
				`{"type":"session.shutdown","data":{"totalNanoAiu":1250000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
				fmt.Sprintf(`{"type":"session.shutdown","data":{"totalNanoAiu":%s,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":80}}}},"timestamp":"2026-06-15T10:03:00Z"}`, tt.value),
			)

			_, _, usage := parseCopilotFull(t, path, "m")
			require.Len(t, usage, 2)
			require.NotNil(t, usage[0].Cost)
			assert.Equal(t, money.MustParseDollars("0.0125"), *usage[0].Cost)
			assert.Equal(t, "copilot-settled", usage[0].CostSource)
			assert.Nil(t, usage[1].Cost)
			assert.Empty(t, usage[1].CostSource)
		})
	}
}

func TestParseCopilotSession_MultiShutdown_LastZeroIsAuthoritative(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"multi-shut-zero","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2026-06-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":1250000000,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
		`{"type":"session.shutdown","data":{"totalNanoAiu":0,"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":200,"outputTokens":80}}}},"timestamp":"2026-06-15T10:03:00Z"}`,
	)

	_, _, usage := parseCopilotFull(t, path, "m")
	require.Len(t, usage, 2)
	assert.Nil(t, usage[0].Cost)
	require.NotNil(t, usage[1].Cost)
	assert.Zero(t, *usage[1].Cost)
	assert.Equal(t, parser.CopilotReportedCostSource, usage[1].CostSource)
}

func TestParseCopilotSession_ShutdownZeroUsage_Skipped(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"zero-use","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi."},"timestamp":"2025-01-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":0,"outputTokens":0,"cacheReadTokens":0,"cacheWriteTokens":0,"reasoningTokens":0}}}},"timestamp":"2025-01-15T10:01:00Z"}`,
	)

	_, _, usage := parseCopilotFull(t, path, "m")
	assert.Empty(t, usage, "zero-usage model entry should be skipped")
}

func TestParseCopilotSession_NoShutdown_NoUsageEvents(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"no-shut","context":{"cwd":"/proj","branch":"main"}},"timestamp":"2025-01-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2025-01-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi.","model":"gpt-5.6-terra","outputTokens":42},"timestamp":"2025-01-15T10:00:02Z"}`,
	)

	_, msgs, usage := parseCopilotFull(t, path, "m")
	assert.Empty(t, usage, "no shutdown event should produce no usage events")
	assert.Equal(t, "gpt-5.6-terra", msgs[1].Model)
	assert.JSONEq(t, `{"output_tokens":42}`, string(msgs[1].TokenUsage))
}

func TestParseCopilotSession_ShutdownUsageSuppressesMessageFallback(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","data":{"sessionId":"shutdown-wins"},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"Hi.","model":"gpt-5.6-terra","outputTokens":42},"timestamp":"2026-06-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"modelMetrics":{"gpt-5.6-terra":{"usage":{"inputTokens":100,"outputTokens":50}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
	)

	session, msgs, usage := parseCopilotFull(t, path, "m")

	assert.Equal(t, 50, session.TotalOutputTokens)
	require.Len(t, usage, 1)
	assert.Equal(t, 50, usage[0].OutputTokens)
	assert.Empty(t, msgs[1].TokenUsage)
}

func TestCopilotResumedOutputAfterShutdown(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"resumed"}}`,
		`{"type":"assistant.message","timestamp":"2026-09-01T10:00:01Z","data":{"content":"First","model":"gpt-5.4","outputTokens":3}}`,
		`{"type":"session.shutdown","timestamp":"2026-09-01T10:00:02Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"outputTokens":3}}}}}`,
		`{"type":"assistant.message","timestamp":"2026-09-01T11:00:00Z","data":{"content":"Later","model":"gpt-5.4","outputTokens":7}}`,
	)
	session, msgs, usage := parseCopilotFull(t, path, "local")
	assert.Equal(t, 10, session.TotalOutputTokens)
	require.Len(t, usage, 1)
	assert.Equal(t, 3, usage[0].OutputTokens)
	assert.Empty(t, msgs[0].TokenUsage)
	assert.JSONEq(t, `{"output_tokens":7}`, string(msgs[1].TokenUsage))
}

func TestParseCopilotSession_UsageRecords(t *testing.T) {
	t.Parallel()
	lines := []string{
		`{"type":"session.start","timestamp":"2026-05-01T23:58:00Z","data":{"sessionId":"receipts"}}`,
		`{"type":"user.message","data":{"content":"Hello"}}`,
		`{"type":"session.usage_record","timestamp":"2026-05-01T23:59:00Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":100,"outputTokens":30,"cacheReadTokens":40,"cacheWriteTokens":10,"reasoningTokens":5}}}`,
		`{"type":"session.usage_record","timestamp":"2026-05-02T00:01:00Z","data":{"usage":{"model":"claude-sonnet-4.6","inputTokens":200,"outputTokens":70,"cacheReadTokens":80,"cacheWriteTokens":20}}}`,
		`{"type":"session.usage_record","timestamp":"2026-05-02T00:02:00Z","data":{"usage":{"model":"claude-sonnet-4.6"}}}`,
	}
	sess, _, events, err := parseCopilotTestSession(t, writeCopilotJSONL(t, lines...), "local")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.Len(t, events, 2)
	assert.True(t, sess.HasTotalOutputTokens)
	assert.Equal(t, 100, sess.TotalOutputTokens)
	assert.Equal(t, 200, sess.PeakContextTokens)
	assert.Equal(t, "2026-05-01T23:59:00Z", events[0].OccurredAt)
	assert.Equal(t, "2026-05-02T00:01:00Z", events[1].OccurredAt)
	assert.Equal(t, 50, events[0].InputTokens)
	assert.Equal(t, 40, events[0].CacheReadInputTokens)
	assert.Equal(t, 10, events[0].CacheCreationInputTokens)
	assert.Equal(t, 5, events[0].ReasoningTokens)
	assert.Equal(t, 100, events[1].InputTokens)
	for _, event := range events {
		assert.Equal(t, "usage-record", event.Source)
		assert.Equal(t, "claude-sonnet-4-6", event.Model)
	}
}

func TestParseCopilotSession_UsageRecordsKeepUncoveredShutdown(t *testing.T) {
	const coveredShutdown = `{"type":"session.shutdown","timestamp":"2026-09-01T12:03:00Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":100,"outputTokens":7}}}}}`
	const laterShutdown = `{"type":"session.shutdown","timestamp":"2026-09-01T12:04:00Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":100,"outputTokens":7}}}}}`
	for _, tc := range []struct {
		name       string
		extra      []string
		wantOutput int
		wantRows   int
		withOutput bool
	}{
		{"crashed after receipt", nil, 507, 2, false},
		{"next shutdown has no receipts", []string{coveredShutdown, laterShutdown}, 507, 2, false},
		{"shutdown covers message output", nil, 507, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := []string{
				`{"type":"session.start","timestamp":"2026-09-01T12:00:00Z"}`,
				`{"type":"user.message","data":{"content":"Hello"}}`,
			}
			if tc.withOutput {
				lines = append(lines, `{"type":"assistant.message","timestamp":"2026-09-01T12:00:30Z","data":{"content":"First","model":"gpt-5.4","outputTokens":500}}`)
			}
			lines = append(lines,
				`{"type":"session.shutdown","timestamp":"2026-09-01T12:01:00Z","data":{"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":1000,"outputTokens":500}}}}}`,
				`{"type":"session.usage_record","timestamp":"2026-09-01T12:02:00Z","data":{"usage":{"model":"gpt-5.4","inputTokens":100,"outputTokens":7}}}`,
			)
			lines = append(lines, tc.extra...)
			sess, _, events, err := parseCopilotTestSession(t, writeCopilotJSONL(t, lines...), "local")
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.True(t, sess.HasTotalOutputTokens)
			assert.Equal(t, tc.wantOutput, sess.TotalOutputTokens)
			assert.True(t, sess.HasPeakContextTokens)
			assert.Equal(t, 100, sess.PeakContextTokens)
			require.Len(t, events, tc.wantRows)
			assert.Equal(t, "usage-record", events[0].Source)
			assert.Equal(t, 7, events[0].OutputTokens)
			assert.Equal(t, "shutdown", events[1].Source)
			assert.Equal(t, 1000, events[1].InputTokens)
			assert.Equal(t, 500, events[1].OutputTokens)
		})
	}
}

func TestParseCopilotSession_UsageRecordReportedCost(t *testing.T) {
	const receipt = `{"type":"session.usage_record","timestamp":"2026-09-01T12:01:00Z","data":{"usage":{"model":"gpt-5.4","inputTokens":100,"outputTokens":7}}}`
	const emptyReceipt = `{"type":"session.usage_record","data":{"usage":{}}}`
	const costOnly = `{"type":"session.shutdown","timestamp":"2026-09-01T12:02:00Z","data":{"totalNanoAiu":100000000}}`
	const withMetrics = `{"type":"session.shutdown","timestamp":"2026-09-01T12:02:00Z","data":{"totalNanoAiu":100000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":100,"outputTokens":7}}}}}`
	for _, tc := range []struct {
		name       string
		lines      []string
		wantCost   bool
		wantOutput int
		wantRows   int
	}{
		{"cost only covers receipt", []string{receipt, costOnly}, true, 7, 2},
		{"empty receipts preserve reported cost", []string{receipt, costOnly, emptyReceipt, withMetrics, emptyReceipt}, true, 7, 2},
		{"empty receipts before usable receipt preserve shutdown metrics", []string{emptyReceipt, withMetrics, emptyReceipt, receipt}, false, 14, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := append([]string{
				`{"type":"session.start","timestamp":"2026-09-01T12:00:00Z"}`,
				`{"type":"user.message","data":{"content":"Hello"}}`,
			}, tc.lines...)
			sess, _, events, err := parseCopilotTestSession(t, writeCopilotJSONL(t, lines...), "local")
			require.NoError(t, err)
			require.NotNil(t, sess)
			assert.Equal(t, tc.wantOutput, sess.TotalOutputTokens)
			require.Len(t, events, tc.wantRows)
			assert.Equal(t, "usage-record", events[0].Source)
			if tc.wantCost {
				costEvent := events[len(events)-1]
				require.NotNil(t, costEvent.Cost)
				assert.Equal(t, money.MustParseDollars("0.001"), *costEvent.Cost)
				assert.Equal(t, parser.CopilotReportedCostSource, costEvent.CostSource)
				assert.Zero(t, costEvent.InputTokens)
				assert.Zero(t, costEvent.OutputTokens)
			} else {
				for _, event := range events {
					assert.Nil(t, event.Cost)
					assert.Empty(t, event.CostSource)
				}
			}
		})
	}
}

func collectSkillNames(msgs []parser.ParsedMessage) []string {
	var names []string
	for _, m := range msgs {
		for _, skill := range m.DirectSkills {
			names = append(names, skill.SkillName)
		}
		for _, tc := range m.ToolCalls {
			if tc.SkillName != "" {
				names = append(names, tc.SkillName)
			}
		}
	}
	return names
}

func TestParseCopilotSession_SkillUsageAndDeduplication(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","id":"e0","timestamp":"2026-12-02T10:00:00Z","data":{"sessionId":"skill-dedup"}}`,
		// Standalone user-invoked skill before the first prompt.
		`{"type":"skill.invoked","id":"e1","parentId":"e0","timestamp":"2026-12-02T10:00:01Z","data":{"name":"triage-mail","source":"custom","trigger":"user-invoked","content":"Large skill body that must stay out of visible prose."}}`,
		`{"type":"user.message","id":"e2","parentId":"e1","timestamp":"2026-12-02T10:00:02Z","data":{"content":"Check messages"}}`,
		// Explicit skill tool call (object args) + paired agent-invoked skill.invoked + delivery ref.
		`{"type":"assistant.message","id":"e3","parentId":"e2","timestamp":"2026-12-02T10:00:03Z","data":{"model":"gpt-5.4","toolRequests":[{"toolCallId":"tc-1","name":"skill","arguments":{"skill":"plan-check"}}]}}`,
		`{"type":"tool.execution_start","id":"e4","parentId":"e3","timestamp":"2026-12-02T10:00:03.100Z","data":{"toolCallId":"tc-1","toolName":"skill"}}`,
		`{"type":"tool.execution_complete","id":"e5","parentId":"e4","timestamp":"2026-12-02T10:00:03.200Z","data":{"toolCallId":"tc-1","success":true,"result":{"content":"loaded"}}}`,
		`{"type":"skill.invoked","id":"e6","parentId":"e5","timestamp":"2026-12-02T10:00:03.250Z","data":{"name":"plan-check","source":"project","trigger":"agent-invoked","model":"gpt-5.4","content":"Skill body."}}`,
		`{"type":"skill.context_delivered_ref","id":"e7","parentId":"e6","timestamp":"2026-12-02T10:00:03.260Z","data":{"contentId":"cid-1","source":"skill-plan-check"}}`,
		`{"type":"user.message","id":"e8","parentId":"e6","timestamp":"2026-12-02T10:00:03.270Z","data":{"source":"skill-plan-check","content":"<skill-context name=\"plan-check\">Skill body.</skill-context>"}}`,
		// Repeated invocation of the same skill (stringified JSON args) + paired skill.invoked_ref.
		`{"type":"assistant.message","id":"e9","parentId":"e8","timestamp":"2026-12-02T10:00:04Z","data":{"model":"gpt-5.4","toolRequests":[{"toolCallId":"tc-2","name":"skill","arguments":"{\"skill\":\"plan-check\"}"}]}}`,
		`{"type":"tool.execution_complete","id":"e10","parentId":"e9","timestamp":"2026-12-02T10:00:04.200Z","data":{"toolCallId":"tc-2","success":true,"result":{"content":"loaded"}}}`,
		`{"type":"skill.invoked_ref","id":"e11","parentId":"e10","timestamp":"2026-12-02T10:00:04.250Z","data":{"name":"plan-check","source":"project","trigger":"agent-invoked","model":"gpt-5.4","contentId":"cid-1","contentLength":11}}`,
		// Legacy triggerless skill.invoked paired with a skill tool call whose arguments omitted skill (MCP URI form).
		`{"type":"assistant.message","id":"e12","parentId":"e11","timestamp":"2026-12-02T10:00:05Z","data":{"model":"gpt-5.4","toolRequests":[{"toolCallId":"tc-3","name":"skill","arguments":{"server":"mcp-srv","uri":"skill://docs/SKILL.md"}}]}}`,
		`{"type":"tool.execution_complete","id":"e13","parentId":"e12","timestamp":"2026-12-02T10:00:05.200Z","data":{"toolCallId":"tc-3","success":true,"result":{"content":"loaded"}}}`,
		`{"type":"skill.invoked","id":"e14","parentId":"e13","timestamp":"2026-12-02T10:00:05.250Z","data":{"name":"mcp-docs","content":"Docs skill."}}`,
		// Unmatched agent-invoked event must not fabricate a duplicate invocation.
		`{"type":"skill.invoked_ref","id":"e15","parentId":"e14","timestamp":"2026-12-02T10:00:05.500Z","data":{"name":"orphan-agent","trigger":"agent-invoked","contentId":"cid-x","contentLength":10}}`,
		// Standalone user-invoked reference event (metadata only, no content body).
		`{"type":"skill.invoked_ref","id":"e16","parentId":"e15","timestamp":"2026-12-02T10:00:06Z","data":{"name":"ship-notes","source":"plugin","trigger":"user-invoked","contentId":"cid-2","contentLength":90}}`,
		// Failed skill tool call followed by a user-invoked skill parented to it must not swallow the user invocation.
		`{"type":"assistant.message","id":"e16b","parentId":"e16","timestamp":"2026-12-02T10:00:06.100Z","data":{"model":"gpt-5.4","toolRequests":[{"toolCallId":"tc-fail","name":"skill","arguments":{"skill":"missing-skill"}}]}}`,
		`{"type":"tool.execution_complete","id":"e16c","parentId":"e16b","timestamp":"2026-12-02T10:00:06.200Z","data":{"toolCallId":"tc-fail","success":false,"result":{"content":"not found"}}}`,
		`{"type":"skill.invoked","id":"e16d","parentId":"e16c","timestamp":"2026-12-02T10:00:06.300Z","data":{"name":"slash-after-fail","source":"custom","trigger":"user-invoked","content":"Body"}}`,
		`{"type":"assistant.message","id":"e17","parentId":"e16d","timestamp":"2026-12-02T10:00:07Z","data":{"model":"gpt-5.4","content":"Done."}}`,
	)

	sess, msgs, _, err := parseCopilotTestSession(t, path, "local")
	require.NoError(t, err)
	require.NotNil(t, sess)

	assert.Equal(t, "Check messages", sess.FirstMessage)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.Equal(t, []string{"triage-mail", "plan-check", "plan-check", "mcp-docs", "ship-notes", "missing-skill", "slash-after-fail"}, collectSkillNames(msgs))

	require.NotEmpty(t, msgs)
	assert.Equal(t, "Check messages", msgs[0].Content)
	assert.Empty(t, msgs[0].ToolCalls)
	assert.Equal(t, []parser.SkillInvocation{{SkillName: "triage-mail", Timestamp: "2026-12-02T10:00:01Z"}}, msgs[0].DirectSkills)

	// Verify MCP URI skill call was backfilled directly on the original ParsedToolCall.
	var mcpCall *parser.ParsedToolCall
	for i := range msgs {
		for j := range msgs[i].ToolCalls {
			if msgs[i].ToolCalls[j].ToolUseID == "tc-3" {
				mcpCall = &msgs[i].ToolCalls[j]
			}
		}
	}
	require.NotNil(t, mcpCall)
	assert.Equal(t, "mcp-docs", mcpCall.SkillName)

	// Skill body never leaks into transcript message content.
	for _, m := range msgs {
		assert.NotContains(t, m.Content, "Large skill body")
	}
}

func TestParseCopilotSession_SkillOnlySessionSkipped(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","id":"e0","timestamp":"2026-12-02T10:00:00Z","data":{"sessionId":"skill-only"}}`,
		`{"type":"skill.invoked","id":"e1","parentId":"e0","timestamp":"2026-12-02T10:00:01Z","data":{"name":"triage-mail","trigger":"user-invoked","content":"Body"}}`,
	)
	sess, msgs, _, err := parseCopilotTestSession(t, path, "local")
	require.NoError(t, err)
	assert.Nil(t, sess)
	assert.Nil(t, msgs)
}

func TestParseCopilotSession_SubagentSkillOwnershipAndEmptyChildPruned(t *testing.T) {
	t.Parallel()
	path := writeCopilotJSONL(t,
		`{"type":"session.start","id":"e0","timestamp":"2026-12-02T10:00:00Z","data":{"sessionId":"parent"}}`,
		`{"type":"user.message","id":"e1","parentId":"e0","timestamp":"2026-12-02T10:00:01Z","data":{"content":"Run both checks"}}`,
		`{"type":"assistant.message","id":"e2","parentId":"e1","timestamp":"2026-12-02T10:00:02Z","data":{"model":"gpt-5.4","outputTokens":10,"toolRequests":[{"toolCallId":"tc-p","name":"skill","arguments":{"skill":"parent-skill"}},{"toolCallId":"tc-task-1","name":"task"},{"toolCallId":"tc-task-2","name":"task"}]}}`,
		`{"type":"tool.execution_complete","id":"e3","parentId":"e2","timestamp":"2026-12-02T10:00:02.100Z","data":{"toolCallId":"tc-p","success":true,"result":"ok"}}`,
		`{"type":"skill.invoked","id":"e4","parentId":"e3","timestamp":"2026-12-02T10:00:02.200Z","data":{"name":"parent-skill","trigger":"agent-invoked","content":"body"}}`,
		// Active child with its own skill invocation.
		`{"type":"subagent.started","agentId":"worker","id":"e5","parentId":"e2","timestamp":"2026-12-02T10:00:03Z","data":{"toolCallId":"tc-task-1","model":"gpt-5.4"}}`,
		`{"type":"assistant.message","agentId":"worker","id":"e6","parentId":"e5","timestamp":"2026-12-02T10:00:04Z","data":{"model":"gpt-5.4","outputTokens":5,"toolRequests":[{"toolCallId":"tc-c","name":"skill","arguments":{"skill":"child-skill"}}]}}`,
		`{"type":"tool.execution_complete","agentId":"worker","id":"e7","parentId":"e6","timestamp":"2026-12-02T10:00:04.100Z","data":{"toolCallId":"tc-c","success":true,"result":"ok"}}`,
		`{"type":"skill.invoked_ref","agentId":"worker","id":"e8","parentId":"e7","timestamp":"2026-12-02T10:00:04.200Z","data":{"name":"child-skill","trigger":"agent-invoked","contentId":"cid","contentLength":20}}`,
		// Skill-only child (only a standalone skill.invoked, no real child messages) must be pruned.
		`{"type":"subagent.started","agentId":"empty-child","id":"e9","parentId":"e2","timestamp":"2026-12-02T10:00:05Z","data":{"toolCallId":"tc-task-2","model":"gpt-5.4"}}`,
		`{"type":"skill.invoked","agentId":"empty-child","id":"e10","parentId":"e9","timestamp":"2026-12-02T10:00:05.100Z","data":{"name":"unused-skill","trigger":"user-invoked","content":"body"}}`,
	)

	results, err := newCopilotTestProvider(t).parseSessions(t.Context(), path, "local", "")
	require.NoError(t, err)
	require.Len(t, results, 2, "skill-only child must be pruned")

	parent, child := results[0], results[1]
	assert.Equal(t, "copilot:parent", parent.Session.ID)
	assert.Equal(t, "copilot:parent:subagent:worker", child.Session.ID)
	assert.Equal(t, []string{"parent-skill"}, collectSkillNames(parent.Messages))
	assert.Equal(t, []string{"child-skill"}, collectSkillNames(child.Messages))
}

func TestCopilotReceiptReplyOutput(t *testing.T) {
	for _, tc := range []struct {
		name, firstReceipt, secondReceipt, firstReplyTime, secondReplyTime string
		wantOutput                                                         int
	}{
		{"delayed replies", `95`, `403`, "2026-12-14T10:00:02.001Z", "2026-12-14T10:00:03.001Z", 498},
		{"missing receipt", `95`, ``, "2026-12-14T10:00:02.001Z", "2026-12-14T10:00:03.001Z", 498},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := []string{
				`{"type":"session.start","timestamp":"2026-12-14T10:00:00Z","data":{"sessionId":"receipt-reply"}}`,
				`{"type":"user.message","data":{"content":"hello"}}`,
				`{"type":"session.usage_record","timestamp":"2026-12-14T10:00:02Z","data":{"usage":{"model":"m","outputTokens":` + tc.firstReceipt + `}}}`,
				`{"type":"assistant.message","timestamp":"` + tc.firstReplyTime + `","data":{"content":"x","model":"m","outputTokens":95}}`,
			}
			if tc.secondReceipt != "" {
				lines = append(lines, `{"type":"session.usage_record","timestamp":"2026-12-14T10:00:03Z","data":{"usage":{"model":"m","outputTokens":`+tc.secondReceipt+`}}}`)
			}
			lines = append(lines, `{"type":"assistant.message","timestamp":"`+tc.secondReplyTime+`","data":{"content":"y","model":"m","outputTokens":403}}`)
			session, messages, events, err := parseCopilotTestSession(t, writeCopilotJSONL(t, lines...), "local")
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, tc.wantOutput, session.TotalOutputTokens)
			var remainder, receipts int
			for _, event := range events {
				if event.Source == "usage-record" {
					receipts++
				}
				if event.Source == "transcript-output-remainder" {
					remainder += event.OutputTokens
				}
			}
			assert.Zero(t, remainder)
			wantReceipts := 1
			if tc.secondReceipt != "" {
				wantReceipts++
			}
			assert.Equal(t, wantReceipts, receipts)
			for _, message := range messages {
				if tc.secondReceipt == "" && message.Content == "y" {
					assert.JSONEq(t, `{"output_tokens":403}`, string(message.TokenUsage))
				} else {
					assert.Empty(t, message.TokenUsage)
				}
			}
		})
	}
}

func TestCopilotReceiptReplyBoundary(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
		want  int
	}{
		{"outputless message before reply", []string{
			`{"type":"session.usage_record","timestamp":"2026-12-14T10:00:01Z","data":{"usage":{"model":"m","outputTokens":95}}}`,
			`{"type":"assistant.message","timestamp":"2026-12-14T10:00:01.001Z","data":{"content":"x","outputTokens":95}}`,
			`{"type":"session.usage_record","timestamp":"2026-12-14T10:00:02Z","data":{"usage":{"model":"m","outputTokens":403}}}`,
			`{"type":"assistant.message","timestamp":"2026-12-14T10:00:02.001Z","data":{"content":"thinking"}}`,
			`{"type":"assistant.message","timestamp":"2026-12-14T10:00:02.002Z","data":{"content":"y","outputTokens":403}}`,
		}, 498},
		{"interrupted receipt before resumed turn", []string{
			`{"type":"session.usage_record","timestamp":"2026-12-14T10:00:01Z","data":{"usage":{"model":"m","outputTokens":50}}}`,
			`{"type":"assistant.message","timestamp":"2026-12-14T10:00:01.001Z","data":{"content":"thinking"}}`,
			`{"type":"user.message","timestamp":"2026-12-14T10:00:02Z","data":{"content":"resume"}}`,
			`{"type":"assistant.message","timestamp":"2026-12-14T10:00:03Z","data":{"content":"reply","outputTokens":40}}`,
		}, 90},
		{"timestamp tie", []string{
			`{"type":"session.usage_record","timestamp":"2026-12-14T10:00:01Z","data":{"usage":{"model":"m","outputTokens":95}}}`,
			`{"type":"assistant.message","timestamp":"2026-12-14T10:00:02Z","data":{"content":"x","model":"m","outputTokens":95}}`,
			`{"type":"session.usage_record","timestamp":"2026-12-14T10:00:02Z","data":{"usage":{"model":"m","outputTokens":403}}}`,
			`{"type":"assistant.message","timestamp":"2026-12-14T10:00:02.001Z","data":{"content":"y","model":"m","outputTokens":403}}`,
		}, 498},
		{"unrecorded late reply", []string{
			`{"type":"session.usage_record","timestamp":"2026-12-14T10:00:01Z","data":{"usage":{"model":"m","outputTokens":300}}}`,
			`{"type":"session.usage_record","timestamp":"2026-12-14T10:00:02Z","data":{"usage":{"model":"m","outputTokens":50}}}`,
			`{"type":"assistant.message","timestamp":"2026-12-14T10:00:02.001Z","data":{"content":"x","model":"m","outputTokens":50}}`,
			`{"type":"assistant.message","timestamp":"2026-12-14T11:00:02Z","data":{"content":"y","model":"m","outputTokens":100}}`,
		}, 450},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := append([]string{`{"type":"session.start","timestamp":"2026-12-14T10:00:00Z","data":{"sessionId":"boundary"}}`, `{"type":"user.message","data":{"content":"hello"}}`}, tc.lines...)
			session, _, _, err := parseCopilotTestSession(t, writeCopilotJSONL(t, lines...), "local")
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, tc.want, session.TotalOutputTokens)
		})
	}
}

func TestCopilotWorkspaceNameYAML(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{`"Fix: the login bug"`, "Fix: the login bug"},
		{`'It''s fixed'`, "It's fixed"},
		{"|-\n  Fix login\n  and retry", "Fix login and retry"},
		{"Plain title # comment", "Plain title"},
		{`"  "`, ""},
		{`"unclosed`, ""},
	} {
		path := writeDirSession(t, "named", nil, "name: "+tc.value+"\n")
		assert.Equal(t, tc.want, readCopilotWorkspaceName(path))
	}
}

func TestCopilotResumedCharges(t *testing.T) {
	const start = `{"type":"session.start","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"resumed"}}`
	const first = `{"type":"session.shutdown","timestamp":"2026-09-01T10:01:00Z","data":{"totalNanoAiu":8000000000,"modelMetrics":{"z":{"totalNanoAiu":6000000000,"usage":{"outputTokens":3}},"a":{"totalNanoAiu":2000000000,"usage":{"inputTokens":5,"outputTokens":4}}}}}`
	const second = `{"type":"session.shutdown","timestamp":"2026-09-02T10:01:00Z","data":{"totalNanoAiu":%d,"modelMetrics":{"m":{"usage":{"outputTokens":5}}}}}`
	const reply = `{"type":"assistant.message","timestamp":"2026-09-03T10:01:00Z","data":{"model":"m","content":"later","outputTokens":7}}`
	for _, tc := range []struct {
		name  string
		total int64
		want  []int64
	}{
		{"increase", 12000000000, []int64{60000, 20000, 40000}},
		{"correction", 4000000000, []int64{30000, 10000, 0}},
		{"zero", 0, []int64{0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeCopilotJSONL(t, start, first, fmt.Sprintf(second, tc.total), reply)
			session, _, rows := parseCopilotFull(t, path, "local")
			assert.Equal(t, 19, session.TotalOutputTokens)
			require.Len(t, rows, len(tc.want))
			for i, row := range rows {
				require.NotNil(t, row.Cost)
				assert.Equal(t, tc.want[i], row.Cost.Microdollars)
				assert.Equal(t, "exact", row.CostStatus)
				assert.Equal(t, "copilot-settled", row.CostSource)
			}
		})
	}
	t.Run("missing model price", func(t *testing.T) {
		const shutdown = `{"type":"session.shutdown","data":{"totalNanoAiu":8000000000,"modelMetrics":{"gpt-5.4":{"usage":{"inputTokens":1000}},"unknown-model-x":{"usage":{"inputTokens":3000}}}}}`
		path := writeCopilotJSONL(t, start, shutdown, reply)
		_, _, rows := parseCopilotFull(t, path, "local")
		require.Len(t, rows, 2)
		for _, row := range rows {
			require.NotNil(t, row.Cost)
			assert.Equal(t, int64(row.InputTokens)*20, row.Cost.Microdollars)
		}
	})
	t.Run("unchanged bill on quit", func(t *testing.T) {
		path := writeCopilotJSONL(t, start, first, `{"type":"session.shutdown","data":{"totalNanoAiu":8000000000}}`, reply)
		_, _, rows := parseCopilotFull(t, path, "local")
		require.Len(t, rows, 2)
		for i, want := range []int64{60000, 20000} {
			require.NotNil(t, rows[i].Cost)
			assert.Equal(t, want, rows[i].Cost.Microdollars)
			assert.Equal(t, "copilot-settled", rows[i].CostSource)
		}
	})
	t.Run("partial model charges", func(t *testing.T) {
		path := writeCopilotJSONL(t, start, first, `{"type":"session.shutdown","data":{"totalNanoAiu":12000000000,"modelMetrics":{"a":{"totalNanoAiu":5000000000,"usage":{"outputTokens":3}},"z":{"usage":{"outputTokens":1}}}}}`, reply)
		_, _, rows := parseCopilotFull(t, path, "local")
		require.Len(t, rows, 4)
		require.NotNil(t, rows[2].Cost)
		require.NotNil(t, rows[3].Cost)
		assert.Equal(t, int64(30000), rows[2].Cost.Microdollars)
		assert.Equal(t, int64(10000), rows[3].Cost.Microdollars)
	})
	t.Run("catalog estimates per charge", func(t *testing.T) {
		const bill = `{"type":"session.shutdown","data":{"totalNanoAiu":%d,"modelMetrics":{"claude-opus-4.6":{"usage":{"inputTokens":1000000,"outputTokens":100000,"cacheReadTokens":900000,"cacheWriteTokens":50000}},"claude-haiku-4.5":{"usage":{"outputTokens":10}}}}}`
		path := writeCopilotJSONL(t, start, fmt.Sprintf(bill, int64(100000000000)), fmt.Sprintf(bill, int64(200000000000)), reply)
		_, _, rows := parseCopilotFull(t, path, "local")
		require.Len(t, rows, 4)
		for i, want := range []int64{14, 999986, 14, 999986} {
			require.NotNil(t, rows[i].Cost)
			assert.Equal(t, want, rows[i].Cost.Microdollars)
		}
	})
	t.Run("no model rows", func(t *testing.T) {
		path := writeCopilotJSONL(t, start, `{"type":"session.shutdown","data":{"totalNanoAiu":12000000000}}`, reply)
		_, msgs, rows := parseCopilotFull(t, path, "local")
		require.Len(t, rows, 1)
		require.NotNil(t, rows[0].Cost)
		assert.Equal(t, int64(120000), rows[0].Cost.Microdollars)
		assert.Equal(t, parser.CopilotReportedCostSource, rows[0].CostSource)
		assert.JSONEq(t, `{"output_tokens":7}`, string(msgs[0].TokenUsage))
	})
}

func TestCopilotResumedChargeOwnership(t *testing.T) {
	root := t.TempDir()
	store := createCopilotUsageStore(t, root)
	_, err := store.ExecContext(t.Context(), `
		INSERT INTO sessions VALUES ('resumed');
		INSERT INTO assistant_usage_events (session_id, model, output_tokens, created_at)
		VALUES ('resumed', 'm', 3, '2026-09-01T10:00:01Z');`)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, agent, store string
	}{
		{"parent with store", "", filepath.Join(root, "session-store.db")},
		{"child with store", "worker", filepath.Join(root, "session-store.db")},
		{"child without store", "worker", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeCopilotJSONL(t,
				`{"type":"session.start","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"resumed"}}`,
				`{"type":"user.message","data":{"content":"Hello"}}`,
				`{"type":"session.shutdown","timestamp":"2026-09-01T10:00:02Z","data":{"totalNanoAiu":8000000000,"modelMetrics":{"m":{"usage":{"outputTokens":3}}}}}`,
				`{"type":"subagent.started","agentId":"worker","data":{"toolCallId":"launch"}}`,
				fmt.Sprintf(`{"type":"assistant.message","agentId":%q,"timestamp":"2026-09-02T10:00:00Z","data":{"model":"m","content":"later","outputTokens":7}}`, tc.agent),
			)
			results, err := newCopilotTestProvider(t).parseSessions(t.Context(), path, "local", tc.store)
			require.NoError(t, err)
			require.NotEmpty(t, results)
			rows := results[0].UsageEvents
			require.NotEmpty(t, rows)
			if tc.store != "" {
				assert.Equal(t, "session-store", rows[0].Source)
			}
			report := rows[len(rows)-1]
			require.NotNil(t, report.Cost)
			assert.Equal(t, int64(80000), report.Cost.Microdollars)
			assert.Equal(t, parser.CopilotReportedCostSource, report.CostSource)
		})
	}
}

func TestCopilotShutdownReplyWithoutModel(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","timestamp":"2026-09-01T10:00:00Z","data":{"sessionId":"unnamed"}}`,
		`{"type":"user.message","data":{"content":"Hello"}}`,
		`{"type":"assistant.message","data":{"content":"reply","outputTokens":100}}`,
		`{"type":"session.shutdown","data":{"modelMetrics":{"other":{"usage":{"inputTokens":10}}}}}`,
	)
	results, err := newCopilotTestProvider(t).parseSessions(t.Context(), path, "local", "")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, 100, results[0].Session.TotalOutputTokens)
	require.Len(t, results[0].UsageEvents, 1)
	assert.Equal(t, "other", results[0].UsageEvents[0].Model)
}

func TestParseCopilotSession_RepeatedBillDoesNotCoverLaterReceipt(t *testing.T) {
	path := writeCopilotJSONL(t,
		`{"type":"session.start","timestamp":"2026-09-01T12:00:00Z"}`,
		`{"type":"user.message","data":{"content":"Hello"}}`,
		`{"type":"session.shutdown","timestamp":"2026-09-01T12:01:00Z","data":{"totalNanoAiu":100000000,"modelMetrics":{"gpt-5.4":{"usage":{"outputTokens":7}}}}}`,
		`{"type":"session.usage_record","timestamp":"2026-09-01T12:02:00Z","data":{"usage":{"model":"gpt-5.4","outputTokens":12,"copilotUsage":{"totalNanoAiu":200000000}}}}`,
		`{"type":"session.shutdown","timestamp":"2026-09-01T12:03:00Z","data":{"totalNanoAiu":100000000}}`,
	)
	sess, _, events, err := parseCopilotTestSession(t, path, "local")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 19, sess.TotalOutputTokens)
	require.NotEmpty(t, events)
	for _, event := range events {
		assert.Nil(t, event.Cost, "the earlier bill would suppress estimates for the later call")
	}
}
