package server_test

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestSessionSourceHTTP(t *testing.T) {
	te := setup(t)
	ctx := t.Context()
	require.NoError(t, te.db.UpsertSession(ctx, db.Session{ID: "source", Project: "demo", Machine: "test", Agent: "claude"}))
	require.NoError(t, te.db.InsertMessages(ctx, []db.Message{{SessionID: "source", Ordinal: 0, Role: "user", Content: "hello", ContentLength: 5}}))
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/sessions/source/source-revision", nil)
	rec := httptest.NewRecorder()
	te.handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotEmpty(t, body["source_revision"])
}
