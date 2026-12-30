package coretest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

const RewriteTestID = "rewrite"

// RewriteTestTranscript builds messages named by keys, in order. An assistant
// message, named a*, runs one tool.
func RewriteTestTranscript(keys ...string) []db.Message {
	msgs := make([]db.Message, len(keys))
	for i, key := range keys {
		msgs[i] = DiffTestMsg(RewriteTestID, i, "user", "text "+key, func(m *db.Message) {
			m.SourceUUID = "uuid-" + key
			if key[0] != 'a' {
				return
			}
			m.Role, m.HasToolUse = "assistant", true
			m.ToolCalls = []db.ToolCall{{
				ToolName: "Bash", Category: "Bash", ToolUseID: "tool-" + key, InputJSON: `{"command":"pwd"}`,
				ResultEvents: []db.ToolResultEvent{{
					ToolUseID: "tool-" + key, Source: "tool_result", Status: "ok",
					Content: "result " + key, ContentLength: len("result " + key),
				}},
			}}
		})
	}
	return msgs
}

func WriteRewriteTestTranscript(tb testing.TB, d *db.DB, msgs []db.Message) {
	tb.Helper()
	_, err := d.WriteSessionBatchAtomic(tb.Context(), []db.SessionBatchWrite{{
		Session: db.Session{
			ID: RewriteTestID, Project: "proj", Machine: DefaultMachine, Agent: "claude", MessageCount: len(msgs),
		},
		Messages: msgs, DataVersion: db.CurrentDataVersion(),
		ReplaceMessages: true, KeepTrashedCopyOnlyOnPinLoss: true,
	}})
	require.NoError(tb, err)
}
