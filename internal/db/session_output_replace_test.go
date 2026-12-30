package db_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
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
	other.Model = ""
	write(nil, []db.Message{snapshot(3, 20), other}, 60, 40)
	// The earlier record still counts when it omitted the model.
	next := snapshot(5, 30)
	next.ClaudeRequestID = "other"
	write(nil, []db.Message{next}, 70, 50)
}

func TestClaudeAppendDoesNotSortUnrelatedResponses(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	const id = "append-output"
	coretest.InsertSession(t, d, id, "proj", func(s *db.Session) { s.Agent = "claude" })
	// Each key component fits the limit below, but sorting the old
	// response would pack both into a single oversized record.
	coretest.InsertMessages(t, d, db.Message{
		SessionID: id, Ordinal: 0, Role: "assistant", HasOutputTokens: true, OutputTokens: 10,
		ClaudeMessageID: strings.Repeat("m", 5000), ClaudeRequestID: strings.Repeat("r", 5000),
	})
	conn, err := d.Writer().Conn(ctx)
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).SetLimit(sqlite3.SQLITE_LIMIT_LENGTH, 8192)
		return nil
	}))
	require.NoError(t, conn.Close())

	_, err = d.WriteSessionIncremental(ctx, id, []db.Message{{
		SessionID: id, Ordinal: 1, Role: "assistant", HasOutputTokens: true, OutputTokens: 5,
		ClaudeMessageID: "new", ClaudeRequestID: "request",
	}}, db.IncrementalSessionUpdate{
		MsgCount: 2, NextOrdinal: 2, TotalOutputTokens: 15, HasTotalOutputTokens: true,
	})
	require.NoError(t, err)
}
