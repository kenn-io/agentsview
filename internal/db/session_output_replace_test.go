package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestReplaceSessionIncrementalKeepsSplitResponseOutputOnce(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	const id = "split-output"
	coretest.InsertSession(t, d, id, "proj", func(s *db.Session) { s.Agent = "claude" })
	write := func(from *int, messages []db.Message, want int) {
		t.Helper()
		_, err := d.WriteSessionIncremental(ctx, id, messages, db.IncrementalSessionUpdate{
			ReplaceFromOrdinal: from, NextOrdinal: 3, MsgCount: 3,
			TotalOutputTokens: 40, HasTotalOutputTokens: true,
		})
		require.NoError(t, err)
		var total int
		require.NoError(t, d.Reader().QueryRowContext(ctx,
			`SELECT total_output_tokens FROM sessions WHERE id = ?`, id).Scan(&total))
		assert.Equal(t, want, total)
	}
	snapshot := func(ordinal, output int) db.Message {
		return db.Message{
			SessionID: id, Ordinal: ordinal, Role: "assistant",
			HasOutputTokens: true, OutputTokens: output, ClaudeMessageID: "msg-1",
		}
	}
	write(nil, []db.Message{
		snapshot(0, 10), {SessionID: id, Ordinal: 1, Role: "user", Content: "result"}, snapshot(2, 30),
	}, 30)
	// When the tail shrinks below the retained snapshot, the earlier maximum wins.
	write(new(2), []db.Message{snapshot(2, 5)}, 10)
	write(new(2), []db.Message{snapshot(2, 20)}, 20)
}
