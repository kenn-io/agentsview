package webchat

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestParseClaudeAIExport_LoneSurrogateDoesNotAbortImport(t *testing.T) {
	t.Parallel()
	// Three conversations where the second contains a lone UTF-16 high
	// surrogate (\ud83d). All three must decode with U+FFFD replacement
	// instead of aborting the export at conversation 2.
	export := `[
		{
			"uuid": "11111111-1111-4111-8111-111111111111",
			"name": "First chat",
			"created_at": "2026-10-01T10:00:00Z",
			"updated_at": "2026-10-01T10:00:05Z",
			"chat_messages": [
				{"uuid": "m1", "sender": "human", "text": "Hello one", "created_at": "2026-10-01T10:00:00Z"}
			]
		},
		{
			"uuid": "22222222-2222-4222-8222-222222222222",
			"name": "Broken emoji \ud83d chat",
			"created_at": "2026-10-01T10:01:00Z",
			"updated_at": "2026-10-01T10:01:05Z",
			"chat_messages": [
				{"uuid": "m2", "sender": "human", "text": "Cut emoji \ud83d here", "created_at": "2026-10-01T10:01:00Z"}
			]
		},
		{
			"uuid": "33333333-3333-4333-8333-333333333333",
			"name": "Third chat",
			"created_at": "2026-10-01T10:02:00Z",
			"updated_at": "2026-10-01T10:02:05Z",
			"chat_messages": [
				{"uuid": "m3", "sender": "human", "text": "Hello three", "created_at": "2026-10-01T10:02:00Z"}
			]
		}
	]`

	p := &claudeAIImportOnlyProvider{}
	var results []parser.ParseResult
	err := p.ParseClaudeAIExport(strings.NewReader(export), func(res parser.ParseResult, convErr error) error {
		require.NoError(t, convErr)
		results = append(results, res)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, results, 3)
	assert.Equal(t, "First chat", results[0].Session.SessionName)
	assert.Equal(t, "Broken emoji \ufffd chat", results[1].Session.SessionName)
	require.Len(t, results[1].Messages, 1)
	assert.Equal(t, "Cut emoji \ufffd here", results[1].Messages[0].Content)
	assert.Equal(t, "Third chat", results[2].Session.SessionName)
}

func TestParseClaudeAIExport_DamagedDuplicateToolInputKeysDoNotAbortImport(t *testing.T) {
	t.Parallel()
	// Two distinct lone-surrogate keys (\ud83d and \ud83e) inside a tool_use
	// input object fold to U+FFFD under tolerant decoding and must not trigger
	// a duplicate-name error that aborts conversation 2 and skips conversation 3.
	export := `[
		{
			"uuid": "11111111-1111-4111-8111-111111111111",
			"name": "First chat",
			"created_at": "2026-10-01T10:00:00Z",
			"updated_at": "2026-10-01T10:00:05Z",
			"chat_messages": [
				{"uuid": "m1", "sender": "human", "text": "Hello one", "created_at": "2026-10-01T10:00:00Z"}
			]
		},
		{
			"uuid": "22222222-2222-4222-8222-222222222222",
			"name": "Tool keys chat",
			"created_at": "2026-10-01T10:01:00Z",
			"updated_at": "2026-10-01T10:01:05Z",
			"chat_messages": [
				{"uuid": "m2", "sender": "assistant", "created_at": "2026-10-01T10:01:00Z", "content": [
					{"type": "tool_use", "id": "tu-1", "name": "search", "input": {"\ud83d": "a", "\ud83e": "b"}}
				]}
			]
		},
		{
			"uuid": "33333333-3333-4333-8333-333333333333",
			"name": "Third chat",
			"created_at": "2026-10-01T10:02:00Z",
			"updated_at": "2026-10-01T10:02:05Z",
			"chat_messages": [
				{"uuid": "m3", "sender": "human", "text": "Hello three", "created_at": "2026-10-01T10:02:00Z"}
			]
		}
	]`

	p := &claudeAIImportOnlyProvider{}
	var results []parser.ParseResult
	err := p.ParseClaudeAIExport(strings.NewReader(export), func(res parser.ParseResult, convErr error) error {
		require.NoError(t, convErr)
		results = append(results, res)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, results, 3)
	assert.Equal(t, "First chat", results[0].Session.SessionName)
	assert.Equal(t, "Tool keys chat", results[1].Session.SessionName)
	require.Len(t, results[1].Messages, 1)
	require.Len(t, results[1].Messages[0].ToolCalls, 1)
	assert.JSONEq(t, `{"`+"\ufffd"+`":"b"}`, results[1].Messages[0].ToolCalls[0].InputJSON)
	assert.Equal(t, "Third chat", results[2].Session.SessionName)
}

func TestWebchatParsersRejectDamagedInternalIdentifiers(t *testing.T) {
	t.Parallel()

	t.Run("chatgpt_damaged_message_id", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{
			"conversation_id": "11111111-1111-4111-8111-111111111111",
			"title": "Chat",
			"current_node": "n2",
			"mapping": {
				"n1": {"id": "n1", "parent": null, "children": ["n2"], "message": {"id": "m-\ud83d", "author": {"role": "user"}, "content": {"content_type": "text", "parts": ["hi"]}}},
				"n2": {"id": "n2", "parent": "n1", "children": [], "message": {"id": "m-\ud83e", "author": {"role": "assistant"}, "content": {"content_type": "text", "parts": ["hello"]}}}
			}
		}`)
		_, err := ParseChatGPTConversation(raw)
		require.Error(t, err)
	})

	t.Run("claude_ai_damaged_tool_use_ids", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{
			"uuid": "11111111-1111-4111-8111-111111111111",
			"name": "Chat",
			"created_at": "2026-10-01T10:00:00Z",
			"updated_at": "2026-10-01T10:00:05Z",
			"current_leaf_message_uuid": "m2",
			"chat_messages": [
				{"uuid": "m1", "parent_message_uuid": "00000000-0000-4000-8000-000000000000", "sender": "human", "text": "go", "created_at": "2026-10-01T10:00:00Z"},
				{"uuid": "m2", "parent_message_uuid": "m1", "sender": "assistant", "created_at": "2026-10-01T10:00:02Z", "content": [
					{"type": "tool_use", "id": "tu-\ud83d", "name": "write_file", "input": {"path": "a.txt"}},
					{"type": "tool_result", "tool_use_id": "tu-\ud83e", "content": "read output"}
				]}
			]
		}`)
		_, err := ParseClaudeAIDetail(raw)
		require.Error(t, err)
	})

	t.Run("grok_damaged_response_ids", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{
			"id": "11111111-1111-4111-8111-111111111111",
			"title": "Grok",
			"modify_time": "2026-10-01T10:00:05Z",
			"responses": {
				"responses": [
					{"responseId": "r-\ud83d", "parentResponseId": "", "sender": "human", "message": "hi", "createTime": "2026-10-01T10:00:00Z"},
					{"responseId": "r-2", "parentResponseId": "r-\ud83e", "sender": "assistant", "message": "hello", "createTime": "2026-10-01T10:00:02Z"}
				]
			}
		}`)
		_, err := ParseGrokWebConversation(raw)
		require.Error(t, err)
	})

	t.Run("gemini_damaged_draft_and_turn_ids", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{
			"id": "c_1111111111111111",
			"title": "Gemini",
			"updated_at": [1760000000, 0],
			"turns": [
				[
					[
						["c_1111111111111111", "t-1"],
						null,
						[["hi"]],
						[
							[
								["d-\ud83d", ["draft one"]],
								["d-2", ["draft two"]]
							],
							null, null, null, null, null, null, null, null,
							"d-\ud83e"
						],
						null,
						[1760000000, 0]
					]
				]
			]
		}`)
		_, err := ParseGeminiAppsWebConversation(raw)
		require.Error(t, err)
	})
}

