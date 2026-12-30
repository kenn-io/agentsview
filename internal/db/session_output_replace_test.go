package db_test

import (
	"fmt"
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
	write := func(from *int, messages []db.Message, rawTotal, want int) {
		t.Helper()
		next := messages[len(messages)-1].Ordinal + 1
		_, err := d.WriteSessionIncremental(ctx, id, messages, db.IncrementalSessionUpdate{
			ReplaceFromOrdinal: from, NextOrdinal: next, MsgCount: next,
			TotalOutputTokens: rawTotal, HasTotalOutputTokens: true,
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
			Model: "claude", TokenUsage: fmt.Appendf(nil, `{"output_tokens":%d}`, output),
		}
	}
	write(nil, []db.Message{
		snapshot(0, 10), {SessionID: id, Ordinal: 1, Role: "user", Content: "result"}, snapshot(2, 30),
	}, 40, 30)
	// When the tail shrinks below the retained snapshot, the earlier maximum wins.
	write(new(2), []db.Message{snapshot(2, 5)}, 15, 10)
	write(new(2), []db.Message{snapshot(2, 20)}, 30, 20)
	// An append can repeat a prior response alongside a different request.
	other := snapshot(4, 20)
	other.ClaudeRequestID = "other"
	write(nil, []db.Message{snapshot(3, 20), other}, 60, 40)
}

func TestRepeatedClaudeOutputUsesSnapshotIndex(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	plan := coretest.QueryPlanOf(t, d, db.RepeatedClaudeOutputSQLForTest, "split-output", 1)
	assert.Contains(t, plan, "idx_messages_claude_snapshot")
}
