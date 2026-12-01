package server_test

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestInitializeConversationExportPublishesColdBatch(t *testing.T) {
	te := setup(t)
	for i := 0; i < 257; i++ {
		id := fmt.Sprintf("session-%03d", i)
		te.seedSession(t, id, "alpha", 1)
		require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{SessionID: id, Role: "user", Content: id}}))
	}
	w := te.requestJSON(t, http.MethodPost, "/api/v1/export/conversations/initialize", "")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	pending, err := te.db.ConversationExportPending(t.Context())
	require.NoError(t, err)
	require.True(t, pending)
	reader, err := db.OpenReadOnly(t.Context(), te.db.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	page, err := reader.ExportConversationChanges(t.Context(), db.ConversationExportOptions{})
	require.NoError(t, err)
	require.Len(t, page.Changes, 256)
	require.NoError(t, te.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER fail_pending BEFORE INSERT ON conversation_messages BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
		return err
	}))
	w = te.requestJSON(t, http.MethodPost, "/api/v1/export/conversations/initialize", "")
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.NoError(t, te.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DROP TRIGGER fail_pending`)
		return err
	}))
	w = te.requestJSON(t, http.MethodPost, "/api/v1/export/conversations/initialize", "")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	next, err := reader.ExportConversationChanges(t.Context(), db.ConversationExportOptions{Checkpoint: page.Checkpoint})
	require.NoError(t, err)
	require.Len(t, next.Changes, 1)
}

func TestInitializeConversationExportBuildsProjectionOnce(t *testing.T) {
	te := setup(t)
	te.seedSession(t, "chat", "alpha", 1)
	require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{
		SessionID: "chat", Role: "assistant", Content: "Saved reply", SourceUUID: "reply-one",
	}}))
	reader, err := db.OpenReadOnly(t.Context(), te.db.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	_, err = reader.ExportConversationChanges(t.Context(), db.ConversationExportOptions{})
	require.ErrorIs(t, err, db.ErrConversationInitializationRequired, "sync leaves a fresh archive cold")

	var response struct {
		DatabaseID  string `json:"database_id"`
		Initialized bool   `json:"initialized"`
	}
	w := te.requestJSON(t, http.MethodPost, "/api/v1/export/conversations/initialize", "")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.True(t, response.Initialized)
	page, err := reader.ExportConversationChanges(t.Context(), db.ConversationExportOptions{})
	require.NoError(t, err)
	assert.Equal(t, response.DatabaseID, page.DatabaseID)
	require.Len(t, page.Changes, 1)

	w = te.requestJSON(t, http.MethodPost, "/api/v1/export/conversations/initialize", "")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	assert.False(t, response.Initialized, "an active archive is not rebuilt")
}
