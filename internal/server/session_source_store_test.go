package server

import (
	"context"
	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"net/http"
	"testing"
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
	require.Equal(t, http.StatusNotImplemented, err.(huma.StatusError).GetStatus())
	s.db = struct{ db.Store }{}
	_, err = s.humaSessionSourceRevision(t.Context(), &sessionSourceInput{ID: "demo"})
	require.Equal(t, http.StatusNotFound, err.(huma.StatusError).GetStatus())
}
