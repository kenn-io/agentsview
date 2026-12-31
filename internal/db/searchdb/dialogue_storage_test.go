package searchdb

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestOpenMovesExistingDuplicateDialogue(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := New(coretest.OpenUnmanaged(t, path, "source"))
	coretest.InsertSession(t, d.DB, "s", "proj")
	coretest.InsertMessages(t, d.DB, coretest.DialogueStorageMessages("s")...)
	// Rebuild the shape an older release wrote: the copy in dialogue_text and
	// no marker column.
	_, err := d.Writer().Exec(t.Context(), `UPDATE messages SET dialogue_text = content WHERE dialogue_is_content = 1;
 ALTER TABLE messages DROP COLUMN dialogue_is_content;`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	dReopened27, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	d = New(dReopened27)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	assert.Equal(t, []sql.NullString{
		{}, {}, {String: "thinkcopy", Valid: true}, {String: "said\ndone", Valid: true},
	}, coretest.StoredDialogueColumn(t, d.DB, "s"))
	assert.Equal(t, []*string{new("plainneedle"), nil, new("thinkcopy"), new("said\ndone")}, coretest.DialogueValues(t, d.DB, "s"))
	found, err := d.Search(t.Context(), db.SearchFilter{Query: "plainneedle"})
	require.NoError(t, err)
	assert.Len(t, found.Results, 1)

	// The full-text update trigger is back: a later edit reaches the index.
	_, err = d.Writer().Exec(t.Context(),
		"UPDATE messages SET content = 'freshneedle', dialogue_text = 'freshneedle', dialogue_is_content = 0 WHERE session_id = 's' AND ordinal = 0")
	require.NoError(t, err)
	found, err = d.Search(t.Context(), db.SearchFilter{Query: "freshneedle"})
	require.NoError(t, err)
	assert.Len(t, found.Results, 1)
	found, err = d.Search(t.Context(), db.SearchFilter{Query: "plainneedle"})
	require.NoError(t, err)
	assert.Empty(t, found.Results)
}
