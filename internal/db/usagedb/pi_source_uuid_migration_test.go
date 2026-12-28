//go:build fts5

package usagedb_test

import (
	"database/sql"
	"fmt"
	"testing"

	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/usagedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// Reopening an archive with a warm rollup must correct usage without
// counting fork copies twice. Revisions, lineage, Recall evidence, export
// IDs and pins must survive a repeated stale open and subsequent reparse.
func TestOpenScopesLegacyPiSourceUUIDs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := annotationdb.New(coretest.Open(t))
	path := d.Path()
	const (
		prompt = "2026-12-10T09:59:59Z"
		first  = "2026-12-10T10:00:00Z"
		second = "2026-12-10T11:00:00Z"
	)
	seed := func(id, agent, stamp, uuid string, output int) []db.Message {
		coretest.InsertSession(t, d.DB, id, "project", func(s *db.Session) {
			s.Agent, s.StartedAt = agent, &stamp
		})
		parent := ""
		if uuid != "" {
			parent = "12345678"
		}
		msgs := []db.Message{
			{SessionID: id, Ordinal: 0, Role: "user", Timestamp: prompt, Content: "task", SourceUUID: parent},
			{
				SessionID: id, Ordinal: 1, Role: "assistant", Timestamp: stamp, Content: "reply", Model: "claude-sonnet-4-20250514",
				SourceUUID: uuid, SourceParentUUID: parent,
				TokenUsage: []byte(fmt.Sprintf(`{"input_tokens":100,"output_tokens":%d}`, output)),
			},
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
	filter := usagedb.UsageFilter{Agent: "pi", From: "2026-12-10", To: "2026-12-10", Timezone: "UTC"}
	require.Equal(t, 23, usagedb.GetDailyUsageRollupForTest(t, usagedb.New(d.DB), filter).Totals.OutputTokens)
	revision := func(id string) string {
		s, err := d.GetSession(ctx, id)
		require.NoError(t, err)
		require.NotNil(t, s.TranscriptRevision)
		return *s.TranscriptRevision
	}
	before, other, empty := revision("pi:one"), revision("omp:other"), revision("pi:v1")
	rows, err := d.GetAllMessages(ctx, "pi:one")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	_, err = d.PinMessage(ctx, "pi:one", rows[1].ID, nil)
	require.NoError(t, err)
	_, err = d.Writer().Exec(ctx, `INSERT INTO recall_entries (id, type, scope, title, body, source_session_id)
		VALUES ('entry', 'fact', 'project', 'title', 'body', 'pi:one')`)
	require.NoError(t, err)
	_, err = d.Writer().Exec(ctx, `INSERT INTO recall_evidence (entry_id, session_id,
		message_start_ordinal, message_end_ordinal, message_start_source_uuid, message_end_source_uuid)
		VALUES ('entry', 'pi:one', 0, 1, ?, ?)`, rows[0].SourceUUID, rows[1].SourceUUID)
	require.NoError(t, err)
	exportID := func(id, source string) string {
		var messageID string
		require.NoError(t, d.Reader().QueryRow(ctx, `SELECT message_id FROM conversation_messages
			WHERE session_id=? AND ordinal=1 AND source_id=?`, id, source).Scan(&messageID))
		return messageID
	}
	_, err = conversationdb.New(d.DB).EnsureConversationExportInitialized(ctx)
	require.NoError(t, err)
	oldID := exportID("pi:one", "deadbeef")
	reopen := func() {
		require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error { return db.WriteUserVersion(ctx, tx, 237) }))
		require.NoError(t, d.Close())
		next, err := db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, next.Close()) })
		d = annotationdb.New(next)
	}
	reopen()
	after := revision("pi:one")
	assert.NotEqual(t, before, after)
	assert.Equal(t, other, revision("omp:other"))
	assert.Equal(t, empty, revision("pi:v1"))
	rollup := usagedb.GetDailyUsageRollupForTest(t, usagedb.New(d.DB), filter)
	assert.Equal(t, usagedb.GetDailyUsageLegacyForRollupTest(t, usagedb.New(d.DB), filter), rollup)
	assert.Equal(t, 200, rollup.Totals.InputTokens)
	assert.Equal(t, 30, rollup.Totals.OutputTokens)
	counts, err := usagedb.New(d.DB).GetUsageSessionCounts(ctx, filter)
	require.NoError(t, err)
	assert.Equal(t, 2, counts.Total)
	msgs[0].SourceUUID += "@" + prompt
	msgs[1].SourceUUID += "@" + first
	msgs[1].SourceParentUUID = msgs[0].SourceUUID
	rows, err = d.GetAllMessages(ctx, "pi:one")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Equal(t, msgs[0].SourceUUID, rows[0].SourceUUID)
	assert.Equal(t, msgs[1].SourceUUID, rows[1].SourceUUID)
	assert.Equal(t, msgs[1].SourceParentUUID, rows[1].SourceParentUUID)
	var start, end string
	require.NoError(t, d.Reader().QueryRow(ctx, `SELECT message_start_source_uuid, message_end_source_uuid
		FROM recall_evidence WHERE entry_id = 'entry'`).Scan(&start, &end))
	assert.Equal(t, msgs[0].SourceUUID, start)
	assert.Equal(t, msgs[1].SourceUUID, end)
	assert.Equal(t, oldID, exportID("pi:one", end))

	rows, err = d.GetAllMessages(ctx, "pi:v1")
	require.NoError(t, err)
	require.Len(t, rows, 2)
	for _, row := range rows {
		assert.Empty(t, row.SourceUUID)
		assert.Empty(t, row.SourceParentUUID)
	}
	assert.NotEmpty(t, exportID("pi:v1", ""))

	reopen()
	assert.Equal(t, after, revision("pi:one"))
	require.NoError(t, d.ReplaceSessionMessages(ctx, "pi:one", msgs))
	assert.Equal(t, oldID, exportID("pi:one", msgs[1].SourceUUID))
	pins, err := d.ListPinnedMessages(ctx, "pi:one", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, 1, pins[0].Ordinal)
}
