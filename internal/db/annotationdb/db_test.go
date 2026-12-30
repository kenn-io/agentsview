package annotationdb

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// insertSession creates and upserts a session with sensible
// defaults. Override any field via the opts functions.
// seedOneSession inserts a single session so reader queries have a row to
// return across a writer handoff.
func seedOneSession(t *testing.T, d *Annotation) {
	t.Helper()
	coretest.InsertSession(t, d.DB, "writer-handoff-seed", "handoff")
}

// writeOneSession attempts a single write through the writer pool. It returns
// the write error unchanged so callers can assert on ErrWriterClosed.
func writeOneSession(ctx context.Context, d *Annotation) error {
	return d.UpsertSession(ctx, db.Session{
		ID:      "writer-handoff-write",
		Project: "handoff",
		Machine: coretest.DefaultMachine,
		Agent:   coretest.DefaultAgent,
	})
}

func TestCloseWriterKeepsReadersServing(t *testing.T) {
	database := testDB(t)
	seedOneSession(t, database)

	require.NoError(t, database.CloseWriter())

	rows, err := database.ListSessionsModifiedBetween(
		t.Context(), "", "", nil, nil,
	)
	require.NoError(t, err, "readers must survive a writer handoff")
	assert.NotEmpty(t, rows, "seeded session must still be readable")

	err = writeOneSession(t.Context(), database)
	require.Error(t, err, "writes must fail cleanly while the writer is closed")
	require.ErrorIs(t, err, db.ErrWriterClosed)

	t.Run("Update", func(t *testing.T) {
		err := database.Update(t.Context(), func(tx *sql.Tx) error {
			_, execErr := tx.ExecContext(t.Context(),
				"UPDATE sessions SET first_message = ? WHERE id = ?",
				"x", "writer-handoff-seed",
			)
			return execErr
		})
		require.ErrorIs(t, err, db.ErrWriterClosed)
	})

	t.Run("StarSession", func(t *testing.T) {
		_, err := database.StarSession(t.Context(), "writer-handoff-seed")
		require.ErrorIs(t, err, db.ErrWriterClosed)
	})

	t.Run("DeleteSession", func(t *testing.T) {
		err := database.DeleteSession(t.Context(), "writer-handoff-seed")
		require.ErrorIs(t, err, db.ErrWriterClosed)
	})

	t.Run("RestoreSession", func(t *testing.T) {
		_, err := database.RestoreSession(t.Context(), "writer-handoff-seed")
		require.ErrorIs(t, err, db.ErrWriterClosed)
	})

	require.NoError(t, database.ReopenWriter())
	assert.NoError(t, writeOneSession(t.Context(), database),
		"writer must accept writes again after ReopenWriter")
}

