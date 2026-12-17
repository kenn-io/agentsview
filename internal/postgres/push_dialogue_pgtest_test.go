//go:build pgtest

package postgres

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestPGPushRepushesDialogueOnlyChanges(t *testing.T) {
	t.Parallel()
	syncer, local, pg, ctx := newSessionProvenancePushSync(t, pgPushTestSchema)
	dbtest.SeedDialogueSearch(t, local)
	session, err := local.GetSession(ctx, "dialogue-search")
	require.NoError(t, err)
	require.NotNil(t, session)
	messages, err := local.GetMessages(ctx, session.ID, 0, 100, true)
	require.NoError(t, err)
	session.DataVersion = db.CurrentDataVersion()
	_, err = local.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{Session: *session, Messages: messages, DataVersion: session.DataVersion, ReplaceMessages: true}})
	require.NoError(t, err)
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	unchanged, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, unchanged.SessionsPushed)
	beforeFingerprint, err := local.MessageDialogueFingerprints(ctx, []string{session.ID})
	require.NoError(t, err)
	messages[1].DialogueText = new("updated\x00dialogue\xe2")
	_, err = local.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{Session: *session, Messages: messages, DataVersion: session.DataVersion, ReplaceMessages: true}})
	require.NoError(t, err)
	after, err := local.GetSession(ctx, session.ID)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, session.DataVersion, after.DataVersion)
	afterFingerprint, err := local.MessageDialogueFingerprints(ctx, []string{session.ID})
	require.NoError(t, err)
	assert.NotEqual(t, beforeFingerprint[session.ID], afterFingerprint[session.ID])
	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, result.SessionsPushed)
	var dialogue string
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT dialogue_text FROM messages WHERE session_id=$1 AND ordinal=1`, session.ID).Scan(&dialogue))
	assert.Equal(t, "updateddialogue", dialogue)
	unchanged, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, unchanged.SessionsPushed)

	// The single-session path is also used outside the batched push loop.
	_, err = pg.ExecContext(ctx, `UPDATE messages SET dialogue_text='stale' WHERE session_id=$1 AND ordinal=1`, session.ID)
	require.NoError(t, err)
	tx, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	count, changed, err := syncer.pushMessages(ctx, tx, session.ID, false, nil, nil)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, len(messages)-1, count)
	require.NoError(t, tx.Commit())
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT dialogue_text FROM messages WHERE session_id=$1 AND ordinal=1`, session.ID).Scan(&dialogue))
	assert.Equal(t, "updateddialogue", dialogue)
}

func TestPGPushSkipsDialogueThatMatchesCleanedContent(t *testing.T) {
	t.Parallel()
	syncer, local, pg, ctx := newSessionProvenancePushSync(t, pgPushTestSchema)
	const id = "cleaned-dialogue"
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: id, Agent: "claude", Project: "sample", Machine: "machine", MessageCount: 1,
	}))
	require.NoError(t, local.InsertMessages(ctx, []db.Message{{
		SessionID: id, Ordinal: 0, Role: "assistant", Content: "a\x00b", DialogueText: new("ab"),
	}}))
	result, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Zero(t, result.Errors)

	// Bypass the session marker to exercise the message comparison itself.
	tx, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var content, dialogue string
	var isContent bool
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT content, dialogue_text, dialogue_is_content
		FROM messages WHERE session_id=$1`, id).Scan(&content, &dialogue, &isContent))
	assert.Equal(t, "ab", content)
	assert.Equal(t, "ab", dialogue)
	assert.False(t, isContent, "the explicit projection only matches content after sanitization")
	count, changed, err := syncer.pushMessages(ctx, tx, id, false, nil, nil)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Zero(t, count)
}

func TestPGDialogueBackfillPerScope(t *testing.T) {
	t.Parallel()
	unfiltered, local, pg, ctx := newSessionProvenancePushSync(t, pgPushTestSchema)
	dbtest.SeedDialogueSearch(t, local)
	projects := []string{"dialogue-search"}
	scope := pushSyncStateScope("", projects, nil)
	filtered := &Sync{
		pg: pg, local: local, machine: unfiltered.machine, schema: unfiltered.schema, schemaDone: true,
		syncState: newScopedSyncStateStore(local, scope, false), syncStateTarget: scope, projects: projects,
		aliasBackfillState: newScopedSyncStateStore(local, "", false),
	}
	_, err := filtered.Push(ctx, false, nil)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `UPDATE messages SET dialogue_text=NULL WHERE session_id='dialogue-search'`)
	require.NoError(t, err)
	require.NoError(t, filtered.syncState.SetSyncState(ctx, messageDialogueBackfillStateKey, ""))
	_, err = filtered.Push(ctx, false, nil)
	require.NoError(t, err)
	var dialogue string
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT dialogue_text FROM messages WHERE session_id='dialogue-search' AND ordinal=1`).Scan(&dialogue))
	assert.Equal(t, "answerneedle", dialogue)

	// A mirror that already populated dialogue still needs the copy markers.
	_, err = pg.ExecContext(ctx, `UPDATE messages SET dialogue_is_content=FALSE WHERE session_id='dialogue-search'`)
	require.NoError(t, err)
	require.NoError(t, filtered.syncState.SetSyncState(ctx, dialogueCopyBackfillStateKey, ""))
	result, err := filtered.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.False(t, result.Full)
	assert.Zero(t, result.SessionsPushed)
	var copied, unknown bool
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT bool_or(dialogue_is_content) FILTER (WHERE ordinal=10),
		bool_or(dialogue_is_content) FILTER (WHERE ordinal=0) FROM messages WHERE session_id='dialogue-search'`).Scan(&copied, &unknown))
	assert.True(t, copied)
	assert.False(t, unknown)
	done, err := filtered.syncState.GetSyncState(ctx, dialogueCopyBackfillStateKey)
	require.NoError(t, err)
	assert.Equal(t, "1", done)

	// A matching ordinal alone cannot classify a different mirrored body.
	_, err = pg.ExecContext(ctx, `UPDATE messages SET dialogue_is_content=FALSE, content='different'
		WHERE session_id='dialogue-search' AND ordinal=10`)
	require.NoError(t, err)
	require.NoError(t, filtered.syncState.SetSyncState(ctx, dialogueCopyBackfillStateKey, ""))
	_, err = filtered.Push(ctx, false, nil)
	require.NoError(t, err)
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT dialogue_is_content FROM messages
		WHERE session_id='dialogue-search' AND ordinal=10`).Scan(&copied))
	assert.False(t, copied)
}

