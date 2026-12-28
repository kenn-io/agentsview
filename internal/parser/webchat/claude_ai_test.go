package webchat

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

const testExportJSON = `[
  {
    "uuid": "conv-001",
    "name": "Test Chat",
    "summary": "A test conversation",
    "created_at": "2026-01-15T10:00:00.000000Z",
    "updated_at": "2026-01-15T10:30:00.000000Z",
    "account": {"uuid": "acct-1"},
    "chat_messages": [
      {
        "uuid": "msg-001",
        "text": "Hello, how are you?",
        "content": [{"type": "text", "text": "Hello, how are you?"}],
        "sender": "human",
        "created_at": "2026-01-15T10:00:00.000000Z",
        "updated_at": "2026-01-15T10:00:00.000000Z",
        "attachments": [],
        "files": []
      },
      {
        "uuid": "msg-002",
        "text": "I'm doing well, thanks!",
        "content": [{"type": "text", "text": "I'm doing well, thanks!"}],
        "sender": "assistant",
        "created_at": "2026-01-15T10:00:30.000000Z",
        "updated_at": "2026-01-15T10:00:30.000000Z",
        "attachments": [],
        "files": []
      }
    ]
  },
  {
    "uuid": "conv-002",
    "name": "",
    "summary": "",
    "created_at": "2026-01-16T12:00:00.000000Z",
    "updated_at": "2026-01-16T12:05:00.000000Z",
    "account": {"uuid": "acct-1"},
    "chat_messages": []
  },
  {
    "uuid": "conv-003",
    "name": "Second Chat",
    "summary": "",
    "created_at": "2026-01-17T08:00:00.000000Z",
    "updated_at": "2026-01-17T08:10:00.000000Z",
    "account": {"uuid": "acct-1"},
    "chat_messages": [
      {
        "uuid": "msg-003",
        "text": "What is Go?",
        "content": [{"type": "text", "text": "What is Go?"}],
        "sender": "human",
        "created_at": "2026-01-17T08:00:00.000000Z",
        "updated_at": "2026-01-17T08:00:00.000000Z",
        "attachments": [],
        "files": []
      }
    ]
  }
]`

func TestParseClaudeAIExport(t *testing.T) {
	t.Parallel()
	var results []parser.ParseResult
	err := parseClaudeAIExport(
		strings.NewReader(testExportJSON),
		func(r parser.ParseResult) error {
			results = append(results, r)
			return nil
		},
	)
	require.NoError(t, err)

	// conv-002 has no messages, should be skipped.
	require.Len(t, results, 2)

	// First conversation.
	s := results[0].Session
	assert.Equal(t, "claude-ai:conv-001", s.ID)
	assert.Equal(t, "claude.ai", s.Project)
	assert.Equal(t, "local", s.Machine)
	assert.Equal(t, parser.AgentClaudeAI, s.Agent)
	assert.Equal(t, "Hello, how are you?", s.FirstMessage)
	assert.Equal(t, "Test Chat", s.SessionName)
	assert.Equal(t, 2, s.MessageCount)
	assert.Equal(t, 1, s.UserMessageCount)
	assert.Equal(t, "2026-01-15T10:00:00.000000Z",
		s.StartedAt.Format("2006-01-02T15:04:05.000000Z"),
	)

	msgs := results[0].Messages
	require.Len(t, msgs, 2)
	assert.Equal(t, 0, msgs[0].Ordinal)
	assert.Equal(t, parser.RoleUser, msgs[0].Role)
	assert.Equal(t, "Hello, how are you?", msgs[0].Content)
	assert.Equal(t, 1, msgs[1].Ordinal)
	assert.Equal(t, parser.RoleAssistant, msgs[1].Role)

	// Third conversation (second result).
	s2 := results[1].Session
	assert.Equal(t, "claude-ai:conv-003", s2.ID)
	assert.Equal(t, 1, s2.MessageCount)
	assert.Equal(t, 1, s2.UserMessageCount)
}

