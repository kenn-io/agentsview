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