func TestWebchatParsersRejectDuplicateConversationIDs(t *testing.T) {
	t.Parallel()

	t.Run("chatgpt_duplicate_conversation_id", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{
			"conversation_id": "22222222-2222-4222-8222-222222222222",
			"conversation_id": "11111111-1111-4111-8111-111111111111",
			"title": "Secret B",
			"current_node": "n1",
			"mapping": {
				"n1": {"id": "n1", "parent": null, "children": [], "message": {"id": "m1", "author": {"role": "user"}, "content": {"content_type": "text", "parts": ["Secret B"]}}}
			}
		}`)
		_, err := ParseChatGPTConversation(raw)
		require.Error(t, err)
	})

	t.Run("claude_ai_duplicate_uuid", func(t *testing.T) {
		t.Parallel()
		export := `[{
			"uuid": "22222222-2222-4222-8222-222222222222",
			"uuid": "11111111-1111-4111-8111-111111111111",
			"name": "Secret B",
			"created_at": "2026-10-01T10:00:00Z",
			"updated_at": "2026-10-01T10:00:05Z",
			"chat_messages": [
				{"uuid": "m1", "sender": "human", "text": "Secret B", "created_at": "2026-10-01T10:00:00Z"}
			]
		}]`
		p := &claudeAIImportOnlyProvider{}
		var errs []error
		var okCount int
		err := p.ParseClaudeAIExport(strings.NewReader(export), func(_ parser.ParseResult, convErr error) error {
			if convErr != nil {
				errs = append(errs, convErr)
			} else {
				okCount++
			}
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 0, okCount)
		require.Len(t, errs, 1)
	})
}