// TestReplaceSessionMessagesPreservesPins verifies that pinned
// messages survive a full message replacement (regression test for
// the ON DELETE CASCADE bug: deleting messages used to cascade-delete
// pinned_messages rows).
func TestReplaceSessionMessagesPreservesPins(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")
	oldMessages := []db.Message{
		coretest.UserMsg("s1", 0, "msg0"),
		coretest.AsstMsg("s1", 1, "msg1"),
		coretest.UserMsg("s1", 2, "msg2"),
	}
	for i := range oldMessages {
		oldMessages[i].SourceUUID = fmt.Sprintf("uuid-%d", i)
	}
	coretest.InsertMessages(t, d.DB, oldMessages...)

	msgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages")

	// Pin ordinal-0 with a note and ordinal-2 with no note.
	note := "important"
	_, err = d.PinMessage(ctx, "s1", msgs[0].ID, &note)
	require.NoError(t, err, "PinMessage ord=0")
	_, err = d.PinMessage(ctx, "s1", msgs[2].ID, nil)
	require.NoError(t, err, "PinMessage ord=2")

	// Record created_at before replace so we can verify it is preserved.
	prePins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages before replace")
	pinCreatedAt := make(map[int]string) // ordinal → created_at
	for _, p := range prePins {
		pinCreatedAt[p.Ordinal] = p.CreatedAt
	}

	// Full replace (simulates a resync of an OpenCode or
	// explicitly re-synced session).
	newMessages := []db.Message{
		coretest.UserMsg("s1", 0, "msg0-updated"),
		coretest.AsstMsg("s1", 1, "msg1-updated"),
		coretest.UserMsg("s1", 2, "msg2-updated"),
	}
	for i := range newMessages {
		newMessages[i].SourceUUID = fmt.Sprintf("uuid-%d", i)
	}
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", newMessages),
		"ReplaceSessionMessages")

	newMsgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages after replace")
	require.Len(t, newMsgs, 3, "want 3 messages after replace")

	pins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 2, "want 2 pins after replace")

	byOrdinal := make(map[int]db.PinnedMessage)
	for _, p := range pins {
		byOrdinal[p.Ordinal] = p
	}

	// Ordinal-0: note preserved, message_id updated, created_at preserved.
	p0, ok := byOrdinal[0]
	require.True(t, ok, "pin for ordinal 0 missing after replace")
	assert.Equal(t, newMsgs[0].ID, p0.MessageID, "ord=0 pin message_id")
	if assert.NotNil(t, p0.Note, "ord=0 pin note want %q", note) {
		assert.Equal(t, note, *p0.Note, "ord=0 pin note")
	}
	assert.Equal(t, pinCreatedAt[0], p0.CreatedAt, "ord=0 pin created_at")

	// Ordinal-2: nil note preserved, message_id updated.
	p2, ok := byOrdinal[2]
	require.True(t, ok, "pin for ordinal 2 missing after replace")
	assert.Equal(t, newMsgs[2].ID, p2.MessageID, "ord=2 pin message_id")
	assert.Nil(t, p2.Note, "ord=2 pin note")
	assert.Equal(t, pinCreatedAt[2], p2.CreatedAt, "ord=2 pin created_at")
}

// TestReplaceSessionMessagesDropsPinsForRemovedOrdinals verifies that
// pins whose ordinal no longer exists after a replace are silently
// dropped (the underlying message was removed from the session).
func TestReplaceSessionMessagesDropsPinsForRemovedOrdinals(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")
	oldMessages := []db.Message{
		coretest.UserMsg("s1", 0, "msg0"),
		coretest.AsstMsg("s1", 1, "msg1"),
	}
	oldMessages[0].SourceUUID = "uuid-0"
	oldMessages[1].SourceUUID = "uuid-1"
	coretest.InsertMessages(t, d.DB, oldMessages...)

	msgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages")
	// Pin both messages.
	for _, m := range msgs {
		_, err := d.PinMessage(ctx, "s1", m.ID, nil)
		require.NoError(t, err, "PinMessage")
	}

	// Replace with only ordinal-0 (ordinal-1 is gone).
	replacement := coretest.UserMsg("s1", 0, "msg0-updated")
	replacement.SourceUUID = "uuid-0"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []db.Message{replacement}),
		"ReplaceSessionMessages")

	pins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "want 1 pin (ordinal-1 dropped)")
	assert.Equal(t, 0, pins[0].Ordinal, "surviving pin ordinal")
	assert.Nil(t, pins[0].Note, "surviving pin note")
}

// TestReplaceSessionMessagesPinSourceUUIDFollowsRow verifies that a
// pin tracks its message by source_uuid even when the message's
// ordinal shifts on rewrite (e.g. when a new compact-boundary row
// is inserted earlier in the stream). The pin must follow the
// content, not the position.
func TestReplaceSessionMessagesPinSourceUUIDFollowsRow(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "first", Timestamp: coretest.TsZero,
			SourceUUID: "uuid-first",
		},
		db.Message{
			SessionID: "s1", Ordinal: 1, Role: "assistant",
			Content: "answer", Timestamp: coretest.TsZero,
			SourceUUID: "uuid-answer",
		},
	)

	msgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages")
	note := "important"
	_, err = d.PinMessage(ctx, "s1", msgs[1].ID, &note)
	require.NoError(t, err, "PinMessage")

	// Rewrite: a compact-boundary row is now ordinal 1, pushing
	// "answer" to ordinal 2. The pin should follow uuid-answer
	// to its new ordinal, not stay on ordinal 1 (the boundary).
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "first", Timestamp: coretest.TsZero,
			SourceUUID: "uuid-first",
		},
		{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content: "[compact]", Timestamp: coretest.TsZero,
			SourceUUID:        "uuid-boundary",
			IsCompactBoundary: true,
		},
		{
			SessionID: "s1", Ordinal: 2, Role: "assistant",
			Content: "answer", Timestamp: coretest.TsZero,
			SourceUUID: "uuid-answer",
		},
	}), "ReplaceSessionMessages")

	pins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "want 1 pin")
	assert.Equal(t, 2, pins[0].Ordinal,
		"pin ordinal want 2 (followed source_uuid)")
	if assert.NotNil(t, pins[0].Note, "pin note want %q", note) {
		assert.Equal(t, note, *pins[0].Note, "pin note")
	}
}

