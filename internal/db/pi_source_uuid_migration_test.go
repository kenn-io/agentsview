//go:build fts5

package db

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
)

func TestOpenScopesLegacyPiSourceUUIDs(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	path := d.Path()
	const (
		prompt = "2026-12-10T09:59:59Z"
		first  = "2026-12-10T10:00:00Z"
		second = "2026-12-10T11:00:00Z"
	)
	seed := func(id, agent, stamp, uuid string, output int) []Message {
		insertSession(t, d, id, "project", func(s *Session) {
			s.Agent, s.StartedAt = agent, &stamp
		})
		parent := ""
		if uuid != "" {
			parent = "12345678"
		}
		msgs := []Message{
			{SessionID: id, Ordinal: 0, Role: "user", Timestamp: prompt, Content: "task", SourceUUID: parent},
			{
				SessionID: id, Ordinal: 1, Role: "assistant", Timestamp: stamp, Content: "reply", Model: "claude-sonnet-4-20250514",
				SourceUUID: uuid, SourceParentUUID: parent,
				TokenUsage: []byte(fmt.Sprintf(`{"input_tokens":100,"output_tokens":%d}`, output)),
			},
			{SessionID: id, Ordinal: 2, Role: "user", Timestamp: stamp, Content: "without ID"},
		}
		if output == 0 {
			msgs[1].TokenUsage = nil
		}
		require.NoError(t, d.ReplaceSessionMessages(ctx, id, msgs))
		return msgs
	}
	msgs := seed("pi:one", "pi", first, "deadbeef", 23)
	seed("host~pi:two", "pi", second, "deadbeef", 7)
	seed("pi:fork", "pi", first, "deadbeef", 23)
	seed("omp:other", "omp", first, "deadbeef", 23)
	seed("pi:v1", "pi", first, "", 0)
	filter := UsageFilter{Agent: "pi", From: "2026-12-10", To: "2026-12-10", Timezone: "UTC"}
	require.Equal(t, 23, getDailyUsageRollupForTest(t, d, filter).Totals.OutputTokens)
	revision := func(id string) string {
		s, err := d.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, s.TranscriptRevision)
		return *s.TranscriptRevision
	}
	before, other, empty := revision("pi:one"), revision("omp:other"), revision("pi:v1")
	for _, id := range []string{"pi:one", "pi:v1"} {
		rows, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, rows, 3)
		_, err = d.PinMessage(ctx, id, rows[1].ID, nil)
		require.NoError(t, err)
		_, err = d.getWriter().Exec(ctx, `INSERT INTO recall_entries (id,type,scope,title,body,source_session_id)
			VALUES (?, 'fact','project','title','body',?)`, id, id)
		require.NoError(t, err)
		_, err = d.getWriter().Exec(ctx, `INSERT INTO recall_evidence (entry_id,session_id,
			message_start_ordinal,message_end_ordinal,message_start_source_uuid,message_end_source_uuid)
			VALUES (?,?,0,1,?,?)`, id, id, rows[0].SourceUUID, rows[1].SourceUUID)
		require.NoError(t, err)
	}
	exportID := func(id, source string) string {
		var messageID string
		require.NoError(t, d.getReader().QueryRow(ctx, `SELECT message_id FROM conversation_messages
			WHERE session_id=? AND ordinal=1 AND source_id=?`, id, source).Scan(&messageID))
		return messageID
	}
	_, err := d.EnsureConversationExportInitialized(ctx)
	require.NoError(t, err)
	oldID := exportID("pi:one", "deadbeef")
	reopen := func() {
		require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error { return writeUserVersion(ctx, tx, 228) }))
		require.NoError(t, d.Close())
		next, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, next.Close()) })
		d = next
	}
	reopen()
	after := revision("pi:one")
	assert.NotEqual(t, before, after)
	assert.Equal(t, other, revision("omp:other"))
	assert.Equal(t, empty, revision("pi:v1"))
	rollup := getDailyUsageRollupForTest(t, d, filter)
	assert.Equal(t, getDailyUsageLegacyForRollupTest(t, d, filter), rollup)
	assert.Equal(t, 200, rollup.Totals.InputTokens)
	assert.Equal(t, 30, rollup.Totals.OutputTokens)
	counts, err := d.GetUsageSessionCounts(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 2, counts.Total)
	msgs[0].SourceUUID += "@" + prompt
	msgs[1].SourceUUID += "@" + first
	msgs[1].SourceParentUUID = msgs[0].SourceUUID
	for _, id := range []string{"pi:one", "pi:v1"} {
		rows, err := d.GetAllMessages(ctx, id)
		require.NoError(t, err)
		require.Len(t, rows, 3)
		var start, end string
		require.NoError(t, d.getReader().QueryRow(ctx, `SELECT message_start_source_uuid,message_end_source_uuid
			FROM recall_evidence WHERE entry_id=?`, id).Scan(&start, &end))
		if id == "pi:one" {
			assert.Equal(t, msgs[0].SourceUUID, start)
			assert.Equal(t, msgs[1].SourceUUID, end)
		} else {
			assert.Empty(t, start)
			assert.Empty(t, end)
		}
		assert.Equal(t, start, rows[0].SourceUUID)
		assert.Equal(t, end, rows[1].SourceUUID)
		assert.Equal(t, start, rows[1].SourceParentUUID)
		assert.Empty(t, rows[2].SourceUUID)
		assert.Empty(t, rows[2].SourceParentUUID)
		assert.NotEmpty(t, exportID(id, end))
	}
	reopen()
	assert.Equal(t, after, revision("pi:one"))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "pi:one", msgs))
	assert.Equal(t, oldID, exportID("pi:one", msgs[1].SourceUUID))
	for _, id := range []string{"pi:one", "pi:v1"} {
		pins, err := d.ListPinnedMessages(ctx, id, "")
		require.NoError(t, err)
		require.Len(t, pins, 1)
		assert.Equal(t, 1, pins[0].Ordinal)
	}
}
