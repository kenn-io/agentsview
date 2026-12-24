package db

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReplaceSessionIncrementalKeepsSplitResponseOutputOnce covers a ranged
// replacement that resumes a Claude response already stored in the session.
// The response's rows hold cumulative output counts (10, then 20 and 30 after
// the tool result), and the replacement must keep the largest one in the
// session total.
func TestReplaceSessionIncrementalKeepsSplitResponseOutputOnce(t *testing.T) {
	for _, tc := range []struct {
		name        string
		replaceAt   int
		replacement []Message
	}{
		{
			name:      "tool result separates continuations",
			replaceAt: 0,
			replacement: []Message{
				claudeUsageMessage("split-output", 0, "msg-1", 20),
				{
					SessionID: "split-output", Ordinal: 1, Role: "user",
					Content: "tool result",
				},
				claudeUsageMessage("split-output", 2, "msg-1", 30),
			},
		},
		{
			name:      "contiguous continuations",
			replaceAt: 1,
			replacement: []Message{
				claudeUsageMessage("split-output", 1, "msg-1", 20),
				claudeUsageMessage("split-output", 2, "msg-1", 30),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.UpsertSession(ctx, Session{
				ID: "split-output", Project: "proj", Machine: "local", Agent: "claude",
			}))
			_, err := d.WriteSessionIncremental(ctx, "split-output",
				[]Message{claudeUsageMessage("split-output", 0, "msg-1", 10)},
				IncrementalSessionUpdate{
					MsgCount: 1, NextOrdinal: 1,
					TotalOutputTokens: 10, HasTotalOutputTokens: true,
				})
			require.NoError(t, err)

			from := tc.replaceAt
			_, err = d.WriteSessionIncremental(ctx, "split-output", tc.replacement,
				IncrementalSessionUpdate{ReplaceFromOrdinal: &from, NextOrdinal: 3})
			require.NoError(t, err)

			var total int
			require.NoError(t, d.getReader().QueryRowContext(ctx,
				`SELECT total_output_tokens FROM sessions WHERE id = ?`,
				"split-output").Scan(&total))
			assert.Equal(t, 30, total,
				"a response split by a tool result counts once in the session total")
		})
	}
}

func claudeUsageMessage(sessionID string, ordinal int, messageID string, output int) Message {
	return Message{
		SessionID: sessionID, Ordinal: ordinal, Role: "assistant",
		Content: fmt.Sprintf("chunk %d", ordinal),
		Model:   "claude-opus-4-6", ClaudeMessageID: messageID,
		ClaudeRequestID: "req-1",
		HasOutputTokens: true, OutputTokens: output,
		TokenUsage: jsontext.Value(fmt.Sprintf(`{"output_tokens":%d}`, output)),
	}
}
