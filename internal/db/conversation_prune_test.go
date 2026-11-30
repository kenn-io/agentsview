package db

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// conversationTombstoneCounts returns the live and removed conversation rows.
func conversationTombstoneCounts(t *testing.T, d *DB) (live, removed int) {
	t.Helper()
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(removed = 0), 0), COALESCE(SUM(removed), 0) FROM conversation_messages`).Scan(&live, &removed)
	}))
	return live, removed
}

// seedConversationTombstones activates the conversation index for a session
// without native IDs and rewrites it once, leaving a tombstone per message.
func seedConversationTombstones(t *testing.T, d *DB) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	msgs := []Message{
		{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Question"},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Answer"},
	}
	require.NoError(t, d.InsertMessages(ctx, msgs))
	_, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	// Changing every row is a full replacement, so both rows are retired.
	msgs[0].Content, msgs[1].Content = "Other question", "Other answer"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
}

func TestPruneConversationTombstonesRestartsOlderReaders(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	msgs := []Message{
		{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Question"},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Answer"},
	}
	require.NoError(t, d.InsertMessages(ctx, msgs))
	before, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	beforeHead, err := d.ReadChangeStreamHead(ctx)
	require.NoError(t, err)

	msgs[0].Content, msgs[1].Content = "Other question", "Other answer"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	after, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: before.Checkpoint})
	require.NoError(t, err)
	afterHead, err := d.ReadChangeStreamHead(ctx)
	require.NoError(t, err)
	live, removed := conversationTombstoneCounts(t, d)
	require.Equal(t, 2, live)
	require.Equal(t, 2, removed)

	pruned, err := d.PruneConversationTombstones(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 2, pruned)
	live, removed = conversationTombstoneCounts(t, d)
	assert.Equal(t, 2, live)
	assert.Zero(t, removed)

	// A reader that never saw the deletions restarts.
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: before.Checkpoint})
	require.ErrorIs(t, err, ErrConversationReconciliationRequired)
	stale, err := d.ReadChangeStream(ctx, beforeHead.Head, nil)
	require.NoError(t, err)
	assert.True(t, stale.Reset)

	// A reader that already saw them keeps its position.
	quiet, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: after.Checkpoint})
	require.NoError(t, err)
	assert.Empty(t, quiet.Changes)
	current, err := d.ReadChangeStream(ctx, afterHead.Head, nil)
	require.NoError(t, err)
	assert.False(t, current.Reset)
	assert.Empty(t, current.Messages)

	// A full walk sees only the live rows.
	full, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	var messages int
	for _, change := range full.Changes {
		if change.Type == "message" {
			messages++
			assert.False(t, change.Deleted)
		}
	}
	assert.Equal(t, 2, messages)

	// Nothing left to prune leaves the floor where it was.
	pruned, err = d.PruneConversationTombstones(ctx)
	require.NoError(t, err)
	assert.Zero(t, pruned)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: after.Checkpoint})
	require.NoError(t, err)
}

func TestCompactPrunesConversationTombstones(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	_, removed := conversationTombstoneCounts(t, d)
	require.Positive(t, removed)

	_, err := d.Compact(t.Context(), CompactOptions{StagingDir: t.TempDir()})
	require.NoError(t, err)

	live, removed := conversationTombstoneCounts(t, d)
	assert.Equal(t, 2, live)
	assert.Zero(t, removed)
}

func TestPruneConversationTombstonesFreshWalkPagesBelowFloor(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "long", Project: "sample", Machine: "local", Agent: "codex"}))
	long := make([]Message, MaxSessionLimit+20)
	for i := range long {
		long[i] = Message{SessionID: "long", Ordinal: i, Role: "user", Content: fmt.Sprintf("Message %d", i)}
	}
	require.NoError(t, d.InsertMessages(ctx, long))
	// The tombstones come after every long-session row, so the whole session
	// sits below the pruned floor.
	seedConversationTombstones(t, d)
	pruned, err := d.PruneConversationTombstones(ctx)
	require.NoError(t, err)
	require.Positive(t, pruned)

	// A fresh export walks every page.
	var exported int
	cursor := ""
	for {
		page, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Cursor: cursor, Limit: 100})
		require.NoError(t, err)
		for _, change := range page.Changes {
			if change.Type == "message" {
				exported++
			}
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	assert.Equal(t, len(long)+2, exported)

	// A fresh change stream resets once, then pages forward.
	var streamed int
	batch, err := d.ReadChangeStream(ctx, "", nil)
	require.NoError(t, err)
	require.True(t, batch.Reset)
	require.True(t, batch.More)
	streamed += len(batch.Messages)
	for batch.More {
		batch, err = d.ReadChangeStream(ctx, batch.To, nil)
		require.NoError(t, err)
		require.False(t, batch.Reset)
		streamed += len(batch.Messages)
	}
	assert.Equal(t, len(long)+2, streamed)
}

func TestPruneConversationTombstonesBodyReadReportsSuperseded(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	msgs := []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Question"}}
	require.NoError(t, d.InsertMessages(ctx, msgs))
	listed, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, listed.Changes, 1)
	msgs[0].Content = "Other question"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	_, err = d.PruneConversationTombstones(ctx)
	require.NoError(t, err)

	_, err = d.GetConversationMessage(ctx, ConversationMessageOptions{
		DatabaseID: listed.DatabaseID, SessionID: "chat",
		MessageID: listed.Changes[0].MessageID, Revision: listed.Changes[0].Revision,
	})
	require.ErrorIs(t, err, ErrConversationRevisionChanged)
}

func TestPruneConversationTombstonesKeepsNativeIdentity(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	msgs := []Message{
		{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Question", SourceUUID: "question"},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Answer", SourceUUID: "answer"},
	}
	require.NoError(t, d.InsertMessages(ctx, msgs))
	initial, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	ids := map[int]string{}
	for _, change := range initial.Changes {
		ids[change.Ordinal] = change.MessageID
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs[:1]))
	_, err = d.PruneConversationTombstones(ctx)
	require.NoError(t, err)
	_, removed := conversationTombstoneCounts(t, d)
	assert.Equal(t, 1, removed, "a tombstone with a native ID is kept")

	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	restored, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: initial.Checkpoint})
	require.NoError(t, err)
	var returned []string
	for _, change := range restored.Changes {
		if change.Type == "message" && change.Ordinal == 1 && !change.Deleted {
			returned = append(returned, change.MessageID)
		}
	}
	assert.Equal(t, []string{ids[1]}, returned)
}

func TestPruneExpiredConversationTombstonesKeepsRetentionWindow(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	const retention = 7 * 24 * time.Hour
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// A cold archive has no index to prune and starts no clock.
	pruned, err := d.PruneExpiredConversationTombstones(ctx, start, retention)
	require.NoError(t, err)
	assert.Zero(t, pruned)

	seedConversationTombstones(t, d)
	_, old := conversationTombstoneCounts(t, d)
	require.Positive(t, old)

	// The first run starts the clock at the current head.
	pruned, err = d.PruneExpiredConversationTombstones(ctx, start, retention)
	require.NoError(t, err)
	assert.Zero(t, pruned)

	// Deletions after the clock started belong to the next window.
	msgs := []Message{
		{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Third question"},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Third answer"},
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	_, removed := conversationTombstoneCounts(t, d)
	require.Equal(t, old+2, removed)

	pruned, err = d.PruneExpiredConversationTombstones(ctx, start.Add(retention-time.Hour), retention)
	require.NoError(t, err)
	assert.Zero(t, pruned, "nothing is pruned inside the retention window")

	pruned, err = d.PruneExpiredConversationTombstones(ctx, start.Add(retention), retention)
	require.NoError(t, err)
	assert.EqualValues(t, old, pruned)
	live, removed := conversationTombstoneCounts(t, d)
	assert.Equal(t, 2, live)
	assert.Equal(t, 2, removed, "deletions newer than the clock start stay")

	// The clock restarted, so the newer deletions wait a full window.
	pruned, err = d.PruneExpiredConversationTombstones(ctx, start.Add(2*retention-time.Hour), retention)
	require.NoError(t, err)
	assert.Zero(t, pruned)
	pruned, err = d.PruneExpiredConversationTombstones(ctx, start.Add(2*retention), retention)
	require.NoError(t, err)
	assert.EqualValues(t, 2, pruned)
}

func TestPruneConversationTombstonesStopsOnReplacedArchive(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	_, removed := conversationTombstoneCounts(t, d)
	require.Positive(t, removed)

	_, err := d.pruneConversationTombstonesThrough(t.Context(), math.MaxInt64, "an-earlier-generation")
	require.ErrorIs(t, err, errConversationGenerationChanged)
	_, after := conversationTombstoneCounts(t, d)
	assert.Equal(t, removed, after)
	var floor int64
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		var err error
		floor, err = archiveJournalRevision(t.Context(), tx, conversationPrunedRevisionKey, "conversation pruned")
		return err
	}))
	assert.Zero(t, floor)
}

func pruneChurnNow(t *testing.T, d *DB, ctx context.Context, minimum, ratio int64, pageSize int) (int64, error) {
	t.Helper()
	state, generation, head, err := d.readConversationChurnState(ctx)
	if err != nil {
		return 0, err
	}
	if state.Version == 0 {
		state.Version = conversationChurnVersion
	}
	state.Head = head
	if err := d.saveConversationChurn(ctx, generation, state, 0); err != nil {
		return 0, err
	}
	return d.pruneChurnedConversationTombstones(ctx, minimum, ratio, pageSize)
}

func TestPruneChurnedConversationTombstones(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	msgs := []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "First"}}
	require.NoError(t, d.InsertMessages(ctx, msgs))
	before, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	beforeHead, err := d.ReadChangeStreamHead(ctx)
	require.NoError(t, err)
	for _, content := range []string{"Second", "Third", "Fourth"} {
		msgs[0].Content = content
		require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	}
	after, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: before.Checkpoint})
	require.NoError(t, err)
	afterHead, err := d.ReadChangeStreamHead(ctx)
	require.NoError(t, err)
	pruned, err := pruneChurnNow(t, d, ctx, 4, 3, 2)
	require.NoError(t, err)
	assert.Zero(t, pruned)
	_, err = d.getWriter().ExecContext(ctx, `DELETE FROM archive_metadata WHERE key = ?`, conversationChurnScanKey)
	require.NoError(t, err)
	pruned, err = pruneChurnNow(t, d, ctx, 3, 4, 2)
	require.NoError(t, err)
	assert.Zero(t, pruned)
	// New removals cause the session to be reconsidered after the scan advances.
	msgs[0].Content = "Fifth"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	current, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: after.Checkpoint})
	require.NoError(t, err)
	currentHead, err := d.ReadChangeStreamHead(ctx)
	require.NoError(t, err)
	pruned, err = pruneChurnNow(t, d, ctx, 3, 3, 2)
	require.NoError(t, err)
	assert.EqualValues(t, 4, pruned)
	live, removed := conversationTombstoneCounts(t, d)
	assert.Equal(t, 1, live)
	assert.Zero(t, removed)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: before.Checkpoint})
	assert.ErrorIs(t, err, ErrConversationReconciliationRequired)
	stale, err := d.ReadChangeStream(ctx, beforeHead.Head, nil)
	require.NoError(t, err)
	assert.True(t, stale.Reset)
	// This checkpoint preceded the last removal, so it too must restart.
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: after.Checkpoint})
	assert.ErrorIs(t, err, ErrConversationReconciliationRequired)
	stale, err = d.ReadChangeStream(ctx, afterHead.Head, nil)
	require.NoError(t, err)
	assert.True(t, stale.Reset)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: current.Checkpoint})
	require.NoError(t, err)
	stream, err := d.ReadChangeStream(ctx, currentHead.Head, nil)
	require.NoError(t, err)
	assert.False(t, stream.Reset)
}

func TestPruneChurnedConversationTombstonesResumeExisting(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	ctx := t.Context()
	var generation string
	var cutoff int64
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		var err error
		generation, err = sessionExportMetadataValue(ctx, tx, archiveMetadataDatabaseIDKey, ErrDatabaseIDMissing, "database id")
		if err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT MAX(revision) FROM conversation_messages WHERE removed = 1`).Scan(&cutoff)
	}))
	state := conversationChurnScan{Version: conversationChurnVersion, Head: cutoff, Session: "chat", Cutoff: cutoff}
	budget := 1
	_, _, err := d.deleteChurnedConversationTombstonesLimited(ctx, "old-generation", state, &budget)
	require.ErrorIs(t, err, errConversationGenerationChanged)
	_, _, err = d.scanConversationChurnPage(ctx, "old-generation", 0, cutoff, 2)
	require.ErrorIs(t, err, errConversationGenerationChanged)
	require.NoError(t, d.saveConversationChurn(ctx, generation, state, cutoff))
	// The remaining rows are below this run's threshold, but the saved work finishes.
	pruned, err := pruneChurnNow(t, d, ctx, 100, 10, 2)
	require.NoError(t, err)
	assert.EqualValues(t, 2, pruned)
	_, removed := conversationTombstoneCounts(t, d)
	assert.Zero(t, removed)
	assert.ErrorIs(t, d.saveConversationChurn(ctx, "old-generation", state, cutoff), errConversationGenerationChanged)
}