func TestReplaceSessionMessagesSystemPin(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s", "p")
	card := coretest.AsSystem(coretest.AsstMsg("s", 0, "same"))
	coretest.InsertMessages(t, d.DB, card, coretest.AsstMsg("s", 1, "same"))
	msgs, err := d.GetAllMessages(ctx, "s")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	_, err = d.PinMessage(ctx, "s", msgs[0].ID, new("card"))
	require.NoError(t, err)
	reply := coretest.AsstMsg("s", 0, "rendered")
	reply.PriorContent = "same"
	card.Ordinal = 1
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []db.Message{reply, card}))
	pins, err := d.ListPinnedMessages(ctx, "s", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, 1, pins[0].Ordinal)
	assert.Equal(t, new("card"), pins[0].Note)
}

// TestReplaceSessionMessagesPinFallsBackToOrdinal verifies that
// when a pin's source_uuid is empty (legacy row from before the
// column existed) the restore falls back to ordinal matching.
func TestReplaceSessionMessagesPinFallsBackToOrdinal(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")
	// Messages without source_uuid (legacy).
	coretest.InsertMessages(t, d.DB,
		coretest.UserMsg("s1", 0, "msg0"),
		coretest.AsstMsg("s1", 1, "msg1"),
		coretest.UserMsg("s1", 2, "removed"),
	)

	msgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages")
	_, err = d.PinMessage(ctx, "s1", msgs[1].ID, nil)
	require.NoError(t, err, "PinMessage")

	// Truncation forces a full replacement. The pinned legacy row remains
	// unchanged at its old ordinal, so the guarded fallback can restore it.
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []db.Message{
		coretest.UserMsg("s1", 0, "msg0"),
		coretest.AsstMsg("s1", 1, "msg1"),
	}), "ReplaceSessionMessages")

	pins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "want 1 pin")
	assert.Equal(t, 1, pins[0].Ordinal, "pin ordinal")
}

func TestReplaceSessionMessagesPinFallbackAllowsSourceUUIDEnrichment(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")
	coretest.InsertMessages(t, d.DB,
		coretest.UserMsg("s1", 0, "msg0"),
		coretest.AsstMsg("s1", 1, "msg1"),
	)
	msgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages")
	_, err = d.PinMessage(ctx, "s1", msgs[1].ID, nil)
	require.NoError(t, err, "PinMessage")

	enriched := coretest.AsstMsg("s1", 1, "msg1")
	enriched.SourceUUID = "new-provider-uuid"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []db.Message{
		coretest.UserMsg("s1", 0, "msg0"),
		enriched,
	}), "ReplaceSessionMessages")

	pins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "UUID enrichment must preserve the pin")
	assert.Equal(t, 1, pins[0].Ordinal, "pin ordinal")
}

func TestReplaceSessionContentDuplicateSourceUUIDRestoresOnePin(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "pinned", SourceUUID: "duplicate",
		},
		db.Message{
			SessionID: "s1", Ordinal: 1, Role: "assistant",
			Content: "not pinned", SourceUUID: "duplicate",
		},
		db.Message{
			SessionID: "s1", Ordinal: 2, Role: "user",
			Content: "removed", SourceUUID: "tail",
		},
	)
	msgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages")
	_, err = d.PinMessage(ctx, "s1", msgs[0].ID, nil)
	require.NoError(t, err, "PinMessage")

	require.NoError(t, d.ReplaceSessionContent(ctx, "s1", []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "pinned", SourceUUID: "duplicate",
		},
		{
			SessionID: "s1", Ordinal: 1, Role: "assistant",
			Content: "not pinned", SourceUUID: "duplicate",
		},
	}, db.SessionSignalUpdate{}, nil), "ReplaceSessionContent")

	pins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "duplicate UUID must not duplicate the pin")
	assert.Equal(t, 0, pins[0].Ordinal, "pin stays on its original message")
}