func TestParseClaudeAIExport_ContentBlocks(t *testing.T) {
	t.Parallel()
	input := `[{
		"uuid": "conv-blocks",
		"name": "Block Test",
		"created_at": "2026-01-20T10:00:00.000000Z",
		"updated_at": "2026-01-20T10:05:00.000000Z",
		"account": {"uuid": "acct-1"},
		"chat_messages": [
			{
				"uuid": "m1",
				"text": "This block is not supported on your current device yet.",
				"content": [
					{"type": "text", "text": "First part."},
					{"type": "tool_use", "text": ""},
					{"type": "tool_result", "text": ""},
					{"type": "text", "text": "Second part."}
				],
				"sender": "assistant",
				"created_at": "2026-01-20T10:00:00.000000Z"
			},
			{
				"uuid": "m2",
				"text": "",
				"content": [
					{"type": "thinking", "thinking": "deep thought"},
					{"type": "text", "text": "The answer."}
				],
				"sender": "assistant",
				"created_at": "2026-01-20T10:01:00.000000Z"
			}
		]
	}]`

	var results []parser.ParseResult
	err := parseClaudeAIExport(
		strings.NewReader(input),
		func(r parser.ParseResult) error {
			results = append(results, r)
			return nil
		},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)

	msgs := results[0].Messages

	// Message with tool_use/tool_result blocks should use
	// text blocks, not the truncated top-level text.
	assert.Equal(t, "First part.\n\nSecond part.", msgs[0].Content)
	assert.False(t, msgs[0].HasThinking)

	// Message with thinking block.
	assert.Contains(t, msgs[1].Content, "[Thinking]")
	assert.Contains(t, msgs[1].Content, "deep thought")
	assert.Contains(t, msgs[1].Content, "The answer.")
	assert.True(t, msgs[1].HasThinking)
}

func TestParseClaudeAIExport_AttachmentContent(t *testing.T) {
	t.Parallel()
	input := `[{
		"uuid": "conv-attachments",
		"name": "Attachment Test",
		"created_at": "2026-01-21T10:00:00.000000Z",
		"updated_at": "2026-01-21T10:05:00.000000Z",
		"account": {"uuid": "acct-1"},
		"chat_messages": [
			{
				"uuid": "m1",
				"text": "Here is the base idea.",
				"content": [
					{"type": "text", "text": "Here is the base idea."}
				],
				"sender": "assistant",
				"created_at": "2026-01-21T10:00:00.000000Z",
				"attachments": [
					{
						"file_name": "notes.md",
						"extracted_content": "line one\nline two"
					}
				]
			}
		]
	}]`

	var results []parser.ParseResult
	err := parseClaudeAIExport(
		strings.NewReader(input),
		func(r parser.ParseResult) error {
			results = append(results, r)
			return nil
		},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)

	msgs := results[0].Messages
	require.Len(t, msgs, 1)

	assert.Equal(
		t,
		"Here is the base idea.\n\n[Attachment: notes.md]\nline one\nline two",
		msgs[0].Content,
	)
}

func TestParseClaudeAIExport_AttachmentFallbackPaths(t *testing.T) {
	t.Parallel()
	input := `[{
		"uuid": "conv-attachment-fallbacks",
		"name": "Attachment Fallback Test",
		"created_at": "2026-01-21T11:00:00.000000Z",
		"updated_at": "2026-01-21T11:05:00.000000Z",
		"account": {"uuid": "acct-1"},
		"chat_messages": [
			{
				"uuid": "m1",
				"text": "Top-level text survives.",
				"content": [],
				"sender": "assistant",
				"created_at": "2026-01-21T11:00:00.000000Z",
				"attachments": [
					{
						"extracted_content": "attachment with no filename"
					}
				]
			},
			{
				"uuid": "m2",
				"text": "Fallback text survives too.",
				"content": [
					{"type": "tool_use", "text": ""}
				],
				"sender": "assistant",
				"created_at": "2026-01-21T11:01:00.000000Z",
				"attachments": [
					{
						"extracted_content": "attachment after unsupported block"
					}
				]
			}
		]
	}]`

	var results []parser.ParseResult
	err := parseClaudeAIExport(
		strings.NewReader(input),
		func(r parser.ParseResult) error {
			results = append(results, r)
			return nil
		},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)

	msgs := results[0].Messages
	require.Len(t, msgs, 2)
	assert.Equal(t,
		"Top-level text survives.\n\nattachment with no filename",
		msgs[0].Content,
	)
	assert.Equal(t,
		"Fallback text survives too.\n\nattachment after unsupported block",
		msgs[1].Content,
	)
}