func TestPruneChurnedConversationTombstonesInactiveAndInvalidState(t *testing.T) {
	d := testDB(t)
	pruned, err := d.pruneChurnedConversationTombstones(t.Context(), 1, 1, 2)
	require.NoError(t, err)
	assert.Zero(t, pruned)
	seedConversationTombstones(t, d)
	_, err = d.getWriter().ExecContext(t.Context(), `INSERT INTO archive_metadata(key, value) VALUES (?, 'broken')`, conversationChurnScanKey)
	require.NoError(t, err)
	_, err = d.pruneChurnedConversationTombstones(t.Context(), 1, 1, 2)
	require.NoError(t, err)
}

func TestPruneChurnedConversationTombstonesRetryAndNewRevisions(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	ctx := t.Context()
	_, err := d.getWriter().ExecContext(ctx, `CREATE TRIGGER fail_churn_delete BEFORE DELETE ON conversation_messages BEGIN SELECT RAISE(ABORT, 'delete failed'); END`)
	require.NoError(t, err)
	_, err = pruneChurnNow(t, d, ctx, 2, 1, 2)
	require.ErrorContains(t, err, "delete failed")
	state, generation, _, err := d.readConversationChurnState(ctx)
	require.NoError(t, err)
	assert.Zero(t, state.Scan)
	require.Equal(t, "chat", state.Session)
	_, err = d.getWriter().ExecContext(ctx, `DROP TRIGGER fail_churn_delete`)
	require.NoError(t, err)
	// A new removal after the saved cutoff survives the pending delete.
	msgs := []Message{
		{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Again"},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Again too"},
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	budget := 1
	n, _, err := d.deleteChurnedConversationTombstonesLimited(ctx, generation, state, &budget)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	_, removed := conversationTombstoneCounts(t, d)
	assert.Equal(t, 2, removed)
	n, err = pruneChurnNow(t, d, ctx, 2, 1, 2)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	_, removed = conversationTombstoneCounts(t, d)
	assert.Zero(t, removed)
}

func TestPruneChurnedConversationTombstonesNativeRemovalRediscovers(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	ctx := t.Context()
	// An ineligible session is skipped and its revision saved.
	n, err := pruneChurnNow(t, d, ctx, 2, 2, 2)
	require.NoError(t, err)
	assert.Zero(t, n)
	// Give one live row a native ID, then remove it. Its deletion must cause
	// discovery even though the native tombstone itself must be retained.
	_, err = d.getWriter().ExecContext(ctx, `UPDATE conversation_messages SET source_id = 'native' WHERE rowid = (SELECT rowid FROM conversation_messages WHERE session_id = 'chat' AND removed = 0 LIMIT 1)`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `UPDATE conversation_messages SET removed = 1 WHERE session_id = 'chat' AND source_id = 'native'`)
	require.NoError(t, err)
	n, err = pruneChurnNow(t, d, ctx, 2, 2, 2)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	live, removed := conversationTombstoneCounts(t, d)
	assert.Equal(t, 1, live)
	assert.Equal(t, 1, removed)
}

func TestPruneChurnedConversationTombstonesPages(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "other", Project: "sample", Machine: "local", Agent: "codex"}))
	msgs := []Message{{SessionID: "other", Ordinal: 0, Role: "user", Content: "First"}}
	require.NoError(t, d.InsertMessages(ctx, msgs))
	msgs[0].Content = "Second"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "other", msgs))
	// One-row pages exercise page boundaries after deleting earlier rows.
	n, err := pruneChurnNow(t, d, ctx, 2, 1, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	live, removed := conversationTombstoneCounts(t, d)
	assert.Equal(t, 3, live)
	assert.Equal(t, 1, removed)

	rows, err := d.getReader().QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT session_id, revision FROM conversation_messages WHERE revision > ? AND revision <= ? AND removed = 1 ORDER BY revision LIMIT ?`, 0, 100, 1)
	require.NoError(t, err)
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, details, "SEARCH conversation_messages USING INDEX idx_conversation_messages_revision (revision>? AND revision<?)")
}

func TestPruneChurnedConversationTombstonesZeroLiveAndLiveChanges(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	ctx := t.Context()
	n, err := pruneChurnNow(t, d, ctx, 3, 1, 1)
	require.NoError(t, err)
	assert.Zero(t, n)
	before, _, oldHead, err := d.readConversationChurnState(ctx)
	require.NoError(t, err)
	assert.Equal(t, oldHead, before.Scan)
	// Publish a live-only revision, then advance through it without pruning.
	_, err = d.getWriter().ExecContext(ctx, `UPDATE conversation_messages SET role = 'assistant' WHERE removed = 0 AND role = 'user'`)
	require.NoError(t, err)
	n, err = pruneChurnNow(t, d, ctx, 2, 1, 1)
	require.NoError(t, err)
	assert.Zero(t, n)
	after, _, head, err := d.readConversationChurnState(ctx)
	require.NoError(t, err)
	assert.Greater(t, head, oldHead)
	assert.Equal(t, head, after.Scan)
	_, err = d.getWriter().ExecContext(ctx, `UPDATE conversation_messages SET removed = 1 WHERE removed = 0`)
	require.NoError(t, err)
	n, err = pruneChurnNow(t, d, ctx, 3, 10, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 4, n)
}

func TestConversationChurnScanExcludedFromRebuildExisting(t *testing.T) {
	source := testDB(t)
	seedConversationTombstones(t, source)
	_, err := pruneChurnNow(t, source, t.Context(), 100, 10, 2)
	require.NoError(t, err)
	rebuilt := testDB(t)
	require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), source.Path()))
	var count int
	require.NoError(t, rebuilt.getReader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_metadata WHERE key = ?`, conversationChurnScanKey).Scan(&count))
	assert.Zero(t, count)
}

