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

func (f *sessionSourceFake) SessionSourceRevision(context.Context, string) (string, bool, error) {
	return "revision", f.found, f.err
}

func TestSessionSourceStore(t *testing.T) {
	f := &sessionSourceFake{}
	s := &Server{db: f}
	f.err = db.ErrSessionRevisionUnavailable
	_, err := s.humaSessionSourceRevision(t.Context(), &sessionSourceInput{ID: "demo"})
	var statusErr huma.StatusError
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusNotImplemented, statusErr.GetStatus())
	s.db = struct{ db.Store }{}
	_, err = s.humaSessionSourceRevision(t.Context(), &sessionSourceInput{ID: "demo"})
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusNotFound, statusErr.GetStatus())
}
