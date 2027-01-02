package webchat

import (
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestChatExportsSkipDamagedConversationIDs(t *testing.T) {
	t.Parallel()
	claude := func(id string) string {
		return `{"uuid":"` + id + `","name":"n","created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z","current_leaf_message_uuid":"m1","chat_messages":[{"uuid":"m1","sender":"human","text":"hello","created_at":"2026-01-02T03:04:05Z"}]}`
	}
	var got []string
	err := (&claudeAIImportOnlyProvider{}).ParseClaudeAIExport(strings.NewReader("["+
		claude("ab")+","+
		claude(`a\u0000b`)+","+
		claude(`chat-\ud83d`)+","+
		claude(`chat-\ud83e`)+","+
		claude("chat-\xff")+","+
		claude("chat-\xfe")+","+
		claude("cd")+
		"]"), func(r parser.ParseResult, err error) error {
		require.NoError(t, err)
		got = append(got, r.Session.ID)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"claude-ai:ab", "claude-ai:cd"}, got)
	_, err = ParseClaudeAIDetail([]byte(claude("ab")))
	require.NoError(t, err)
	for _, damaged := range []string{`a\u0000b`, `chat-\ud83d`, "chat-\xff"} {
		_, err = ParseClaudeAIDetail([]byte(claude(damaged)))
		require.Error(t, err, "expected damaged id %q to fail", damaged)
	}

	chatgpt := func(id string) string {
		return `{"conversation_id":"` + id + `","title":"t","current_node":"n1","mapping":{"n1":{"id":"n1","message":{"id":"n1","author":{"role":"user"},"content":{"content_type":"text","parts":["hello"]}}}}}`
	}
	res, err := ParseChatGPTConversation([]byte(chatgpt("ok-1")))
	require.NoError(t, err)
	assert.Equal(t, "chatgpt:ok-1", res.Session.ID)
	for _, damaged := range []string{`a\u0000b`, `chat-\ud83d`, `chat-\ud83e`, "chat-\xff"} {
		res, err = ParseChatGPTConversation([]byte(chatgpt(damaged)))
		require.NoError(t, err)
		assert.Empty(t, res.Session.ID, "expected damaged ChatGPT id %q to be skipped", damaged)
	}

	for id, want := range map[string]bool{"WEB:ab-1": true, "a\x00b": false, "a\xffb": false, "": false} {
		assert.Equal(t, want, validExportedChatID(id), "%q", id)
	}
	for id, want := range map[string]bool{"ab": true, "a\x00b": false} {
		_, ok := convertChatGPTConversation(chatGPTConversation{ID: exportedChatID(id), CurrentNode: "n1", Mapping: map[string]chatGPTNode{
			"n1": {ID: "n1", Message: &chatGPTMessage{ID: "n1", Author: chatGPTAuthor{Role: "user"}, Content: chatGPTContent{
				ContentType: "text", Parts: []jsontext.Value{jsontext.Value(`"hello"`)},
			}}},
		}}, nil)
		assert.Equal(t, want, ok, "%q", id)
	}
}

func TestClaudeAIToolInputSanitizesDamagedBytesAndSurrogates(t *testing.T) {
	t.Parallel()

	raw := `{"uuid":"conv-tool","name":"tool chat","created_at":"2026-10-01T10:00:00Z","updated_at":"2026-10-01T10:00:01Z","current_leaf_message_uuid":"m2","chat_messages":[` +
		`{"uuid":"m1","sender":"human","text":"run it","created_at":"2026-10-01T10:00:00Z"},` +
		`{"uuid":"m2","parent_message_uuid":"m1","sender":"assistant","created_at":"2026-10-01T10:00:01Z","content":[` +
		`{"type":"tool_use","id":"tu-1","name":"search","input":{"q":"x` + "\xff" + `y","e":"\ud83d"}},` +
		`{"type":"tool_use","id":"tu-2","name":"clean","input":{"q": "ok"}}` +
		`]}]}`
	res, err := ParseClaudeAIDetail([]byte(raw))
	require.NoError(t, err)
	require.Len(t, res.Messages, 2)
	require.Len(t, res.Messages[1].ToolCalls, 2)
	assert.Equal(t, `{"q":"x`+"\ufffd"+`y","e":"`+"\ufffd"+`"}`, res.Messages[1].ToolCalls[0].InputJSON)
	assert.Equal(t, `{"q": "ok"}`, res.Messages[1].ToolCalls[1].InputJSON)
}

func TestWebchatRejectsDamagedMessageAndNodeIDs(t *testing.T) {
	t.Parallel()

	// Claude.ai: leaf ending in \ud83d must not match message uuid ending in \ud83e.
	claudeRaw := `{"uuid":"conv-branch","name":"branch","created_at":"2026-10-01T10:00:00Z","updated_at":"2026-10-01T10:00:01Z","current_leaf_message_uuid":"m-\ud83d","chat_messages":[{"uuid":"m-\ud83e","sender":"human","text":"unrelated","created_at":"2026-10-01T10:00:00Z"}]}`
	_, err := ParseClaudeAIDetail([]byte(claudeRaw))
	require.Error(t, err)

	// ChatGPT: current_node ending in \ud83d must not match mapping key ending in \ud83e.
	chatgptRaw := `{"conversation_id":"conv-cgpt","title":"t","current_node":"n-\ud83d","mapping":{"n-\ud83e":{"id":"n-\ud83e","message":{"id":"m1","author":{"role":"user"},"content":{"content_type":"text","parts":["unrelated"]}}}}}`
	_, err = ParseChatGPTConversation([]byte(chatgptRaw))
	require.Error(t, err)
}
