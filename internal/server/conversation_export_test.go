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

func TestInitializeConversationExportResumesPendingProjection(t *testing.T) {
	te := setup(t)
	for i := 0; i < 257; i++ {
		id := fmt.Sprintf("session-%03d", i)
		te.seedSession(t, id, "alpha", 1)
		require.NoError(t, te.db.InsertMessages(t.Context(), []db.Message{{SessionID: id, Role: "user", Content: id}}))
	}
	require.NoError(t, te.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER fail_pending BEFORE INSERT ON conversation_messages WHEN NEW.session_id='session-000' BEGIN SELECT RAISE(ABORT,'interrupted'); END`)
		return err
	}))
	_, err := te.db.EnsureConversationExportInitialized(t.Context())
	require.ErrorContains(t, err, "interrupted")
	require.NoError(t, te.db.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DROP TRIGGER fail_pending`)
		return err
	}))
	w := te.requestJSON(t, http.MethodPost, "/api/v1/export/conversations/initialize", "")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	pending, err := te.db.ConversationExportPending(t.Context())
	require.NoError(t, err)
	assert.False(t, pending)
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