func TestReplaceSessionContentSourceUUIDBecomesDuplicateRestoresOnePin(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "pinned", SourceUUID: "becomes-duplicate",
		},
		db.Message{
			SessionID: "s1", Ordinal: 1, Role: "assistant",
			Content: "old tail", SourceUUID: "old-tail",
		},
	)
	msgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages")
	_, err = d.PinMessage(ctx, "s1", msgs[0].ID, nil)
	require.NoError(t, err, "PinMessage")

	require.NoError(t, d.ReplaceSessionContent(ctx, "s1", []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "pinned", SourceUUID: "becomes-duplicate",
		},
		{
			SessionID: "s1", Ordinal: 1, Role: "assistant",
			Content: "new duplicate", SourceUUID: "becomes-duplicate",
		},
	}, db.SessionSignalUpdate{}, nil), "ReplaceSessionContent")

	pins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1,
		"a newly duplicated UUID must use the guarded identity fallback")
	assert.Equal(t, 0, pins[0].Ordinal, "pin stays on its original message")
}

func TestReplaceSessionContentIdenticalDuplicatesKeepPin(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "same", SourceUUID: "duplicate",
		},
		db.Message{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content: "same", SourceUUID: "duplicate",
		},
		db.Message{
			SessionID: "s1", Ordinal: 2, Role: "assistant",
			Content: "truncated tail", SourceUUID: "tail",
		},
	)
	msgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages")
	require.Len(t, msgs, 3, "seeded messages")
	_, err = d.PinMessage(ctx, "s1", msgs[1].ID, nil)
	require.NoError(t, err, "PinMessage")

	// Only the tail changes; the identical duplicates survive intact,
	// so the pin must keep its saved ordinal instead of being dropped.
	require.NoError(t, d.ReplaceSessionContent(ctx, "s1", []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "same", SourceUUID: "duplicate",
		},
		{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content: "same", SourceUUID: "duplicate",
		},
	}, db.SessionSignalUpdate{}, nil), "ReplaceSessionContent")

	pins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1,
		"unchanged identical duplicates must keep the pin")
	assert.Equal(t, 1, pins[0].Ordinal, "pin stays at its saved ordinal")
}

func TestReplaceSessionContentIdenticalDuplicateMultiplicityChangeDropsPin(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "same", SourceUUID: "duplicate",
		},
		db.Message{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content: "same", SourceUUID: "duplicate",
		},
		db.Message{
			SessionID: "s1", Ordinal: 2, Role: "assistant",
			Content: "replaced tail", SourceUUID: "tail",
		},
	)
	msgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages")
	require.Len(t, msgs, 3, "seeded messages")
	_, err = d.PinMessage(ctx, "s1", msgs[1].ID, nil)
	require.NoError(t, err, "PinMessage")

	// The tail's identity changes (forcing a full replacement) and a
	// third identical duplicate takes its place: the saved ordinal can
	// no longer prove which duplicate was pinned, so the pin is
	// dropped.
	require.NoError(t, d.ReplaceSessionContent(ctx, "s1", []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "same", SourceUUID: "duplicate",
		},
		{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content: "same", SourceUUID: "duplicate",
		},
		{
			SessionID: "s1", Ordinal: 2, Role: "user",
			Content: "same", SourceUUID: "duplicate",
		},
	}, db.SessionSignalUpdate{}, nil), "ReplaceSessionContent")

	pins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	assert.Empty(t, pins,
		"changed duplicate multiplicity must drop the ambiguous pin")
}

func TestReplaceSessionMessagesIdenticalDuplicatesFollowLeadingInsert(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "same", SourceUUID: "dup",
		},
		db.Message{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content: "same", SourceUUID: "dup",
		},
	)
	msgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages")
	require.Len(t, msgs, 2, "seeded messages")
	_, err = d.PinMessage(ctx, "s1", msgs[1].ID, nil)
	require.NoError(t, err, "PinMessage")

	// A hidden row inserted before the duplicates shifts both while
	// their multiplicity stays equal: the pin must follow its
	// occurrence rank, not stay on the saved ordinal where the first
	// duplicate now sits.
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "context", SourceUUID: "env", IsSystem: true,
			SourceType: "system", SourceSubtype: "ide_opened_file",
		},
		{
			SessionID: "s1", Ordinal: 1, Role: "user",
			Content: "same", SourceUUID: "dup",
		},
		{
			SessionID: "s1", Ordinal: 2, Role: "user",
			Content: "same", SourceUUID: "dup",
		},
	}), "ReplaceSessionMessages")

	pins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "shifted duplicates must keep the pin")
	assert.Equal(t, 2, pins[0].Ordinal,
		"pin follows the second occurrence, not the saved ordinal")
}