func TestPGPushStoresDialogueCopyOnceAndMigratesOldCopies(t *testing.T) {
	t.Parallel()
	syncer, local, pg, ctx := newSessionProvenancePushSync(t, pgPushTestSchema)
	dbtest.SeedDialogueSearch(t, local)
	session, err := local.GetSession(ctx, "dialogue-search")
	require.NoError(t, err)
	require.NotNil(t, session)
	messages, err := local.GetMessages(ctx, session.ID, 0, 100, true)
	require.NoError(t, err)
	session.DataVersion = db.CurrentDataVersion()
	_, err = local.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{Session: *session, Messages: messages, DataVersion: session.DataVersion, ReplaceMessages: true}})
	require.NoError(t, err)
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	type projection struct {
		text      sql.NullString
		isContent bool
	}
	dialogueAt := func(ordinal int) projection {
		var got projection
		require.NoError(t, pg.QueryRowContext(ctx, `SELECT dialogue_text,dialogue_is_content FROM messages WHERE session_id=$1 AND ordinal=$2`, session.ID, ordinal).Scan(&got.text, &got.isContent))
		return got
	}
	assert.Equal(t, projection{isContent: true}, dialogueAt(10), "a copy of content is stored once")
	assert.Equal(t, projection{}, dialogueAt(0), "NULL alone is unclassified")
	assert.Equal(t, projection{text: sql.NullString{Valid: true}}, dialogueAt(8), "explicit empty dialogue is classified")
	withThinking := projection{text: sql.NullString{String: "systemneedle", Valid: true}}
	assert.Equal(t, withThinking, dialogueAt(4), "a copy beside thinking text is kept")

	// A legacy explicit copy matches a marked copy even before the dedupe runs.
	_, err = pg.ExecContext(ctx, `UPDATE messages SET dialogue_text=content, dialogue_is_content=FALSE WHERE session_id=$1 AND ordinal=10`, session.ID)
	require.NoError(t, err)
	tx, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	count, changed, err := syncer.pushMessages(ctx, tx, session.ID, false, nil, nil)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Zero(t, count)
	require.NoError(t, tx.Commit())

	// Model a schema from before the marker and the one-time rewrite.
	_, err = pg.ExecContext(ctx, `ALTER TABLE messages DROP COLUMN dialogue_is_content`)
	require.NoError(t, err)
	require.ErrorContains(t, CheckSchemaCompat(ctx, pg), "dialogue_is_content")
	_, err = pg.ExecContext(ctx, `DELETE FROM sync_metadata WHERE key=$1`, dialogueDedupeMetadataKey)
	require.NoError(t, err)
	require.NoError(t, EnsureSchema(ctx, pg, syncer.schema))
	require.NoError(t, CheckSchemaCompat(ctx, pg))
	assert.Equal(t, projection{isContent: true}, dialogueAt(10))
	assert.Equal(t, projection{}, dialogueAt(0))
	assert.Equal(t, withThinking, dialogueAt(4))

	unchanged, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, unchanged.SessionsPushed)

	// Change one classification at a time so either missing comparison
	// would leave a row unchanged on the mirror.
	for _, tc := range []struct {
		ordinal  int
		dialogue *string
		want     projection
	}{
		{ordinal: 0, dialogue: new(messages[0].Content), want: projection{isContent: true}},
		{ordinal: 8},
	} {
		messages[tc.ordinal].DialogueText = tc.dialogue
		_, err := local.WriteSessionBatchContext(ctx, []db.SessionBatchWrite{{Session: *session, Messages: messages, DataVersion: session.DataVersion, ReplaceMessages: true}})
		require.NoError(t, err)
		result, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, result.SessionsPushed)
		assert.Equal(t, tc.want, dialogueAt(tc.ordinal), "ordinal %d", tc.ordinal)
	}
	unchanged, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Zero(t, unchanged.SessionsPushed)
}
