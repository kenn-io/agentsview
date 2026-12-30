package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

type sessionSourceFake struct {
	archivedb.Store
	found bool
	err   error
}

func (f *sessionSourceFake) ReadOnly() bool { return false }

func (f *sessionSourceFake) SessionSourceRevision(context.Context, string) (db.SessionSourceRevision, bool, error) {
	return db.SessionSourceRevision{TranscriptRevision: "1", SourceArchiveID: "archive", SourceDatabaseGeneration: "generation"}, f.found, f.err
}

func TestSessionSourceStore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		store  archivedb.Store
		status int
	}{
		{"found", &sessionSourceFake{found: true}, http.StatusOK},
		{"missing", &sessionSourceFake{}, http.StatusNotFound},
		{"unavailable", &sessionSourceFake{err: db.ErrSessionRevisionUnavailable}, http.StatusNotImplemented},
		{"unsupported", struct{ archivedb.Store }{}, http.StatusNotImplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{db: tc.store}
			result, err := s.humaSessionSourceRevision(t.Context(), &sessionSourceInput{ID: "demo"})
			if tc.status == http.StatusOK {
				require.NoError(t, err)
				require.Equal(t, "1", result.Body.TranscriptRevision)
				require.Equal(t, "archive", result.Body.SourceArchiveID)
				require.Equal(t, "generation", result.Body.SourceDatabaseGeneration)
				return
			}
			var statusErr huma.StatusError
			require.ErrorAs(t, err, &statusErr)
			require.Equal(t, tc.status, statusErr.GetStatus())
		})
	}
}

func TestSessionSourceRevisionUnavailableRouter(t *testing.T) {
	s := New(config.Config{PublicURL: "http://localhost", PublicOrigins: []string{"http://localhost"}}, &sessionSourceFake{err: db.ErrSessionRevisionUnavailable}, nil)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/api/v1/sessions/demo/source-revision", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusNotImplemented, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"code":"revision_unavailable"`)
	require.Contains(t, w.Body.String(), "session source revision is unavailable")
}

func TestSessionSourceRevisionLocalRouter(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	ctx := t.Context()
	require.NoError(t, database.UpsertSession(ctx, db.Session{ID: "demo", Agent: "codex", Project: "test"}))
	require.NoError(t, database.InsertMessages(ctx, []db.Message{{SessionID: "demo", Ordinal: 0, Role: "user", Content: "hello", ContentLength: 5}}))
	want, found, err := database.SessionSourceRevision(ctx, "demo")
	require.NoError(t, err)
	require.True(t, found)
	s := New(config.Config{PublicURL: "http://localhost", PublicOrigins: []string{"http://localhost"}}, database, nil)
	for _, tc := range []struct {
		id     string
		status int
	}{{"demo", http.StatusOK}, {"missing", http.StatusNotFound}} {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/api/v1/sessions/"+tc.id+"/source-revision", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		require.Equal(t, tc.status, w.Code, w.Body.String())
		if tc.status == http.StatusOK {
			var got db.SessionSourceRevision
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			require.Equal(t, want, got)
		} else {
			require.Contains(t, w.Body.String(), "Session not found")
		}
	}
}