func TestParseClaudeAIExport_IgnoredAttachments(t *testing.T) {
	t.Parallel()
	input := `[{
		"uuid": "conv-attachments-ignored",
		"name": "Attachment Ignore Test",
		"created_at": "2026-01-22T10:00:00.000000Z",
		"updated_at": "2026-01-22T10:05:00.000000Z",
		"account": {"uuid": "acct-1"},
		"chat_messages": [
			{
				"uuid": "m1",
				"text": "User prompt",
				"content": [
					{"type": "text", "text": "User prompt"}
				],
				"sender": "human",
				"created_at": "2026-01-22T10:00:00.000000Z"
			},
			{
				"uuid": "m2",
				"text": "Response kept the same.",
				"content": [
					{"type": "text", "text": "Response kept the same."}
				],
				"sender": "assistant",
				"created_at": "2026-01-22T10:01:00.000000Z",
				"attachments": [
					{"file_name": "empty.txt", "extracted_content": ""},
					{"file_name": "noop.txt", "extracted_content": "   "},
					{"file_name": "missing.txt"},
					{
						"file_name": "metadata.json",
						"mime_type": "application/json",
						"metadata": {"unexpected": "value"}
					}
				]
			}
		]
	}]`

	var results []parser.ParseResult
	err := parseClaudeAIExport(
		strings.NewReader(input),
		func(r parser.ParseResult) error {
			results = append(results, r)
			return nil
		},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)

	msgs := results[0].Messages
	require.Len(t, msgs, 2)

	assert.Equal(t, "User prompt", msgs[0].Content)
	assert.Equal(t, "Response kept the same.", msgs[1].Content)
	assert.NotContains(t, msgs[1].Content, "metadata.json")
	assert.NotContains(t, msgs[1].Content, "unexpected")
}

func TestParseClaudeAIExport_TextFallbackPreservesWhitespace(t *testing.T) {
	t.Parallel()
	input := `[{
		"uuid": "conv-fallback",
		"name": "Fallback Test",
		"created_at": "2026-01-23T10:00:00.000000Z",
		"updated_at": "2026-01-23T10:05:00.000000Z",
		"account": {"uuid": "acct-1"},
		"chat_messages": [
			{
				"uuid": "m1",
				"text": "  keep surrounding whitespace  ",
				"content": [],
				"sender": "assistant",
				"created_at": "2026-01-23T10:00:00.000000Z",
				"attachments": []
			}
		]
	}]`

	var results []parser.ParseResult
	err := parseClaudeAIExport(
		strings.NewReader(input),
		func(r parser.ParseResult) error {
			results = append(results, r)
			return nil
		},
	)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Len(t, results[0].Messages, 1)
	assert.Equal(
		t,
		"  keep surrounding whitespace  ",
		results[0].Messages[0].Content,
	)
}

func TestParseClaudeAIExport_EmptyArray(t *testing.T) {
	t.Parallel()
	var results []parser.ParseResult
	err := parseClaudeAIExport(
		strings.NewReader("[]"),
		func(r parser.ParseResult) error {
			results = append(results, r)
			return nil
		},
	)
	require.NoError(t, err)
	assert.Empty(t, results)
}

