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
	if err := d.saveConversationChurn(ctx, generation, state); err != nil {
		return 0, err
	}
	return d.pruneChurnedConversationTombstones(ctx, minimum, ratio, pageSize)
}

func TestPruneChurnedConversationTombstonesRetryAndNewRevisions(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	ctx := t.Context()
	_, err := d.getWriter().ExecContext(ctx, `CREATE TRIGGER fail_churn_delete BEFORE DELETE ON conversation_messages BEGIN SELECT RAISE(ABORT, 'delete failed'); END`)
	require.NoError(t, err)
	_, err = pruneChurnNow(t, d, ctx, 2, 1, 2)
	require.ErrorContains(t, err, "delete failed")
	state, _, _, err := d.readConversationChurnState(ctx)
	require.NoError(t, err)
	assert.Zero(t, state.Scan)
	require.Equal(t, "chat", state.Session)
	_, _, err = d.scanConversationChurnPage(ctx, "old-generation", 0, state.Head, 1)
	require.ErrorIs(t, err, errConversationGenerationChanged)
	budget := 1
	_, _, err = d.deleteChurnedConversationTombstonesLimited(ctx, "old-generation", state, &budget)
	require.ErrorIs(t, err, errConversationGenerationChanged)
	require.ErrorIs(t, d.saveConversationChurn(ctx, "old-generation", state), errConversationGenerationChanged)
	_, err = d.getWriter().ExecContext(ctx, `DROP TRIGGER fail_churn_delete`)
	require.NoError(t, err)
	// A new removal after the saved cutoff survives the pending delete.
	msgs := []Message{
		{SessionID: "chat", Ordinal: 0, Role: "user", Content: "Again"},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Again too"},
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", msgs))
	n, err := d.pruneChurnedConversationTombstones(ctx, 100, 10, 2)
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
	require.NoError(t, d.saveConversationChurn(ctx, generation, state))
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
	inactive := testDB(t)
	n, err := inactive.pruneChurnedConversationTombstones(t.Context(), 1, 1, 2)
	require.NoError(t, err)
	assert.Zero(t, n)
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
	_, err = d.getWriter().ExecContext(t.Context(), `INSERT INTO archive_metadata(key,value) VALUES (?, '{"version":2,"head":"invalid"}')`, conversationChurnScanKey)
	require.NoError(t, err)
	_, err = d.pruneChurnedConversationTombstones(t.Context(), 1, 1, 2)
	require.ErrorContains(t, err, "unsupported conversation churn scan version")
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

func TestPruneChurnedConversationTombstonesFloorFollowsCommittedBatches(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	ctx := t.Context()
	before, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	beforeHead, err := d.ReadChangeStreamHead(ctx)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?) INSERT INTO conversation_messages(session_id,message_id,ordinal,role,removed) SELECT 'chat',printf('batch-%d',i),i,'user',1 FROM n`, conversationPruneRowidBatch-2)
	require.NoError(t, err)
	var checkpoint string
	cursor := ""
	for {
		var result ConversationExportResult
		if cursor == "" {
			result, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: before.Checkpoint})
		} else {
			result, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Cursor: cursor})
		}
		require.NoError(t, err)
		if result.NextCursor == "" {
			checkpoint = result.Checkpoint
			break
		}
		cursor = result.NextCursor
	}
	caughtUpHead, err := d.ReadChangeStreamHead(ctx)
	require.NoError(t, err)
	var firstFloor int64
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT MAX(revision) FROM conversation_messages WHERE removed=1`).Scan(&firstFloor))
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO conversation_messages(session_id,message_id,ordinal,role,removed) VALUES('chat','fail',0,'user',1)`)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `CREATE TRIGGER fail_second_churn_batch BEFORE DELETE ON conversation_messages WHEN OLD.message_id='fail' BEGIN SELECT RAISE(ABORT, 'second batch failed'); END`)
	require.NoError(t, err)
	_, err = d.pruneChurnedConversationTombstones(ctx, 1, 1, 10000)
	require.NoError(t, err)
	n, err := d.pruneChurnedConversationTombstones(ctx, 1, 1, 10000)
	require.ErrorContains(t, err, "second batch failed")
	assert.EqualValues(t, conversationPruneRowidBatch, n)
	var floor int64
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key=?`, conversationPrunedRevisionKey).Scan(&floor))
	assert.Equal(t, firstFloor, floor)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: checkpoint})
	require.NoError(t, err)
	caughtUp, err := d.ReadChangeStream(ctx, caughtUpHead.Head, nil)
	require.NoError(t, err)
	assert.False(t, caughtUp.Reset)
	_, err = d.ExportConversationChanges(ctx, ConversationExportOptions{Checkpoint: before.Checkpoint})
	assert.ErrorIs(t, err, ErrConversationReconciliationRequired)
	old, err := d.ReadChangeStream(ctx, beforeHead.Head, nil)
	require.NoError(t, err)
	assert.True(t, old.Reset)
	_, err = d.getWriter().ExecContext(ctx, `DROP TRIGGER fail_second_churn_batch`)
	require.NoError(t, err)
	n, err = d.pruneChurnedConversationTombstones(ctx, 1, 1, 10000)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key=?`, conversationPrunedRevisionKey).Scan(&floor))
	assert.Greater(t, floor, firstFloor)
}

func TestConversationChurnPageCountsLiveRevisions(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	require.NoError(t, d.InsertMessages(ctx, []Message{
		{SessionID: "chat", Ordinal: 0, Role: "user", Content: "First"},
		{SessionID: "chat", Ordinal: 1, Role: "assistant", Content: "Second"},
	}))
	_, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
	require.NoError(t, err)
	_, generation, head, err := d.readConversationChurnState(ctx)
	require.NoError(t, err)
	var first int64
	require.NoError(t, d.getReader().QueryRowContext(ctx, `SELECT MIN(revision) FROM conversation_messages`).Scan(&first))
	sessions, boundary, err := d.scanConversationChurnPage(ctx, generation, 0, head, 1)
	require.NoError(t, err)
	assert.Empty(t, sessions)
	assert.Equal(t, first, boundary)
	assert.Less(t, boundary, head)

}

func TestConversationChurnCutoffThresholds(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		live, removed, native int
		want                  bool
	}{
		{"below minimum", 0, 2, 0, false},
		{"below ratio", 2, 3, 0, false},
		{"zero live", 0, 3, 0, true},
		{"native only", 0, 0, 4, false},
		{"ratio met", 1, 3, 0, true},
		{"live growth", 4, 3, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
			_, err := d.ExportConversationChanges(ctx, ConversationExportOptions{})
			require.NoError(t, err)
			for i := range tc.live + tc.removed + tc.native {
				removed := i >= tc.live
				source := ""
				if i >= tc.live+tc.removed {
					source = fmt.Sprintf("native-%d", i)
				}
				_, err := d.getWriter().ExecContext(ctx, `INSERT INTO conversation_messages(session_id,message_id,ordinal,role,removed,source_id) VALUES('chat',?,?,'user',?,?)`, fmt.Sprintf("m%d", i), i, removed, source)
				require.NoError(t, err)
			}
			_, generation, head, err := d.readConversationChurnState(ctx)
			require.NoError(t, err)
			cutoff, err := d.conversationChurnCutoff(ctx, generation, "chat", head, 3, 3)
			require.NoError(t, err)
			if tc.want {
				assert.Positive(t, cutoff)
			} else {
				assert.Zero(t, cutoff)
			}
		})
	}
}

func TestPruneChurnedConversationTombstonesProductionThreshold(t *testing.T) {
	d := testDB(t)
	seedConversationTombstones(t, d)
	ctx := t.Context()
	_, err := d.getWriter().ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?) INSERT INTO conversation_messages(session_id,message_id,ordinal,role,removed) SELECT 'chat',printf('large-%d',i),i,'user',1 FROM n`, conversationChurnMinimum-2)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "other", Project: "sample", Machine: "local", Agent: "codex"}))
	_, err = d.getWriter().ExecContext(ctx, `INSERT INTO conversation_messages(session_id,message_id,ordinal,role,removed,source_id) VALUES ('other','small',0,'user',1,''),('other','native',1,'user',1,'native-id')`)
	require.NoError(t, err)
	live, removed := conversationTombstoneCounts(t, d)
	require.Equal(t, 2, live)
	require.Equal(t, conversationChurnMinimum+2, removed)
	t.Logf("before: %d live, %d deleted", live, removed)
	n, err := d.PruneChurnedConversationTombstones(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	n, err = d.PruneChurnedConversationTombstones(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, conversationChurnMinimum, n)
	live, removed = conversationTombstoneCounts(t, d)
	assert.Equal(t, 2, live)
	assert.Equal(t, 2, removed)
	t.Logf("after: %d live, %d deleted", live, removed)
}
