package parser

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatExportsSkipDamagedConversationIDs(t *testing.T) {
	t.Parallel()
	claude := func(id string) string {
		return `{"uuid":"` + id + `","name":"n","created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z","chat_messages":[{"uuid":"m1","sender":"human","text":"hello","created_at":"2026-01-02T03:04:05Z"}]}`
	}
	var got []string
	err := (&claudeAIImportOnlyProvider{}).ParseClaudeAIExport(strings.NewReader("["+claude("ab")+","+claude(`a\u0000b`)+","+claude("cd")+"]"), func(r ParseResult, err error) error {
		require.NoError(t, err)
		got = append(got, r.Session.ID)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"claude-ai:ab", "claude-ai:cd"}, got)
	_, err = ParseClaudeAIDetail([]byte(claude(`a\u0000b`)))
	require.Error(t, err)

	for id, want := range map[string]bool{"WEB:ab-1": true, "a\x00b": false, "a\xffb": false, "": false} {
		assert.Equal(t, want, validExportedChatID(id), "%q", id)
	}
	_, ok := convertChatGPTConversation(chatGPTConversation{ID: "a\x00b"}, nil)
	assert.False(t, ok)
}