// A wrong-typed field ahead of the UUID and name must not hide either.
func TestParseClaudeAIExport_UnreadableKeepsIDAndName(t *testing.T) {
	p, ok := newTestProvider(parser.AgentClaudeAI, parser.ProviderConfig{})
	require.True(t, ok)
	exporter, ok := p.(ClaudeAIExportParser)
	require.True(t, ok)
	calls := 0
	require.NoError(t, exporter.ParseClaudeAIExport(
		strings.NewReader(`[{"created_at":1,"uuid":"late","name":"Trip plan"}]`),
		func(r parser.ParseResult, err error) error {
			calls++
			require.Error(t, err)
			assert.Equal(t, "claude-ai:late", r.Session.ID)
			assert.Equal(t, "Trip plan", r.Session.SessionName)
			return nil
		},
	))
	assert.Equal(t, 1, calls)
}

func TestParseClaudeAIExport_InvalidJSON(t *testing.T) {
	t.Parallel()
	err := parseClaudeAIExport(
		strings.NewReader("{not json"),
		func(r parser.ParseResult) error { return nil },
	)
	require.Error(t, err)
}

func TestParseClaudeAIDetail_SelectedPath(t *testing.T) {
	const question = `{"uuid":"q","parent_message_uuid":"00000000-0000-4000-8000-000000000000","sender":"human","content":[{"type":"text","text":"Question"}]}`
	const first = `{"uuid":"a","parent_message_uuid":"q","sender":"assistant","content":[{"type":"text","text":"First"}]}`
	const retry = `{"uuid":"retry","parent_message_uuid":"q","sender":"assistant","content":[{"type":"text","text":"Retry"}]}`
	const more = `{"uuid":"q2","parent_message_uuid":"a","sender":"human","content":[{"type":"text","text":"More"}]},{"uuid":"a2","parent_message_uuid":"q2","sender":"assistant","content":[{"type":"text","text":"Answer"}]}`
	const edit = `{"uuid":"edited","parent_message_uuid":"00000000-0000-4000-8000-000000000000","sender":"human","content":[{"type":"text","text":"Edited"}]},{"uuid":"b","parent_message_uuid":"edited","sender":"assistant","content":[{"type":"text","text":"Second"}]}`
	for _, tt := range []struct {
		name, leaf string
		want       []string
	}{
		{"edit", "b", []string{"Edited", "Second"}},
		{"switch back", "a2", []string{"Question", "First", "More", "Answer"}},
		{"retry", "retry", []string{"Question", "Retry"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := `{"uuid":"tree","created_at":"2026-03-01T10:00:00Z","updated_at":"2026-03-01T10:05:00Z","current_leaf_message_uuid":"` + tt.leaf + `","chat_messages":[` + edit + "," + more + "," + retry + "," + first + "," + question + `,{"uuid":"orphan","parent_message_uuid":"missing"},{"uuid":"invalid","parent_message_uuid":null}]}`
			result, err := ParseClaudeAIDetail([]byte(input))
			require.NoError(t, err)
			var contents []string
			for i, m := range result.Messages {
				contents = append(contents, m.Content)
				assert.Equal(t, i, m.Ordinal)
			}
			assert.Equal(t, tt.want, contents)
			assert.Equal(t, len(tt.want), result.Session.MessageCount)
		})
	}
}

