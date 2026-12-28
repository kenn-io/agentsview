package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSanitizeSessionDropsSelfParent(t *testing.T) {
	for _, tc := range []struct {
		name             string
		parent           *string
		parserParent     *string
		wantParent       *string
		wantParserParent *string
	}{
		{
			name:   "self parent cleared",
			parent: Ptr("s1"),
		},
		{
			name:             "self parent falls back to parser parent",
			parent:           Ptr("s1"),
			parserParent:     Ptr("main"),
			wantParent:       Ptr("main"),
			wantParserParent: Ptr("main"),
		},
		{
			name:         "self parser parent cleared",
			parserParent: Ptr("s1"),
		},
		{
			name:         "both self references cleared",
			parent:       Ptr("s1"),
			parserParent: Ptr("s1"),
		},
		{
			name:             "real parent kept",
			parent:           Ptr("main"),
			parserParent:     Ptr("main"),
			wantParent:       Ptr("main"),
			wantParserParent: Ptr("main"),
		},
		{
			name: "nil parent kept",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Session{
				ID: "s1", ParentSessionID: tc.parent,
				ParserParentSessionID: tc.parserParent,
				RelationshipType:      "subagent",
			}
			SanitizeSession(&s)
			assert.Equal(t, tc.wantParent, s.ParentSessionID)
			assert.Equal(t, tc.wantParserParent, s.ParserParentSessionID)
			assert.Equal(t, "subagent", s.RelationshipType,
				"dropping the parent claim must not retag the row")
		})
	}
}

// Dialogue classification survives sanitization and persistence, including
// ordinary prose whose dialogue and display text happen to be identical.
func TestSanitizeMessagePreservesDialogueClassification(t *testing.T) {
	for _, tc := range []struct {
		name, content, thinking string
		dialogue, want          *string
	}{
		{name: "equal after content sanitization", content: "ans\x00wer", dialogue: Ptr("answer"), want: Ptr("answer")},
		{name: "equal after dialogue sanitization", content: "answer", dialogue: Ptr("ans\x00wer\xff"), want: Ptr("answer")},
		{name: "distinct dialogue kept", content: "answer [Read: file.txt]", dialogue: Ptr("answer"), want: Ptr("answer")},
		{name: "empty dialogue for tool-only message kept", content: "[Read: file.txt]", dialogue: Ptr(""), want: Ptr("")},
		{name: "duplicate with thinking kept", content: "answer", thinking: "reasoning", dialogue: Ptr("answer"), want: Ptr("answer")},
		{name: "nil dialogue kept", content: "answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := Message{
				SessionID: "s1", Ordinal: 0, Role: "assistant",
				Content: tc.content, ThinkingText: tc.thinking, DialogueText: tc.dialogue,
			}
			sanitized := m
			if tc.dialogue != nil {
				sanitized.DialogueText = Ptr(*tc.dialogue)
			}
			SanitizeMessage(&sanitized)
			assert.Equal(t, tc.want, sanitized.DialogueText, "sanitized")
		})
	}

	d := testDB(t)
	insertSession(t, d, "s1", "project")
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "s1", []Message{{
		SessionID: "s1", Role: "assistant", Content: "answer", DialogueText: Ptr("answer"),
	}}))
	stored, err := d.GetMessageByOrdinal(t.Context(), "s1", 0)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NotNil(t, stored.DialogueText)
	assert.Equal(t, "answer", *stored.DialogueText)
}
