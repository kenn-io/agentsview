package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestConversationExportReopenKeepsColdArchiveCold(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "claude"}))
	require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: "chat", Role: "user", Content: "Question", SourceUUID: "one"}}))
	path := d.Path()
	require.NoError(t, d.Close())
	d, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	rows, active := coretest.ConversationProjectionState(t, d)
	assert.Zero(t, rows, "opening an archive does not build the projection")
	assert.False(t, active)
}