func TestParseClaudeAIDetail_NullableRoot(t *testing.T) {
	for _, tc := range []struct {
		name   string
		parent string
	}{
		{"null", `,"parent_message_uuid":null`},
		{"absent", ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const start = `{"uuid":"tree","created_at":"2026-03-01T10:00:00Z","updated_at":"2026-03-01T10:05:00Z",`
			question := `{"uuid":"q","sender":"human","text":"Question"` + tc.parent + `}`
			result, err := ParseClaudeAIDetail([]byte(start + `"current_leaf_message_uuid":"q","chat_messages":[` + question + `]}`))
			require.NoError(t, err)
			require.Len(t, result.Messages, 1)
			assert.Equal(t, "Question", result.Messages[0].Content)

			const other = `{"uuid":"other","sender":"human","text":"Unselected","parent_message_uuid":"00000000-0000-4000-8000-000000000000"}`
			const reply = `{"uuid":"a","sender":"assistant","text":"Reply","parent_message_uuid":"q"}`
			result, err = ParseClaudeAIDetail([]byte(start + `"current_leaf_message_uuid":"a","chat_messages":[` + other + `,` + question + `,` + reply + `]}`))
			require.NoError(t, err)
			require.Len(t, result.Messages, 2)
			assert.Equal(t, "Question", result.Messages[0].Content)
			assert.Equal(t, "Reply", result.Messages[1].Content)
		})
	}
}

func TestParseClaudeAIDetail_InvalidTree(t *testing.T) {
	const question = `{"uuid":"q","parent_message_uuid":"00000000-0000-4000-8000-000000000000","sender":"human"}`
	const answer = `{"uuid":"a","parent_message_uuid":"q","sender":"assistant"}`
	for _, tt := range []struct{ name, leaf, messages, err string }{
		{"null leaf", `"current_leaf_message_uuid":null,`, question + "," + answer, "expected current_leaf"},
		{"absent leaf", "", question + "," + answer, "expected current_leaf"},
		{"numeric leaf", `"current_leaf_message_uuid":42,`, question + "," + answer, "expected current_leaf"},
		{"empty leaf", `"current_leaf_message_uuid":"",`, question + "," + answer, "expected current_leaf"},
		{"root leaf", `"current_leaf_message_uuid":"00000000-0000-4000-8000-000000000000",`, question + "," + answer, "expected current_leaf"},
		{"missing leaf message", `"current_leaf_message_uuid":"missing",`, question + "," + answer, "message missing is missing"},
		{"numeric parent", `"current_leaf_message_uuid":"a",`, question + `,{"uuid":"a","parent_message_uuid":42}`, "parent must be a string"},
		{"orphan parent", `"current_leaf_message_uuid":"a",`, question + `,{"uuid":"a","parent_message_uuid":"missing"}`, "message missing is missing"},
		{"cycle", `"current_leaf_message_uuid":"a",`, `{"uuid":"q","parent_message_uuid":"a"},` + answer, "cycle"},
		{"duplicate", `"current_leaf_message_uuid":"a",`, question + "," + answer + "," + answer, "duplicate message uuid a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := `{"uuid":"tree","created_at":"2026-03-01T10:00:00Z","updated_at":"2026-03-01T10:05:00Z",` + tt.leaf + `"chat_messages":[` + tt.messages + `]}`
			result, err := ParseClaudeAIDetail([]byte(input))
			require.ErrorContains(t, err, tt.err)
			assert.Empty(t, result.Messages)
		})
	}
}

