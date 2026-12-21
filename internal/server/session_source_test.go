package server_test

import (
	"encoding/json/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSessionSourceHTTP(t *testing.T) {
	te := setup(t)
	ctx := t.Context()
	require.NoError(t, te.db.UpsertSession(ctx, db.Session{ID: "source", Project: "demo", Machine: "test", Agent: "claude"}))
	require.NoError(t, te.db.InsertMessages(ctx, []db.Message{{SessionID: "source", Ordinal: 0, Role: "user", Content: "hello", ContentLength: 5}}))
	read := func(path string, status int) map[string]string {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/sessions/"+path, nil)
		rec := httptest.NewRecorder()
		te.handler.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code, rec.Body.String())
		var body map[string]string
		if status == 200 {
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		}
		return body
	}
	cheap := read("source/source-revision", 200)
	require.NotEmpty(t, cheap["source_revision"])
	require.NotContains(t, cheap, "source_proof")
	first := read("source/source-revision?proof=true", 200)
	require.Equal(t, cheap["source_revision"], first["source_revision"])
	require.NotContains(t, first, "source_proof")
	require.NoError(t, te.db.ReplaceSessionMessages(ctx, "source", []db.Message{{SessionID: "source", Ordinal: 0, Role: "user", Content: "world", ContentLength: 5}}))
	next := read("source/source-revision?proof=true", 200)
	require.NotEqual(t, first["source_revision"], next["source_revision"])
	read("missing/source-revision", 404)
}
