package db_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestDuplicateDialogueStoredOnceAndRestoredOnRead(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "s", "proj")
	coretest.InsertMessages(t, d, coretest.DialogueStorageMessages("s")...)

	assert.Equal(t, []sql.NullString{
		{}, {}, {String: "thinkcopy", Valid: true}, {String: "said\ndone", Valid: true},
	}, coretest.StoredDialogueColumn(t, d, "s"))
	assert.Equal(t, []*string{new("plainneedle"), nil, new("thinkcopy"), new("said\ndone")}, coretest.DialogueValues(t, d, "s"))

	single, err := d.GetMessageByOrdinal(t.Context(), "s", 0)
	require.NoError(t, err)
	require.NotNil(t, single)
	assert.Equal(t, new("plainneedle"), single.DialogueText)
}