func TestParseClaudeAIExport_IgnoresTreeFields(t *testing.T) {
	for _, tt := range []struct {
		name, messages, leaf string
		want                 []string
		lastUUID             string
	}{
		{"null leaf 1", `{"uuid":"q","sender":"human","text":"Question"},{"uuid":"a","sender":"assistant","text":"Answer"}`, "null", []string{"Question", "Answer"}, "a"},
		{"null leaf 3", `{"sender":"human","text":"Question","parent_message_uuid":null},{"sender":"assistant","text":"Answer","parent_message_uuid":null}`, "null", []string{"Question", "Answer"}, ""},
		{"tree fields 1", `{"uuid":"q","parent_message_uuid":"00000000-0000-4000-8000-000000000000","sender":"human","text":"Question"},{"uuid":"a","parent_message_uuid":"q","sender":"assistant","text":"First"},{"uuid":"b","parent_message_uuid":"q","sender":"assistant","text":"Second"}`, `"a"`, []string{"Question", "First", "Second"}, "b"},
		{"tree fields 2", `{"uuid":"same","sender":"human","text":"Question"},{"uuid":"same","sender":"assistant","text":"First"},{"uuid":"b","parent_message_uuid":"missing","sender":"assistant","text":"Second"}`, `"a"`, []string{"Question", "First", "Second"}, "b"},
		{"tree fields 3", `{"uuid":"q","parent_message_uuid":"b","sender":"human","text":"Question"},{"uuid":"a","parent_message_uuid":"q","sender":"assistant","text":"First"},{"uuid":"b","parent_message_uuid":"a","sender":"assistant","text":"Second"}`, `"a"`, []string{"Question", "First", "Second"}, "b"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := `[null,{"uuid":"export","created_at":"2026-03-01T10:00:00Z","updated_at":"2026-03-01T10:05:00Z","current_leaf_message_uuid":` + tt.leaf + `,"chat_messages":[` + tt.messages + `]}]`
			var results []parser.ParseResult
			require.NoError(t, parseClaudeAIExport(strings.NewReader(input), func(r parser.ParseResult) error { results = append(results, r); return nil }))
			require.Len(t, results, 1)
			require.Len(t, results[0].Messages, len(tt.want))
			for i, want := range tt.want {
				assert.Equal(t, want, results[0].Messages[i].Content)
			}
			assert.Equal(t, tt.lastUUID, results[0].Messages[len(tt.want)-1].SourceUUID)
		})
	}
}

// The block shape matches the Claude Desktop cache of a merged-Claude
// agentic chat: an assistant turn holds text, tool_use, tool_result, and
// text blocks in order, and a tool_result names its call by tool_use_id.
func TestParseClaudeAIDetail_ToolBlocks(t *testing.T) {
	t.Parallel()
	const detail = `{
  "uuid": "agentic-chat",
  "name": "Rename a file",
  "created_at": "2026-12-01T09:00:00Z",
  "updated_at": "2026-12-01T09:01:00Z",
  "current_leaf_message_uuid": "a1",
  "chat_messages": [
    {"uuid": "q1", "parent_message_uuid": "00000000-0000-4000-8000-000000000000",
     "sender": "human", "created_at": "2026-12-01T09:00:00Z",
     "content": [{"type": "text", "text": "Rename hello.txt"}]},
    {"uuid": "a1", "parent_message_uuid": "q1",
     "sender": "assistant", "created_at": "2026-12-01T09:00:30Z",
     "content": [
       {"type": "text", "text": "Renaming it now."},
       {"type": "tool_use", "id": "cblk_one", "name": "Bash",
        "input": {"command": "mv hello.txt hello2.txt", "description": "Rename file"}},
       {"type": "tool_result", "tool_use_id": "cblk_one", "name": "Bash", "is_error": false,
        "content": [{"type": "text", "text": "renamed"}]},
       {"type": "tool_use", "id": "cblk_two", "name": "mcp__remote-devices__device_bash",
        "input": {"command": "cat hello3.txt"}},
       {"type": "tool_result", "tool_use_id": "cblk_two", "is_error": true,
        "content": [{"type": "text", "text": "No such file"}]},
       {"type": "tool_result", "tool_use_id": "cblk_unknown",
        "content": [{"type": "text", "text": "orphan"}]},
       {"type": "tool_use", "id": "cblk_nameless", "input": {}},
       {"type": "text", "text": "Done."}
     ]}
  ]
}`
	result, err := ParseClaudeAIDetail([]byte(detail))
	require.NoError(t, err)
	require.Len(t, result.Messages, 2)

	user := result.Messages[0]
	assert.Equal(t, "Rename hello.txt", user.Content)
	assert.False(t, user.HasToolUse)
	assert.Empty(t, user.ToolCalls)

	asst := result.Messages[1]
	assert.Equal(t,
		"Renaming it now.\n\n[Bash: Rename file]\n$ mv hello.txt hello2.txt\n\n"+
			"[Tool: mcp__remote-devices__device_bash]\n\nDone.",
		asst.Content,
	)
	assert.Equal(t, len(asst.Content), asst.ContentLength)
	assert.True(t, asst.HasToolUse)
	assert.Equal(t, []parser.ParsedToolCall{
		{
			ToolUseID: "cblk_one",
			ToolName:  "Bash",
			Category:  "Bash",
			InputJSON: `{"command": "mv hello.txt hello2.txt", "description": "Rename file"}`,
			Rendering: "[Bash: Rename file]\n$ mv hello.txt hello2.txt",
			ResultEvents: []parser.ParsedToolResultEvent{{
				ToolUseID: "cblk_one", Source: "tool_result", Content: "renamed",
			}},
		},
		{
			ToolUseID: "cblk_two",
			ToolName:  "mcp__remote-devices__device_bash",
			Category:  "Other",
			InputJSON: `{"command": "cat hello3.txt"}`,
			Rendering: "[Tool: mcp__remote-devices__device_bash]",
			ResultEvents: []parser.ParsedToolResultEvent{{
				ToolUseID: "cblk_two", Source: "tool_result", Status: "errored",
				Content: "No such file",
			}},
		},
	}, asst.ToolCalls)
}

