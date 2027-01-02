package annotationdb

import (
	"slices"
	"testing"

	"go.kenn.io/agentsview/internal/db/listingdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestWriteSessionBatchKeepsPinsAcrossInsertedRecord(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		pinned      int
		wantOrdinal int
	}{
		{"on a message before the record", 1, 1},
		{"on a message the record moved", 3, 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			d := testDB(t)
			coretest.WriteRewriteTestTranscript(t, d.DB, coretest.RewriteTestTranscript("u1", "a1", "u2", "a2"))
			note := "keep this"
			_, err := d.PinMessage(ctx, coretest.RewriteTestID, coretest.MessageIDsByOrdinal(t, d.DB, coretest.RewriteTestID)[tt.pinned], &note)
			require.NoError(t, err)

			coretest.WriteRewriteTestTranscript(t, d.DB, coretest.RewriteTestTranscript("u1", "a1", "u2", "h1", "a2"))

			pins, err := d.ListPinnedMessages(ctx, coretest.RewriteTestID, "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, coretest.MessageIDsByOrdinal(t, d.DB, coretest.RewriteTestID)[tt.wantOrdinal], pins[0].MessageID)
			assert.Equal(t, &note, pins[0].Note)
			trashed, err := listingdb.New(d.DB).ListTrashedSessions(ctx)
			require.NoError(t, err)
			assert.Empty(t, trashed)
		})
	}
}

// Queued prompts have no source ID. When an identical one sorts before a pinned
// prompt, the pin must not end up on the earlier prompt: distinct timestamps
// keep the pin on its original prompt, while an equal-timestamp duplicate drops
// the pin to Trash rather than attaching to the earlier prompt.
func TestWriteSessionBatchKeepsPinOffEarlierIdenticalPrompt(t *testing.T) {
	t.Parallel()
	prompt := func(ordinal int, at string) db.Message {
		return coretest.DiffTestMsg(coretest.RewriteTestID, ordinal, "user", "continue", func(m *db.Message) { m.Timestamp = at })
	}
	opening := coretest.RewriteTestTranscript("u1", "a1")
	late, pinned := "2026-06-20T10:00:05Z", "2026-06-20T10:00:09Z"

	t.Run("distinct timestamps follow original prompt", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		d := testDB(t)
		coretest.WriteRewriteTestTranscript(t, d.DB, append(slices.Clone(opening), prompt(2, pinned)))
		note := "keep this"
		_, err := d.PinMessage(ctx, coretest.RewriteTestID, coretest.MessageIDsByOrdinal(t, d.DB, coretest.RewriteTestID)[2], &note)
		require.NoError(t, err)

		coretest.WriteRewriteTestTranscript(t, d.DB, append(slices.Clone(opening), prompt(2, late), prompt(3, pinned)))

		pins, err := d.ListPinnedMessages(ctx, coretest.RewriteTestID, "")
		require.NoError(t, err)
		require.Len(t, pins, 1)
		assert.Equal(t, coretest.MessageIDsByOrdinal(t, d.DB, coretest.RewriteTestID)[3], pins[0].MessageID)
		assert.Equal(t, &note, pins[0].Note)
		trashed, err := listingdb.New(d.DB).ListTrashedSessions(ctx)
		require.NoError(t, err)
		assert.Empty(t, trashed)
	})

	t.Run("same timestamp keeps prior pinned session in Trash", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		d := testDB(t)
		coretest.WriteRewriteTestTranscript(t, d.DB, append(slices.Clone(opening), prompt(2, pinned)))
		note := "keep this"
		_, err := d.PinMessage(ctx, coretest.RewriteTestID, coretest.MessageIDsByOrdinal(t, d.DB, coretest.RewriteTestID)[2], &note)
		require.NoError(t, err)

		// Shift ordinal 2 via an earlier inserted record so the pinned prompt is
		// rewritten alongside an equal-timestamp duplicate.
		shifted := coretest.RewriteTestTranscript("u1", "a1", "h1")
		coretest.WriteRewriteTestTranscript(t, d.DB, append(shifted, prompt(3, pinned), prompt(4, pinned)))

		pins, err := d.ListPinnedMessages(ctx, coretest.RewriteTestID, "")
		require.NoError(t, err)
		assert.Empty(t, pins)
		trashed, err := listingdb.New(d.DB).ListTrashedSessions(ctx)
		require.NoError(t, err)
		require.Len(t, trashed, 1)
		pins, err = d.ListPinnedMessages(ctx, trashed[0].ID, "")
		require.NoError(t, err)
		require.Len(t, pins, 1)
		assert.Equal(t, &note, pins[0].Note)
	})
}
