package db_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMessageDialogueFingerprints(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "classified", "proj")
	coretest.InsertSession(t, d, "legacy", "proj")
	coretest.InsertMessages(t, d,
		db.Message{SessionID: "classified", Ordinal: 2, Role: "assistant", DialogueText: new("a\x00bc\xff")},
		db.Message{SessionID: "classified", Ordinal: 1, Role: "tool", Content: "tool output", DialogueText: new("")},
		db.Message{SessionID: "classified", Ordinal: 0, Role: "assistant", Content: "unclassified"},
		db.Message{SessionID: "classified", Ordinal: 3, Role: "user", Content: "copy", DialogueText: new("copy")},
		db.Message{SessionID: "legacy", Ordinal: 0, Role: "assistant", Content: "legacy"},
	)
	got, err := d.MessageDialogueFingerprints(t.Context(), []string{"classified", "legacy", "missing"})
	require.NoError(t, err)
	assert.Equal(t, "1|e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855;"+
		"2|ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad;"+
		"3|6f5a6034e770acbfb3f797e6a7eb7948d470d45f9928f92b7d72dc7c45e6d0cd;", got["classified"])
	assert.Empty(t, got["legacy"])
	assert.Empty(t, got["missing"])

	// The suffix comparator builds the same records from hydrated messages.
	messages, err := d.GetMessages(t.Context(), "classified", 0, 10, true)
	require.NoError(t, err)
	var compact strings.Builder
	for _, m := range messages {
		compact.WriteString(db.MessageComparisonRow(m, func(s string) string { return s }).Dialogue)
	}
	assert.Equal(t, got["classified"], compact.String())

	// SQLite can still have old explicit copies while dedupe is pending.
	_, err = d.Writer().ExecContext(t.Context(), `UPDATE messages SET dialogue_text=content, dialogue_is_content=0 WHERE session_id='classified' AND ordinal=3`)
	require.NoError(t, err)
	legacy, err := d.MessageDialogueFingerprints(t.Context(), []string{"classified"})
	require.NoError(t, err)
	assert.Equal(t, got["classified"], legacy["classified"])
}