// A message whose blocks hold only tool calls still shows the top-level
// text an export carries alongside them.
func TestParseClaudeAIExport_ToolOnlyBlocksKeepTopLevelText(t *testing.T) {
	t.Parallel()
	const export = `[{
  "uuid": "tool-only",
  "name": "Tools",
  "created_at": "2026-12-01T09:00:00Z",
  "updated_at": "2026-12-01T09:01:00Z",
  "chat_messages": [
    {"uuid": "a1", "sender": "assistant", "created_at": "2026-12-01T09:00:30Z",
     "text": "Listing the folder.",
     "content": [{"type": "tool_use", "id": "t1", "name": "Bash", "input": {"command": "ls"}}]}
  ]
}]`
	var results []parser.ParseResult
	p := &claudeAIImportOnlyProvider{}
	require.NoError(t, p.ParseClaudeAIExport(strings.NewReader(export), func(r parser.ParseResult, err error) error {
		require.NoError(t, err)
		results = append(results, r)
		return nil
	}))
	require.Len(t, results, 1)
	require.Len(t, results[0].Messages, 1)
	assert.Equal(t, "Listing the folder.\n\n[Bash]\n$ ls", results[0].Messages[0].Content)
	require.Len(t, results[0].Messages[0].ToolCalls, 1)
	assert.Equal(t, "t1", results[0].Messages[0].ToolCalls[0].ToolUseID)
}

// Attachment text survives a message whose blocks hold only metadata and
// whose top-level text is empty.
func TestParseClaudeAIExport_AttachmentWithMetadataOnlyBlocks(t *testing.T) {
	t.Parallel()
	const export = `[{
  "uuid": "attachment-only",
  "name": "Config",
  "created_at": "2026-12-01T09:00:00Z",
  "updated_at": "2026-12-01T09:01:00Z",
  "chat_messages": [
    {"uuid": "q1", "sender": "human", "created_at": "2026-12-01T09:00:00Z",
     "text": "",
     "content": [{"type": "text", "text": ""}, {"type": "token_budget"}],
     "attachments": [{"file_name": "agent.yaml", "extracted_content": "mode: debug"}]}
  ]
}]`
	var results []parser.ParseResult
	p := &claudeAIImportOnlyProvider{}
	require.NoError(t, p.ParseClaudeAIExport(strings.NewReader(export), func(r parser.ParseResult, err error) error {
		require.NoError(t, err)
		results = append(results, r)
		return nil
	}))
	require.Len(t, results, 1)
	require.Len(t, results[0].Messages, 1)
	assert.Equal(t, "[Attachment: agent.yaml]\nmode: debug", results[0].Messages[0].Content)
}