func TestPruneChurnedConversationTombstonesResumesBelowCheckpoint(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	ctx := t.Context()
	_, err := pruneChurnNow(t, d, ctx, 10, 1, 1)
	require.NoError(t, err)
	state, generation, _, err := d.readConversationChurnState(ctx)
	require.NoError(t, err)
	msgs := []Message{
		{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Next question"},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Next answer"},
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	var cutoff int64
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT MAX(revision) FROM conversation_messages WHERE removed = 1`).Scan(&cutoff))
	state.Session, state.Cutoff, state.Head = "chat", cutoff, cutoff
	require.NoError(t, d.saveConversationChurn(ctx, generation, state, cutoff))
	// Simulate a committed batch that erased every discovery row beyond scan.
	_, err = d.getWriter().ExecContext(ctx, `DELETE FROM conversation_messages WHERE removed = 1 AND revision > ?`, state.Scan)
	require.NoError(t, err)
	n, err := pruneChurnNow(t, d, ctx, 10, 10, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	_, removed := conversationTombstoneCounts(t, d)
	assert.Zero(t, removed)
}

func TestPruneChurnedConversationTombstonesManySessions(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	_, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	for i := range 5 {
		id := fmt.Sprintf("chat-%d", i)
		require.NoError(t, d.UpsertSession(ctx, Session{ID: id, Project: "sample", Machine: "local", Agent: "codex"}))
		msgs := []Message{{SessionID: id, Ordinal: 0, Role: "user", Content: "First"}}
		require.NoError(t, d.InsertMessages(ctx, msgs))
		msgs[0].Content = "Second"
		require.NoError(t, d.ReplaceSessionMessages(ctx, id, msgs))
	}
	n, err := pruneChurnNow(t, d, ctx, 1, 1, 2)
	require.NoError(t, err)
	assert.EqualValues(t, 5, n)
	live, removed := conversationTombstoneCounts(t, d)
	assert.Equal(t, 5, live)
	assert.Zero(t, removed)
}

func TestPruneChurnedConversationTombstonesHoldback(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	msgs := []Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "First"}}
	require.NoError(t, d.InsertMessages(ctx, msgs))
	before, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	msgs[0].Content = "Second"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	caughtUp, err := d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: before.Checkpoint})
	require.NoError(t, err)
	caughtUpHead, err := d.ReadChangeStreamHead(ctx)
	require.NoError(t, err)
	n, err := d.pruneChurnedConversationTombstones(ctx, 1, 1, 1)
	require.NoError(t, err)
	assert.Zero(t, n)
	msgs[0].Content = "Third"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	n, err = d.pruneChurnedConversationTombstones(ctx, 1, 1, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: before.Checkpoint})
	assert.ErrorIs(t, err, ErrConversationReconciliationRequired)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: caughtUp.Checkpoint})
	require.NoError(t, err)
	stream, err := d.ReadChangeStream(ctx, caughtUpHead.Head, nil)
	require.NoError(t, err)
	assert.False(t, stream.Reset)
	_, removed := conversationTombstoneCounts(t, d)
	assert.Equal(t, 1, removed)
	n, err = d.pruneChurnedConversationTombstones(ctx, 1, 1, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
}

func TestPruneChurnedConversationTombstonesPageLimit(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	ctx := t.Context()
	_, err := d.pruneChurnedConversationTombstonesLimited(ctx, 100, 10, 1, 1, 1)
	require.NoError(t, err)
	state, _, captured, err := d.readConversationChurnState(ctx)
	require.NoError(t, err)
	assert.Equal(t, captured, state.Head)
	assert.Zero(t, state.Scan)
	_, err = d.pruneChurnedConversationTombstonesLimited(ctx, 100, 10, 1, 1, 1)
	require.NoError(t, err)
	state, _, _, err = d.readConversationChurnState(ctx)
	require.NoError(t, err)
	assert.Positive(t, state.Scan)
	assert.Less(t, state.Scan, state.Head)
	_, err = d.getWriter().ExecContext(ctx, `UPDATE conversation_messages SET role='assistant' WHERE removed=0 AND role='user'`)
	require.NoError(t, err)
	for state.Scan < captured {
		_, err = d.pruneChurnedConversationTombstonesLimited(ctx, 100, 10, 1, 1, 1)
		require.NoError(t, err)
		state, _, _, err = d.readConversationChurnState(ctx)
		require.NoError(t, err)
	}
	assert.Equal(t, captured, state.Scan)
	assert.Greater(t, state.Head, captured)
}

func TestPruneChurnedConversationTombstonesBatchLimit(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	ctx := t.Context()
	_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?) INSERT INTO conversation_messages(session_id,message_id,ordinal,role,removed) SELECT 'chat',printf('batch-%d',i),i,'user',1 FROM n`, conversationPruneRowidBatch)
	require.NoError(t, err)
	_, err = d.pruneChurnedConversationTombstonesLimited(ctx, 1, 1, 1, 10, 1)
	require.NoError(t, err)
	n, err := d.pruneChurnedConversationTombstonesLimited(ctx, 1, 1, 1, 10, 1)
	require.NoError(t, err)
	assert.EqualValues(t, conversationPruneRowidBatch, n)
	state, _, _, err := d.readConversationChurnState(ctx)
	require.NoError(t, err)
	assert.Equal(t, "chat", state.Session)
	n, err = d.pruneChurnedConversationTombstonesLimited(ctx, 1, 1, 1, 10, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	_, removed := conversationTombstoneCounts(t, d)
	assert.Zero(t, removed)
}

func TestPruneChurnedConversationTombstonesState(t *testing.T) {
	for _, raw := range []string{"broken", `{}`, `{"version":1,"scan":9,"head":1}`, `{"version":1,"scan":0,"head":1,"session":"chat"}`} {
		t.Run(raw, func(t *testing.T) {
			d := testDB(t)
			seedConversationTombstones(t, d)
			ctx := t.Context()
			_, err := d.getWriter().ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES (?,?)`, conversationChurnScanKey, raw)
			require.NoError(t, err)
			n, err := d.pruneChurnedConversationTombstones(ctx, 1, 1, 2)
			require.NoError(t, err)
			assert.Zero(t, n)
			state, _, head, err := d.readConversationChurnState(ctx)
			require.NoError(t, err)
			assert.Equal(t, conversationChurnVersion, state.Version)
			assert.Equal(t, head, state.Head)
			assert.Zero(t, state.Scan)
		})
	}
	d := testDB(t)
	seedConversationTombstones(t, d)
	_, err := d.getWriter().ExecContext(t.Context(), `INSERT INTO archive_metadata(key,value) VALUES (?, '{"version":2,"head":"invalid"}')`, conversationChurnScanKey)
	require.NoError(t, err)
	_, err = d.pruneChurnedConversationTombstones(t.Context(), 1, 1, 2)
	require.ErrorContains(t, err, "unsupported conversation churn scan version")
}

func TestPruneChurnedConversationTombstonesResume(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	ctx := t.Context()
	_, err := d.pruneChurnedConversationTombstones(ctx, 2, 1, 1)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `CREATE TRIGGER fail_churn_delete BEFORE DELETE ON conversation_messages BEGIN SELECT RAISE(ABORT, 'delete failed'); END`)
	require.NoError(t, err)
	_, err = d.pruneChurnedConversationTombstones(ctx, 2, 1, 1)
	require.ErrorContains(t, err, "delete failed")
	state, _, _, err := d.readConversationChurnState(ctx)
	require.NoError(t, err)
	assert.Equal(t, "chat", state.Session)
	assert.Zero(t, state.Scan)
	_, err = d.getWriter().ExecContext(ctx, `DROP TRIGGER fail_churn_delete`)
	require.NoError(t, err)
	budget := 1
	_, _, err = d.deleteChurnedConversationTombstonesLimited(ctx, "old-generation", state, &budget)
	require.ErrorIs(t, err, errConversationGenerationChanged)
	require.ErrorIs(t, d.saveConversationChurn(ctx, "old-generation", state, state.Cutoff), errConversationGenerationChanged)
	n, err := d.pruneChurnedConversationTombstones(ctx, 100, 10, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	_, removed := conversationTombstoneCounts(t, d)
	assert.Zero(t, removed)
}

func TestConversationChurnScanExcludedFromRebuild(t *testing.T) {
	source := testDB(t)
	seedConversationTombstones(t, source)
	_, err := source.pruneChurnedConversationTombstones(t.Context(), 100, 10, 2)
	require.NoError(t, err)
	rebuilt := testDB(t)
	require.NoError(t, rebuilt.CopySessionMetadataFrom(t.Context(), source.Path()))
	var count int
	require.NoError(t, rebuilt.getReader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_metadata WHERE key = ?`, conversationChurnScanKey).Scan(&count))
	assert.Zero(t, count)
}
