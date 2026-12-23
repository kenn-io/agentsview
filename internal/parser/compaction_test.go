package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProviderCompactions(t *testing.T) {
	const root = "testdata/data-version-corpus/"
	check := func(t *testing.T, sess *ParsedSession, msgs []ParsedMessage, err error, id, summary string) {
		t.Helper()
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, id, sess.ID)
		assert.Equal(t, 1, sess.UserMessageCount)
		require.Len(t, msgs, 2)
		assert.Equal(t, 1, msgs[1].Ordinal)
		assert.True(t, msgs[1].IsCompactBoundary)
		assert.True(t, msgs[1].IsSystem)
		assert.Equal(t, summary, msgs[1].Content)
	}
	t.Run("qwen", func(t *testing.T) {
		sess, msgs, err := parseQwenTestSession(t, root+"qwen/project/chats/session-compact.jsonl", "project", "local")
		check(t, sess, msgs, err, "qwen:compact", "Reviewed the route planner.")
	})
	t.Run("kimi", func(t *testing.T) {
		sess, msgs, err := parseKimiSessionForTest(t, root+"kimi/abc123/compact/wire.jsonl", "project", "local")
		check(t, sess, msgs, err, "kimi:abc123:compact", "")
	})
	t.Run("copilot", func(t *testing.T) {
		sess, msgs, _, err := parseCopilotTestSession(t, root+"copilot/session-state/compact.jsonl", "local")
		check(t, sess, msgs, err, "copilot:compact", "Read files")
	})
}

func TestOpenCodeCompaction(t *testing.T) {
	for _, tc := range []struct {
		name, status, text, reasoning string
		boundary                      bool
	}{
		{"reasoning only", `,"finish":"stop"`, "", "Thinking ahead", false},
		{"partial", "", "Draft", "Thinking ahead", false},
		{"complete", `,"finish":"stop"`, "Read files", "", true},
		{"failed", `,"finish":"stop","error":{"name":"aborted"}`, "Draft", "Thinking ahead", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msgs, _, malformed := decodeOpenCodeMessageRowsContext(t.Context(), "", "", []openCodeMessageRow{
				{id: "request", data: `{"role":"user"}`},
				{id: "summary", data: `{"role":"assistant","summary":true,"tokens":{"input":12,"output":5}` + tc.status + `}`},
			}, map[string][]openCodePartRow{
				"request": {{data: `{"type":"compaction"}`}},
				"summary": {
					{id: "1", data: `{"type":"reasoning","text":"` + tc.reasoning + `"}`},
					{id: "2", data: `{"type":"text","text":"` + tc.text + `"}`},
				},
			})
			assert.Zero(t, malformed)
			require.Len(t, msgs, 1)
			msg := msgs[0]
			assert.Equal(t, tc.boundary, msg.IsCompactBoundary)
			assert.Equal(t, tc.boundary, msg.IsSystem)
			assert.Equal(t, 5, msg.OutputTokens)
			if tc.boundary {
				assert.Equal(t, tc.text, msg.Content)
				assert.Equal(t, len(tc.text), msg.ContentLength)
			} else {
				assert.Contains(t, msg.Content, "Thinking ahead")
				if tc.text != "" {
					assert.Contains(t, msg.Content, tc.text)
				}
			}
		})
	}
}

func TestOpenCodeCompactionKeepsReasoning(t *testing.T) {
	msgs, _, malformed := decodeOpenCodeMessageRowsContext(t.Context(), "", "", []openCodeMessageRow{
		{id: "request", data: `{"role":"user"}`},
		{id: "summary", data: `{"role":"assistant","summary":true,"finish":"stop","tokens":{"input":12,"output":5}}`},
	}, map[string][]openCodePartRow{
		"request": {{data: `{"type":"compaction"}`}},
		"summary": {
			{id: "1", data: `{"type":"reasoning","text":"Thinking ahead"}`},
			{id: "2", data: `{"type":"text","text":"Read files"}`},
		},
	})
	assert.Zero(t, malformed)
	require.Len(t, msgs, 2)
	thought, boundary := msgs[0], msgs[1]
	assert.Equal(t, RoleAssistant, thought.Role)
	assert.False(t, thought.IsSystem)
	assert.Equal(t, "Thinking ahead", thought.ThinkingText)
	assert.Equal(t, "[Thinking]\nThinking ahead\n[/Thinking]", thought.Content)
	assert.Equal(t, 1, boundary.Ordinal)
	assert.True(t, boundary.IsCompactBoundary)
	assert.True(t, boundary.IsSystem)
	assert.Equal(t, "Read files", boundary.Content)
	assert.Equal(t, len(boundary.Content), boundary.ContentLength)
	assert.Empty(t, boundary.ThinkingText)
	assert.Equal(t, 5, thought.OutputTokens+boundary.OutputTokens)
}
