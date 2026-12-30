package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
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

func TestSplitResponseDuringOutputBackfill(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	path := d.Path()
	snapshot := func(id string, ordinal, output int) db.Message {
		return db.Message{SessionID: id, Ordinal: ordinal, Role: "assistant", ClaudeMessageID: "split", HasOutputTokens: true, OutputTokens: output}
	}
	for _, id := range []string{"on-demand", "background"} {
		coretest.InsertSession(t, d, id, "proj", func(s *db.Session) {
			s.Agent = "claude"
			s.TotalOutputTokens, s.HasTotalOutputTokens = 10, true
		})
		coretest.InsertMessages(t, d, snapshot(id, 0, 10))
	}
	// Reopen with messages that predate the lookup.
	_, err := d.Writer().Exec(ctx, `DROP TRIGGER claude_output_insert;
		DROP TRIGGER claude_output_update;
		DROP TABLE claude_output;
		DROP TABLE claude_output_covered;
		DELETE FROM stats WHERE key = 'claude_output_remaining'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	daemon, err := db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	require.True(t, daemon.DeferredMaintenancePending())
	write := func(id string) {
		t.Helper()
		_, err := daemon.WriteSessionIncremental(ctx, id, []db.Message{snapshot(id, 1, 20)}, db.IncrementalSessionUpdate{
			NextOrdinal: 2, MsgCount: 2, TotalOutputTokens: 30, HasTotalOutputTokens: true,
		})
		require.NoError(t, err)
		s, err := daemon.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, s)
		assert.Equal(t, 20, s.TotalOutputTokens)
	}
	write("on-demand")
	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	needed, err := db.DeferredMaintenanceNeededLockedForTest(daemon, ctx, daemon.Writer())
	require.NoError(t, err)
	assert.False(t, needed)
	write("background")
}