func TestReplaceSessionMessagesLegacyPinFollowsEqualMessageShift(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")
	coretest.InsertMessages(t, d.DB,
		db.Message{SessionID: "s1", Ordinal: 0, Role: "user", Content: "intro"},
		db.Message{SessionID: "s1", Ordinal: 1, Role: "user", Content: "x"},
		db.Message{SessionID: "s1", Ordinal: 2, Role: "user", Content: "x"},
	)
	msgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages")
	require.Len(t, msgs, 3, "seeded messages")
	_, err = d.PinMessage(ctx, "s1", msgs[2].ID, nil)
	require.NoError(t, err, "PinMessage")

	// A hidden row inserted at the front shifts two equal visible
	// messages. The pin on the second "x" must follow its occurrence
	// rank to the shifted ordinal instead of re-attaching to the first
	// "x" that now occupies the saved ordinal.
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []db.Message{
		{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "context", IsSystem: true,
			SourceType: "system", SourceSubtype: "ide_opened_file",
		},
		{SessionID: "s1", Ordinal: 1, Role: "user", Content: "intro"},
		{SessionID: "s1", Ordinal: 2, Role: "user", Content: "x"},
		{SessionID: "s1", Ordinal: 3, Role: "user", Content: "x"},
	}), "ReplaceSessionMessages")

	pins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1, "shifted equal messages must keep the pin")
	assert.Equal(t, 3, pins[0].Ordinal,
		"pin follows the second occurrence, not the saved ordinal")
}

// TestWriteSessionBatchPreservesLegacyPinWhenMetadataBecomesHidden
// models re-uploading an unchanged transcript across the server change
// that started preserving IsSystem: the first upload stored every row
// with is_system = 0, the re-upload reclassifies the metadata row as
// hidden without moving anything, and the pin on the unchanged visible
// row must survive.
func TestWriteSessionBatchPreservesLegacyPinWhenMetadataBecomesHidden(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	base := db.Session{
		ID:               "upload-1",
		Project:          "proj",
		Machine:          coretest.DefaultMachine,
		Agent:            "claude",
		FirstMessage:     new("real question"),
		StartedAt:        new("2024-01-15T10:00:00Z"),
		MessageCount:     2,
		UserMessageCount: 1,
	}
	envelope := "<ide_opened_file>f</ide_opened_file>"
	oldUpload := []db.Message{
		{
			SessionID: "upload-1", Ordinal: 0, Role: "user",
			Content: envelope,
		},
		{
			SessionID: "upload-1", Ordinal: 1, Role: "user",
			Content: "real question",
		},
	}
	_, err := d.WriteSessionBatch([]db.SessionBatchWrite{{
		Session:         base,
		Messages:        oldUpload,
		DataVersion:     db.CurrentDataVersion(),
		ReplaceMessages: true,
	}})
	require.NoError(t, err, "initial upload")

	msgs, err := d.GetAllMessages(ctx, "upload-1")
	require.NoError(t, err, "GetAllMessages")
	require.Len(t, msgs, 2, "uploaded messages")
	_, err = d.PinMessage(ctx, "upload-1", msgs[1].ID, nil)
	require.NoError(t, err, "PinMessage")

	reupload := []db.Message{
		{
			SessionID: "upload-1", Ordinal: 0, Role: "user",
			Content: envelope, IsSystem: true,
			SourceType: "system", SourceSubtype: "ide_opened_file",
		},
		{
			SessionID: "upload-1", Ordinal: 1, Role: "user",
			Content: "real question",
		},
	}
	_, err = d.WriteSessionBatch([]db.SessionBatchWrite{{
		Session:         base,
		Messages:        reupload,
		DataVersion:     db.CurrentDataVersion(),
		ReplaceMessages: true,
	}})
	require.NoError(t, err, "re-upload")

	pins, err := d.ListPinnedMessages(ctx, "upload-1", "")
	require.NoError(t, err, "ListPinnedMessages")
	require.Len(t, pins, 1,
		"reclassified metadata must not drop the unchanged pin")
	assert.Equal(t, 1, pins[0].Ordinal, "pin stays at its saved ordinal")
}

