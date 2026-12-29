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

func TestSplitResponseAcrossWrites(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	const id = "split-requests"
	coretest.InsertSession(t, d, id, "proj", func(s *db.Session) { s.Agent = "claude" })
	write := func(from *int, msgs []db.Message, total, want int) {
		t.Helper()
		next := msgs[len(msgs)-1].Ordinal + 1
		_, err := d.WriteSessionIncremental(ctx, id, msgs, db.IncrementalSessionUpdate{
			ReplaceFromOrdinal: from, NextOrdinal: next, MsgCount: next,
			TotalOutputTokens: total, HasTotalOutputTokens: true,
		})
		require.NoError(t, err)
		s, err := d.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, s)
		assert.Equal(t, want, s.TotalOutputTokens)
	}
	first := db.Message{SessionID: id, Role: "assistant", ClaudeMessageID: "msg", ClaudeRequestID: "a", HasOutputTokens: true, OutputTokens: 10}
	write(nil, []db.Message{first}, 10, 10)
	later := first
	later.Ordinal, later.OutputTokens = 1, 5
	later.Model, later.TokenUsage = "claude", []byte(`{"output_tokens":5}`)
	write(nil, []db.Message{later}, 15, 10)
	later.OutputTokens, later.TokenUsage = 20, []byte(`{"output_tokens":20}`)
	write(new(1), []db.Message{later}, 20, 20)
	later.Ordinal = 2
	other := later
	other.Ordinal, other.ClaudeRequestID = 3, "b"
	write(nil, []db.Message{later, other}, 60, 40)
}
