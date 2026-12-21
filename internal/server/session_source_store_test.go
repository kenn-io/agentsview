package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

type sessionSourceFake struct {
	db.Store
	found bool
	err   error
}

func (f *sessionSourceFake) SessionSourceRevision(context.Context, string) (db.SessionSourceRevision, bool, error) {
	return db.SessionSourceRevision{TranscriptRevision: "1", SourceArchiveID: "archive", SourceDatabaseGeneration: "generation"}, f.found, f.err
}

func TestSessionSourceStore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		store  db.Store
		status int
	}{
		{"found", &sessionSourceFake{found: true}, http.StatusOK},
		{"missing", &sessionSourceFake{}, http.StatusNotFound},
		{"unavailable", &sessionSourceFake{err: db.ErrSessionRevisionUnavailable}, http.StatusNotImplemented},
		{"unsupported", struct{ db.Store }{}, http.StatusNotImplemented},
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