func TestReplaceSessionContentMissingSourceUUIDDropsPin(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "s1", Ordinal: 0, Role: "user",
			Content: "gone", SourceUUID: "gone-uuid",
		},
		db.Message{
			SessionID: "s1", Ordinal: 1, Role: "assistant",
			Content: "removed", SourceUUID: "tail",
		},
	)
	msgs, err := d.GetAllMessages(ctx, "s1")
	require.NoError(t, err, "GetAllMessages")
	_, err = d.PinMessage(ctx, "s1", msgs[0].ID, nil)
	require.NoError(t, err, "PinMessage")

	require.NoError(t, d.ReplaceSessionContent(ctx, "s1", []db.Message{{
		SessionID: "s1", Ordinal: 0, Role: "assistant",
		Content: "unrelated", SourceUUID: "other-uuid",
	}}, db.SessionSignalUpdate{}, nil), "ReplaceSessionContent")

	pins, err := d.ListPinnedMessages(ctx, "s1", "")
	require.NoError(t, err, "ListPinnedMessages")
	assert.Empty(t, pins,
		"a vanished UUID must not fall back to an unrelated ordinal")
}

func TestCopyInsightsFrom(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Source DB with insights.
	srcPath := filepath.Join(dir, "src.db")
	srcDB := New(coretest.OpenUnmanaged(t, srcPath, "src"))
	_, err := srcDB.InsertInsight(t.Context(), Insight{
		Type:     "daily_activity",
		DateFrom: "2025-01-15",
		DateTo:   "2025-01-15",
		Agent:    "claude",
		Content:  "test insight content",
	})
	coretest.RequireNoError(t, err, "InsertInsight")
	srcDB.Close()

	// Destination DB (empty).
	dstPath := filepath.Join(dir, "dst.db")
	dstDB := New(coretest.OpenUnmanaged(t, dstPath, "dst"))
	defer dstDB.Close()

	// Copy insights from source.
	err = dstDB.CopyInsightsFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopyInsightsFrom")

	// Verify insights were copied.
	insights, err := dstDB.ListInsights(
		t.Context(), InsightFilter{},
	)
	coretest.RequireNoError(t, err, "ListInsights")
	require.Len(t, insights, 1, "len")
	assert.Equal(t, "test insight content", insights[0].Content, "content")
}

func TestStarSession(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s1", "proj")

	// Star existing session.
	ok, err := d.StarSession(ctx, "s1")
	require.NoError(t, err, "StarSession")
	require.True(t, ok, "StarSession should succeed for existing session")

	// Idempotent re-star — should still return true (session exists).
	ok, err = d.StarSession(ctx, "s1")
	require.NoError(t, err, "re-star")
	assert.True(t, ok, "re-star should return true (session exists, already starred)")
	// This is acceptable — the session is already starred.

	// Listed.
	ids, err := d.ListStarredSessionIDs(ctx)
	require.NoError(t, err, "ListStarredSessionIDs")
	assert.Equal(t, []string{"s1"}, ids, "listed = %v, want [s1]", ids)

	// Unstar.
	err = d.UnstarSession(ctx, "s1")
	require.NoError(t, err, "UnstarSession")
	ids, err = d.ListStarredSessionIDs(ctx)
	require.NoError(t, err, "ListStarredSessionIDs after unstar")
	assert.Empty(t, ids, "listed after unstar = %v, want []", ids)

	// Star non-existent session returns false (no FK error).
	ok, err = d.StarSession(ctx, "nonexistent")
	require.NoError(t, err, "StarSession nonexistent")
	assert.False(t, ok, "StarSession should return false for non-existent session")
}

func TestBulkStarSessions(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s1", "proj")
	coretest.InsertSession(t, d.DB, "s2", "proj")

	// Bulk star with mix of valid and invalid IDs.
	err := d.BulkStarSessions(ctx, []string{"s1", "s2", "nonexistent"})
	require.NoError(t, err, "BulkStarSessions")

	ids, err := d.ListStarredSessionIDs(ctx)
	require.NoError(t, err, "ListStarredSessionIDs")
	assert.Len(t, ids, 2, "listed")
}

func TestListStarredSessionIDsForScope(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s1", "alpha")
	coretest.InsertSession(t, d.DB, "s2", "beta")
	coretest.InsertSession(t, d.DB, "s3", "beta")

	_, err := d.StarSession(ctx, "s1")
	require.NoError(t, err, "StarSession s1")
	_, err = d.StarSession(ctx, "s2")
	require.NoError(t, err, "StarSession s2")

	all, err := d.ListStarredSessionIDsForScope(ctx, nil, nil)
	require.NoError(t, err, "unfiltered scope")
	assert.ElementsMatch(t, []string{"s1", "s2"}, all)

	alphaOnly, err := d.ListStarredSessionIDsForScope(ctx, []string{"alpha"}, nil)
	require.NoError(t, err, "include alpha")
	assert.Equal(t, []string{"s1"}, alphaOnly)

	excludeAlpha, err := d.ListStarredSessionIDsForScope(ctx, nil, []string{"alpha"})
	require.NoError(t, err, "exclude alpha")
	assert.Equal(t, []string{"s2"}, excludeAlpha)

	betaOnly, err := d.ListStarredSessionIDsForScope(ctx, []string{"beta"}, nil)
	require.NoError(t, err, "include beta (s3 unstarred)")
	assert.Equal(t, []string{"s2"}, betaOnly)
}

func TestPinMessageIdempotent(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s1", "proj")
	coretest.InsertMessages(t, d.DB, coretest.UserMsg("s1", 1, "hello"))

	// First pin should succeed.
	id1, err := d.PinMessage(t.Context(), "s1", 1, nil)
	require.NoError(t, err, "first PinMessage: id=%d", id1)
	require.NotZero(t, id1, "first PinMessage returned id=0")

	// Idempotent re-pin with same note must not return 0.
	id2, err := d.PinMessage(t.Context(), "s1", 1, nil)
	require.NoError(t, err, "idempotent PinMessage err")
	require.NotZero(t, id2,
		"idempotent PinMessage returned id=0; should return existing id")
	assert.Equal(t, id1, id2,
		"idempotent PinMessage id=%d, want %d", id2, id1)

	// Re-pin with different note should succeed and return same id.
	note := "important"
	id2b, err := d.PinMessage(t.Context(), "s1", 1, &note)
	require.NoError(t, err, "re-pin with note err")
	assert.Equal(t, id1, id2b,
		"re-pin with note id=%d, want %d", id2b, id1)

	// Pin with wrong session should return 0.
	id3, err := d.PinMessage(t.Context(), "nonexistent", 1, nil)
	require.NoError(t, err, "wrong-session PinMessage err")
	assert.Equal(t, int64(0), id3, "wrong-session PinMessage id=")
}

func TestLegacyPromptPinWithSharedPrefix(t *testing.T) {
	for _, tc := range []struct {
		agent, old, prompt, output string
	}{
		{"gemini", "review @notes.txt\n\nfile contents", "review @/home/me/proj/notes.txt", ""},
		{"qwen", "review @notes\nfile contents", "review @notes", ""},
		{"codex", "<user_shell_command><command>git status</command><result>clean</result></user_shell_command>", "!git status", ""},
		{"qwen", "review @notes\nfile contents", "review @notes", "file contents"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			ctx := t.Context()
			d := testDB(t)
			coretest.InsertSession(t, d.DB, "s", "project", func(s *db.Session) { s.Agent = tc.agent })
			coretest.InsertMessages(t, d.DB, db.Message{SessionID: "s", Role: "user", Content: tc.old, Timestamp: "2026-01-01T10:00:00Z"})
			msgs, err := d.GetAllMessages(ctx, "s")
			require.NoError(t, err)
			_, err = d.PinMessage(ctx, "s", msgs[0].ID, new("check this"))
			require.NoError(t, err)
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []db.Message{
				{SessionID: "s", Role: "user", Content: "review"},
				{SessionID: "s", Ordinal: 1, Role: "tool", SourceSubtype: "tool_result", Content: tc.output},
				{SessionID: "s", Ordinal: 2, Role: "user", Content: tc.prompt, Timestamp: "2026-01-01T10:00:00Z"},
				{SessionID: "s", Ordinal: 3, Role: "tool", SourceSubtype: "tool_result", Content: tc.output},
			}))
			pins, err := d.ListPinnedMessages(ctx, "s", "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, 2, pins[0].Ordinal)
			assert.Equal(t, new("check this"), pins[0].Note)
		})
	}
}

func TestLegacyQwenPromptPinMatchesStoredAttachment(t *testing.T) {
	for _, tc := range []struct {
		name, timestamp, prompt, attached string
		kept                              bool
	}{
		{"unrelated prompt at old timestamp", "2026-01-01T10:00:00Z", "other @todo", "todo contents", false},
		{"no timestamp", "", "review @notes", "file contents", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := testDB(t)
			coretest.InsertSession(t, d.DB, "s", "project", func(s *db.Session) { s.Agent = "qwen" })
			coretest.InsertMessages(t, d.DB, db.Message{SessionID: "s", Role: "user", Content: "review @notes\nfile contents", Timestamp: tc.timestamp})
			msgs, err := d.GetAllMessages(ctx, "s")
			require.NoError(t, err)
			_, err = d.PinMessage(ctx, "s", msgs[0].ID, new("check this"))
			require.NoError(t, err)
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []db.Message{
				{SessionID: "s", Role: "user", Content: tc.prompt, Timestamp: tc.timestamp},
				{SessionID: "s", Ordinal: 1, Role: "tool", SourceSubtype: "tool_result", Content: tc.attached},
			}))
			pins, err := d.ListPinnedMessages(ctx, "s", "")
			require.NoError(t, err)
			if !tc.kept {
				assert.Empty(t, pins)
				return
			}
			require.Len(t, pins, 1)
			assert.Equal(t, new("check this"), pins[0].Note)
		})
	}
}

func TestRewoundPromptPin(t *testing.T) {
	for _, tc := range []struct{ agent, role string }{
		{"codex", "user"}, {"codex", "assistant"}, {"gemini", "user"}, {"qwen", "user"},
	} {
		t.Run(tc.agent+"/"+tc.role, func(t *testing.T) {
			ctx := t.Context()
			d := testDB(t)
			coretest.InsertSession(t, d.DB, "s", "project", func(s *db.Session) { s.Agent = tc.agent })
			old := db.Message{SessionID: "s", Role: tc.role, Content: "review @notes", Timestamp: "2026-01-01T10:00:00Z"}
			first := old
			first.IsSystem, first.SourceSubtype = true, "withdrawn"
			coretest.InsertMessages(t, d.DB, old)
			msgs, err := d.GetAllMessages(ctx, "s")
			require.NoError(t, err)
			_, err = d.PinMessage(ctx, "s", msgs[0].ID, new("check this"))
			require.NoError(t, err)
			first.Ordinal = 1
			require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []db.Message{{SessionID: "s", Role: "assistant", Content: "earlier"}, first}))
			stored, err := d.GetAllMessages(ctx, "s")
			require.NoError(t, err)
			require.Len(t, stored, 2)
			assert.Equal(t, "withdrawn", stored[1].SourceSubtype)
			pins, err := d.ListPinnedMessages(ctx, "s", "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, 1, pins[0].Ordinal)
			assert.Equal(t, new("check this"), pins[0].Note)
		})
	}
}

func TestRewoundRetryKeepsVisiblePin(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s", "project", func(s *db.Session) { s.Agent = "codex" })
	first, second := coretest.UserMsg("s", 0, "continue"), coretest.UserMsg("s", 1, "discard")
	coretest.InsertMessages(t, d.DB, first, second)
	msgs, err := d.GetAllMessages(ctx, "s")
	require.NoError(t, err)
	_, err = d.PinMessage(ctx, "s", msgs[0].ID, new("original"))
	require.NoError(t, err)
	second.IsSystem, second.SourceSubtype = true, "withdrawn"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s", []db.Message{first, second, coretest.UserMsg("s", 2, "continue")}))
	pins, err := d.ListPinnedMessages(ctx, "s", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Zero(t, pins[0].Ordinal)
	assert.Equal(t, new("original"), pins[0].Note)
}
